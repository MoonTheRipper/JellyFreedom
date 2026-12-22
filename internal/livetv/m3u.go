// Package livetv reads IPTV playlists and rewrites HLS manifests so that a channel can be
// relayed through the VPN without any address in it being fetched directly.
//
// It does no networking. Fetching belongs to the caller, which dials through the
// in-namespace proxy (internal/netnsproxy) and has no direct fallback.
package livetv

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/url"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	// MaxPlaylistBytes bounds a downloaded playlist. The largest public lists are a few MB.
	MaxPlaylistBytes = 8 << 20
	// MaxEntries bounds how many channels are read out of one playlist.
	MaxEntries = 5000

	maxFieldLen = 200
	maxURLLen   = 4096
)

// Entry is one channel as the playlist describes it.
type Entry struct {
	Name  string
	TVGID string
	Logo  string
	Group string
	URL   string
	// UserAgent and Referrer come from #EXTVLCOPT lines. Some streams refuse requests
	// without them.
	UserAgent string
	Referrer  string
}

// Playlist is a parsed playlist.
type Playlist struct {
	Entries []Entry
	// Truncated is set when the playlist held more than MaxEntries channels.
	Truncated bool
	// Skipped counts entries dropped because their address is not http or https.
	Skipped int
}

// ErrNotPlaylist means the document is not an M3U playlist, which is usually an HTML page.
var ErrNotPlaylist = errors.New("that address did not return an M3U playlist")

// resolutionRe matches the "(1080p)" public lists append to names. It is noise in a guide, and
// it changes when a station changes encoder, which would look like a different channel.
var resolutionRe = regexp.MustCompile(`\s*\(\d{3,4}[pi]\)`)

var attrRe = regexp.MustCompile(`([A-Za-z0-9_-]+)="([^"]*)"`)

// ValidateURL accepts an absolute http or https URL and returns it normalised.
func ValidateURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", errors.New("enter a playlist address")
	}
	if len(raw) > maxURLLen {
		return "", errors.New("that address is too long")
	}
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" {
		return "", errors.New("that is not a valid address")
	}
	if s := strings.ToLower(u.Scheme); s != "http" && s != "https" {
		return "", errors.New("the address must start with http:// or https://")
	}
	u.Fragment = ""
	return u.String(), nil
}

// Parse reads an M3U playlist fetched from sourceURL.
//
// An address that is itself an HLS stream, rather than a list of channels, comes back as a
// single entry pointing at sourceURL, so pasting one channel works too.
func Parse(r io.Reader, sourceURL string) (*Playlist, error) {
	base, err := url.Parse(sourceURL)
	if err != nil {
		return nil, fmt.Errorf("playlist address: %w", err)
	}
	data, err := io.ReadAll(io.LimitReader(r, MaxPlaylistBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read playlist: %w", err)
	}
	if len(data) > MaxPlaylistBytes {
		return nil, fmt.Errorf("that playlist is larger than %d MB", MaxPlaylistBytes>>20)
	}
	data = bytes.TrimPrefix(data, []byte("\xef\xbb\xbf"))
	if IsManifest(data) {
		return &Playlist{Entries: []Entry{{Name: nameFromURL(base), URL: base.String()}}}, nil
	}

	out := &Playlist{}
	seen := map[string]bool{}
	var cur Entry
	have, sawTag := false, false
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		switch {
		case line == "":
		case hasTag(line, "#EXTM3U"):
			sawTag = true
		case hasTag(line, "#EXTINF"):
			sawTag, have = true, true
			cur = parseExtinf(line)
		case hasTag(line, "#EXTGRP"):
			if have && cur.Group == "" {
				cur.Group = clean(afterColon(line))
			}
		case hasTag(line, "#EXTVLCOPT"):
			k, v, _ := strings.Cut(afterColon(line), "=")
			switch strings.ToLower(strings.TrimSpace(k)) {
			case "http-user-agent":
				cur.UserAgent = clean(v)
			case "http-referrer", "http-referer":
				cur.Referrer = clean(v)
			}
		case strings.HasPrefix(line, "#"):
		default:
			// Without a tag first this is HTML or plain text, not a playlist.
			if !sawTag {
				return nil, ErrNotPlaylist
			}
			e := cur
			cur, have = Entry{}, false
			ref, perr := base.Parse(line)
			if perr != nil || !isHTTP(ref) || len(line) > maxURLLen {
				out.Skipped++
				continue
			}
			e.URL = ref.String()
			if seen[e.URL] {
				continue
			}
			if len(out.Entries) >= MaxEntries {
				out.Truncated = true
				return out, nil
			}
			seen[e.URL] = true
			if e.Name == "" {
				e.Name = nameFromURL(ref)
			}
			out.Entries = append(out.Entries, e)
		}
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("read playlist: %w", err)
	}
	if !sawTag {
		return nil, ErrNotPlaylist
	}
	return out, nil
}

// parseExtinf reads `#EXTINF:-1 tvg-id="x" group-title="News",Channel name`.
func parseExtinf(line string) Entry {
	rest := afterColon(line)
	// The name starts at the first comma OUTSIDE quotes. Splitting on the last comma would
	// cut "News, World" in half, and on the first would cut a quoted attribute.
	attrs, name, quoted := rest, "", false
	for i := 0; i < len(rest); i++ {
		if rest[i] == '"' {
			quoted = !quoted
		} else if rest[i] == ',' && !quoted {
			attrs, name = rest[:i], rest[i+1:]
			break
		}
	}
	e := Entry{Name: clean(resolutionRe.ReplaceAllString(name, ""))}
	for _, m := range attrRe.FindAllStringSubmatch(attrs, -1) {
		switch strings.ToLower(m[1]) {
		case "tvg-id":
			e.TVGID = clean(m[2])
		case "tvg-name":
			if e.Name == "" {
				e.Name = clean(m[2])
			}
		case "tvg-logo":
			if u, err := url.Parse(strings.TrimSpace(m[2])); err == nil && isHTTP(u) && len(m[2]) <= maxURLLen {
				e.Logo = u.String()
			}
		case "group-title":
			e.Group = clean(m[2])
		}
	}
	return e
}

func hasTag(line, tag string) bool {
	return len(line) >= len(tag) && strings.EqualFold(line[:len(tag)], tag)
}

func afterColon(line string) string {
	_, v, _ := strings.Cut(line, ":")
	return strings.TrimSpace(v)
}

func isHTTP(u *url.URL) bool {
	s := strings.ToLower(u.Scheme)
	return (s == "http" || s == "https") && u.Hostname() != ""
}

func nameFromURL(u *url.URL) string {
	p := strings.TrimSuffix(strings.Trim(u.Path, "/"), ".m3u8")
	if i := strings.LastIndexByte(p, '/'); i >= 0 {
		p = p[i+1:]
	}
	if p = clean(p); p != "" {
		return p
	}
	return u.Hostname()
}

// clean drops control characters and bounds the length. Every field comes from a third
// party and ends up in a header, a playlist line or a database row.
func clean(s string) string {
	s = strings.Map(func(r rune) rune {
		if r == utf8.RuneError || unicode.IsControl(r) {
			return -1
		}
		return r
	}, s)
	s = strings.TrimSpace(s)
	if r := []rune(s); len(r) > maxFieldLen {
		s = strings.TrimSpace(string(r[:maxFieldLen]))
	}
	return s
}
