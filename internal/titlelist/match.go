package titlelist

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"jellyfreedom/internal/tmdb"
)

// Searcher is the part of the TMDB client that matching needs.
type Searcher interface {
	SearchTitles(ctx context.Context, name, kind string, year int) ([]tmdb.Candidate, error)
	OtherNames(ctx context.Context, id int, kind string) ([]string, error)
}

// State says how far a match can be trusted.
type State string

const (
	Sure   State = "sure"   // name and year agree
	Check  State = "check"  // the best guess, for a person to confirm
	None   State = "none"   // TMDB has nothing like it
	Failed State = "failed" // TMDB did not answer
)

// maxOthers is how many alternatives are offered for a guess.
const maxOthers = 8

// Result is what one title in the list turned out to be.
type Result struct {
	Entry Entry
	State State
	// Best is nil for None and Failed.
	Best   *tmdb.Candidate
	Others []tmdb.Candidate // other possibilities, best first
	Why    string           // for Check: what does not agree, in words for the user
}

// Match looks an entry up. It returns more than one result when the entry turns out to be
// several titles, and none when it was not a title after all.
func Match(ctx context.Context, s Searcher, e Entry) []Result {
	r := matchOne(ctx, s, e)
	if r.State == Sure || r.State == Failed || len(e.Parts) == 0 {
		return keep(r)
	}
	var split []Result
	good := 0
	for _, p := range e.Parts {
		for _, pr := range Match(ctx, s, p) {
			if pr.State == Failed {
				return []Result{pr}
			}
			if pr.State == Sure || pr.State == Check && nameLevel(pr.Entry.Readings[0].Title, *pr.Best) == same {
				good++
			}
			split = append(split, pr)
		}
	}
	// Most of the pieces are names in their own right, so the commas separated titles.
	if good*2 > len(split) || good > 0 && good*2 == len(split) && r.Best == nil {
		return split
	}
	return keep(r)
}

// keep drops text that only might have been a title and was not.
func keep(r Result) []Result {
	if r.Entry.Weak {
		if r.Best == nil {
			return nil
		}
		// The words of a heading are names of films nobody has heard of ("Thriller").
		rd := r.Entry.Readings[0]
		if rd.Year == 0 {
			if nameLevel(rd.Title, *r.Best) != same || r.Best.Votes < 50 {
				return nil
			}
		} else if r.State != Sure {
			return nil // a description that mentions a year
		}
		if r.State == Sure && rd.Year == 0 && r.Best.Votes < 1000 {
			r.State, r.Why = Check, "This line may not be a title."
		}
	}
	return []Result{r}
}

func matchOne(ctx context.Context, s Searcher, e Entry) Result {
	var best Result
	if e.Weak {
		e.Readings = e.Readings[:1] // no digging for names inside a sentence
	}
	for i, rd := range e.Readings {
		r, err := matchReading(ctx, s, e, rd)
		if err != nil {
			return Result{Entry: e, State: Failed}
		}
		if r.State == Sure {
			// "Space 1999" may be a forgotten film called Space or a famous series
			// called Space: 1999, so an obscure answer is not taken before the other
			// readings have been tried.
			if best.State == Sure && best.Best.Votes >= r.Best.Votes {
				continue
			}
			best = r
			if r.Best.Votes >= 20 || i == len(e.Readings)-1 {
				return best
			}
			continue
		}
		// Only the first reading may produce a guess; the others are long shots.
		if best.State == "" || best.State == None {
			best = r
		}
	}
	return best
}

func matchReading(ctx context.Context, s Searcher, e Entry, rd Reading) (Result, error) {
	cands, err := s.SearchTitles(ctx, rd.Title, "", 0)
	if err != nil {
		return Result{}, err
	}
	r := judge(e, rd, cands)
	if r.State == Sure && (rd.Year != 0 || len(cands) < 20) || e.Weak && rd.Year == 0 {
		return r, nil
	}
	// Movies and shows separately, and by year: the title may have been past the first
	// page of a common name.
	kinds := []string{KindMovie, KindTV}
	if e.Seasons != nil {
		kinds = []string{KindTV}
	}
	for _, k := range kinds {
		more, err := s.SearchTitles(ctx, rd.Title, k, rd.Year)
		if err != nil {
			return Result{}, err
		}
		for _, c := range more {
			if !slices.ContainsFunc(cands, func(x tmdb.Candidate) bool { return x.TMDBID == c.TMDBID && x.MediaType == c.MediaType }) {
				cands = append(cands, c)
			}
		}
	}
	r = judge(e, rd, cands)
	// The right year under another name: "Seven" is Se7en, "Das Leben der Anderen" is The
	// Lives of Others. TMDB knows those names, so ask before calling it a guess.
	if r.State == Check && rd.Year != 0 && yearGap(rd.Year, *r.Best) <= 1 && nameLevel(rd.Title, *r.Best) < article {
		names, err := s.OtherNames(ctx, r.Best.TMDBID, r.Best.MediaType)
		if err == nil && slices.ContainsFunc(names, func(n string) bool { return sameName(rd.Title, n) }) {
			r.State, r.Why = Sure, ""
		}
	}
	return r, nil
}

// How well a name agrees.
const (
	other   = iota // TMDB found it, by another name or by some of the words
	near           // the same but for a subtitle: "Borat", "Birdman"
	article        // the same but for a leading "The"
	same
)

// judge picks the best candidate and decides whether it needs confirming.
func judge(e Entry, rd Reading, cands []tmdb.Candidate) Result {
	res := Result{Entry: e, State: None}
	if e.Seasons != nil {
		// Only a series has seasons.
		cands = slices.DeleteFunc(slices.Clone(cands), func(c tmdb.Candidate) bool { return c.MediaType != KindTV })
	}
	if len(cands) == 0 {
		return res
	}
	type ranked struct {
		c     tmdb.Candidate
		level int
		gap   int
		score int
	}
	list := make([]ranked, 0, len(cands))
	for _, c := range cands {
		x := ranked{c: c, level: nameLevel(rd.Title, c), gap: -1}
		if rd.Year != 0 {
			x.gap = yearGap(rd.Year, c)
		}
		switch {
		case x.level >= article && x.gap == 0:
			x.score = 7
		case x.level >= article && x.gap == 1:
			x.score = 6 // festival year against cinema year
		case x.level == near && x.gap == 0:
			x.score = 5
		case x.level >= article:
			x.score = 4
		case x.gap == 0:
			x.score = 3
		case x.level == near:
			x.score = 2
		}
		list = append(list, x)
	}
	// known is how well known a title is. The exact name counts for more than one that
	// differs by an article: "Heat" is Heat rather than The Heat, but "Matrix" is not the
	// Matrix nobody has seen.
	known := func(x ranked) int {
		if x.level == same {
			return x.c.Votes * 10
		}
		return x.c.Votes
	}
	prefer := func(c tmdb.Candidate) int {
		if e.Kind != "" && c.MediaType == e.Kind {
			return 1
		}
		return 0
	}
	slices.SortStableFunc(list, func(a, b ranked) int {
		if a.score != b.score {
			return b.score - a.score
		}
		if d := prefer(b.c) - prefer(a.c); d != 0 {
			return d
		}
		return known(b) - known(a)
	})
	// A forgotten title of the same name a year off, against a famous one of that very
	// year whose full name is longer.
	if list[0].score == 6 {
		for i, x := range list {
			if x.score == 5 && x.c.Votes > 50*list[0].c.Votes {
				list = append([]ranked{x}, slices.Delete(list, i, i+1)...)
				break
			}
		}
	}

	top := list[0]
	res.Best, res.State = &top.c, Check
	for _, x := range list[1:min(len(list), maxOthers+1)] {
		res.Others = append(res.Others, x.c)
	}
	// Another title that fits just as well and is not simply unknown.
	rival := false
	for _, x := range list[1:] {
		if x.score != top.score || prefer(x.c) != prefer(top.c) {
			break
		}
		if known(x)*5 > known(top) {
			rival = true
		}
	}

	switch {
	case top.score >= 6 && !rival:
		res.State = Sure
	case top.score == 5 && !rival && top.c.Votes >= 50:
		res.State = Sure
	case top.score == 4 && rd.Year == 0 && !rival && top.c.Votes >= 20:
		res.State = Sure
	case rival && top.score >= 4:
		res.Why = "More than one title has this name."
	case top.level >= article && rd.Year != 0:
		res.Why = fmt.Sprintf("Your list says %d.", rd.Year)
		if top.c.Year != "" {
			res.Why = fmt.Sprintf("Your list says %d, this one is from %s.", rd.Year, top.c.Year)
		}
	case top.level >= article:
		res.Why = "Few people know this one."
	default:
		res.Why = "The name is not quite the same."
	}
	return res
}

func yearGap(year int, c tmdb.Candidate) int {
	y, err := strconv.Atoi(c.Year)
	if err != nil {
		return 9999
	}
	if y > year {
		return y - year
	}
	return year - y
}

func nameLevel(name string, c tmdb.Candidate) int {
	best := other
	for _, t := range []string{c.Title, c.OriginalTitle} {
		if t == "" {
			continue
		}
		if sameName(name, t) {
			return same
		}
		best = max(best, nearName(name, t))
	}
	return best
}

func sameName(a, b string) bool {
	x, y := strings.Join(words(a), ""), strings.Join(words(b), "")
	if x == "" || y == "" {
		return strings.EqualFold(strings.TrimSpace(a), strings.TrimSpace(b))
	}
	return x == y
}

// nearName accepts a missing article ("Matrix") and a missing subtitle ("Borat").
func nearName(a, b string) int {
	x, y := noArticle(words(a)), noArticle(words(b))
	if len(x) == 0 || len(y) == 0 {
		return other
	}
	if strings.Join(x, "") == strings.Join(y, "") {
		return article
	}
	if len(x) > len(y) {
		x, y = y, x
	}
	if slices.Equal(x, y[:len(x)]) {
		return near
	}
	return other
}

func noArticle(w []string) []string {
	if len(w) > 1 && (w[0] == "the" || w[0] == "a" || w[0] == "an") {
		return w[1:]
	}
	return w
}

var numerals = map[string]string{
	"ii": "2", "iii": "3", "iv": "4", "v": "5", "vi": "6", "vii": "7", "viii": "8", "ix": "9", "x": "10",
	"one": "1", "two": "2", "three": "3", "four": "4", "five": "5", "six": "6", "seven": "7",
	"eight": "8", "nine": "9", "ten": "10", "pt": "part", "vol": "volume",
}

// words reduces a name to what people agree on when they type it: no case, accents or
// punctuation, "&" as "and", and "Part II" the same as "Part Two" and "Part 2".
func words(s string) []string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		switch {
		case r == '&':
			b.WriteString(" and ")
		case r == '\'' || r == '’' || r == '.' || r == '*':
			// "Ocean's", "E.T.", "M*A*S*H" close up; a space would make words of them.
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			if f, ok := folded[r]; ok {
				b.WriteString(f)
			} else {
				b.WriteRune(r)
			}
		case unicode.Is(unicode.Mn, r):
		default:
			b.WriteByte(' ')
		}
	}
	out := strings.Fields(b.String())
	for i, w := range out {
		if n, ok := numerals[w]; ok && i > 0 {
			out[i] = n
		}
	}
	return out
}

var folded = func() map[rune]string {
	m := map[rune]string{'ß': "ss", 'æ': "ae", 'œ': "oe", 'ø': "o", 'ł': "l", 'đ': "d", 'ð': "d", 'þ': "th", 'ı': "i"}
	for to, from := range map[string]string{
		"a": "àáâãäåāăą", "c": "çćĉċč", "d": "ď", "e": "èéêëēĕėęě", "g": "ĝğġģ", "h": "ĥħ",
		"i": "ìíîïĩīĭį", "j": "ĵ", "k": "ķ", "l": "ĺļľ", "n": "ñńņň", "o": "òóôõöōŏő",
		"r": "ŕŗř", "s": "śŝşšș", "t": "ţťŧț", "u": "ùúûüũūŭůűų", "w": "ŵ", "y": "ýÿŷ", "z": "źżž",
	} {
		for _, r := range from {
			m[r] = to
		}
	}
	return m
}()
