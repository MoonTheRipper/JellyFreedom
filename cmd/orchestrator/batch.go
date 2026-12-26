package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"sync"
	"time"

	"jellyfreedom/internal/api"
	"jellyfreedom/internal/store"
	"jellyfreedom/internal/titlelist"
	"jellyfreedom/internal/tmdb"
)

// Requesting a pasted list of movies and shows.
//
// Two steps on purpose. POST /api/batch/match reads the list and says what each line is;
// nothing is queued. POST /api/batch/request queues what the user kept. A list says "Crash"
// and means one of four films, so a person sees the answer before anything is fetched.

const (
	batchTextLimit = 100 << 10
	// batchLookups is how many titles are looked up at once, across every list being read.
	batchLookups = 6
	// batchBudget bounds queueing a list. It does not end with the browser's request: a
	// phone that locks its screen must not leave half a list behind.
	batchBudget = 5 * time.Minute
)

type batchRequests struct {
	db   *store.Store
	tmdb *tmdb.Client
	// preflight, library and refuse are the same checks POST /request makes; see main.go.
	preflight func(context.Context) string
	library   func(v store.Viewer, name, mediaType string) (string, error)
	refuse    func(http.ResponseWriter, *http.Request, error)
	slots     chan struct{}
	limit     *searchLimiter
}

func registerBatchRequests(mux *http.ServeMux, b *batchRequests) {
	b.slots = make(chan struct{}, batchLookups)
	b.limit = newSearchLimiter(30, time.Minute)
	mux.Handle("POST /api/batch/match", api.RequireAuth(http.HandlerFunc(b.match)))
	mux.Handle("POST /api/batch/request", api.RequireAuth(http.HandlerFunc(b.request)))
}

// each runs fn for 0..n-1, at most batchLookups at a time over the whole process.
func (b *batchRequests) each(ctx context.Context, n int, fn func(i int)) {
	var wg sync.WaitGroup
	for i := range n {
		select {
		case b.slots <- struct{}{}:
		case <-ctx.Done():
			wg.Wait()
			return
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-b.slots }()
			fn(i)
		}()
	}
	wg.Wait()
}

// ── Reading a list ────────────────────────────────────────────────────────────

type batchCandidate struct {
	tmdb.Result
	Unreleased bool `json:"unreleased,omitempty"`
}

func candidateJSON(c tmdb.Candidate) batchCandidate {
	if r := []rune(c.Overview); len(r) > 160 {
		c.Overview = string(r[:160]) + "…"
	}
	return batchCandidate{Result: c.Result, Unreleased: c.Date > time.Now().Format("2006-01-02")}
}

type batchTitle struct {
	Line    string           `json:"line"`
	Query   string           `json:"query"`
	State   titlelist.State  `json:"state"`
	Why     string           `json:"why,omitempty"`
	Match   *batchCandidate  `json:"match,omitempty"`
	Others  []batchCandidate `json:"others,omitempty"`
	Seasons []int            `json:"seasons,omitempty"` // the ones the line names
	Show    *tmdb.Show       `json:"show,omitempty"`
	// Ready and Queued say how much of the title the user already has: 1 for a movie, a
	// number of episodes for a show. Have is the two together for each season.
	Ready  int         `json:"ready"`
	Queued int         `json:"queued"`
	Have   map[int]int `json:"have,omitempty"`
}

func (b *batchRequests) match(w http.ResponseWriter, r *http.Request) {
	if !b.limit.allow(clientIPOf(r)) {
		w.Header().Set("Retry-After", "60")
		jsonErr(w, "too many lists in one minute — wait a moment", http.StatusTooManyRequests)
		return
	}
	var req struct {
		Text string `json:"text"`
	}
	if err := decodeBody(w, r, &req); err != nil {
		jsonErr(w, "text required", http.StatusBadRequest)
		return
	}
	if len(req.Text) > batchTextLimit {
		jsonErr(w, "that list is too long — paste it in parts", http.StatusRequestEntityTooLarge)
		return
	}
	if !b.tmdb.Configured() {
		jsonErr(w, "TMDB is not configured — Settings → Connections", http.StatusServiceUnavailable)
		return
	}
	list := titlelist.Parse(req.Text)
	ctx := r.Context()

	found := make([][]titlelist.Result, len(list.Entries))
	b.each(ctx, len(list.Entries), func(i int) {
		found[i] = titlelist.Match(ctx, b.tmdb, list.Entries[i])
	})
	if ctx.Err() != nil {
		return // the browser went away
	}
	results, repeated, skipped := mergeResults(list, found)

	failed := 0
	for _, x := range results {
		if x.State == titlelist.Failed {
			failed++
		}
	}
	if failed > 0 && failed == len(results) {
		jsonErr(w, "TMDB did not answer — check Settings → Connections → TMDB", http.StatusBadGateway)
		return
	}

	viewer := store.ViewerOf(api.UserFromContext(r))
	titles := make([]batchTitle, len(results))
	b.each(ctx, len(results), func(i int) {
		titles[i] = b.describe(ctx, viewer, results[i])
	})
	if ctx.Err() != nil {
		return
	}
	slog.Info("read a pasted list", "titles", len(titles), "skipped_lines", len(skipped), "by", viewer.Username)
	jsonOK(w, map[string]any{
		"titles": titles, "skipped": skipped, "repeated": repeated,
		"dropped": list.Dropped, "limit": titlelist.MaxTitles,
	})
}

// mergeResults flattens the matches in list order, folds a title that is listed twice into
// one, and adds the lines that turned out not to be titles to the skipped ones.
func mergeResults(list titlelist.List, found [][]titlelist.Result) (out []titlelist.Result, repeated int, skipped []string) {
	type key struct {
		kind string
		id   int
	}
	at := map[key]int{}
	skipped = append([]string{}, list.Skipped...)
	for i, rs := range found {
		if len(rs) == 0 {
			skipped = append(skipped, list.Entries[i].Line)
		}
		for _, x := range rs {
			if x.Best == nil {
				out = append(out, x)
				continue
			}
			k := key{x.Best.MediaType, x.Best.TMDBID}
			j, dup := at[k]
			if !dup {
				at[k] = len(out)
				out = append(out, x)
				continue
			}
			repeated++
			// "The Wire" beside "The Wire, season 1" asks for all of it.
			seasons := []int(nil)
			if a, b := out[j].Entry.Seasons, x.Entry.Seasons; a != nil && b != nil {
				seasons = append(slices.Clone(a), b...)
				slices.Sort(seasons)
				seasons = slices.Compact(seasons)
			}
			if x.State == titlelist.Sure && out[j].State != titlelist.Sure {
				out[j] = x
			}
			out[j].Entry.Seasons = seasons
		}
	}
	return out, repeated, skipped
}

func (b *batchRequests) describe(ctx context.Context, v store.Viewer, x titlelist.Result) batchTitle {
	t := batchTitle{
		Line: x.Entry.Line, Query: x.Entry.Readings[0].Title,
		State: x.State, Why: x.Why, Seasons: x.Entry.Seasons,
	}
	for i, o := range x.Others {
		if x.State == titlelist.Sure {
			// Rarely looked at, so a long list does not carry eight summaries a title.
			if i == 5 {
				break
			}
			o.Overview = ""
		}
		t.Others = append(t.Others, candidateJSON(o))
	}
	if x.Best == nil {
		return t
	}
	m := candidateJSON(*x.Best)
	t.Match = &m
	if m.MediaType == "tv" {
		show, err := b.tmdb.Show(ctx, m.TMDBID)
		if err != nil {
			// The page can still offer "all seasons"; only the counts are missing.
			slog.Warn("batch: could not load a show's seasons", "tmdb", m.TMDBID, "err", err)
		}
		t.Show = show
	}
	t.Ready, t.Queued, t.Have = b.have(v, m.TMDBID, m.MediaType)
	return t
}

// have counts what the viewer already has or has asked for. Both reads are visibility-gated,
// so a copy in a library the viewer cannot see is never hinted at.
func (b *batchRequests) have(v store.Viewer, tmdbID int, mediaType string) (ready, queued int, seasons map[int]int) {
	type episode struct{ season, number int }
	seen := map[episode]bool{}
	seasons = map[int]int{}
	count := func(n *int, season, number int) {
		e := episode{season, number}
		if seen[e] || mediaType == "tv" && season == 0 {
			return
		}
		seen[e] = true
		*n++
		if mediaType == "tv" {
			seasons[season]++
		}
	}
	items, err := b.db.VisibleItemsByTMDB(tmdbID, mediaType, v)
	if err != nil {
		slog.Error("batch: could not read the library", "tmdb", tmdbID, "err", err)
	}
	for _, it := range items {
		if it.Status == "ready" {
			count(&ready, it.Season, it.Episode)
		}
	}
	rows, err := b.db.ListQueueFiltered(v, store.QueueFilter{TMDBID: tmdbID, MediaType: mediaType, ActiveOnly: true})
	if err != nil {
		slog.Error("batch: could not read the queue", "tmdb", tmdbID, "err", err)
	}
	for _, q := range rows {
		count(&queued, q.Season, q.Episode)
	}
	return ready, queued, seasons
}

// ── Requesting it ─────────────────────────────────────────────────────────────

type batchPick struct {
	TMDBID    int    `json:"tmdb_id"`
	MediaType string `json:"type"`
	Title     string `json:"title"`
	Year      string `json:"year"`
	PosterURL string `json:"poster_url"`
	Seasons   []int  `json:"seasons"` // empty: every season
}

type batchOutcome struct {
	Movies       int      `json:"movies"`         // queued now
	Episodes     int      `json:"episodes"`       // queued now
	Shows        int      `json:"shows"`          // shows with an episode queued now
	Already      int      `json:"already"`        // movies in the library or the queue
	AlreadyEps   int      `json:"already_eps"`    // episodes in the library or the queue
	Followed     int      `json:"followed"`       // shows followed for new episodes
	NothingToAdd []string `json:"nothing_to_add"` // shows with no aired episode in what was asked
	Failed       []string `json:"failed"`
}

func (b *batchRequests) request(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Titles       []batchPick `json:"titles"`
		MovieLibrary string      `json:"movie_library"`
		TVLibrary    string      `json:"tv_library"`
	}
	if err := decodeBody(w, r, &req); err != nil || len(req.Titles) == 0 {
		jsonErr(w, "titles required", http.StatusBadRequest)
		return
	}
	if len(req.Titles) > titlelist.MaxTitles {
		jsonErr(w, "too many titles in one request", http.StatusBadRequest)
		return
	}
	var movies, shows []batchPick
	for _, t := range req.Titles {
		switch {
		case t.TMDBID <= 0 || t.Title == "" || slices.ContainsFunc(t.Seasons, func(n int) bool { return n < 1 }):
			jsonErr(w, "every title needs a tmdb_id and a title, and seasons start at 1", http.StatusBadRequest)
			return
		case t.MediaType == "movie":
			movies = append(movies, t)
		case t.MediaType == "tv":
			shows = append(shows, t)
		default:
			jsonErr(w, "type must be 'movie' or 'tv'", http.StatusBadRequest)
			return
		}
	}

	// Authorise both destinations before anything is looked up or queued.
	user := api.UserFromContext(r)
	viewer := store.ViewerOf(user)
	var movieLib, tvLib string
	var err error
	if len(movies) > 0 {
		if movieLib, err = b.library(viewer, req.MovieLibrary, "movie"); err != nil {
			b.refuse(w, r, err)
			return
		}
	}
	if len(shows) > 0 {
		if tvLib, err = b.library(viewer, req.TVLibrary, "tv"); err != nil {
			b.refuse(w, r, err)
			return
		}
	}
	if msg := b.preflight(r.Context()); msg != "" {
		jsonErr(w, msg, http.StatusServiceUnavailable)
		return
	}

	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), batchBudget)
	defer cancel()
	out := batchOutcome{NothingToAdd: []string{}, Failed: []string{}}
	// Movies first: a season's worth of episodes would keep them waiting.
	for _, m := range movies {
		added, err := b.queueMovie(viewer, m, movieLib)
		switch {
		case err != nil:
			slog.Error("batch: could not queue a movie", "tmdb", m.TMDBID, "err", err)
			out.Failed = append(out.Failed, m.Title)
		case added:
			out.Movies++
		default:
			out.Already++
		}
	}
	b.queueShows(ctx, viewer, shows, tvLib, &out)

	slog.Info("queued a pasted list", "movies", out.Movies, "episodes", out.Episodes, "shows", out.Shows,
		"already", out.Already+out.AlreadyEps, "failed", len(out.Failed), "by", viewer.Username)
	jsonOK(w, out)
}

// queueMovie queues a movie unless the viewer has it or has asked for it. POST /request
// treats a movie that is ready as "find me a better copy"; in a list it only means the
// movie is on the list.
func (b *batchRequests) queueMovie(v store.Viewer, m batchPick, lib string) (bool, error) {
	// Visible, because a copy in a library this viewer cannot see is, for them, not there;
	// and items rather than one item, because it can stand beside a copy they do have.
	items, err := b.db.VisibleItemsByTMDB(m.TMDBID, "movie", v)
	if err != nil {
		return false, err
	}
	if slices.ContainsFunc(items, func(it *store.Item) bool { return it.Status == "ready" }) {
		return false, nil
	}
	active, err := b.db.ActiveQueueItem(m.TMDBID, "movie", 0, 0, v.Username)
	if err != nil {
		return false, err
	}
	if active != nil {
		return false, nil
	}
	if err := b.db.ClearTerminalQueue(m.TMDBID, "movie", 0, 0); err != nil {
		slog.Warn("could not clear terminal queue rows", "tmdb", m.TMDBID, "err", err)
	}
	// No priority: a list is a bulk request, and one title asked for by hand goes first.
	_, err = b.db.Enqueue(&store.QueueItem{
		TMDBID: m.TMDBID, MediaType: "movie", Title: m.Title, Year: m.Year,
		PosterURL: safePosterURL(m.PosterURL), LibraryName: lib, RequestedBy: v.Username,
	})
	return err == nil, err
}

// queueShows looks up the episodes of every show, then queues them season by season across
// the shows, so the first season of each arrives before the last season of any.
func (b *batchRequests) queueShows(ctx context.Context, v store.Viewer, shows []batchPick, lib string, out *batchOutcome) {
	type season struct {
		number   int
		episodes []tmdb.Episode
	}
	type plan struct {
		seasons []season
		follow  []int
		err     error
	}
	plans := make([]plan, len(shows))
	b.each(ctx, len(shows), func(i int) {
		p := &plans[i]
		show, err := b.tmdb.Show(ctx, shows[i].TMDBID)
		if err != nil {
			p.err = err
			return
		}
		want := slices.Clone(shows[i].Seasons)
		slices.Sort(want)
		want = slices.Compact(want)
		if len(want) == 0 {
			for _, s := range show.Seasons {
				want = append(want, s.Number)
			}
		}
		for _, n := range want {
			eps, err := b.tmdb.TVEpisodes(shows[i].TMDBID, n)
			if err != nil {
				p.err = errors.Join(p.err, err)
				continue
			}
			if eps = airedEpisodes(eps, show.Airing); len(eps) > 0 {
				p.seasons = append(p.seasons, season{n, eps})
			}
		}
		p.follow = seasonsToFollow(show, shows[i].Seasons)
	})

	queued := make([]int, len(shows))
	for round, more := 0, true; more; round++ {
		more = false
		for i, p := range plans {
			if round >= len(p.seasons) {
				continue
			}
			more = true
			n, already, failed := enqueueEpisodes(b.db, v, store.QueueItem{
				TMDBID: shows[i].TMDBID, Title: shows[i].Title, Year: shows[i].Year,
				PosterURL: safePosterURL(shows[i].PosterURL), Season: p.seasons[round].number,
				LibraryName: lib, RequestedBy: v.Username,
			}, p.seasons[round].episodes)
			queued[i] += n
			out.Episodes += n
			out.AlreadyEps += already
			if failed > 0 {
				plans[i].err = errors.Join(p.err, errors.New("could not write to the queue"))
			}
		}
	}

	for i, p := range plans {
		if queued[i] > 0 {
			out.Shows++
		}
		if ctx.Err() != nil && p.seasons == nil && p.err == nil {
			p.err = ctx.Err()
		}
		if p.err != nil {
			slog.Error("batch: could not queue all of a show", "tmdb", shows[i].TMDBID, "err", p.err)
			out.Failed = append(out.Failed, shows[i].Title)
		} else if len(p.seasons) == 0 {
			out.NothingToAdd = append(out.NothingToAdd, shows[i].Title)
		}
		for _, n := range p.follow {
			if err := b.db.UpsertSubscription(&store.Subscription{
				TMDBID: shows[i].TMDBID, Season: n, Title: shows[i].Title,
				PosterURL: safePosterURL(shows[i].PosterURL), LibraryName: lib, RequestedBy: v.Username,
			}); err != nil {
				slog.Error("auto-subscribe failed", "tmdb", shows[i].TMDBID, "season", n, "err", err)
			} else if n == p.follow[0] {
				out.Followed++
			}
		}
	}
}

// airedEpisodes drops what has not been broadcast: searching for it can only fail, and the
// subscription fetches it when it airs. TMDB has no dates for some old shows, so a missing
// one only counts as "not yet" while the show is running.
func airedEpisodes(eps []tmdb.Episode, airing bool) []tmdb.Episode {
	today := time.Now().Format("2006-01-02")
	var out []tmdb.Episode
	for _, e := range eps {
		if e.AirDate > today || e.AirDate == "" && airing {
			continue
		}
		out = append(out, e)
	}
	return out
}

// seasonsToFollow picks the seasons of a running show that can still gain episodes: the
// current one when it was asked for, and an announced one when everything was. want empty
// means every season.
func seasonsToFollow(show *tmdb.Show, want []int) []int {
	if !show.Airing {
		return nil
	}
	var out []int
	if n := len(show.Seasons); n > 0 {
		if last := show.Seasons[n-1].Number; len(want) == 0 || slices.Contains(want, last) {
			out = append(out, last)
		}
	}
	if show.Next != 0 && (len(want) == 0 || slices.Contains(want, show.Next)) {
		out = append(out, show.Next)
	}
	return out
}

// enqueueEpisodes queues the episodes of one season that are neither in a library the viewer
// can see nor on their way into one. Shared by POST /request/season and a pasted list, so
// "request all" is idempotent the same way in both. tmpl is everything but the episode number.
func enqueueEpisodes(db *store.Store, v store.Viewer, tmpl store.QueueItem, episodes []tmdb.Episode) (queued, skipped, failed int) {
	for _, ep := range episodes {
		active, err := db.VisibleEpisodeActive(tmpl.TMDBID, tmpl.Season, ep.Number, v)
		if err != nil {
			slog.Error("season request: episode-active check failed; skipping to avoid a duplicate",
				"tmdb", tmpl.TMDBID, "season", tmpl.Season, "episode", ep.Number, "err", err)
		}
		if active {
			skipped++
			continue
		}
		// Supersede a prior failed/cancelled attempt for this episode (the check above only
		// skips ready/in-flight, so a failed episode re-enqueues here) — drop the stale row
		// so it can't keep painting the season ring red after the retry succeeds.
		if err := db.ClearTerminalQueue(tmpl.TMDBID, "tv", tmpl.Season, ep.Number); err != nil {
			slog.Warn("could not clear terminal queue rows", "tmdb", tmpl.TMDBID, "err", err)
		}
		item := tmpl
		item.MediaType, item.Episode = "tv", ep.Number
		if _, err := db.Enqueue(&item); err != nil {
			slog.Error("season request: enqueue failed",
				"tmdb", tmpl.TMDBID, "season", tmpl.Season, "episode", ep.Number, "err", err)
			failed++
			continue
		}
		queued++
	}
	return queued, skipped, failed
}
