package titlelist

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"jellyfreedom/internal/tmdb"
)

// first is how an entry is most likely read, as "Title|Year|kind|seasons".
func first(e Entry) string {
	r := e.Readings[0]
	s := fmt.Sprintf("%s|%d|%s", r.Title, r.Year, e.Kind)
	if e.Seasons != nil {
		s += fmt.Sprintf("|%v", e.Seasons)
	}
	return s
}

func TestParse(t *testing.T) {
	for _, c := range []struct {
		name, text string
		want       []string
	}{
		{"plain", "The Rebound (2009)\n5 to 7 (2014)\nP.S. (2004)\nGood Luck to You, Leo Grande (2022)",
			[]string{"The Rebound|2009|", "5 to 7|2014|", "P.S.|2004|", "Good Luck to You, Leo Grande|2022|"}},
		{"ways to write a year", "Inception [2010]\nInception, 2010\nInception 2010\nInception - 2010\nInception: 2010\nInception\t2010\n(2010) Inception\nInception.2010\nInception （2010）\nInception (dir. Nolan, 2010)\nInception — 2010 — Nolan",
			slices.Concat(slices.Repeat([]string{"Inception|2010|"}, 7), []string{"Inception.|2010|"}, slices.Repeat([]string{"Inception|2010|"}, 3))},
		{"numbers that are names", "1. 1917 (2019)\n2. 300 (2006)\n3. 12 Angry Men 1957\n4. Blade Runner 2049 (2017)\n5. Wonder Woman 1984 2020\n6. (500) Days of Summer (2009)\n7. 24: Legacy (2017)\n8. Blade Runner 2049",
			[]string{"1917|2019|", "300|2006|", "12 Angry Men|1957|", "Blade Runner 2049|2017|", "Wonder Woman 1984|2020|", "(500) Days of Summer|2009|", "24: Legacy|2017|", "Blade Runner 2049|0|"}},
		{"a chatbot's answer", `Here are some great picks for your whole family to enjoy tonight:

## Movies
1. **Inception (2010)** – A thief who steals secrets, a bit like The Matrix (1999).
2. **Coco** (2017): music and family
   - Director: Lee Unkrich
   - Why watch: it is lovely

### TV Shows
* **Dark** (2017–2020) 🎬
* Severance (2022–present)
* Ted Lasso (Season 1)
* The Wire S01-S03

Thriller:
- "Se7en" (1995)`,
			[]string{"Inception|2010|movie", "Coco|2017|movie", "Dark|2017|tv", "Severance|2022|tv", "Ted Lasso|0|tv|[1]", "The Wire|0|tv|[1 2 3]", "Se7en|1995|tv"}},
		{"one line", "Inception (2010), The Matrix (1999), The Good, the Bad and the Ugly (1966) and Heat (1995)",
			[]string{"Inception|2010|", "The Matrix|1999|", "The Good, the Bad and the Ugly|1966|", "Heat|1995|"}},
		{"one line, bare years", "Heat, 1995, Ronin, 1998 / Dune 2021",
			[]string{"Heat|1995|", "Ronin|1998|", "Dune|2021|"}},
		{"one long line", "Heat, Ronin, Se7en, The Matrix, Dune, Up, Coco, Alien, Aliens, Fargo, Jaws, Big, Speed, Blow, Troy, Heat 2, Her and It",
			[]string{"Heat|0|", "Ronin|0|", "Se7en|0|", "The Matrix|0|", "Dune|0|", "Up|0|", "Coco|0|", "Alien|0|", "Aliens|0|", "Fargo|0|", "Jaws|0|", "Big|0|", "Speed|0|", "Blow|0|", "Troy|0|", "Heat 2|0|", "Her and It|0|"}},
		{"markdown table", "| # | Title | Year | Type |\n|---|:---:|---|---|\n| 1 | **Heat** | 1995 | Movie |\n| 2 | Severance | 2022–present | TV Series |",
			[]string{"Heat|1995|movie", "Severance|2022|tv"}},
		{"no bullet but a season", "- Heat\n- Ronin\n- Up\nTrue Detective S1\nThe Bear (TV)\nHave fun",
			[]string{"Heat|0|", "Ronin|0|", "Up|0|", "True Detective|0|tv|[1]", "The Bear|0|tv"}},
		{"csv", "Position,Title,Title Type,Year\n1,\"The Good, the Bad and the Ugly\",Movie,1966\n2,Breaking Bad,TV Series,2008",
			[]string{"The Good, the Bad and the Ugly|1966|movie", "Breaking Bad|2008|tv"}},
		{"numbered without a dot", "1 Heat\n2 Ronin\n3 12 Angry Men", []string{"Heat|0|", "Ronin|0|", "12 Angry Men|0|"}},
		{"title and year on two lines", "Title: Heat\nYear: 1995\n\nTitle: Ronin\nYear: 1998", []string{"Heat|1995|", "Ronin|1998|"}},
		{"sorted by article", "Matrix, The (1999)", []string{"The Matrix|1999|"}},
		{"link", "- [Oldboy (2003)](https://example.com/oldboy-2003)", []string{"Oldboy|2003|"}},
		{"country and season", "The Office (US), Season 2", []string{"The Office (US)|0|tv|[2]"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			var got []string
			for _, e := range Parse(c.text).Entries {
				if !e.Weak {
					got = append(got, first(e))
				}
			}
			if !slices.Equal(got, c.want) {
				t.Errorf("got\n  %s\nwant\n  %s", strings.Join(got, "\n  "), strings.Join(c.want, "\n  "))
			}
		})
	}
}

func TestParseLimit(t *testing.T) {
	l := Parse(strings.Repeat("Heat (1995)\n", MaxTitles+7))
	if len(l.Entries) != MaxTitles || l.Dropped != 7 {
		t.Errorf("got %d entries, %d dropped", len(l.Entries), l.Dropped)
	}
}

// A pasted text is whatever was on the clipboard. Nothing in it may panic, and every entry
// must be something that can be looked up.
func FuzzParse(f *testing.F) {
	f.Add("1. **Inception (2010)** – x\n| a | 1999 |\nTitle,Year\n\"a,b\",2001")
	f.Add("(2010) - [ 1999 ] ; S01-S99, season 3 of 2012 / 2013 and & \"x\" 2014-")
	f.Fuzz(func(t *testing.T, s string) {
		for _, e := range Parse(s).Entries {
			if len(e.Readings) == 0 {
				t.Fatalf("no reading for %q", e.Line)
			}
			for _, r := range e.Readings {
				if !hasWord(r.Title) || strings.ContainsAny(r.Title, "\n\t") {
					t.Fatalf("bad title %q", r.Title)
				}
			}
		}
	})
}

// catalogue is a TMDB with a handful of titles. Like the real one it finds a title by part
// of its name or by another name it is known by.
type catalogue struct {
	calls int
	down  bool
}

type known struct {
	tmdb.Candidate
	aka []string
}

func film(id int, title, year string, votes int, aka ...string) known {
	return known{tmdb.Candidate{Result: tmdb.Result{TMDBID: id, MediaType: "movie", Title: title, Year: year}, Votes: votes}, aka}
}

func show(id int, title, year string, votes int, aka ...string) known {
	k := film(id, title, year, votes, aka...)
	k.MediaType = "tv"
	return k
}

var titles = []known{
	film(1, "Inception", "2010", 36000), film(2, "Inception", "1980", 1),
	film(3, "The Matrix", "1999", 25000), film(4, "Matrix", "1998", 3), film(28, "Matrix", "1999", 0),
	film(5, "The Good, the Bad and the Ugly", "1966", 9000),
	film(6, "Se7en", "1995", 21000, "Seven"),
	film(7, "Fargo", "1996", 8000), show(8, "Fargo", "2014", 2500),
	film(9, "Heat", "1995", 7000), film(10, "The Heat", "2013", 4000),
	film(11, "It Boy", "2013", 900, "20 ans d'écart"),
	film(12, "Death Race 2000", "1975", 700), film(13, "Death Race", "2008", 3000),
	film(14, "Wonder Woman 1984", "2020", 8000), film(15, "Wonder Woman", "2017", 20000),
	film(16, "Rocky II", "1979", 3800), film(17, "Borat: Cultural Learnings of America", "2006", 6900),
	film(18, "Crash", "2004", 3500), film(19, "Crash", "1996", 1300),
	show(20, "Breaking Bad", "2008", 14000), show(21, "The Office", "2005", 4000), show(22, "The Office", "2001", 700),
	film(23, "The Lord of the Rings: The Fellowship of the Ring", "2001", 25000, "Der Herr der Ringe: Die Gefährten"),
	film(24, "Dune: Part Two", "2024", 6000), film(25, "Thriller", "2018", 200), film(26, "Seven Samurai", "1954", 3700),
	film(27, "Amélie", "2001", 11000),
}

func (c *catalogue) SearchTitles(_ context.Context, name, kind string, year int) ([]tmdb.Candidate, error) {
	c.calls++
	if c.down {
		return nil, errors.New("down")
	}
	var out []tmdb.Candidate
	for _, k := range titles {
		if kind != "" && (k.MediaType != kind || year != 0 && k.Year != fmt.Sprint(year)) {
			continue
		}
		hit := false
		for _, n := range append([]string{k.Title}, k.aka...) {
			hit = hit || strings.Contains(" "+strings.Join(words(n), " ")+" ", " "+strings.Join(words(name), " ")+" ")
		}
		if hit {
			out = append(out, k.Candidate)
		}
	}
	return out, nil
}

func (c *catalogue) OtherNames(_ context.Context, id int, kind string) ([]string, error) {
	c.calls++
	for _, k := range titles {
		if k.TMDBID == id && k.MediaType == kind {
			return k.aka, nil
		}
	}
	return nil, nil
}

func TestMatch(t *testing.T) {
	for _, c := range []struct {
		text string
		want string // state:id of every result
	}{
		{"Inception (2010)", "sure:1"},
		{"Inception", "sure:1"},
		{"Matrix (1999)", "sure:3"}, // not the forgotten Matrix of that year or the one before
		{"Heat", "sure:9"},          // not The Heat
		{"The Good, the Bad and the Ugly", "sure:5"},
		{"Inception, The Matrix, Rocky 2 and Heat", "sure:1 sure:3 sure:16 sure:9"},
		{"20 ans d'écart / It Boy (2013)", "sure:11"},
		{"Seven (1995)", "sure:6"},
		{"Der Herr der Ringe: Die Gefährten (2001)", "sure:23"},
		{"Amelie (2001)", "sure:27"},
		{"Fargo (1996)", "sure:7"},
		{"Fargo (2014)", "sure:8"},
		{"Fargo, season 2", "sure:8"},
		{"Death Race 2000", "sure:12"},
		{"Wonder Woman 1984 2020", "sure:14"},
		{"Wonder Woman 1984", "sure:14"},
		{"Borat (2006)", "sure:17"},
		{"Dune Part 2 (2024)", "sure:24"},
		{"Inception (2011)", "sure:1"}, // a year off is a festival, not a mistake
		{"Crash", "check:18"},          // two films, both well known
		{"The Office", "sure:21"},
		{"Seven Samurai (1945)", "check:26"},
		{"No Such Film (2010)", "none"},
		// A film named inside a description is not on the list.
		{"Inception (2010) – a heist, often compared to The Matrix (1999)", "sure:1"},
		{"Inception (2010) - The Matrix (1999) - Heat (1995)", "sure:1 sure:3 sure:9"},
		{"- Inception\n- Heat\n\nThriller\n\nEnjoy the show", "sure:1 sure:9"},
		{"- Inception\n- Heat\n- Up\nBreaking Bad\nIt Boy", "sure:1 sure:9 none sure:20 check:11"},
	} {
		t.Run(c.text, func(t *testing.T) {
			cat := &catalogue{}
			var got []string
			for _, e := range Parse(c.text).Entries {
				for _, r := range Match(context.Background(), cat, e) {
					s := string(r.State)
					if r.Best != nil {
						s += fmt.Sprintf(":%d", r.Best.TMDBID)
					}
					if r.State == Check && r.Why == "" {
						t.Errorf("a guess with no reason: %+v", r)
					}
					got = append(got, s)
				}
			}
			if s := strings.Join(got, " "); s != c.want {
				t.Errorf("got %q, want %q", s, c.want)
			}
		})
	}
}

func TestMatchWhenTMDBIsDown(t *testing.T) {
	e := Parse("Heat, Inception (2010)").Entries[0]
	r := Match(context.Background(), &catalogue{down: true}, e)
	if len(r) != 1 || r[0].State != Failed {
		t.Errorf("got %+v, want one failed result", r)
	}
}
