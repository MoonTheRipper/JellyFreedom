// Package titlelist turns a pasted list of movies and shows into TMDB titles.
//
// The lists come from anywhere: a chatbot's numbered answer with a sentence after every
// title, a spreadsheet, a line of names separated by commas. So nothing here assumes a
// format. Parse finds what COULD be a title on each line and in how many ways the line can
// be read ("Death Race 2000" is a name, "Inception 2010" is a name and a year), and Match
// lets TMDB decide between those readings.
package titlelist

import (
	"encoding/csv"
	"html"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
)

const (
	KindMovie = "movie"
	KindTV    = "tv"

	// MaxTitles is how many titles one list may hold. Each costs a few TMDB calls.
	MaxTitles = 200

	minYear = 1888
	// A sentence this long is not a title. The longest well-known one, "Dr. Strangelove
	// or: How I Learned to Stop Worrying and Love the Bomb", is thirteen words.
	maxTitleWords = 16
)

// Reading is one way to read a line: a name, and the year when the line has one.
type Reading struct {
	Title string
	Year  int
}

// Entry is one title someone asked for, before TMDB has been consulted.
type Entry struct {
	Line     string    // the text it came from, for showing back to the user
	Readings []Reading // most likely first, never empty
	Kind     string    // KindMovie, KindTV, or "" when the text does not say
	Seasons  []int     // seasons the text names, nil for none
	// Weak marks text that is probably a heading, a sentence or part of a description. It
	// only counts when it is exactly the name of something known.
	Weak bool
	// Parts is the same text read as several titles: "Inception, The Matrix, Se7en". It
	// is used only when the text is not one title, because "The Good, the Bad and the
	// Ugly" has a comma too.
	Parts []Entry
}

// List is a parsed text.
type List struct {
	Entries []Entry
	Skipped []string // lines that are not titles
	Dropped int      // titles past MaxTitles
}

var (
	reMarker = regexp.MustCompile(`^(?:[-*+•●○◦▪▫■□·‣⁃►▶→>✓✔☐☑✅]+\s*|\[[ xX✓]?\]\s*|(?:\(\d{1,2}\)|\d{1,3}[.)\]])(?:\s+|$)|#\d{1,3}[.):]?\s+|\d{1,3}\s+-\s+|0\d\s+|[a-zA-Z]\)\s+)`)
	reNumber = regexp.MustCompile(`^(\d{1,3})(?:\s*:)?\s+\S`)
	reLink   = regexp.MustCompile(`!?\[([^\]]+)\]\([^)\s]*(?:\s+"[^"]*")?\)`)
	reURL    = regexp.MustCompile(`\bhttps?://\S+`)
	reStrong = regexp.MustCompile(`^(?:\*\*|__)(.+?)(?:\*\*|__)`)
	reEmph   = regexp.MustCompile(`^[*_]([^*_\s][^*_]*)[*_](?:\W|$)`)
	reQuoted = regexp.MustCompile(`^"([^"]+)"`)
	reRating = regexp.MustCompile(`(?i)(?:\bimdb\b\s*:?\s*)?\b\d{1,2}(?:[.,]\d)?\s*/\s*10\b|\b(?:imdb|rating)\b\s*:?\s*\d{1,2}(?:[.,]\d)?\b|\b\d{1,3}\s*%`)

	reBracketYear = regexp.MustCompile(`[(\[{]([^()\[\]{}]*)[)\]}]`)
	reYear        = regexp.MustCompile(`\b((?:18|19|20)\d\d)\b(?:-\d\d-\d\d\b)?`)
	reRange       = regexp.MustCompile(`(?i)\b((?:18|19|20)\d\d)\s*-\s*(?:(?:(?:18|19|20)\d\d|\d\d|present|now|today|ongoing|current|heute|\?)\b|\?|$|[)\]},;])`)
	reOnlyYear    = regexp.MustCompile(`^\W*(?:18|19|20)\d\d\W*$`)

	seasonWord = `(?:seasons?|staffeln?|saisons?|temporadas?)`
	reSeason   = regexp.MustCompile(`(?i)[\s,:(\[-]*\b(?:` + seasonWord + `\s*(\d{1,2})(?:\s*(?:-|to|and|&|\+|bis)\s*(?:season\s*)?(\d{1,2})\b)?|s(\d{1,2})(?:\s*-\s*s?(\d{1,2}))?)\b(?:\s*only\b)?[)\]]?`)
	reSeries   = regexp.MustCompile(`(?i)[\s,:(\[-]*\bseries\s+(\d{1,2})[)\]]?\s*$`) // British for season; "Series 7: The Contenders" is a film
	reSeasons  = regexp.MustCompile(`(?i)[\s,(\[-]*\b\d{1,2}\s+(?:seasons?|staffeln?|saisons?|episodes?)\b[)\]]?`)

	reTVWord    = regexp.MustCompile(`(?i)\b(?:tv|television|tv[- ]?series|tv[- ]?shows?|mini-?series|series|shows?|sitcoms?|serien?)\b`)
	reMovieWord = regexp.MustCompile(`(?i)\b(?:movies?|films?|filme|feature)\b`)
	reHeading   = regexp.MustCompile(`(?i)\b(?:movies|films|filme|tv|shows|series|serien|sitcoms)\b`)
	rePlainHead = regexp.MustCompile(`(?i)^(?:(?:the|my|best|top|great|good|favou?rite|classic|recommended|more|some|\d+)\s+)*(?:movies|films|filme|(?:tv\s+|television\s+)?(?:shows|series)|tv|serien|sitcoms)(?:\s+(?:and|&)\s+(?:movies|films|(?:tv\s+)?(?:shows|series)))?$`)

	reGenre = regexp.MustCompile(`(?i)^(?:action|adventure|animat(?:ion|ed)|anime|biograph(?:y|ical)|biopics?|children'?s?|classics?|comed(?:y|ies)|crime|cult|documentar(?:y|ies)|drama[s]?|family|fantasy|foreign|histor(?:y|ical)|horror|indie|international|kids|musicals?|myster(?:y|ies)|psychological|romances?|romantic|rom-?coms?|sci-?fi|science fiction|sports?|superhero(?:es)?|suspense|thrillers?|true crime|war|westerns?|and|&|/|,|-|\s)+$`)

	// Lines like "Director: Christopher Nolan" under a title.
	reDetail = regexp.MustCompile(`(?i)^(?:director|directors|directed by|written by|writers?|stars?|starring|cast|with|genres?|plot|synopsis|summary|description|overview|premise|why(?: .{0,30})?|ratings?|imdb|rotten tomatoes|metacritic|runtime|duration|length|languages?|country|where to watch|streaming(?: on)?|available on|network|studio|seasons|episodes|tone|vibe|themes?|note|notes|tip|awards?|release(?:d| date)?|regie|darsteller|handlung|genre)\s*:`)
	// Lines that label the title itself.
	reLabel     = regexp.MustCompile(`(?i)^(?:title|movie|film|show|tv show|series|tv series|name|titel)\s*:\s*`)
	reYearLabel = regexp.MustCompile(`(?i)^(?:year|jahr|release year|released?|release date)\s*:\s*\W*((?:18|19|20)\d\d)\b`)

	reArticleEnd = regexp.MustCompile(`(?i)^(.+), (the|a|an|der|die|das|le|la|les|el|los)$`)
	reCredit     = regexp.MustCompile(`(?i)\s+(?:by|directed by|dir\.?|starring|feat\.?|with|von|mit)\s+\S`)
	reParenEnd   = regexp.MustCompile(`\s*[(\[{][^()\[\]{}]*[)\]}]\s*$`)
	reListStart  = regexp.MustCompile(`(?i)^\s*(?:[,;/|&+•·]|(?:and|or|und|oder|plus|also|then)\b|$)`)
	reOf         = regexp.MustCompile(`(?i)^(?:of|von|de)\s+`)
	reAnd        = regexp.MustCompile(`(?i)\s+(?:and|und|&)\s+`)
	reConjunct   = regexp.MustCompile(`(?i)^(?:and|or|und|oder|plus|also|then|&|\+)\s+`)
	reTableRule  = regexp.MustCompile(`^[\s|:+=-]+$`)
)

// latestYear is the newest year taken for a release year; "2049" in "Blade Runner 2049"
// is part of the name.
func latestYear() int { return time.Now().Year() + 5 }

func validYear(s string) int {
	y, err := strconv.Atoi(s)
	if err != nil || y < minYear || y > latestYear() {
		return 0
	}
	return y
}

// Parse reads a pasted text.
func Parse(text string) List {
	text = tidy(text)
	if rows, ok := asSpreadsheet(text); ok {
		text = rows
	}

	lines := readLines(text)
	marked, dated, bare := 0, 0, 0
	for _, l := range lines {
		if l.marked {
			marked++
		}
		if l.dated {
			dated++
		}
		if !l.marked && !l.dated {
			bare++
		}
	}
	bulleted := marked >= 2 && marked >= bare

	var out List
	count := 0
	section := ""
	base := -1 // indentation of the last line that was clearly a title
	for _, l := range lines {
		if m := reYearLabel.FindStringSubmatch(l.text); m != nil {
			// "Year: 2010" on a line of its own belongs to the title above it.
			if n := len(out.Entries); n > 0 && out.Entries[n-1].Readings[0].Year == 0 {
				if y := validYear(m[1]); y != 0 {
					e := &out.Entries[n-1]
					for i := range e.Readings {
						e.Readings[i].Year = y
					}
					e.Weak = false
				}
			}
			continue
		}
		if reDetail.MatchString(l.text) {
			out.Skipped = append(out.Skipped, l.raw)
			continue
		}
		if l.heading() {
			section = kindOf(l.text)
			out.Skipped = append(out.Skipped, l.raw)
			continue
		}
		if reGenre.MatchString(strings.TrimRight(l.text, ": ")) && !l.marked && (bulleted || strings.HasSuffix(l.text, ":")) {
			out.Skipped = append(out.Skipped, l.raw)
			continue
		}

		weak := false
		if !l.dated {
			switch {
			case l.hash || l.strongOnly || strings.HasSuffix(l.text, ":"):
				weak = !l.marked
			case base >= 0 && l.indent > base:
				weak = true // a description under the title
			case !l.marked && bulleted:
				weak = true // prose around a bulleted list
			case !l.marked && dated >= 2 && len(strings.Fields(l.text)) > 6:
				weak = true // prose around a list with years
			}
		}
		found := parseLine(l, weak)
		if len(found) == 0 {
			out.Skipped = append(out.Skipped, l.raw)
			continue
		}
		if !weak && (l.dated || l.marked) {
			base = l.indent
		}
		for _, e := range found {
			if e.Kind == "" {
				e.Kind = section
			}
			for i := range e.Parts {
				if e.Parts[i].Kind == "" {
					e.Parts[i].Kind = e.Kind
				}
			}
			n := max(1, len(e.Parts))
			if count+n > MaxTitles {
				out.Dropped += n
				continue
			}
			count += n
			out.Entries = append(out.Entries, e)
		}
	}
	return out
}

// line is one line of the text with its list marker and markup taken off.
type line struct {
	raw        string
	text       string
	lead       string // what was bold or in quotes at the start of the line
	indent     int
	marked     bool // had a bullet or a number
	dated      bool // has a year
	hash       bool // was a markdown heading
	strongOnly bool // was bold from end to end
}

// heading reports whether the line introduces a group ("## TV Shows", "Movies:").
func (l line) heading() bool {
	if l.dated {
		return false
	}
	t := strings.TrimSpace(strings.TrimRight(l.text, ":. "))
	if rePlainHead.MatchString(t) {
		return true
	}
	formatted := l.hash || l.strongOnly || strings.HasSuffix(l.text, ":")
	return formatted && !l.marked && reHeading.MatchString(t)
}

func readLines(text string) []line {
	raws := strings.Split(text, "\n")
	numbered := plainNumbering(raws)

	var out []line
	var columns *tableColumns
	for i, raw := range raws {
		t := strings.TrimSpace(raw)
		if t == "" || strings.HasPrefix(t, "```") || reTableRule.MatchString(t) {
			continue
		}
		l := line{raw: strings.Trim(t, "| \t"), indent: indentOf(raw)}

		if cells := tableCells(t); cells != nil {
			if c := headerColumns(cells); c != nil {
				columns = c
				continue
			}
			t = rowText(cells, columns)
			if t == "" {
				continue
			}
			l.marked, l.indent = true, 0
		}

		if strings.HasPrefix(t, "#") {
			if h := strings.TrimLeft(t, "#"); strings.HasPrefix(h, " ") {
				l.hash, t = true, strings.TrimSpace(h)
			}
		}
		t, l.marked = stripMarkers(t, l.marked)
		if numbered[i] && !l.marked {
			t, l.marked = strings.TrimLeft(strings.TrimLeft(t, "0123456789"), ": "), true
		}
		t = reLink.ReplaceAllString(t, "$1")
		t = strings.TrimSpace(reURL.ReplaceAllString(t, ""))
		t = strings.ReplaceAll(t, "`", "")

		if m := reStrong.FindStringSubmatch(t); m != nil {
			l.lead = m[1]
			l.strongOnly = strings.TrimRight(strings.TrimPrefix(t, m[0]), ": ") == ""
		} else if m := reEmph.FindStringSubmatch(t); m != nil {
			l.lead = m[1]
		}
		t = strings.NewReplacer("**", "", "__", "").Replace(t)
		if l.lead != "" {
			t = strings.TrimLeft(t, "*_")
			if rest, ok := strings.CutPrefix(t, l.lead); ok {
				t = l.lead + strings.TrimLeft(rest, "*_")
			}
			// "**Title:** Inception": the bold part is a label, not a name.
			if strings.HasSuffix(strings.TrimSpace(l.lead), ":") {
				l.lead = ""
			}
		}
		// Numbers inside the bold part: "**1. Inception (2010)**".
		t, l.marked = stripMarkers(t, l.marked)
		if l.lead != "" {
			l.lead, _ = stripMarkers(l.lead, false)
		}
		t = reLabel.ReplaceAllString(t, "")
		if m := reQuoted.FindStringSubmatch(t); m != nil && l.lead == "" {
			l.lead = m[1]
		}
		l.text = strings.TrimSpace(t)
		if !hasWord(l.text) {
			continue
		}
		l.dated = len(findYears(l.text)) > 0
		out = append(out, l)
	}
	return out
}

func indentOf(s string) int {
	n := 0
	for _, r := range s {
		switch r {
		case ' ':
			n++
		case '\t':
			n += 4
		default:
			return n
		}
	}
	return n
}

// stripMarkers takes list markers off the start of a line. A number is only a marker when
// something is left after it: "300." is a film.
func stripMarkers(s string, marked bool) (string, bool) {
	for range 3 {
		m := reMarker.FindString(s)
		if m == "" {
			break
		}
		rest := strings.TrimSpace(s[len(m):])
		if !hasWord(rest) || strings.HasPrefix(m, "*") && strings.HasPrefix(s, "**") ||
			m == "*" && reEmph.MatchString(s) {
			break
		}
		s, marked = rest, true
	}
	return s, marked
}

// plainNumbering finds lists numbered with a space or a colon ("1 Inception", "2: Se7en").
// They are told apart from "12 Angry Men" and "24: Legacy" by counting up from one, line after line.
func plainNumbering(raws []string) map[int]bool {
	at := map[int]bool{}
	want := 1
	for i, r := range raws {
		m := reNumber.FindStringSubmatch(strings.TrimSpace(r))
		if m == nil {
			continue
		}
		if n, _ := strconv.Atoi(m[1]); n == want {
			at[i] = true
			want++
		}
	}
	if len(at) < 3 {
		return nil
	}
	return at
}

func hasWord(s string) bool {
	return strings.IndexFunc(s, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }) >= 0
}

// tidy maps the many ways to type a space, a dash, a quote or a bracket to one each, and
// drops emoji and invisible characters.
func tidy(s string) string {
	s = html.UnescapeString(s)
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.NewReplacer("\r", "\n", " ", "\n", " ", "\n", "—", " - ", "―", " - ").Replace(s)
	return strings.Map(func(r rune) rune {
		switch r {
		case '\n', '\t':
			return r
		case '–', '‒', '‑', '‐', '−':
			return '-'
		case '“', '”', '„', '‟', '«', '»', '″':
			return '"'
		case '‘', '’', '‚', '‛', '′', '`', '´':
			if r == '`' {
				return r
			}
			return '\''
		case '（', '【', '〔':
			return '('
		case '）', '】', '〕':
			return ')'
		case '，', '、':
			return ','
		case '｜':
			return '|'
		case '：':
			return ':'
		case '♥':
			return r // "I ♥ Huckabees"
		case '✓', '✔', '☐', '☑', '✅', '●', '○', '▪', '▫', '■', '□', '►', '▶', '◦':
			return r // list markers, taken off later
		}
		switch {
		case unicode.IsSpace(r):
			return ' '
		case unicode.Is(unicode.So, r), unicode.Is(unicode.Sk, r), unicode.Is(unicode.Cf, r),
			unicode.Is(unicode.Mn, r) && r >= 0xFE00, unicode.IsControl(r), r == unicode.ReplacementChar:
			return -1
		}
		return r
	}, s)
}

// ── Tables ────────────────────────────────────────────────────────────────────

type tableColumns struct{ title, year, kind int }

var (
	titleHeads = []string{"title", "name", "movie", "film", "show", "series", "tv show", "titel", "movie title", "film title", "show title", "primarytitle", "movie/show", "title (year)", "movie name", "show name"}
	yearHeads  = []string{"year", "release year", "released", "release", "release date", "jahr", "startyear", "years", "first aired"}
	kindHeads  = []string{"type", "title type", "kind", "media", "format", "movie/tv", "titletype", "category"}
)

// tableCells splits a table row, or returns nil for a line that is not one.
func tableCells(t string) []string {
	var cells []string
	switch {
	case strings.HasPrefix(t, "|") || strings.Count(t, "|") >= 2:
		cells = strings.Split(strings.Trim(t, "|"), "|")
	case strings.Contains(t, "\t"):
		cells = strings.Split(t, "\t")
	default:
		return nil
	}
	for i := range cells {
		cells[i] = strings.TrimSpace(cells[i])
	}
	return cells
}

func headerColumns(cells []string) *tableColumns {
	c := &tableColumns{title: -1, year: -1, kind: -1}
	for i, cell := range cells {
		h := strings.ToLower(strings.Trim(cell, "*_ \"#"))
		switch {
		case c.title < 0 && slices.Contains(titleHeads, h):
			c.title = i
		case c.year < 0 && slices.Contains(yearHeads, h):
			c.year = i
		case c.kind < 0 && slices.Contains(kindHeads, h):
			c.kind = i
		}
	}
	// "1 | Heat | 1995 | Movie" has a cell that could be a heading; a heading has no year.
	if c.title < 0 || len(cells) < 2 || reYear.MatchString(strings.Join(cells, " ")) {
		return nil
	}
	return c
}

// rowText rebuilds a table row as "Title (Year) (type)", so it is read like any other line.
func rowText(cells []string, c *tableColumns) string {
	at := func(i int) string {
		if i < 0 || i >= len(cells) {
			return ""
		}
		return cells[i]
	}
	title, year, kind := "", "", ""
	if c != nil && at(c.title) != "" {
		title, year, kind = at(c.title), at(c.year), kindOf(at(c.kind))
	} else {
		for i, cell := range cells {
			switch {
			case cell == "":
			case title == "" && i == 0 && len(cells) > 1 && isIndex(cell) && (len(cells) > 2 || hasLetter(cells[1])):
			case title == "" && hasWord(cell):
				title = cell
			case year == "" && reOnlyYear.MatchString(strings.SplitN(cell, "-", 2)[0]) && len(cell) <= 14:
				year = cell
			}
		}
	}
	if title == "" {
		return ""
	}
	if m := reYear.FindString(year); m != "" && !hasBracketYear(title) {
		if reRange.MatchString(year) {
			m += "-"
		}
		title += " (" + m + ")"
	}
	if kind != "" {
		title += " (" + kind + ")"
	}
	return title
}

func isIndex(s string) bool {
	s = strings.Trim(s, "#.) ")
	n, err := strconv.Atoi(s)
	return err == nil && n < minYear
}

func hasLetter(s string) bool { return strings.IndexFunc(s, unicode.IsLetter) >= 0 }

func hasBracketYear(s string) bool {
	for _, y := range findYears(s) {
		if y.bracket {
			return true
		}
	}
	return false
}

// asSpreadsheet rewrites a CSV file with a header row as one title per line. IMDb and
// Letterboxd exports look like this. Without a header, the line rules do a better job.
func asSpreadsheet(text string) (string, bool) {
	trimmed := strings.TrimSpace(text)
	head, _, more := strings.Cut(trimmed, "\n")
	if !more || strings.HasPrefix(head, "|") {
		return "", false
	}
	for _, comma := range []rune{',', ';'} {
		if !strings.ContainsRune(head, comma) {
			continue
		}
		r := csv.NewReader(strings.NewReader(trimmed))
		r.Comma, r.LazyQuotes, r.FieldsPerRecord, r.TrimLeadingSpace = comma, true, -1, true
		rows, err := r.ReadAll()
		if err != nil || len(rows) < 2 {
			continue
		}
		cols := headerColumns(rows[0])
		if cols == nil {
			continue
		}
		var b strings.Builder
		for _, row := range rows[1:] {
			if cols.title < len(row) {
				b.WriteString("- " + strings.Join(strings.Fields(rowText(row, cols)), " ") + "\n")
			}
		}
		return b.String(), true
	}
	return "", false
}

// ── One line ──────────────────────────────────────────────────────────────────

type yearAt struct {
	year       int
	start, end int
	bracket    bool
	span       bool   // "2008-2013": something that ran for years is a show
	inside     string // what else was in the brackets
}

// findYears locates the release years on a line. Years in brackets win: when there is one,
// the rest are part of a name or a description.
func findYears(s string) []yearAt {
	var out []yearAt
	for _, m := range reBracketYear.FindAllStringSubmatchIndex(s, -1) {
		in := s[m[2]:m[3]]
		for _, y := range reYear.FindAllStringSubmatch(in, -1) {
			if n := validYear(y[1]); n != 0 {
				out = append(out, yearAt{year: n, start: m[0], end: m[1], bracket: true,
					span: reRange.MatchString(in), inside: in})
				break
			}
		}
	}
	if len(out) > 0 {
		return out
	}
	spans := reRange.FindAllStringSubmatchIndex(s, -1)
	covered := -1
	for _, m := range reYear.FindAllStringSubmatchIndex(s, -1) {
		n := validYear(s[m[2]:m[3]])
		if n == 0 || m[0] < covered {
			continue
		}
		y := yearAt{year: n, start: m[0], end: m[1]}
		for _, sp := range spans {
			// "1917 - 2019" is a film and its year, not a run of 102 years.
			if sp[0] == m[0] && m[0] > 0 {
				y.span, y.end = true, sp[1]
				if strings.HasSuffix(s[sp[0]:sp[1]], ",") || strings.HasSuffix(s[sp[0]:sp[1]], ";") {
					y.end--
				}
				covered = y.end
			}
		}
		// Two years with nothing between them: the first is the end of the name
		// ("Wonder Woman 1984 2020").
		if k := len(out); k > 0 && !hasLetter(s[out[k-1].end:y.start]) && !hasDigit(s[out[k-1].end:y.start]) {
			out[k-1] = y
			continue
		}
		out = append(out, y)
	}
	return out
}

func hasDigit(s string) bool { return strings.ContainsAny(s, "0123456789") }

func parseLine(l line, weak bool) []Entry {
	// "I, Robot; Crazy, Stupid, Love": semicolons separate names that have commas.
	if pieces := strings.Split(l.text, "; "); len(pieces) > 1 {
		var out []Entry
		first := len(findYears(pieces[0])) > 0
		for i, p := range pieces {
			sub := line{raw: strings.TrimSpace(p), text: strings.TrimSpace(p)}
			if i == 0 {
				sub.lead = l.lead
			}
			// "Inception (2010); a dream heist"
			out = append(out, parseLine(sub, weak || i > 0 && first && len(findYears(p)) == 0)...)
		}
		return out
	}
	years := findYears(l.text)
	if len(years) == 0 {
		e, ok := entry(l.text, l.lead, 0, "", "", false)
		// "True Detective S1" and "The Bear (TV)" are titles wherever they stand.
		e.Line, e.Weak = l.raw, weak && e.Seasons == nil && e.Kind == ""
		return withParts(e, ok, parts(l.text, 0, weak))
	}

	var out []Entry
	leading := !hasWord(l.text[:years[0].start]) // "(2010) Inception", "2010 - Inception"
	prev := 0
	for i, y := range years {
		name, tail := l.text[prev:y.start], ""
		next := len(l.text)
		if i+1 < len(years) {
			next = years[i+1].start
		}
		if leading {
			name = l.text[y.end:next]
			if i+1 == len(years) && len(out) > 0 {
				name = firstClause(name)
			}
		} else {
			tail = l.text[y.end:next]
			if i > 0 {
				// Text after the first title is either the next title or a
				// description that mentions another one.
				optional := !reListStart.MatchString(name) && !startsUpper(name)
				if !y.bracket && !reListStart.MatchString(name) {
					break
				}
				e, ok := entry(name, "", y.year, y.inside, "", y.bracket)
				if ok || strings.Contains(name, ",") {
					e.Line = reConjunct.ReplaceAllString(strings.Trim(l.text[prev:y.end], " ,;/|-"), "")
					e.Weak = optional
					e.setKind(y)
					out = append(out, withParts(e, ok, parts(name, y.year, optional))...)
				}
				prev = y.end
				continue
			}
		}
		lead := ""
		if i == 0 {
			lead = l.lead
		}
		e, ok := entry(name, lead, y.year, y.inside, tail, y.bracket)
		prev = y.end
		e.Line = l.raw
		if len(years) > 1 {
			e.Line = strings.Trim(l.text[:y.end], " ,;/|-")
		}
		e.setKind(y)
		if !y.bracket {
			// The number may be part of the name: "Death Race 2000", "2001: A Space
			// Odyssey".
			whole := Reading{Title: trimName(l.text)}
			switch {
			case leading:
				e.Readings = append([]Reading{whole}, e.Readings...)
			case strings.HasSuffix(name, " "):
				e.Readings = append(e.Readings, Reading{Title: trimName(l.text[:y.end])})
			}
		}
		out = append(out, withParts(e, ok, parts(name, y.year, weak))...)
	}
	// "Inception (2010), The Matrix (1999), Se7en": the last one has no year.
	if last := years[len(years)-1]; len(years) > 1 && !leading {
		if tail := l.text[last.end:]; reListStart.MatchString(tail) {
			for _, p := range splitNames(tail) {
				if e, ok := entry(p, "", 0, "", "", false); ok {
					e.Line, e.Weak = p, true
					out = append(out, e)
				}
			}
		}
	}
	return out
}

// withParts decides whether text is worth trying as one title before it is split. No title
// has seven commas in it, and one that is too long to be a title is still a list.
func withParts(e Entry, ok bool, ps []Entry) []Entry {
	if !ok || len(ps) > 6 {
		return ps
	}
	e.Parts = ps
	return []Entry{e}
}

func (e *Entry) setKind(y yearAt) {
	if e.Kind == "" && y.span {
		e.Kind = KindTV
	}
}

// firstClause cuts a name off where a description starts.
func firstClause(s string) string {
	if i := strings.Index(s, " - "); i > 0 && hasWord(s[:i]) {
		return s[:i]
	}
	return s
}

func startsUpper(s string) bool {
	s = strings.TrimLeft(s, " \"'(")
	if s == "" {
		return false
	}
	r := []rune(s)[0]
	return unicode.IsUpper(r) || unicode.IsDigit(r)
}

// entry works out the readings of one name. inside is what stood in the brackets with the
// year, tail what followed it.
func entry(name, lead string, year int, inside, tail string, sure bool) (Entry, bool) {
	var e Entry
	name = reRating.ReplaceAllString(name, " ")
	name, _ = stripMarkers(strings.TrimSpace(strings.TrimLeft(name, " ,;/|&+")), false)
	name = reConjunct.ReplaceAllString(name, "")

	name, e.Seasons = takeSeasons(name)
	if e.Seasons == nil && tail != "" {
		// "Breaking Bad (2008) - Season 1", but not "(2016) - Season 4 was the best".
		if rest, s := takeSeasons(tail); s != nil && !hasWord(rest) {
			e.Seasons = s
		}
	}
	if stripped := reSeasons.ReplaceAllString(name, " "); stripped != name && hasWord(stripped) {
		name, e.Kind = stripped, KindTV
	}
	if e.Seasons != nil {
		e.Kind = KindTV
	}
	if e.Kind == "" {
		e.Kind = kindOf(inside)
	}
	if e.Kind == "" && len(strings.Fields(tail)) <= 4 {
		e.Kind = kindOf(tail)
	}

	add := func(s string) {
		s = trimName(s)
		if !hasWord(s) || len(strings.Fields(s)) > maxTitleWords {
			return
		}
		r := Reading{Title: s, Year: year}
		if !slices.Contains(e.Readings, r) {
			e.Readings = append(e.Readings, r)
		}
	}

	if lead != "" && strings.Contains(name, strings.TrimSpace(lead)) && len(trimName(lead)) < len(trimName(name)) {
		clean, _ := takeSeasons(lead)
		add(clean)
	}
	full := trimName(name)
	if m := reArticleEnd.FindStringSubmatch(full); m != nil {
		add(m[2] + " " + m[1]) // "Matrix, The"
	}
	// "(TV Series)", "(US)", "(dir. Nolan)" after the name. Kept as a second reading,
	// because some names do end in brackets.
	if bare := reParenEnd.ReplaceAllString(full, ""); bare != full && hasWord(bare) {
		if k := kindOf(full[len(bare):]); k != "" {
			if e.Kind == "" {
				e.Kind = k
			}
			full = trimName(bare)
			add(full)
		} else {
			add(full)
			add(bare)
			full = trimName(bare)
		}
	}
	add(full)
	if year != 0 {
		// "20 ans d'écart / It Boy (2013)" is one film with two names.
		for _, n := range strings.Split(full, " / ") {
			add(n)
		}
	}
	for _, sep := range []string{" - ", ": ", " | ", " ("} {
		if i := strings.Index(full, sep); i > 0 {
			add(full[:i])
		}
	}
	if m := reCredit.FindStringIndex(full); m != nil {
		add(full[:m[0]])
	}
	if year != 0 && sure {
		// "Christopher Nolan - Inception (2010)", "My favourite: Inception (2010)".
		for _, sep := range []string{" - ", ": "} {
			if i := strings.LastIndex(full, sep); i > 0 {
				add(full[i+len(sep):])
			}
		}
	}
	return e, len(e.Readings) > 0
}

// takeSeasons removes "Season 2", "S01-S03" and the like from a name and returns which
// seasons they were.
func takeSeasons(s string) (string, []int) {
	m := reSeason.FindStringSubmatchIndex(s)
	if m == nil {
		if m := reSeries.FindStringSubmatchIndex(s); m != nil && hasWord(s[:m[0]]) {
			n, _ := strconv.Atoi(s[m[2]:m[3]])
			return s[:m[0]], []int{n}
		}
		return s, nil
	}
	num := func(i int) int {
		if m[i] < 0 {
			return 0
		}
		n, _ := strconv.Atoi(s[m[i]:m[i+1]])
		return n
	}
	from, to := num(2), num(4)
	if from == 0 {
		from, to = num(6), num(8)
	}
	rest := strings.TrimSpace(s[:m[0]] + " " + s[m[1]:])
	if from == 0 {
		return rest, nil // "Season 0" is the specials, which are never requested
	}
	seasons := []int{from}
	for n := from + 1; n <= to; n++ {
		seasons = append(seasons, n)
	}
	// "Season 2 of The Wire".
	if m[0] == 0 {
		rest = reOf.ReplaceAllString(rest, "")
	}
	return rest, seasons
}

func kindOf(s string) string {
	tv, movie := reTVWord.MatchString(s), reMovieWord.MatchString(s)
	switch {
	case tv && !movie:
		return KindTV
	case movie && !tv:
		return KindMovie
	}
	return ""
}

// parts reads text as several titles, or returns nil when it cannot be.
func parts(s string, year int, weak bool) []Entry {
	names := splitNames(s)
	if len(names) < 2 {
		return nil
	}
	var out []Entry
	for i, n := range names {
		y := 0
		if i == len(names)-1 {
			y = year
		}
		if e, ok := entry(n, "", y, "", "", false); ok {
			e.Line, e.Weak = n, weak
			// "Inception, The Matrix and Heat"
			if i == len(names)-1 {
				if m := reAnd.FindStringIndex(n); m != nil {
					a, okA := entry(n[:m[0]], "", 0, "", "", false)
					b, okB := entry(n[m[1]:], "", y, "", "", false)
					if okA && okB {
						a.Line, a.Weak, b.Line, b.Weak = n[:m[0]], weak, n[m[1]:], weak
						e.Parts = []Entry{a, b}
					}
				}
			}
			out = append(out, e)
		}
	}
	if len(out) < 2 {
		return nil
	}
	return out
}

func splitNames(s string) []string {
	s = strings.NewReplacer(" / ", ",", " | ", ",", " • ", ",", " · ", ",", ";", ",", " + ", ",").Replace(s)
	var out []string
	for _, p := range strings.Split(s, ",") {
		p = reConjunct.ReplaceAllString(strings.TrimSpace(p), "")
		if hasWord(p) {
			out = append(out, p)
		}
	}
	return out
}

// trimName takes separators, quotes and half a pair of brackets off both ends.
func trimName(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	for {
		t := strings.TrimLeft(strings.TrimRight(s, " ,;:|/-\"'•·=~*_"), " ,;:|/-\"'•·=~*_.")
		if strings.HasSuffix(t, "..") {
			t = strings.TrimRight(t, ".")
		}
		if n := len(t); n > 0 {
			if strings.ContainsRune("([{", rune(t[n-1])) || strings.ContainsRune(")]}", rune(t[n-1])) && !strings.ContainsAny(t[:n-1], "([{") {
				t = t[:n-1]
			} else if strings.ContainsRune("[{", rune(t[0])) && !strings.ContainsAny(t, "]}") ||
				t[0] == '(' && !strings.Contains(t, ")") {
				t = t[1:]
			}
		}
		if t == s {
			return s
		}
		s = t
	}
}
