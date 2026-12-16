#!/usr/bin/env bash
# uninstall.sh — remove JellyFreedom.
#
#   sudo jellyfreedom uninstall            remove our app + plumbing; keep data, config,
#                                          and the third-party stack (Jellyfin etc.)
#   sudo jellyfreedom uninstall --all      also remove TorrServer, FlareSolverr and Prowlarr
#   sudo jellyfreedom uninstall --purge    --all, plus your database, config and VPN configs
#
# --purge destroys your library index and uploaded VPN configs. It asks first.
set -uo pipefail
[ "$(id -u)" -eq 0 ] || { echo "run as root"; exit 1; }

ALL=0; PURGE=0
for a in "$@"; do
  case "$a" in
    --all) ALL=1 ;;
    --purge) ALL=1; PURGE=1 ;;
    --yes|-y) ASSUME_YES=1 ;;
    --help|-h) sed -n '2,10p' "$0" | sed 's/^# \{0,1\}//'; exit 0 ;;
    *) echo "unknown option: $a" >&2; exit 2 ;;
  esac
done
say(){ printf '\033[1;36m==>\033[0m %s\n' "$*"; }

if [ "$PURGE" = 1 ] && [ "${ASSUME_YES:-0}" != 1 ]; then
  echo "--purge will DELETE your database, config and uploaded VPN configs."
  printf 'Type PURGE to confirm: '
  read -r reply </dev/tty || reply=""
  [ "$reply" = "PURGE" ] || { echo "aborted."; exit 1; }
fi

# Prowlarr outlives a plain uninstall, so undo what the installer set on it: the proxy setting
# that points into a namespace about to vanish, and the filter that confines Prowlarr to it.
# Left behind, every search would fail. A proxy the operator set is not ours, and stays.
PW_DROPIN=/etc/systemd/system/prowlarr.service.d/20-jellyfreedom-vpn.conf
if [ "$ALL" != 1 ] && [ -f /var/lib/prowlarr/config.xml ]; then
  say "switching Prowlarr back to this machine's own connection"
  pw_key="$(sed -n 's:.*<ApiKey>\([^<]*\)</ApiKey>.*:\1:p' /var/lib/prowlarr/config.xml | head -1)"
  vip="$(sed -n 's/^VETH_VPN_IP=//p' /run/vpntorrent/netns.env 2>/dev/null | head -1)"
  t="$(umask 077 && mktemp -d)"
  if [ -n "$pw_key" ] && curl -4 -fsS --max-time 10 -H "X-Api-Key: $pw_key" -o "$t/host.json" \
       http://127.0.0.1:9696/api/v1/config/host 2>/dev/null \
     && python3 - "$t/host.json" "${vip:-10.42.0.2}" > "$t/put.json" 2>/dev/null <<'PYEOF'
import json, sys
d = json.load(open(sys.argv[1]))
ours = (d.get("proxyEnabled") and str(d.get("proxyType", "")).lower() == "socks5"
        and d.get("proxyHostname") == sys.argv[2] and str(d.get("proxyPort")) == "1080")
if not ours:
    sys.exit(1)
d["proxyEnabled"] = False
print(json.dumps(d))
PYEOF
  then
    if curl -4 -fsS --max-time 15 -o /dev/null -X PUT -H "X-Api-Key: $pw_key" -H 'Content-Type: application/json' \
         --data-binary @"$t/put.json" http://127.0.0.1:9696/api/v1/config/host 2>/dev/null; then
      echo "  switched off Prowlarr's VPN proxy"
    else
      echo "  could not switch off Prowlarr's VPN proxy — do it under Settings → General → Proxy"
    fi
  fi
  rm -rf "$t"
fi
if [ -f "$PW_DROPIN" ]; then
  rm -f "$PW_DROPIN"; rmdir "${PW_DROPIN%/*}" 2>/dev/null || true
  systemctl daemon-reload 2>/dev/null || true
  [ "$ALL" = 1 ] || systemctl try-restart prowlarr.service 2>/dev/null || true
fi

say "stopping and disabling services"
UNITS="jellyfreedom.service jf-netnsproxy.service jf-tmpreaper.timer jf-tmpreaper.service
       vpntorrent-watchdog.timer vpntorrent-watchdog.service
       vpntorrent-portforward.service torrserver-netns.service vpntorrent-netns.service"
[ "$ALL" = 1 ] && UNITS="$UNITS flaresolverr.service prowlarr.service"
for u in $UNITS; do systemctl disable --now "$u" 2>/dev/null || true; done

/usr/sbin/ip netns del vpntorrent 2>/dev/null || true
/usr/sbin/ip link del veth-host 2>/dev/null || true

say "removing units, sudoers, AppArmor override and app files"
rm -f /etc/systemd/system/jellyfreedom.service \
      /etc/systemd/system/vpntorrent-netns.service \
      /etc/systemd/system/torrserver-netns.service \
      /etc/systemd/system/vpntorrent-portforward.service \
      /etc/systemd/system/vpntorrent-watchdog.service \
      /etc/systemd/system/vpntorrent-watchdog.timer \
      /etc/systemd/system/jf-netnsproxy.service \
      /etc/systemd/system/jf-tmpreaper.service \
      /etc/systemd/system/jf-tmpreaper.timer \
      /etc/sudoers.d/jellyfreedom \
      /etc/apparmor.d/local/wg-quick
rm -rf /opt/jellyfreedom /opt/vpntorrent /etc/netns/vpntorrent /run/vpntorrent
rm -f /usr/local/bin/jellyfreedom
systemctl daemon-reload 2>/dev/null || true
command -v apparmor_parser >/dev/null && apparmor_parser -r /etc/apparmor.d/wg-quick 2>/dev/null || true

if [ "$ALL" = 1 ]; then
  # These were installed by us, so --all removes them. Previously they were left behind
  # silently — roughly 1GB of orphaned files the "KEPT" notice never mentioned.
  say "removing the third-party components we installed"
  rm -f /etc/systemd/system/flaresolverr.service /etc/systemd/system/prowlarr.service
  systemctl daemon-reload 2>/dev/null || true
  rm -f /usr/local/bin/torrserver /usr/local/bin/yt-dlp
  # /var/lib/prowlarr was created by our installer and holds config.xml (the API key) and
  # prowlarr.db (indexer credentials and cookies). Leaving it behind meant a user who ran
  # --purge believing they had wiped their secrets had not: the directory stayed at 0755 with
  # a readable config for anyone on the box.
  rm -rf /opt/flaresolverr /opt/Prowlarr /opt/prowlarr /var/lib/torrserver /var/lib/flaresolverr \
         /var/lib/prowlarr
  echo "  removed TorrServer, yt-dlp, FlareSolverr and Prowlarr (including its API key and indexer database)"
  echo "  NOTE: Jellyfin is left installed — remove it with: sudo apt-get remove jellyfin"
fi

if [ "$PURGE" = 1 ]; then
  say "purging data and config"
  rm -rf /var/lib/jellyfreedom /etc/jellyfreedom /var/log/jellyfreedom-install.log
  for u in jellyfreedom torrserver flaresolverr prowlarr; do userdel "$u" 2>/dev/null || true; done
  echo "  removed data, config and service users"
  echo "  NOTE: your media library folders under /srv/jellyfreedom are NOT deleted."
fi

say "done."
if [ "$PURGE" != 1 ]; then
  echo "    KEPT (delete manually for a clean slate):"
  echo "      data:    /var/lib/jellyfreedom   (library index + uploaded VPN configs)"
  echo "      config:  /etc/jellyfreedom"
  echo "      library: /srv/jellyfreedom       (.strm files)"
  echo "      users:   jellyfreedom, torrserver, flaresolverr"
  [ "$ALL" != 1 ] && echo "      apps:    Jellyfin, Prowlarr, TorrServer, FlareSolverr  (use --all)"
fi

# A trailing `[ test ] && cmd` sets the script exit status when the test fails, so be
# explicit rather than letting the last conditional decide it.
exit 0
