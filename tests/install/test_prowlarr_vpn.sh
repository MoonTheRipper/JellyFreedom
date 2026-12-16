#!/usr/bin/env bash
# prowlarr_route_via_vpn sends Prowlarr's searches through the VPN and makes them fail
# closed: Prowlarr's proxy setting points at jf-netnsproxy inside the namespace, and a systemd
# drop-in (IPAddressDeny=any) stops Prowlarr reaching any public address directly, so a
# switched-off setting or a dead tunnel means a failed search, never one from the home
# address. (docs/dev/decisions.md D25.)
#
# The properties that matter, each guarded below:
#   * the filter is only ever installed together with OUR proxy — alone, it would make every
#     search fail;
#   * an operator's own proxy is never replaced, and never gets our filter;
#   * the opt-out undoes only what the installer set;
#   * the PUT changes the proxy fields and nothing else (it carries Prowlarr's password hash
#     back unchanged, which is what keeps the login intact);
#   * a re-run changes nothing and restarts nothing;
#   * a unit file that says "deny" is not trusted — enforcement is tested.
#
# autowire() returns early under JF_DESTDIR, so the main harness never reaches this code.
# The functions are extracted and driven against a mock Prowlarr instead (curl, systemctl,
# systemd-run and probe are stubbed).
set -uo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/../.." || exit 1

PASS=0; FAIL=0
ok_()   { printf '  \033[1;32m✓\033[0m %s\n' "$1"; PASS=$((PASS+1)); }
bad_()  { printf '  \033[1;31m✗\033[0m %s\n     %s\n' "$1" "$2"; FAIL=$((FAIL+1)); }

extract() { awk -v f="^$1\\\\(\\\\)\\\\{" '$0 ~ f {p=1} p {print} p && /^\}$/ {exit}' release/install.sh; }
FNS="prowlarr_wait_up prowlarr_vpn_dropin prowlarr_proxy_state prowlarr_proxy_put prowlarr_set_dropin prowlarr_filter_enforced prowlarr_record_route prowlarr_route_via_vpn"
fn="$(grep -E '^PROWLARR_API=|^NETNS_PROXY_PORT=' release/install.sh)"
for f in $FNS; do
  body="$(extract "$f")"
  grep -q "^$f(){" <<<"$body" || { echo "could not extract $f from release/install.sh"; exit 1; }
  fn="$fn
$body"
done

R="$(mktemp -d)"; trap 'rm -rf "$R"' EXIT
DROPIN="$R/units/prowlarr.service.d/20-jellyfreedom-vpn.conf"

# Prowlarr's host config as GET /api/v1/config/host returns it: the password field holds
# the stored HASH, not the password.
stock_host() {  # stock_host <proxyEnabled> [type] [host] [port]
  printf '{"bindAddress":"*","port":9696,"authenticationMethod":"forms","authenticationRequired":"enabled","username":"jellyfreedom","password":"HASHED-PW","passwordConfirmation":"","proxyEnabled":%s,"proxyType":"%s","proxyHostname":"%s","proxyPort":%s,"proxyUsername":"","proxyPassword":"","proxyBypassFilter":"","proxyBypassLocalAddresses":true}' \
    "$1" "${2:-http}" "${3:-}" "${4:-8080}"
}

# run_case <host json> [options...]
#   put=<code>      what Prowlarr answers a PUT with (default 202)
#   enforced=0|1    whether systemd enforces IPAddressDeny (default 1)
#   dropin=ours|stale|none   the drop-in before the run (default none)
#   direct=1        the opt-out file exists before the run
#   route=direct|vpn  the flag given on this run
#   netns=<ip>,<subnet>  what setup-netns.sh published (default: nothing, so the fallback)
# Leaves: $R/calls, $R/put.json (last PUT body), $R/host.json (Prowlarr's state after), $R/out
run_case() {
  local host="$1"; shift
  local put=202 enforced=1 dropin=none direct=0 route="" netns="" o
  for o in "$@"; do
    case "$o" in
      put=*) put="${o#put=}" ;; enforced=*) enforced="${o#enforced=}" ;; dropin=*) dropin="${o#dropin=}" ;;
      direct=*) direct="${o#direct=}" ;; route=*) route="${o#route=}" ;; netns=*) netns="${o#netns=}" ;;
    esac
  done
  rm -rf "${R:?}/units" "${R:?}/etc" "${R:?}/tmp" "$R/run"; mkdir -p "$R/units" "$R/etc" "$R/tmp" "$R/run"
  : > "$R/calls"; rm -f "$R/put.json"
  printf '%s' "$host" > "$R/host.json"
  [ "$direct" = 1 ] && echo "opted out" > "$R/etc/prowlarr-direct"
  if [ -n "$netns" ]; then printf 'VETH_HOST_IP=x\nVETH_VPN_IP=%s\nVETH_SUBNET=%s\n' "${netns%,*}" "${netns#*,}" > "$R/run/netns.env"; fi
  (
    export TMPDIR="$R/tmp"
    # Read by the eval'd installer code, which shellcheck cannot see.
    # shellcheck disable=SC2034
    D="" UNIT_DIR="$R/units" CONF_DIR="$R/etc" PROWLARR_ROUTE="$route" \
      PROWLARR_VPN_DROPIN="$DROPIN" PROWLARR_DIRECT_FILE="$R/etc/prowlarr-direct" NETNS_ENV="$R/run/netns.env"
    PUT_CODE="$put"; ENFORCED="$enforced"
    # shellcheck disable=SC2329
    ok(){ echo "ok: $*"; }
    # shellcheck disable=SC2329
    warn(){ echo "warn: $*"; }
    # shellcheck disable=SC2329
    hint(){ echo "hint: $*"; }
    # shellcheck disable=SC2329
    mark(){ echo "mark: $*"; }
    # shellcheck disable=SC2329
    sleep(){ :; }
    # shellcheck disable=SC2329
    probe(){ echo 200; }
    # shellcheck disable=SC2329
    systemctl(){ echo "systemctl $*" >> "$R/calls"; }
    # A filtered throwaway unit fails to reach localhost only when the filter is enforced.
    # shellcheck disable=SC2329
    systemd-run(){
      echo "systemd-run $*" >> "$R/calls"
      case "$*" in *IPAddressDeny=any*) [ "$ENFORCED" = 1 ] && return 7; return 0 ;; esac
      return 0
    }
    # The mock Prowlarr: GET returns the current host config; an accepted PUT replaces it.
    # shellcheck disable=SC2329
    curl(){
      printf 'curl' >> "$R/calls"; printf ' %q' "$@" >> "$R/calls"; echo >> "$R/calls"
      local out="" body="" put=0 a
      while [ $# -gt 0 ]; do
        a="$1"; shift
        case "$a" in
          -o) out="$1"; shift ;;
          -X) [ "$1" = PUT ] && put=1; shift ;;
          --data-binary) body="${1#@}"; shift ;;
          -H|--max-time|-w) shift ;;
        esac
      done
      if [ "$put" = 1 ]; then
        cp "$body" "$R/put.json"
        case "$PUT_CODE" in 2??) cp "$body" "$R/host.json" ;; esac
        printf '%s' "$PUT_CODE"; return 0
      fi
      if [ -n "$out" ] && [ "$out" != /dev/null ]; then cp "$R/host.json" "$out"; else cat "$R/host.json"; fi
    }
    eval "$fn"
    case "$dropin" in
      ours)  mkdir -p "${DROPIN%/*}"; prowlarr_vpn_dropin "${netns#*,}" > "$DROPIN"
             [ -n "$netns" ] || prowlarr_vpn_dropin 10.42.0.0/30 > "$DROPIN" ;;
      stale) mkdir -p "${DROPIN%/*}"; echo "[Service]" > "$DROPIN" ;;
    esac
    prowlarr_record_route
    prowlarr_route_via_vpn k
  ) > "$R/out" 2>&1
}
has()   { grep -qF -- "$1" "$2"; }
hj()    { python3 -c 'import json,sys; v=json.load(open(sys.argv[1])).get(sys.argv[2]); print(str(v).lower() if isinstance(v,bool) else v)' "$R/host.json" "$1" 2>/dev/null; }
pj()    { python3 -c 'import json,sys; v=json.load(open(sys.argv[1])).get(sys.argv[2]); print(str(v).lower() if isinstance(v,bool) else v)' "$R/put.json" "$1" 2>/dev/null; }
restarted() { grep -q '^systemctl restart prowlarr' "$R/calls"; }

printf '\033[1;33m▸ fresh install (no proxy): point Prowlarr at the VPN proxy and add the filter\033[0m\n'
run_case "$(stock_host false)"
[ "$(hj proxyEnabled)" = true ] && [ "$(hj proxyType)" = socks5 ] && [ "$(hj proxyHostname)" = 10.42.0.2 ] && [ "$(hj proxyPort)" = 1080 ] \
  && ok_ "proxy set to socks5 10.42.0.2:1080" || bad_ "proxy set" "$(cat "$R/host.json")"
[ "$(pj proxyBypassLocalAddresses)" = true ] && pj proxyBypassFilter | grep -q '192.168.0.0/16' && pj proxyBypassFilter | grep -q '100.64.0.0/10' \
  && ok_ "LAN and Tailscale skip the proxy, so Sonarr/Radarr keep working" || bad_ "bypass list" "$(pj proxyBypassFilter)"
[ "$(pj password)" = HASHED-PW ] && [ "$(pj username)" = jellyfreedom ] && [ "$(pj authenticationMethod)" = forms ] \
  && ok_ "the PUT carries the login back unchanged" || bad_ "login untouched" "$(cat "$R/put.json")"
[ -f "$DROPIN" ] && has 'IPAddressDeny=any' "$DROPIN" && has '192.168.0.0/16' "$DROPIN" && has ' 10.42.0.0/30' "$DROPIN" \
  && ok_ "drop-in written: deny everything but local, LAN and the namespace link" || bad_ "drop-in" "$(cat "$DROPIN" 2>/dev/null)"
! grep -Eq '^IPAddressAllow=.*(any|0\.0\.0\.0/0|::/0)' "$DROPIN" && ok_ "the allow-list holds no public range" || bad_ "no public range" "$(grep IPAddressAllow "$DROPIN")"
has 'Wants=jf-netnsproxy.service' "$DROPIN" && ok_ "Prowlarr pulls in the proxy it depends on" || bad_ "Wants= the proxy" "$(cat "$DROPIN")"
awk '/^systemctl daemon-reload/{d=1} d && /^systemctl restart prowlarr/{print "ok"; exit}' "$R/calls" | grep -q ok \
  && ok_ "daemon-reload, then restart Prowlarr so the filter applies" || bad_ "reload + restart" "$(cat "$R/calls")"
has 'fail rather than leak' "$R/out" && ! has 'mark:' "$R/out" && ok_ "says it is routed and enforced" || bad_ "success message" "$(cat "$R/out")"
[ -z "$(ls -A "$R/tmp")" ] && ok_ "no temporary files left behind" || bad_ "temp cleanup" "$(ls -A "$R/tmp")"

printf '\033[1;33m▸ a re-run over a routed Prowlarr changes nothing\033[0m\n'
run_case "$(stock_host true socks5 10.42.0.2 1080)" dropin=ours
[ ! -e "$R/put.json" ] && ok_ "no PUT" || bad_ "no PUT" "$(cat "$R/put.json")"
! restarted && ok_ "no needless restart" || bad_ "no restart" "$(cat "$R/calls")"
has 'fail rather than leak' "$R/out" && ok_ "still verifies enforcement and reports it" || bad_ "reports" "$(cat "$R/out")"

printf '\033[1;33m▸ our proxy but a stale or missing filter: rewrite the filter only\033[0m\n'
run_case "$(stock_host true socks5 10.42.0.2 1080)" dropin=stale
[ ! -e "$R/put.json" ] && ok_ "the setting is left alone" || bad_ "no PUT" "$(cat "$R/put.json")"
has 'IPAddressDeny=any' "$DROPIN" && restarted && ok_ "filter rewritten and Prowlarr restarted" || bad_ "filter rewritten" "$(cat "$DROPIN")"

printf '\033[1;33m▸ the operator set a proxy of their own: leave it, and give it no filter\033[0m\n'
run_case "$(stock_host true http 192.168.1.50 3128)" dropin=stale
[ ! -e "$R/put.json" ] && [ "$(hj proxyHostname)" = 192.168.1.50 ] && ok_ "their proxy is untouched" || bad_ "their proxy kept" "$(cat "$R/host.json")"
[ ! -e "$DROPIN" ] && ok_ "no filter (and a leftover one is removed)" || bad_ "no filter" "$(cat "$DROPIN")"
has '192.168.1.50:3128' "$R/out" && has 'not through JellyFreedom' "$R/out" && ok_ "says whose proxy it is and what that means" || bad_ "explains" "$(cat "$R/out")"
! has 'fail rather than leak' "$R/out" && ok_ "does not claim the VPN routing" || bad_ "no false claim" "$(cat "$R/out")"

printf '\033[1;33m▸ Prowlarr refuses the setting: NO filter, or every search would fail\033[0m\n'
run_case "$(stock_host false)" put=500
[ ! -e "$DROPIN" ] && ok_ "no filter without the proxy" || bad_ "no filter" "$(cat "$DROPIN")"
has 'mark: prowlarr searches not routed through the VPN' "$R/out" && ok_ "reported in the component table" || bad_ "marked" "$(cat "$R/out")"

printf '\033[1;33m▸ --prowlarr-direct over a routed Prowlarr: undo exactly what the installer set\033[0m\n'
run_case "$(stock_host true socks5 10.42.0.2 1080)" dropin=ours route=direct
[ -f "$R/etc/prowlarr-direct" ] && ok_ "the choice is remembered (so --update keeps it)" || bad_ "remembered" "no prowlarr-direct file"
[ "$(hj proxyEnabled)" = false ] && [ "$(pj password)" = HASHED-PW ] && ok_ "our proxy switched off, login untouched" || bad_ "proxy off" "$(cat "$R/host.json")"
[ ! -e "$DROPIN" ] && restarted && ok_ "filter removed, Prowlarr restarted" || bad_ "filter removed" "$(cat "$R/calls")"
has '--prowlarr-vpn' "$R/out" && ok_ "says how to undo the opt-out" || bad_ "explains undo" "$(cat "$R/out")"

printf '\033[1;33m▸ opted out earlier, re-run with no flags (what --update does): stay direct\033[0m\n'
run_case "$(stock_host false)" direct=1
[ ! -e "$R/put.json" ] && [ ! -e "$DROPIN" ] && ok_ "no proxy, no filter" || bad_ "stays direct" "$(cat "$R/calls")"

printf '\033[1;33m▸ opted out with a proxy of their own: that proxy stays\033[0m\n'
run_case "$(stock_host true http 192.168.1.50 3128)" direct=1
[ ! -e "$R/put.json" ] && ok_ "their proxy is not switched off" || bad_ "their proxy kept" "$(cat "$R/put.json")"

printf '\033[1;33m▸ --prowlarr-vpn after an opt-out: back through the VPN\033[0m\n'
run_case "$(stock_host false)" direct=1 route=vpn
[ ! -e "$R/etc/prowlarr-direct" ] && [ "$(hj proxyEnabled)" = true ] && [ -f "$DROPIN" ] \
  && ok_ "opt-out cleared, proxy and filter back" || bad_ "routed again" "$(cat "$R/out")"

printf '\033[1;33m▸ systemd does not enforce IPAddressDeny here: say so, do not claim fail-closed\033[0m\n'
run_case "$(stock_host false)" enforced=0
has 'mark: prowlarr VPN routing not enforced' "$R/out" && ! has 'fail rather than leak' "$R/out" \
  && ok_ "reported as not enforced" || bad_ "not enforced" "$(cat "$R/out")"

printf '\033[1;33m▸ a custom namespace subnet is followed, not assumed\033[0m\n'
run_case "$(stock_host false)" netns=10.99.0.6,10.99.0.4/30
[ "$(hj proxyHostname)" = 10.99.0.6 ] && has ' 10.99.0.4/30' "$DROPIN" \
  && ok_ "proxy and filter use the published address and subnet" || bad_ "custom subnet" "host=$(hj proxyHostname); $(grep IPAddressAllow "$DROPIN")"

printf '\033[1;33m▸ wiring\033[0m\n'
awk '/^autowire\(\)\{/{p=1} p&&/prowlarr_route_via_vpn "\$pw_key"/{r=NR} p&&/^}$/{exit} END{exit !r}' release/install.sh \
  && ok_ "autowire routes Prowlarr" || bad_ "autowire routes Prowlarr" "call missing"
awk '/^autowire\(\)\{/{p=1} p&&/STATUS\[flaresolverr\]/{f=NR} p&&/prowlarr_route_via_vpn/{r=NR} p&&/^}$/{exit} END{exit !(f&&r&&r>f)}' release/install.sh \
  && ! awk '/^autowire\(\)\{/{p=1} p&&/STATUS\[flaresolverr\].*!= *"ok"/{print; exit}' release/install.sh | grep -q . \
  && ok_ "routing does not depend on FlareSolverr working" || bad_ "independent of FlareSolverr" "an early return skips it"
grep -q 'indexerproxy?forceSave=true' release/install.sh \
  && ok_ "the FlareSolverr proxy is saved without Prowlarr's test (which needs the VPN up)" || bad_ "forceSave" "missing"
grep -q '20-jellyfreedom-vpn.conf' release/uninstall.sh \
  && ok_ "uninstall removes the filter" || bad_ "uninstall removes the filter" "not referenced"

echo
if [ "$FAIL" -gt 0 ]; then printf '\033[1;31m%d of %d checks FAILED\033[0m\n' "$FAIL" "$((PASS+FAIL))"; exit 1; fi
printf '\033[1;32m%d checks passed\033[0m\n' "$PASS"
