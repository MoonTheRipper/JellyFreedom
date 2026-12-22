package livetv

import (
	"bufio"
	"bytes"
	"encoding/csv"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"
)

var (
	// ErrNotPlaylist means the document is none of the formats below. From an address it is
	// usually an HTML page.
	ErrNotPlaylist = errors.New("that is not a channel list JellyFreedom can read")
	// ErrGuide, ErrCompressed and ErrSingleStream name the near misses, which have a next step.
	ErrGuide        = errors.New("that is a TV guide (XMLTV), not a list of channels")
	ErrCompressed   = errors.New("that file is compressed; unpack it and use the playlist inside")
	ErrSingleStream = errors.New("that file describes one stream, not a list of channels; paste the stream's address instead")
)

// Parse reads a channel list in any supported format: M3U, PLS, XSPF, ASX, JSON (W3U and
// similar), an Enigma2 bouquet, CSV, or plain text with one channel per line.
//
// The format is decided by content. File names and content types are wrong too often, and an
// address frequently has neither.
//
// sourceURL is where the document came from, and is empty for an uploaded file, whose
// relative addresses then have nothing to resolve against and are skipped. An address that is
// itself an HLS stream comes back as a single entry, so pasting one channel works too.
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
	if bytes.HasPrefix(data, []byte("PK\x03\x04")) || bytes.HasPrefix(data, []byte("\x1f\x8b")) {
		return nil, ErrCompressed
	}
	data = bytes.TrimSpace(toUTF8(data))
	if len(data) == 0 {
		return nil, ErrNotPlaylist
	}

	c := &collector{base: base, seen: map[string]bool{}}
	switch {
	case data[0] == '<':
		err = parseXML(data, c)
	case hasTag(string(data[:min(len(data), 16)]), "[playlist]"):
		err = parsePLS(data, c)
	case data[0] == '{' || data[0] == '[':
		err = parseJSON(data, c)
	case bouquetRe.Match(data):
		err = parseBouquet(data, c)
	case !m3uRe.Match(data):
		err = parseText(data, c)
	case IsManifest(data):
		if sourceURL == "" {
			return nil, ErrSingleStream
		}
		return &Playlist{Entries: []Entry{{Name: nameFromURL(base), URL: base.String()}}}, nil
	default:
		// An M3U with nothing in it is still an M3U.
		if err := parseM3U(data, c); err != nil && !errors.Is(err, errFull) {
			return nil, err
		}
		return &c.out, nil
	}
	if err != nil && !errors.Is(err, errFull) {
		return nil, err
	}
	if len(c.out.Entries) == 0 && c.out.Skipped == 0 {
		return nil, ErrNotPlaylist
	}
	return &c.out, nil
}

var (
	m3uRe     = regexp.MustCompile(`(?im)^\s*#EXT(M3U|INF)`)
	bouquetRe = regexp.MustCompile(`(?m)^\s*#SERVICE[ :]`)
)

// ── Collecting entries ────────────────────────────────────────────────────────

// errFull stops a parser once MaxEntries is reached. It is not a failure.
var errFull = errors.New("playlist is full")

type collector struct {
	base *url.URL
	seen map[string]bool
	out  Playlist
}

// add takes one channel and the address the document gave for it. Everything in e came from
// a third party, so this is the one place it is cleaned and checked.
func (c *collector) add(e Entry, raw string) error {
	// "http://a#http://b" lists alternatives for one channel. The first is the main one.
	if i := strings.Index(raw, "#http"); i > 0 {
		raw = raw[:i]
	}
	// Kodi's way of attaching headers: http://host/x.m3u8|User-Agent=A&Referer=B
	raw, headers, _ := strings.Cut(strings.TrimSpace(raw), "|")
	for _, h := range strings.Split(headers, "&") {
		// Not url.ParseQuery: it rejects the bare ";" found in most User-Agents.
		if k, v, ok := strings.Cut(h, "="); ok {
			if dec, err := url.QueryUnescape(v); err == nil {
				v = dec
			}
			setHeader(&e, k, v)
		}
	}
	u, err := c.base.Parse(strings.TrimSpace(raw))
	if err != nil || !isHTTP(u) || len(raw) > maxURLLen {
		c.out.Skipped++
		return nil
	}
	e.URL = u.String()
	if c.seen[e.URL] {
		return nil
	}
	if len(c.out.Entries) >= MaxEntries {
		c.out.Truncated = true
		return errFull
	}
	c.seen[e.URL] = true
	for _, f := range []*string{&e.TVGID, &e.Group, &e.UserAgent, &e.Referrer} {
		*f = clean(*f)
	}
	if e.Name = clean(resolutionRe.ReplaceAllString(e.Name, "")); e.Name == "" {
		e.Name = nameFromURL(u)
	}
	logo, err := url.Parse(strings.TrimSpace(e.Logo))
	if e.Logo = ""; err == nil && isHTTP(logo) && len(logo.String()) <= maxURLLen {
		e.Logo = logo.String()
	}
	c.out.Entries = append(c.out.Entries, e)
	return nil
}

// setHeader applies one named header, under any of the spellings playlists use.
func setHeader(e *Entry, key, val string) {
	switch fieldKey(key) {
	case "httpuseragent", "useragent":
		e.UserAgent = val
	case "httpreferrer", "httpreferer", "referrer", "referer":
		e.Referrer = val
	}
}

// toUTF8 undoes what Windows editors do to a text file. Without it "Télé" would lose its
// accents, and a UTF-16 file would not be recognised at all. A line that is not valid UTF-8
// is read as Latin-1, on its own, so one bad byte cannot garble the rest of the list.
func toUTF8(data []byte) []byte {
	if len(data) >= 2 && (data[0] == 0xff && data[1] == 0xfe || data[0] == 0xfe && data[1] == 0xff) {
		little := data[0] == 0xff
		var u []uint16
		for i := 2; i+1 < len(data); i += 2 {
			if little {
				u = append(u, uint16(data[i])|uint16(data[i+1])<<8)
			} else {
				u = append(u, uint16(data[i+1])|uint16(data[i])<<8)
			}
		}
		return []byte(string(utf16.Decode(u)))
	}
	data = bytes.TrimPrefix(data, []byte("\xef\xbb\xbf"))
	if utf8.Valid(data) {
		return data
	}
	lines := bytes.Split(data, []byte("\n"))
	for i, l := range lines {
		if !utf8.Valid(l) {
			r := make([]rune, len(l))
			for j, b := range l {
				r[j] = rune(b)
			}
			lines[i] = []byte(string(r))
		}
	}
	return bytes.Join(lines, []byte("\n"))
}

// eachLine calls f with every non-empty line, trimmed.
func eachLine(data []byte, f func(line string) error) error {
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		if line := strings.TrimSpace(sc.Text()); line != "" {
			if err := f(line); err != nil {
				return err
			}
		}
	}
	if sc.Err() != nil { // a line over 1 MB
		return ErrNotPlaylist
	}
	return nil
}

// ── Named fields: JSON and CSV ────────────────────────────────────────────────

// There is no standard for either, so a field is recognised by any of the names in use.
var (
	urlKeys   = []string{"url", "streamurl", "stream", "link", "src", "file", "address", "urllist", "urls"}
	nameKeys  = []string{"name", "title", "channelname", "channel", "label", "tvgname"}
	logoKeys  = []string{"tvglogo", "logo", "logourl", "image", "icon", "streamicon"}
	groupKeys = []string{"grouptitle", "group", "category", "categoryname", "genre"}
	idKeys    = []string{"tvgid", "epgid", "epgchannelid"}
	uaKeys    = []string{"httpuseragent", "useragent"}
	refKeys   = []string{"httpreferrer", "httpreferer", "referrer", "referer"}
)

// fieldKey makes "group-title", "group_title" and "GroupTitle" the same key.
func fieldKey(s string) string {
	return strings.Map(func(r rune) rune {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) {
			return -1
		}
		return unicode.ToLower(r)
	}, s)
}

func pick(fields map[string]string, keys []string) string {
	for _, k := range keys {
		if v := strings.TrimSpace(fields[k]); v != "" {
			return v
		}
	}
	return ""
}

func fromFields(f map[string]string) (Entry, string) {
	return Entry{Name: pick(f, nameKeys), TVGID: pick(f, idKeys), Logo: pick(f, logoKeys), Group: pick(f, groupKeys),
		UserAgent: pick(f, uaKeys), Referrer: pick(f, refKeys)}, pick(f, urlKeys)
}

// parseJSON finds channels wherever they sit. W3U nests them as groups → stations; others
// are a flat array. An object that holds a list of objects is a group, whose name its
// channels inherit, even when it has an address: a W3U file gives its own at the top.
func parseJSON(data []byte, c *collector) error {
	var doc any
	if json.Unmarshal(data, &doc) != nil && json.Unmarshal(dropTrailingCommas(data), &doc) != nil {
		return ErrNotPlaylist
	}
	var walk func(v any, group string, depth int) error
	walk = func(v any, group string, depth int) error {
		if depth > 12 {
			return nil
		}
		switch v := v.(type) {
		case []any:
			for _, x := range v {
				if err := walk(x, group, depth+1); err != nil {
					return err
				}
			}
		case map[string]any:
			fields := map[string]string{}
			var nested []string
			isGroup := false
			for k, x := range v {
				switch x := x.(type) {
				case string:
					fields[fieldKey(k)] = x
				case map[string]any:
					nested = append(nested, k)
				case []any:
					nested = append(nested, k)
					if len(x) > 0 {
						_, obj := x[0].(map[string]any)
						isGroup = isGroup || obj
					}
				}
			}
			e, addr := fromFields(fields)
			if strings.Contains(addr, "://") && !isGroup {
				if h, ok := v["headers"].(map[string]any); ok {
					for k, x := range h {
						if s, ok := x.(string); ok {
							setHeader(&e, k, s)
						}
					}
				}
				if e.Group == "" {
					e.Group = group
				}
				return c.add(e, addr)
			}
			// The outermost name is the list's own title, not a group.
			if e.Name != "" && depth > 0 {
				group = e.Name
			}
			sort.Strings(nested) // map order is random, and the channel order should not be
			for _, k := range nested {
				if err := walk(v[k], group, depth+1); err != nil {
					return err
				}
			}
		}
		return nil
	}
	return walk(doc, "", 0)
}

// dropTrailingCommas removes the comma in "[1, 2,]". JSON forbids it, and people who edit
// these files by hand leave it there; W3U's own sample does.
func dropTrailingCommas(data []byte) []byte {
	out := make([]byte, 0, len(data))
	quoted := false
	for i := 0; i < len(data); i++ {
		switch b := data[i]; {
		case quoted && b == '\\' && i+1 < len(data):
			out = append(out, b)
			i++
		case b == '"':
			quoted = !quoted
		case (b == ']' || b == '}') && !quoted:
			if t := bytes.TrimRight(out, " \t\r\n"); len(t) > 0 && t[len(t)-1] == ',' {
				out = t[:len(t)-1]
			}
		}
		out = append(out, data[i])
	}
	return out
}

// ── Plain text and CSV ────────────────────────────────────────────────────────

// textLineRe is "address" or "name, address". The address runs to the end of the line,
// because addresses contain commas more often than these files have a third column.
var textLineRe = regexp.MustCompile(`(?i)^(?:"?(.*?)"?\s*[,;|\t]\s*)?"?([a-z][a-z0-9+.-]*://[^\s"]+)"?$`)

// textGroupRe is the heading line of the "name,address" lists common for Asian channels.
var textGroupRe = regexp.MustCompile(`(?i)^(.*?)\s*,\s*#genre#$`)

func parseText(data []byte, c *collector) error {
	first, _, _ := strings.Cut(string(data), "\n")
	if delim := csvHeader(first); delim != 0 {
		return parseCSV(data, delim, c)
	}
	group, started := "", false
	return eachLine(data, func(line string) error {
		if m := textGroupRe.FindStringSubmatch(line); m != nil {
			group, started = m[1], true
			return nil
		}
		if strings.HasPrefix(line, "#") || strings.HasPrefix(line, "//") {
			return nil
		}
		m := textLineRe.FindStringSubmatch(line)
		if m == nil {
			// The first real line decides. Prose that mentions an address further down is not
			// a channel list.
			if !started {
				return ErrNotPlaylist
			}
			return nil
		}
		started = true
		return c.add(Entry{Name: m[1], Group: group}, m[2])
	})
}

// csvHeader returns the delimiter if line is a header row naming an address column.
func csvHeader(line string) rune {
	if strings.Contains(line, "://") {
		return 0
	}
	for _, d := range []rune{',', ';', '\t'} {
		cells := strings.Split(line, string(d))
		for _, cell := range cells {
			for _, k := range urlKeys {
				if len(cells) > 1 && fieldKey(cell) == k {
					return d
				}
			}
		}
	}
	return 0
}

func parseCSV(data []byte, delim rune, c *collector) error {
	r := csv.NewReader(bytes.NewReader(data))
	r.Comma, r.FieldsPerRecord, r.LazyQuotes = delim, -1, true
	var head []string
	for {
		rec, err := r.Read()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return ErrNotPlaylist
		}
		if head == nil {
			for _, h := range rec {
				head = append(head, fieldKey(h))
			}
			continue
		}
		f := map[string]string{}
		for i, v := range rec {
			if i < len(head) {
				f[head[i]] = v
			}
		}
		if e, addr := fromFields(f); addr != "" {
			if err := c.add(e, addr); err != nil {
				return err
			}
		}
	}
}

// ── PLS ───────────────────────────────────────────────────────────────────────

func parsePLS(data []byte, c *collector) error {
	files, titles := map[int]string{}, map[int]string{}
	if err := eachLine(data, func(line string) error {
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			return nil
		}
		k = strings.ToLower(strings.TrimSpace(k))
		for prefix, into := range map[string]map[int]string{"file": files, "title": titles} {
			if n, err := strconv.Atoi(strings.TrimPrefix(k, prefix)); err == nil && strings.HasPrefix(k, prefix) {
				into[n] = v
			}
		}
		return nil
	}); err != nil {
		return err
	}
	order := make([]int, 0, len(files))
	for n := range files {
		order = append(order, n)
	}
	sort.Ints(order)
	for _, n := range order {
		if err := c.add(Entry{Name: titles[n]}, files[n]); err != nil {
			return err
		}
	}
	return nil
}

// ── Enigma2 bouquets ──────────────────────────────────────────────────────────

// parseBouquet reads userbouquet.*.tv from an Enigma2 receiver:
//
//	#SERVICE 4097:0:1:0:0:0:0:0:0:0:http%3a//host/x.m3u8:Name
//	#DESCRIPTION Name
//
// The ten numbers are the receiver's own. A satellite channel has no address after them.
func parseBouquet(data []byte, c *collector) error {
	var cur Entry
	addr, group, marker, open := "", "", false, false
	flush := func() error {
		if !open {
			return nil
		}
		open = false
		if marker {
			group = strings.Trim(cur.Name, " -=*#")
			return nil
		}
		cur.Group = group
		return c.add(cur, addr)
	}
	err := eachLine(data, func(line string) error {
		switch {
		case hasTag(line, "#SERVICE"):
			if err := flush(); err != nil {
				return err
			}
			f := strings.SplitN(strings.TrimLeft(line[len("#SERVICE"):], ": "), ":", 11)
			cur, addr, open = Entry{}, "", true
			// 64 in the second field marks a heading.
			marker = len(f) > 1 && f[1] == "64"
			if len(f) < 11 {
				return nil
			}
			// Only the colon is escaped, so a full unescape would change the address.
			addr, cur.Name, _ = strings.Cut(f[10], ":")
			if strings.HasPrefix(cur.Name, "//") {
				addr, cur.Name = f[10], ""
			}
			addr = strings.NewReplacer("%3a", ":", "%3A", ":").Replace(addr)
			if marker {
				cur.Name = strings.TrimLeft(f[10], ":")
			}
		case hasTag(line, "#DESCRIPTION"):
			if d := strings.TrimLeft(line[len("#DESCRIPTION"):], ": "); d != "" {
				cur.Name = d
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	return flush()
}

// ── XSPF and ASX ──────────────────────────────────────────────────────────────

// parseXML reads XSPF (<playlist><track>) and ASX (<asx><entry>). ASX is not really XML: its
// tags mix case and its addresses hold bare ampersands, hence the lenient decoder.
func parseXML(data []byte, c *collector) error {
	d := xml.NewDecoder(bytes.NewReader(data))
	d.Strict = false
	d.Entity = xml.HTMLEntity
	// toUTF8 already converted it, whatever the declaration says.
	d.CharsetReader = func(_ string, in io.Reader) (io.Reader, error) { return in, nil }

	var cur Entry
	root, record, addr := "", "", ""
	var text strings.Builder
	for {
		// Raw, so that <Title>…</title> is not an error.
		tok, err := d.RawToken()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			// A damaged tail does not take the channels before it with it.
			if len(c.out.Entries) > 0 {
				return nil
			}
			return ErrNotPlaylist
		}
		switch t := tok.(type) {
		case xml.StartElement:
			name := strings.ToLower(t.Name.Local)
			text.Reset()
			switch {
			case root == "":
				root = name
				switch root {
				case "playlist":
					record = "track"
				case "asx":
					record = "entry"
				case "tv":
					return ErrGuide
				default:
					return ErrNotPlaylist
				}
			case name == record:
				cur, addr = Entry{}, ""
			case name == "ref" && root == "asx" && addr == "":
				for _, a := range t.Attr {
					if strings.EqualFold(a.Name.Local, "href") {
						addr = a.Value
					}
				}
			}
		case xml.CharData:
			if text.Len() <= maxURLLen { // nothing longer is a usable value
				text.Write(t)
			}
		case xml.EndElement:
			v := strings.TrimSpace(text.String())
			text.Reset()
			switch strings.ToLower(t.Name.Local) {
			case record:
				if addr != "" {
					if err := c.add(cur, addr); err != nil {
						return err
					}
				}
				cur, addr = Entry{}, ""
			case "title":
				cur.Name = v
			case "location":
				if addr == "" {
					addr = v
				}
			case "image":
				cur.Logo = v
			case "album":
				cur.Group = v
			case "option": // VLC writes #EXTVLCOPT lines out as <vlc:option>
				k, val, _ := strings.Cut(v, "=")
				setHeader(&cur, k, val)
			}
		}
	}
}
