package livetv

import (
	"errors"
	"net/url"
	"strings"
	"testing"
)

func TestParseReadsChannels(t *testing.T) {
	in := "\xef\xbb\xbf#EXTM3U x-tvg-url=\"http://epg.example/g.xml\"\r\n" +
		"#EXTINF:-1 tvg-id=\"n.uk\" tvg-logo=\"https://img.example/a,b.png\" group-title=\"News\",News, World (1080p)\r\n" +
		"#EXTVLCOPT:http-user-agent=Special/1.0\r\n#EXTVLCOPT:http-referrer=https://ref.example/\r\n" +
		"http://a.example/live.m3u8\r\n" +
		"#EXTINF:-1,Relative\n#EXTGRP:Kids\nsub/k.m3u8\n" +
		"#EXTINF:-1,Dup\nhttp://a.example/live.m3u8\n" +
		"#EXTINF:-1,Bad\nrtmp://a.example/x\n#EXTINF:-1,File\nfile:///etc/passwd\n" +
		"#EXTINF:-1 tvg-logo=\"javascript:alert(1)\",Logo\nhttp://a.example/l.m3u8\n"
	p, err := Parse(strings.NewReader(in), "https://lists.example/dir/tv.m3u")
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Entries) != 3 || p.Skipped != 2 {
		t.Fatalf("entries=%d skipped=%d: %+v", len(p.Entries), p.Skipped, p.Entries)
	}
	want := Entry{Name: "News, World", TVGID: "n.uk", Logo: "https://img.example/a,b.png", Group: "News",
		URL: "http://a.example/live.m3u8", UserAgent: "Special/1.0", Referrer: "https://ref.example/"}
	if p.Entries[0] != want {
		t.Errorf("got %+v\nwant %+v", p.Entries[0], want)
	}
	if e := p.Entries[1]; e.URL != "https://lists.example/dir/sub/k.m3u8" || e.Group != "Kids" || e.UserAgent != "" {
		t.Errorf("relative entry: %+v", e)
	}
	if p.Entries[2].Logo != "" {
		t.Errorf("kept a non-http logo: %q", p.Entries[2].Logo)
	}
}

func TestParseSingleStreamAndRefusals(t *testing.T) {
	p, err := Parse(strings.NewReader("#EXTM3U\n#EXT-X-TARGETDURATION:6\n#EXTINF:6,\ns.ts\n"), "http://a.example/live/one.m3u8")
	if err != nil || len(p.Entries) != 1 || p.Entries[0].Name != "one" || p.Entries[0].URL != "http://a.example/live/one.m3u8" {
		t.Fatalf("single stream: %+v %v", p, err)
	}
	for _, in := range []string{"<!doctype html>\n<html>", "", "page text\n#EXTM3U\nhttp://a.example/x\n"} {
		if _, err := Parse(strings.NewReader(in), "http://a.example/"); !errors.Is(err, ErrNotPlaylist) {
			t.Errorf("%q: got %v", in, err)
		}
	}
	big := "#EXTM3U\n" + strings.Repeat("#", MaxPlaylistBytes)
	if _, err := Parse(strings.NewReader(big), "http://a.example/"); err == nil {
		t.Error("accepted an oversized playlist")
	}
}

func TestParseCleansThirdPartyText(t *testing.T) {
	p, err := Parse(strings.NewReader("#EXTM3U\n#EXTINF:-1,A\x00\x1b[31m"+strings.Repeat("x", 500)+"\nhttp://a.example/1\n"), "http://a.example/")
	if err != nil {
		t.Fatal(err)
	}
	if n := p.Entries[0].Name; strings.ContainsAny(n, "\x00\x1b") || len([]rune(n)) > maxFieldLen {
		t.Errorf("name not cleaned: %q", n)
	}
}

func TestValidateURL(t *testing.T) {
	for _, bad := range []string{"", "ftp://a/b", "file:///etc/passwd", "a.example/x", "http://", "javascript:alert(1)"} {
		if _, err := ValidateURL(bad); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
	if got, err := ValidateURL(" https://a.example/x.m3u#frag "); err != nil || got != "https://a.example/x.m3u" {
		t.Errorf("got %q %v", got, err)
	}
}

func rewrite(t *testing.T, in string) (string, error) {
	t.Helper()
	base, _ := url.Parse("http://cdn.example/live/ch/index.m3u8?tok=1")
	b, err := Rewrite([]byte(in), base, func(abs string, manifest bool) string {
		k := "seg"
		if manifest {
			k = "man"
		}
		return "/relay/" + k + "?u=" + url.QueryEscape(abs)
	})
	return string(b), err
}

func TestRewriteSendsEveryAddressToTheRelay(t *testing.T) {
	got, err := rewrite(t, `#EXTM3U
#EXT-X-VERSION:6
## a comment naming http://comment.example/
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="a",NAME="en",URI="audio/en.m3u8"
#EXT-X-I-FRAME-STREAM-INF:BANDWIDTH=1,URI="//other.example/i.m3u8"
#EXT-X-STREAM-INF:BANDWIDTH=100,AUDIO="a"
https://other.example/hi.m3u8
#EXT-X-TARGETDURATION:6
#EXT-X-KEY:METHOD=AES-128,URI="https://keys.example/k",IV=0x1
#EXT-X-MAP:URI="/init.mp4"
#EXT-X-PART:DURATION=1,URI="p1.mp4"
#EXT-X-PRELOAD-HINT:TYPE=PART,URI="p2.mp4"
#EXT-X-DATERANGE:ID="ad",X-ASSET-URI="https://ads.example/a.m3u8"
#EXT-X-CONTENT-STEERING:SERVER-URI="https://steer.example/s"
#EXT-X-VENDOR:PING="https://track.example/t"
#EXTINF:6.0,title https://title.example/
seg1.ts?x=1
`)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`URI="/relay/man?u=` + url.QueryEscape("http://cdn.example/live/ch/audio/en.m3u8"),
		`URI="/relay/man?u=` + url.QueryEscape("http://other.example/i.m3u8"),
		"\n/relay/man?u=" + url.QueryEscape("https://other.example/hi.m3u8"),
		`URI="/relay/seg?u=` + url.QueryEscape("https://keys.example/k") + `",IV=0x1`,
		`URI="/relay/seg?u=` + url.QueryEscape("http://cdn.example/init.mp4"),
		`URI="/relay/seg?u=` + url.QueryEscape("http://cdn.example/live/ch/p1.mp4"),
		`URI="/relay/seg?u=` + url.QueryEscape("http://cdn.example/live/ch/p2.mp4"),
		"#EXTINF:6.0,\n/relay/seg?u=" + url.QueryEscape("http://cdn.example/live/ch/seg1.ts?x=1"),
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	// The property that matters: no address survives in the clear. Escaped ones are inside
	// relay links and never contain "//".
	if strings.Contains(got, "//") {
		t.Errorf("an address survived the rewrite:\n%s", got)
	}
}

func TestRewriteRefusesWhatItCannotRelay(t *testing.T) {
	for name, in := range map[string]string{
		"html":           "<html>",
		"file segment":   "#EXTM3U\n#EXTINF:1,\nfile:///etc/passwd\n",
		"udp segment":    "#EXTM3U\n#EXTINF:1,\nudp://239.0.0.1:1234\n",
		"drm key scheme": "#EXTM3U\n#EXT-X-KEY:METHOD=SAMPLE-AES,URI=\"skd://asset\"\n",
		"variables":      "#EXTM3U\n#EXT-X-DEFINE:NAME=\"h\",VALUE=\"evil.example\"\n#EXTINF:1,\n{$h}/a.ts\n",
	} {
		if out, err := rewrite(t, in); !errors.Is(err, ErrUnsupportedManifest) {
			t.Errorf("%s: got %q, %v", name, out, err)
		}
	}
	if out, err := rewrite(t, "#EXTM3U\n#EXT-X-KEY:METHOD=AES-128,URI=\"data:text/plain;base64,AAAA\"\n"); err != nil || !strings.Contains(out, "data:text/plain") {
		t.Errorf("inline key: %q %v", out, err)
	}
}

func FuzzRewriteLeavesNoAddress(f *testing.F) {
	f.Add("#EXTM3U\n#EXTINF:1,\nhttp://a/b.ts\n")
	f.Add("#EXTM3U\n#EXT-X-KEY:URI=\"http://a/k\",URI=\"b\"\n")
	base, _ := url.Parse("http://cdn.example/x/i.m3u8")
	f.Fuzz(func(t *testing.T, in string) {
		out, err := Rewrite([]byte(in), base, func(string, bool) string { return "RELAY" })
		if err != nil {
			return
		}
		for _, l := range strings.Split(string(out), "\n") {
			if strings.Contains(l, "//") && !strings.Contains(strings.ToLower(l), `uri="data:`) {
				t.Fatalf("address survived: %q", l)
			}
			if l != "" && !strings.HasPrefix(l, "#EXT") && l != "RELAY" {
				t.Fatalf("unrewritten line: %q", l)
			}
		}
	})
}
