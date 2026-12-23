package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"path"
	"strings"
	"sync"
	"time"

	"jellyfreedom/internal/config"
	"jellyfreedom/internal/jellyfin"
	"jellyfreedom/internal/livetv"
	"jellyfreedom/internal/netnsproxy"
	"jellyfreedom/internal/store"
)

// ── The Live TV relay ─────────────────────────────────────────────────────────
//
// Jellyfin plays an IPTV channel by fetching it itself, from the host, so a playlist added
// to Jellyfin directly shows the station and the ISP the home address. Here Jellyfin only
// ever talks to JellyFreedom: it gets our playlist, whose channels are our URLs, and every
// upstream byte is fetched through the in-namespace proxy. There is no direct fallback.
// When the tunnel is down, channels stop.

const (
	liveTVUserAgent = "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/142.0.0.0 Safari/537.36"
	// liveTVPlaylistID is the identity the tuner playlist's capability token signs. The
	// "livetv" prefix is neither a media type nor "p", so it cannot equal a play identity.
	liveTVPlaylistID = "livetv:playlist"
	maxLogoBytes     = 2 << 20
)

type liveTV struct {
	db   *store.Store
	cfg  *config.Config
	jf   *jellyfin.Client
	http *http.Client

	previewMu sync.Mutex
	previews  map[string]*liveTVPreview

	syncMu sync.Mutex
	sync   liveTVSync
	// again asks a sync that is already running for one more pass.
	again bool
}

func newLiveTV(db *store.Store, cfg *config.Config, jf *jellyfin.Client) *liveTV {
	dialer := netnsproxy.Dialer{Addr: cfg.WebSourcesProxyAddr(), Timeout: 20 * time.Second}
	return &liveTV{db: db, cfg: cfg, jf: jf, previews: map[string]*liveTVPreview{}, http: &http.Client{
		// No overall timeout: a raw stream is one response that lasts as long as someone
		// watches. Proxy is nil so HTTP_PROXY in the environment cannot reroute it.
		Transport: &http.Transport{
			Proxy:                 nil,
			DialContext:           dialer.DialContext,
			TLSHandshakeTimeout:   20 * time.Second,
			ResponseHeaderTimeout: 30 * time.Second,
			MaxIdleConnsPerHost:   6,
			IdleConnTimeout:       60 * time.Second,
		},
	}}
}

func liveTVChannelIdentity(id string) string { return "livetv:ch:" + id }

func validLiveTVToken(got, identity string) bool {
	want := signIdentity(identity)
	return want != "" && got != "" && hmac.Equal([]byte(got), []byte(want))
}

// ── Sealed links ──────────────────────────────────────────────────────────────

// upstream is one address the relay may fetch, with the headers its channel needs.
type upstream struct {
	URL       string `json:"u"`
	UserAgent string `json:"a,omitempty"`
	Referrer  string `json:"r,omitempty"`
}

func liveTVSealKeys() (enc, mac []byte, err error) {
	playKeyMu.RLock()
	defer playKeyMu.RUnlock()
	if len(playKey) == 0 {
		return nil, nil, errors.New("no signing key loaded")
	}
	derive := func(label string) []byte {
		h := hmac.New(sha256.New, playKey)
		h.Write([]byte(label))
		return h.Sum(nil)
	}
	return derive("livetv/seal"), derive("livetv/nonce"), nil
}

func liveTVAEAD(key []byte) (cipher.AEAD, error) {
	b, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(b)
}

// seal turns an address into an opaque, unforgeable token. /livetv/s/ is unauthenticated,
// because Jellyfin has no session, so this is what stops it being an open proxy.
//
// The nonce is derived from the content, so one address always seals to one token. Players
// compare segment addresses between manifest reloads, and a random nonce would make every
// segment look new. The only thing that gives away is that two links are the same.
func seal(up upstream) (string, error) {
	enc, mac, err := liveTVSealKeys()
	if err != nil {
		return "", err
	}
	plain, err := json.Marshal(up)
	if err != nil {
		return "", err
	}
	aead, err := liveTVAEAD(enc)
	if err != nil {
		return "", err
	}
	h := hmac.New(sha256.New, mac)
	h.Write(plain)
	nonce := h.Sum(nil)[:aead.NonceSize()]
	return base64.RawURLEncoding.EncodeToString(aead.Seal(nonce, nonce, plain, nil)), nil
}

func unseal(token string) (upstream, error) {
	var up upstream
	enc, _, err := liveTVSealKeys()
	if err != nil {
		return up, err
	}
	raw, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil {
		return up, err
	}
	aead, err := liveTVAEAD(enc)
	if err != nil {
		return up, err
	}
	if len(raw) < aead.NonceSize() {
		return up, errors.New("short token")
	}
	plain, err := aead.Open(nil, raw[:aead.NonceSize()], raw[aead.NonceSize():], nil)
	if err != nil {
		return up, err
	}
	return up, json.Unmarshal(plain, &up)
}

// mediaTypes is every type the relay will serve, by file extension. The bytes come from a
// third party and are served from our own origin, so upstream's Content-Type is never
// passed on: text/html there would be a script running with the dashboard's cookies.
var mediaTypes = map[string]string{
	".ts": "video/mp2t", ".m2ts": "video/mp2t", ".mp4": "video/mp4", ".m4s": "video/mp4",
	".m4v": "video/mp4", ".cmfv": "video/mp4", ".m4a": "audio/mp4", ".cmfa": "audio/mp4",
	".aac": "audio/aac", ".mp3": "audio/mpeg", ".ac3": "audio/ac3", ".ec3": "audio/eac3",
	".vtt": "text/vtt", ".webvtt": "text/vtt", ".key": "application/octet-stream",
}

// sealedPath is the relay link for one address. The file name is cosmetic to us and not to
// ffmpeg, whose HLS reader refuses a segment whose extension does not match its contents.
func sealedPath(up upstream, manifest bool) string {
	tok, err := seal(up)
	if err != nil {
		return "/livetv/s/unavailable/x"
	}
	name := "index.m3u8"
	if !manifest {
		ext := ".ts"
		if u, err := url.Parse(up.URL); err == nil {
			if e := strings.ToLower(path.Ext(u.Path)); mediaTypes[e] != "" {
				ext = e
			}
		}
		name = "media" + ext
	}
	return "/livetv/s/" + tok + "/" + name
}

// ── Fetching ──────────────────────────────────────────────────────────────────

func (l *liveTV) fetch(ctx context.Context, up upstream, rng string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, up.URL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", liveTVUserAgent)
	if up.UserAgent != "" {
		req.Header.Set("User-Agent", up.UserAgent)
	}
	if up.Referrer != "" {
		req.Header.Set("Referer", up.Referrer)
	}
	if rng != "" {
		req.Header.Set("Range", rng)
	}
	return l.http.Do(req)
}

// relay answers with whatever is at up, rewriting it first if it is a manifest. An empty
// contentType means only a manifest will do.
func (l *liveTV) relay(w http.ResponseWriter, r *http.Request, up upstream, contentType string) error {
	resp, err := l.fetch(r.Context(), up, r.Header.Get("Range"))
	if err != nil {
		http.Error(w, "could not reach the channel (is the VPN up?)", http.StatusBadGateway)
		return errors.New("could not be reached")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		http.Error(w, "the channel refused the request", http.StatusBadGateway)
		return fmt.Errorf("answered HTTP %d", resp.StatusCode)
	}

	h := w.Header()
	// Replaces the site-wide policy: nothing relayed is ever a page.
	h.Set("Content-Security-Policy", "default-src 'none'; sandbox")
	h.Set("Cache-Control", "no-store")

	// Decided by content, never by what the link was expected to be. A manifest handed on
	// as if it were media would carry its addresses to the player untouched.
	body := bufio.NewReaderSize(resp.Body, 64<<10)
	head, _ := body.Peek(512)
	head = bytes.TrimSpace(bytes.TrimPrefix(head, []byte("\xef\xbb\xbf")))
	if bytes.HasPrefix(head, []byte("#EXTM3U")) {
		data, err := io.ReadAll(io.LimitReader(body, livetv.MaxManifestBytes+1))
		if err != nil {
			http.Error(w, "the channel stopped answering", http.StatusBadGateway)
			return errors.New("stopped answering")
		}
		// Relative addresses resolve against where we ended up, not where we started.
		out, err := livetv.Rewrite(data, resp.Request.URL, func(abs string, manifest bool) string {
			return sealedPath(upstream{URL: abs, UserAgent: up.UserAgent, Referrer: up.Referrer}, manifest)
		})
		if err != nil {
			http.Error(w, livetv.ErrUnsupportedManifest.Error(), http.StatusBadGateway)
			return err
		}
		h.Set("Content-Type", "application/vnd.apple.mpegurl")
		_, _ = w.Write(out)
		return nil
	}
	if bytes.HasPrefix(head, []byte("<")) {
		http.Error(w, "the channel answered with a web page, not video", http.StatusBadGateway)
		return errors.New("answered with a web page")
	}

	if contentType == "" {
		// Endless plain video. A browser player would read it for ever, waiting for a manifest.
		http.Error(w, "this channel is plain video, not HLS", http.StatusUnsupportedMediaType)
		return errors.New("is plain video, not HLS")
	}

	h.Set("Content-Type", contentType)
	for _, k := range []string{"Content-Length", "Content-Range", "Accept-Ranges"} {
		if v := resp.Header.Get(k); v != "" {
			h.Set(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	defer trackStream()()
	_, _ = io.Copy(w, body)
	return nil
}

var errUnreachable = errors.New("could not be reached")

// probe reports whether a channel really delivers video: it follows the manifest down to
// the first media bytes. A manifest alone proves little, since a geo-blocked channel often
// serves one and then refuses every segment.
func (l *liveTV) probe(ctx context.Context, up upstream) error {
	ctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	for depth := 0; depth < 4; depth++ {
		resp, err := l.fetch(ctx, up, "")
		if err != nil {
			if depth > 0 {
				// The channel's own server answered; one it points at did not.
				return errors.New("its video server could not be reached")
			}
			return errUnreachable
		}
		data, rerr := io.ReadAll(io.LimitReader(resp.Body, 256<<10))
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("answered HTTP %d", resp.StatusCode)
		}
		t := bytes.TrimSpace(bytes.TrimPrefix(data, []byte("\xef\xbb\xbf")))
		if !bytes.HasPrefix(t, []byte("#EXTM3U")) {
			if len(t) == 0 || (rerr != nil && len(t) < 188) {
				return errors.New("sent no video")
			}
			if t[0] == '<' {
				return errors.New("answered with a web page")
			}
			if isText(t) {
				return errors.New("answered with text, not video")
			}
			return nil
		}
		next := ""
		if _, err := livetv.Rewrite(data, resp.Request.URL, func(abs string, _ bool) string {
			next = abs // the last address is the newest segment, the least likely to have expired
			return "x"
		}); err != nil {
			return errors.New("uses a format that cannot be relayed")
		}
		if next == "" {
			return errors.New("has nothing playing")
		}
		up.URL = next
	}
	return errors.New("has too many nested playlists")
}

// isText reports whether data opens with a run of plain text, as an error message or a link
// to another list does. Subtitles are text too, and belong to a stream that works.
func isText(data []byte) bool {
	if bytes.HasPrefix(data, []byte("WEBVTT")) {
		return false
	}
	for _, b := range data[:min(len(data), 64)] {
		if (b < 0x20 && b != '\t' && b != '\r' && b != '\n') || b > 0x7e {
			return false
		}
	}
	return true
}

// ── What Jellyfin fetches ─────────────────────────────────────────────────────

func (l *liveTV) channelURL(id string) string {
	return strings.TrimRight(l.cfg.Server.PublicURL, "/") + "/livetv/ch/" + id + "/index.m3u8?t=" +
		url.QueryEscape(signIdentity(liveTVChannelIdentity(id)))
}

// tunerURL is the one address Jellyfin's tuner is given.
func (l *liveTV) tunerURL() string {
	return strings.TrimRight(l.cfg.Server.PublicURL, "/") + "/livetv/playlist.m3u?t=" +
		url.QueryEscape(signIdentity(liveTVPlaylistID))
}

// quoteSafe keeps third-party text from ending an attribute or a line early.
var quoteSafe = strings.NewReplacer(`"`, "'", "\r", " ", "\n", " ")

func (l *liveTV) tunerPlaylist(chans []*store.LiveTVChannel) string {
	var b strings.Builder
	b.WriteString("#EXTM3U\n")
	for _, c := range chans {
		g, _ := store.GenreByID(c.Genre)
		fmt.Fprintf(&b, "#EXTINF:-1 tvg-id=\"jf-%s\" tvg-chno=\"%d\" group-title=\"%s\"", c.ID, c.Number, quoteSafe.Replace(g.Label))
		if c.Logo != "" {
			fmt.Fprintf(&b, " tvg-logo=\"%s%s\"", strings.TrimRight(l.cfg.Server.PublicURL, "/"), logoPath(c.Logo))
		}
		fmt.Fprintf(&b, ",%s\n%s\n", quoteSafe.Replace(c.Name), l.channelURL(c.ID))
	}
	return b.String()
}

func logoPath(raw string) string {
	tok, err := seal(upstream{URL: raw})
	if err != nil {
		return ""
	}
	return "/livetv/logo/" + tok
}

func registerLiveTVRelay(mux *http.ServeMux, l *liveTV) {
	mux.HandleFunc("GET /livetv/playlist.m3u", func(w http.ResponseWriter, r *http.Request) {
		if !validLiveTVToken(r.URL.Query().Get("t"), liveTVPlaylistID) {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		chans, err := l.published()
		if err != nil {
			httpFail(w, r, http.StatusInternalServerError, "could not read the channels", err)
			return
		}
		w.Header().Set("Content-Type", "audio/x-mpegurl; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = io.WriteString(w, l.tunerPlaylist(chans))
	})

	mux.HandleFunc("GET /livetv/ch/{id}/index.m3u8", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		if !validLiveTVToken(r.URL.Query().Get("t"), liveTVChannelIdentity(id)) {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		c, err := l.db.GetLiveTVChannel(id)
		if err != nil {
			httpFail(w, r, http.StatusInternalServerError, "could not read the channel", err)
			return
		}
		if c == nil {
			http.NotFound(w, r)
			return
		}
		problem := ""
		if err := l.relay(w, r, upstream{URL: c.URL, UserAgent: c.UserAgent, Referrer: c.Referrer}, "video/mp2t"); err != nil {
			problem = err.Error()
			slog.Warn("livetv: channel failed", "number", c.Number, "host", requestHost(c.URL), "problem", problem)
		}
		// The viewer leaving mid-request is not the channel's fault. And a player re-reads a
		// manifest every few seconds, so a healthy channel is recorded once a minute at most.
		fresh := c.LastError == "" && c.LastOK != nil && time.Since(*c.LastOK) < time.Minute
		if r.Context().Err() == nil && (problem != "" || !fresh) {
			_ = l.db.MarkLiveTVChannel(id, problem)
		}
	})

	mux.HandleFunc("GET /livetv/s/{token}/{name}", func(w http.ResponseWriter, r *http.Request) {
		up, err := unseal(r.PathValue("token"))
		if err != nil {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		ext := strings.ToLower(path.Ext(r.PathValue("name")))
		ct := mediaTypes[ext]
		if ct == "" && ext != ".m3u8" {
			ct = "video/mp2t"
		}
		if err := l.relay(w, r, up, ct); err != nil && r.Context().Err() == nil {
			slog.Debug("livetv: relay failed", "host", requestHost(up.URL), "err", err)
		}
	})

	mux.HandleFunc("GET /livetv/logo/{token}", func(w http.ResponseWriter, r *http.Request) {
		up, err := unseal(r.PathValue("token"))
		if err != nil {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
		defer cancel()
		resp, err := l.fetch(ctx, up, "")
		if err != nil {
			http.Error(w, "logo unavailable", http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		data, err := io.ReadAll(io.LimitReader(resp.Body, maxLogoBytes+1))
		// Sniffed, not believed. SVG is refused with everything else that is not a bitmap,
		// because it can carry script.
		ct := http.DetectContentType(data)
		if err != nil || resp.StatusCode != http.StatusOK || len(data) > maxLogoBytes || !strings.HasPrefix(ct, "image/") {
			http.Error(w, "logo unavailable", http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Type", ct)
		w.Header().Set("Content-Security-Policy", "default-src 'none'; sandbox")
		w.Header().Set("Cache-Control", "private, max-age=86400")
		_, _ = w.Write(data)
	})
}
