package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"jellyfreedom/internal/config"
	"jellyfreedom/internal/jellyfin"
	"jellyfreedom/internal/store"
)

// liveTVFixture is a relay with one kept channel at upstreamURL.
func liveTVFixture(t *testing.T, upstreamURL string) (*liveTV, http.Handler, *store.LiveTVChannel) {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := loadPlayKey(db); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{}
	cfg.Server.PublicURL = "http://jf.lan:1990"
	cfg.WebSources.ProxyAddr = "127.0.0.1:1" // nothing listens here
	if _, err := db.SaveLiveTVSource(store.LiveTVSource{URL: "http://l/1", Genre: "news", Rating: "PG"},
		[]store.LiveTVChannel{{Name: `Ne"ws` + "\n#EXTINF:-1,Fake", Logo: "https://img.example/l.png", URL: upstreamURL,
			UserAgent: "UA/1", Referrer: "http://ref/", Genre: "news", Rating: "PG"}}, 60); err != nil {
		t.Fatal(err)
	}
	chans, err := db.ListLiveTVChannels()
	if err != nil || len(chans) != 1 {
		t.Fatalf("channels: %v %v", chans, err)
	}
	l := newLiveTV(db, cfg, jellyfin.New("", ""))
	mux := http.NewServeMux()
	registerLiveTVRelay(mux, l)
	registerLiveTVAPI(mux, l)
	return l, securityHeaders(mux), chans[0]
}

func get(h http.Handler, target string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", strings.TrimPrefix(target, "http://jf.lan:1990"), nil))
	return rec
}

func TestLiveTVPlaysAChannelWithoutNamingItsSource(t *testing.T) {
	var ua, ref string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ua, ref = r.UserAgent(), r.Referer()
		switch r.URL.Path {
		case "/start.m3u8":
			http.Redirect(w, r, "/moved/i.m3u8", http.StatusFound)
		case "/moved/i.m3u8":
			_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-TARGETDURATION:6\n#EXTINF:6,\nseg.ts\n")
		case "/moved/seg.ts":
			w.Header().Set("Content-Type", "text/html")
			w.Header().Set("Set-Cookie", "track=1")
			_, _ = io.WriteString(w, "\x47media")
		default:
			http.NotFound(w, r)
		}
	}))
	defer up.Close()
	l, h, c := liveTVFixture(t, up.URL+"/start.m3u8")
	l.http = up.Client()

	pl := get(h, l.tunerURL())
	if pl.Code != 200 || strings.Count(pl.Body.String(), "#EXTINF") != 2 || strings.Count(pl.Body.String(), "\n") != 3 {
		t.Fatalf("tuner playlist %d:\n%s", pl.Code, pl.Body)
	}
	if strings.Contains(pl.Body.String(), up.URL) || strings.Contains(pl.Body.String(), "img.example") {
		t.Errorf("the tuner playlist names a source:\n%s", pl.Body)
	}
	man := get(h, l.channelURL(c.ID))
	if man.Code != 200 || strings.Contains(man.Body.String(), "//") {
		t.Fatalf("manifest %d:\n%s", man.Code, man.Body)
	}
	lines := strings.Fields(man.Body.String())
	link := lines[len(lines)-1]
	if !strings.HasSuffix(link, "/media.ts") {
		t.Errorf("segment link lost its extension: %s", link)
	}
	if again := get(h, l.channelURL(c.ID)); again.Body.String() != man.Body.String() {
		t.Error("the same segment got a different link on reload")
	}
	seg := get(h, link)
	if seg.Code != 200 || seg.Body.String() != "\x47media" {
		t.Fatalf("segment %d %q", seg.Code, seg.Body)
	}
	if ct := seg.Header().Get("Content-Type"); ct != "video/mp2t" {
		t.Errorf("served upstream's content type: %q", ct)
	}
	if seg.Header().Get("Set-Cookie") != "" || !strings.Contains(seg.Header().Get("Content-Security-Policy"), "sandbox") {
		t.Errorf("headers: %v", seg.Header())
	}
	if ua != "UA/1" || ref != "http://ref/" {
		t.Errorf("segment request lost the channel's headers: %q %q", ua, ref)
	}
	if got, _ := l.db.GetLiveTVChannel(c.ID); got.LastOK == nil || got.LastError != "" {
		t.Errorf("health not recorded: %+v", got)
	}
}

// The guarantee the feature exists for.
func TestLiveTVNeverConnectsDirectly(t *testing.T) {
	var hits atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits.Add(1) }))
	defer up.Close()
	t.Setenv("HTTP_PROXY", up.URL)
	t.Setenv("http_proxy", up.URL)
	l, h, c := liveTVFixture(t, up.URL+"/a.m3u8")
	for _, u := range []string{l.channelURL(c.ID), sealedPath(upstream{URL: up.URL + "/s.ts"}, false), logoPath(up.URL + "/l.png")} {
		if rec := get(h, u); rec.Code != http.StatusBadGateway {
			t.Errorf("%s: got %d with the proxy down", u, rec.Code)
		}
	}
	if err := l.probe(context.Background(), upstream{URL: up.URL}); err == nil {
		t.Error("probe succeeded with the proxy down")
	}
	if n := hits.Load(); n != 0 {
		t.Fatalf("%d requests bypassed the VPN proxy", n)
	}
}

func TestLiveTVLinksCannotBeForged(t *testing.T) {
	l, h, c := liveTVFixture(t, "http://127.0.0.1:1/a.m3u8")
	good, _ := seal(upstream{URL: "http://a.example/s.ts"})
	flipped := []byte(good)
	flipped[len(flipped)/2] ^= 1
	for _, u := range []string{
		"/livetv/playlist.m3u", "/livetv/playlist.m3u?t=x",
		"/livetv/ch/" + c.ID + "/index.m3u8", "/livetv/ch/" + c.ID + "/index.m3u8?t=" + signIdentity(liveTVPlaylistID),
		"/livetv/s/" + string(flipped) + "/media.ts", "/livetv/s/aHR0cDovL2EvYg/media.ts", "/livetv/s/x/media.ts", "/livetv/logo/x",
	} {
		if rec := get(h, u); rec.Code != http.StatusForbidden {
			t.Errorf("%s: got %d", u, rec.Code)
		}
	}
	_ = l
}

func TestLiveTVRefusesPagesAndCatchesHiddenManifests(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/page.ts":
			_, _ = io.WriteString(w, "\n <html><script>alert(1)</script>")
		case "/hidden.ts":
			_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXTINF:1,\nhttp://direct.example/x.ts\n")
		case "/blocked.m3u8":
			_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXTINF:1,\nno.ts\n")
		case "/logo.png":
			_, _ = io.WriteString(w, `<svg xmlns="http://www.w3.org/2000/svg"><script/></svg>`)
		default:
			http.Error(w, "no", http.StatusForbidden)
		}
	}))
	defer up.Close()
	l, h, _ := liveTVFixture(t, up.URL+"/x")
	l.http = up.Client()
	if rec := get(h, sealedPath(upstream{URL: up.URL + "/page.ts"}, false)); rec.Code != http.StatusBadGateway || strings.Contains(rec.Body.String(), "script") {
		t.Errorf("served a page: %d %s", rec.Code, rec.Body)
	}
	if rec := get(h, sealedPath(upstream{URL: up.URL + "/hidden.ts"}, false)); rec.Code != 200 || strings.Contains(rec.Body.String(), "direct.example") {
		t.Errorf("a manifest posing as media leaked its addresses: %d %s", rec.Code, rec.Body)
	}
	if rec := get(h, logoPath(up.URL+"/logo.png")); rec.Code != http.StatusBadGateway {
		t.Errorf("served an SVG logo: %d", rec.Code)
	}
	if err := l.probe(context.Background(), upstream{URL: up.URL + "/blocked.m3u8"}); err == nil || !strings.Contains(err.Error(), "403") {
		t.Errorf("probe trusted a manifest whose video is refused: %v", err)
	}
}

func TestLiveTVAPINeedsAnAdmin(t *testing.T) {
	_, h, c := liveTVFixture(t, "http://127.0.0.1:1/a.m3u8")
	for _, r := range [][2]string{{"GET", "/api/livetv"}, {"POST", "/api/livetv/preview"}, {"POST", "/api/livetv/check"},
		{"POST", "/api/livetv/sources"}, {"DELETE", "/api/livetv/sources/1"}, {"DELETE", "/api/livetv/channels/" + c.ID},
		{"POST", "/api/livetv/channels/" + c.ID + "/rating"}, {"POST", "/api/livetv/sync"}, {"POST", "/api/livetv/protect"}} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(r[0], r[1], strings.NewReader("{}")))
		if rec.Code != http.StatusUnauthorized && rec.Code != http.StatusForbidden && rec.Code != http.StatusServiceUnavailable {
			t.Errorf("%s %s without a login: %d", r[0], r[1], rec.Code)
		}
	}
}

// Adult channels stay out of the tuner until a sync has confirmed that no limited account
// can see an unrated one. "Never checked" has to count as unsafe.
func TestLiveTVHoldsAdultChannelsUntilConfirmedSafe(t *testing.T) {
	l, h, _ := liveTVFixture(t, "http://127.0.0.1:1/a.m3u8")
	if _, err := l.db.SaveLiveTVSource(store.LiveTVSource{URL: "http://l/2", Genre: "adult", Rating: "XXX"},
		[]store.LiveTVChannel{{Name: "Late", URL: "http://x/late", Genre: "adult", Rating: "XXX"}}, 60); err != nil {
		t.Fatal(err)
	}
	listed := func() bool { return strings.Contains(get(h, l.tunerURL()).Body.String(), ",Late\n") }
	if listed() {
		t.Error("an adult channel was published before any check")
	}
	for v, want := range map[string]bool{"true": true, "false": false} {
		if err := l.db.SetSetting(liveTVAdultOKSetting, v); err != nil {
			t.Fatal(err)
		}
		if listed() != want {
			t.Errorf("adult_ok=%s: listed=%v", v, !want)
		}
	}
	// Jellyfin is not configured here, so the sync cannot check anybody and must not unlock.
	_ = l.db.SetSetting(liveTVAdultOKSetting, "")
	if st := l.syncOnce(); st.Error == "" || listed() {
		t.Errorf("a failed check released the adult channels: %+v", st)
	}
}
