package livetv

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"unicode"
	"unicode/utf16"
)

// parseFile parses in the way an upload does: with no address of its own.
func parseFile(t *testing.T, in string) *Playlist {
	t.Helper()
	p, err := Parse(strings.NewReader(in), "")
	if err != nil {
		t.Fatalf("%v\n%s", err, in)
	}
	return p
}

func TestParseEveryFormat(t *testing.T) {
	news := Entry{Name: "BBC News", Group: "News", URL: "http://a.example:8080/n.m3u8?a=1&b=2"}
	kids := Entry{Name: "Kika", Group: "Kids", URL: "https://b.example/k.m3u8"}
	ungrouped := func(e Entry) Entry { e.Group = ""; return e }
	with := func(e Entry, f func(*Entry)) Entry { f(&e); return e }
	for _, tc := range []struct {
		name, in string
		want     []Entry
		skipped  int
	}{
		{"m3u", "#EXTM3U\n#EXTINF:-1 group-title=\"News\",BBC News\nhttp://a.example:8080/n.m3u8?a=1&b=2\n" +
			"#EXTINF:-1 group-title=\"Kids\",Kika\nhttps://b.example/k.m3u8\n#EXTINF:-1,Rel\nsub/x.m3u8\n", []Entry{news, kids}, 1},
		{"m3u with Kodi headers", "#EXTM3U\n#EXTINF:-1,Kika\nhttps://b.example/k.m3u8|User-Agent=My/1 (X11; Linux)&Referer=http%3A%2F%2Fr.example%2F\n",
			[]Entry{with(ungrouped(kids), func(e *Entry) { e.UserAgent, e.Referrer = "My/1 (X11; Linux)", "http://r.example/" })}, 0},
		{"pls", "[playlist]\r\nTitle2=Kika\r\nFile2=https://b.example/k.m3u8\r\nFile1=http://a.example:8080/n.m3u8?a=1&b=2\r\nTitle1=BBC News\r\nLength1=-1\r\nFile10=rtmp://c/x\r\nNumberOfEntries=3\r\n",
			[]Entry{ungrouped(news), ungrouped(kids)}, 1},
		{"xspf", `<?xml version="1.0" encoding="ISO-8859-1"?>
<playlist version="1" xmlns="http://xspf.org/ns/0/" xmlns:vlc="http://www.videolan.org/vlc/playlist/ns/0/"><title>Mine</title><trackList>
<track><location>http://a.example:8080/n.m3u8?a=1&amp;b=2</location><title>BBC News</title><album>News</album><image>https://i.example/n.png</image>
<extension application="http://www.videolan.org/vlc/playlist/0"><vlc:option>http-user-agent=My/1</vlc:option></extension></track>
<track><title><![CDATA[Kika]]></title><album>Kids</album><location>https://b.example/k.m3u8</location></track>
<track><title>Disk</title><location>file:///etc/passwd</location></track></trackList></playlist>`,
			[]Entry{with(news, func(e *Entry) { e.Logo, e.UserAgent = "https://i.example/n.png", "My/1" }), kids}, 1},
		{"asx", `<ASX version="3.0"><Title>Mine</Title><Entry><Title>BBC News</title><REF HREF="http://a.example:8080/n.m3u8?a=1&b=2"/></Entry>
<entry><ref href="https://b.example/k.m3u8" /><title>Kika</title></entry></ASX>`, []Entry{ungrouped(news), ungrouped(kids)}, 0},
		{"w3u", `{"name":"Mine","author":"x","image":"http://i.example/l.png","groups":[
{"name":"News","image":"http://i.example/g.png","stations":[{"name":"BBC News","image":"https://i.example/n.png","url":"http://a.example:8080/n.m3u8?a=1&b=2","referer":"http://r.example/","userAgent":"My/1"}]},
{"name":"Kids","stations":[{"name":"Kika","url":"https://b.example/k.m3u8"}]}]}`,
			[]Entry{with(news, func(e *Entry) {
				e.Logo, e.Referrer, e.UserAgent = "https://i.example/n.png", "http://r.example/", "My/1"
			}), kids}, 0},
		{"w3u with its own address, headers and stray commas", `{"name":"Mine, [x,]","url":"http://lists.example/mine.w3u","groups":[
{"name":"News","url":"http://lists.example/news.w3u","stations":[{"name":"BBC News","url":"http://a.example:8080/n.m3u8?a=1&b=2","headers":{"User-Agent":"My/1 \",]","Referer":"http://r.example/"},"tags":["a","b",],},
]},],"stations":[{"name":"Kika","url":"https://b.example/k.m3u8"} , ]}`,
			[]Entry{with(news, func(e *Entry) { e.UserAgent, e.Referrer = `My/1 ",]`, "http://r.example/" }), ungrouped(kids)}, 0},
		{"flat json", `[{"channel":"bbc.uk","title":"BBC News","group-title":"News","tvg_id":"b1","url":"http://a.example:8080/n.m3u8?a=1&b=2","user_agent":null,"id":7},
{"name":"Kika","category":"Kids","stream_url":"https://b.example/k.m3u8"},{"name":"None","url":""}]`,
			[]Entry{with(news, func(e *Entry) { e.TVGID = "b1" }), kids}, 0},
		{"enigma2 bouquet", "#NAME Mine\n#SERVICE 1:64:1:0:0:0:0:0:0:0::--- News ---\n#DESCRIPTION --- News ---\n" +
			"#SERVICE 4097:0:1:0:0:0:0:0:0:0:http%3a//a.example%3a8080/n.m3u8?a=1&b=2:BBC News\n" +
			"#SERVICE 1:64:2:0:0:0:0:0:0:0:\n#DESCRIPTION == Kids ==\n" +
			"#SERVICE 5002:0:1:0:0:0:0:0:0:0:https%3A//b.example/k.m3u8\n#DESCRIPTION Kika\n" +
			"#SERVICE 1:0:19:283D:3FB:1:C00000:0:0:0:\n", []Entry{news, kids}, 1},
		{"csv", "Name;Group;Logo;Stream URL\n\"BBC News\";News;;http://a.example:8080/n.m3u8?a=1&b=2\nKika;Kids;javascript:x;https://b.example/k.m3u8\nBad;;;udp://239.0.0.1:1\n",
			[]Entry{news, kids}, 1},
		{"text with headings", "News,#genre#\nBBC News,http://a.example:8080/n.m3u8?a=1&b=2#http://spare.example/x\n\nKids,#genre#\nKika, https://b.example/k.m3u8\n",
			[]Entry{news, kids}, 0},
		{"bare addresses", "# mine\nhttp://a.example/x/one.m3u8\nhttp://a.example/two,b.m3u8\nhttp://a.example/x/one.m3u8\n",
			[]Entry{{Name: "one", URL: "http://a.example/x/one.m3u8"}, {Name: "two,b", URL: "http://a.example/two,b.m3u8"}}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := parseFile(t, tc.in)
			if p.Skipped != tc.skipped || len(p.Entries) != len(tc.want) {
				t.Fatalf("skipped %d, entries %+v", p.Skipped, p.Entries)
			}
			for i, w := range tc.want {
				if p.Entries[i] != w {
					t.Errorf("got  %+v\nwant %+v", p.Entries[i], w)
				}
			}
		})
	}
}

func TestParseExplainsNearMisses(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want error
	}{
		{`<?xml version="1.0"?><!DOCTYPE tv SYSTEM "x.dtd"><tv><channel id="a"/></tv>`, ErrGuide},
		{"PK\x03\x04rest", ErrCompressed}, {"\x1f\x8b\x08rest", ErrCompressed},
		{"#EXTM3U\n#EXT-X-TARGETDURATION:6\n#EXTINF:6,\nhttp://a.example/s.ts\n", ErrSingleStream},
		{"<rss><item><link>http://a.example/</link></item></rss>", ErrNotPlaylist},
		{`{"error":"no such user"}`, ErrNotPlaylist}, {"{broken", ErrNotPlaylist}, {"[playlist]\nFile1", ErrNotPlaylist},
		{"\x89PNG\r\n\x1a\n\x00\x00", ErrNotPlaylist}, {"Dear customer,\nBBC,http://a.example/x\n", ErrNotPlaylist}, {" \n", ErrNotPlaylist},
	} {
		if p, err := Parse(strings.NewReader(tc.in), ""); !errors.Is(err, tc.want) {
			t.Errorf("%q: got %+v, %v", tc.in, p, err)
		}
	}
}

func TestParseReadsWindowsEncodings(t *testing.T) {
	latin := "#EXTM3U\n#EXTINF:-1,T\xe9l\xe9\nhttp://a.example/1\n#EXTINF:-1,Zażółć\nhttp://a.example/2\n"
	p := parseFile(t, latin)
	if p.Entries[0].Name != "Télé" || p.Entries[1].Name != "Zażółć" {
		t.Errorf("mixed Latin-1: %+v", p.Entries)
	}
	for _, le := range []bool{true, false} {
		b := []byte{0xfe, 0xff}
		if le {
			b = []byte{0xff, 0xfe}
		}
		for _, u := range utf16.Encode([]rune("#EXTM3U\r\n#EXTINF:-1,Télé 😀\r\nhttp://a.example/1\r\n")) {
			if le {
				b = append(b, byte(u), byte(u>>8))
			} else {
				b = append(b, byte(u>>8), byte(u))
			}
		}
		if p := parseFile(t, string(b)); p.Entries[0].Name != "Télé 😀" {
			t.Errorf("UTF-16 le=%v: %+v", le, p.Entries)
		}
	}
}

func TestParseStopsAtTheLimit(t *testing.T) {
	var m3u, text strings.Builder
	m3u.WriteString("#EXTM3U\n")
	for i := 0; i <= MaxEntries; i++ {
		fmt.Fprintf(&m3u, "#EXTINF:-1,C%d\nhttp://a.example/%d\n", i, i)
		fmt.Fprintf(&text, "C%d,http://a.example/%d\n", i, i)
	}
	for name, in := range map[string]string{"m3u": m3u.String(), "text": text.String()} {
		if p := parseFile(t, in); len(p.Entries) != MaxEntries || !p.Truncated {
			t.Errorf("%s: %d entries, truncated=%v", name, len(p.Entries), p.Truncated)
		}
	}
}

// Whatever is uploaded, an entry is always a clean http address with a printable name.
func FuzzParseEntriesAreClean(f *testing.F) {
	for _, s := range []string{"#EXTM3U\n#EXTINF:-1 tvg-logo=\"http://l/\",A\nhttp://a/b|User-Agent=x\n", "[playlist]\nFile1=http://a/\n",
		"<asx><entry><ref href=\"http://a/&b\"/></entry></asx>", "<playlist><track><location>http://a/</location></track></playlist>",
		`{"groups":[{"name":"g","stations":[{"url":"http://a/"}]}]}`, "#SERVICE 4097:0:1:0:0:0:0:0:0:0:http%3a//a/:N\n",
		"name,url\nA,http://a/\n", "G,#genre#\nA,http://a/#http://b/\n", "\xff\xfeh\x00", "http://\u008a/"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, in string) {
		p, err := Parse(strings.NewReader(in), "")
		if err != nil {
			return
		}
		for _, e := range p.Entries {
			if !strings.HasPrefix(e.URL, "http://") && !strings.HasPrefix(e.URL, "https://") {
				t.Fatalf("address %q", e.URL)
			}
			if e.Logo != "" && !strings.HasPrefix(e.Logo, "http://") && !strings.HasPrefix(e.Logo, "https://") {
				t.Fatalf("logo %q", e.Logo)
			}
			for _, s := range []string{e.Name, e.Group, e.TVGID, e.UserAgent, e.Referrer, e.URL} {
				if strings.IndexFunc(s, unicode.IsControl) >= 0 {
					t.Fatalf("control character in %+v", e)
				}
			}
			if e.Name == "" {
				t.Fatalf("no name: %+v", e)
			}
		}
	})
}
