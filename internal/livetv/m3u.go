// Package livetv reads IPTV channel lists and rewrites HLS manifests so that a channel can be
// relayed through the VPN without any address in it being fetched directly.
//
// It does no networking. Fetching belongs to the caller, which dials through the
// in-namespace proxy (internal/netnsproxy) and has no direct fallback.
package livetv

import (
	"errors"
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

// parseM3U reads M3U and M3U8 channel lists.
func parseM3U(data []byte, c *collector) error {
	var cur Entry
	have, sawTag := false, false
	return eachLine(data, func(line string) error {
		switch {
		case hasTag(line, "#EXTM3U"):
			sawTag = true
		case hasTag(line, "#EXTINF"):
			sawTag, have = true, true
			cur = parseExtinf(line)
		case hasTag(line, "#EXTGRP"):
			if have && cur.Group == "" {
				cur.Group = afterColon(line)
			}
		case hasTag(line, "#EXTVLCOPT"):
			k, v, _ := strings.Cut(afterColon(line), "=")
			setHeader(&cur, k, v)
		case strings.HasPrefix(line, "#"):
		default:
			// Text before the first tag means this is a page that quotes a playlist.
			if !sawTag {
				return ErrNotPlaylist
			}
			e := cur
			cur, have = Entry{}, false
			return c.add(e, line)
		}
		return nil
	})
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
	e := Entry{Name: strings.TrimSpace(name)}
	for _, m := range attrRe.FindAllStringSubmatch(attrs, -1) {
		switch strings.ToLower(m[1]) {
		case "tvg-id":
			e.TVGID = m[2]
		case "tvg-name":
			if e.Name == "" {
				e.Name = m[2]
			}
		case "tvg-logo":
			e.Logo = m[2]
		case "group-title":
			e.Group = m[2]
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
	for _, name := range []string{p, u.Hostname()} {
		if name = clean(name); name != "" {
			return name
		}
	}
	return "Channel"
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
