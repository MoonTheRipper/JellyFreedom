package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"jellyfreedom/internal/api"
	"jellyfreedom/internal/store"
	"jellyfreedom/internal/tmdb"
)

type batchEnv struct {
	h      http.Handler
	db     *store.Store
	tokens map[string]string
	ready  string // what the preflight says, "" for all well
}

// newBatchEnv is a household with a Kids and an Adults library for each kind: root is the
// admin, kim may see Kids only.
func newBatchEnv(t *testing.T) *batchEnv {
	t.Helper()
	future := time.Now().AddDate(0, 1, 0).Format("2006-01-02")
	pages := map[string]string{
		"/search/multi?Heat": `{"results":[{"id":1,"media_type":"movie","title":"Heat","release_date":"1995-12-15","vote_count":7000}]}`,
		"/search/multi?Dark": `{"results":[{"id":2,"media_type":"tv","name":"Dark","first_air_date":"2017-12-01","vote_count":6000}]}`,
		"/search/multi?Live": `{"results":[{"id":3,"media_type":"tv","name":"Live","first_air_date":"2020-01-01","vote_count":600}]}`,
		"/tv/2":              `{"status":"Ended","seasons":[{"season_number":1,"episode_count":2,"air_date":"2017-12-01"},{"season_number":2,"episode_count":2,"air_date":"2019-06-21"}]}`,
		"/tv/2/season/1":     `{"episodes":[{"episode_number":1,"air_date":"2017-12-01"},{"episode_number":2,"air_date":"2017-12-01"}]}`,
		"/tv/2/season/2":     `{"episodes":[{"episode_number":1,"air_date":"2019-06-21"},{"episode_number":2,"air_date":"2019-06-21"}]}`,
		"/tv/3":              `{"status":"Returning Series","last_episode_to_air":{"season_number":1,"episode_number":1},"seasons":[{"season_number":1,"episode_count":2,"air_date":"2020-01-01"},{"season_number":2,"episode_count":1,"air_date":"` + future + `"}]}`,
		"/tv/3/season/1":     `{"episodes":[{"episode_number":1,"air_date":"2020-01-01"},{"episode_number":2,"air_date":"` + future + `"},{"episode_number":3,"air_date":""}]}`,
	}
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := r.URL.Path
		if q := r.URL.Query().Get("query"); q != "" {
			key += "?" + q
		}
		body, ok := pages[key]
		switch {
		case ok:
			_, _ = w.Write([]byte(body))
		case strings.HasPrefix(r.URL.Path, "/search/"):
			_, _ = w.Write([]byte(`{"results":[]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(up.Close)
	client := tmdb.New("k")
	client.SetBaseURL(up.URL)

	db, err := store.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	api.SetStore(db)
	e := &batchEnv{db: db, tokens: map[string]string{}}
	for _, u := range []*store.User{{Username: "root", IsAdmin: true, AuthSource: "local"}, {Username: "kim", AuthSource: "local"}} {
		if err := db.CreateUser(u); err != nil {
			t.Fatal(err)
		}
		got, err := db.GetUserByUsername(u.Username)
		if err != nil || got == nil {
			t.Fatal(err)
		}
		e.tokens[u.Username] = "tok-" + u.Username
		if err := db.CreateSession(e.tokens[u.Username], got.ID, time.Now().Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
		if u.Username == "kim" {
			if err := db.SetLibraryAccess(got.ID, []string{"Kids movie", "Kids tv"}); err != nil {
				t.Fatal(err)
			}
		}
	}

	mux := http.NewServeMux()
	registerBatchRequests(mux, &batchRequests{
		db: db, tmdb: client,
		preflight: func(context.Context) string { return e.ready },
		library: func(v store.Viewer, name, kind string) (string, error) {
			if name == "" {
				name = "Kids " + kind
			}
			if ok, err := db.CanUseLibrary(v, name); err != nil || !ok {
				return "", errUnknownLibrary
			}
			return name, nil
		},
		refuse: func(w http.ResponseWriter, _ *http.Request, err error) {
			if !errors.Is(err, errUnknownLibrary) {
				t.Errorf("refused with %v", err)
			}
			jsonErr(w, err.Error(), http.StatusBadRequest)
		},
	})
	e.h = mux
	return e
}

func (e *batchEnv) post(t *testing.T, user, path, body string, dst any) int {
	t.Helper()
	req := httptest.NewRequest("POST", path, strings.NewReader(body))
	if user != "" {
		req.AddCookie(&http.Cookie{Name: "jf_session", Value: e.tokens[user]})
	}
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	if dst != nil && rec.Code == http.StatusOK {
		if err := json.Unmarshal(rec.Body.Bytes(), dst); err != nil {
			t.Fatalf("%s: %v in %s", path, err, rec.Body)
		}
	}
	return rec.Code
}

// queue lists what is waiting, in the order the worker will take it.
func (e *batchEnv) queue(t *testing.T) (out []string) {
	t.Helper()
	for {
		it, err := e.db.NextPending()
		if err != nil {
			t.Fatal(err)
		}
		if it == nil {
			return out
		}
		s := fmt.Sprintf("%s:%s:%s", it.Title, it.LibraryName, it.RequestedBy)
		if it.MediaType == "tv" {
			s = fmt.Sprintf("%s %dx%d:%s:%s", it.Title, it.Season, it.Episode, it.LibraryName, it.RequestedBy)
		}
		out = append(out, s)
	}
}

type matchReply struct {
	Titles   []batchTitle `json:"titles"`
	Skipped  []string     `json:"skipped"`
	Repeated int          `json:"repeated"`
}

func (e *batchEnv) match(t *testing.T, user, text string) (m matchReply) {
	t.Helper()
	b, _ := json.Marshal(map[string]string{"text": text})
	if code := e.post(t, user, "/api/batch/match", string(b), &m); code != http.StatusOK {
		t.Fatalf("match answered %d", code)
	}
	return m
}

const heat, dark, live = `{"tmdb_id":1,"type":"movie","title":"Heat","year":"1995"}`,
	`{"tmdb_id":2,"type":"tv","title":"Dark","year":"2017"%s}`,
	`{"tmdb_id":3,"type":"tv","title":"Live","year":"2020"%s}`

func pick(titles ...string) string { return `{"titles":[` + strings.Join(titles, ",") + `]}` }

func all(s string) string { return fmt.Sprintf(s, "") }

func TestBatchNeedsASession(t *testing.T) {
	e := newBatchEnv(t)
	for path, body := range map[string]string{"/api/batch/match": `{"text":"Heat"}`, "/api/batch/request": pick(heat)} {
		if code := e.post(t, "", path, body, nil); code != http.StatusUnauthorized {
			t.Errorf("%s without a session answered %d, want 401", path, code)
		}
	}
	if q := e.queue(t); q != nil {
		t.Errorf("queued %v", q)
	}
}

func TestBatchMatchReadsAList(t *testing.T) {
	e := newBatchEnv(t)
	m := e.match(t, "root", "My list:\n- Heat (1995)\n- Dark (2017) season 2\n- Heat, 1995\n- Nothing Like It (2001)\nHave fun with these")
	if len(m.Titles) != 3 || m.Repeated != 1 || len(m.Skipped) != 2 {
		t.Fatalf("got %+v", m)
	}
	h, d, n := m.Titles[0], m.Titles[1], m.Titles[2]
	if h.State != "sure" || h.Match.MediaType != "movie" || h.Match.TMDBID != 1 {
		t.Errorf("Heat = %+v", h)
	}
	if d.Match.MediaType != "tv" || !slices.Equal(d.Seasons, []int{2}) || d.Show == nil || len(d.Show.Seasons) != 2 {
		t.Errorf("Dark = %+v", d)
	}
	if n.State != "none" || n.Match != nil {
		t.Errorf("the unknown one = %+v", n)
	}
	if q := e.queue(t); q != nil {
		t.Errorf("reading a list queued %v", q)
	}
}

func TestBatchQueuesMoviesFirstThenSeasonBySeason(t *testing.T) {
	e := newBatchEnv(t)
	var out batchOutcome
	if code := e.post(t, "root", "/api/batch/request", pick(all(dark), all(live), heat), &out); code != http.StatusOK {
		t.Fatalf("answered %d", code)
	}
	if out.Movies != 1 || out.Episodes != 5 || out.Shows != 2 || out.Followed != 1 || len(out.Failed) != 0 {
		t.Errorf("outcome = %+v", out)
	}
	// One title asked for by hand still goes ahead of all of it.
	if _, err := e.db.Enqueue(&store.QueueItem{TMDBID: 99, MediaType: "movie", Title: "By hand", LibraryName: "L", RequestedBy: "root", Priority: 1}); err != nil {
		t.Fatal(err)
	}
	want := []string{"By hand:L:root", "Heat:Kids movie:root",
		"Dark 1x1:Kids tv:root", "Dark 1x2:Kids tv:root", "Live 1x1:Kids tv:root", // 1x2 and 1x3 have not aired
		"Dark 2x1:Kids tv:root", "Dark 2x2:Kids tv:root"}
	if got := e.queue(t); !slices.Equal(got, want) {
		t.Errorf("queue\n  %s\nwant\n  %s", strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
	// The running show is followed for its current season and the announced one.
	subs, err := e.db.ListAiringSubscriptions()
	if err != nil {
		t.Fatal(err)
	}
	var followed []int
	for _, s := range subs {
		if s.TMDBID != 3 {
			t.Errorf("follows %+v", s)
		}
		followed = append(followed, s.Season)
	}
	if slices.Sort(followed); !slices.Equal(followed, []int{1, 2}) {
		t.Errorf("follows seasons %v", followed)
	}
}

func TestBatchTwiceAddsNothing(t *testing.T) {
	e := newBatchEnv(t)
	body := pick(heat, fmt.Sprintf(dark, `,"seasons":[2]`))
	var a, b batchOutcome
	e.post(t, "root", "/api/batch/request", body, &a)
	e.post(t, "root", "/api/batch/request", body, &b)
	if a.Movies != 1 || a.Episodes != 2 || b.Movies != 0 || b.Episodes != 0 || b.Already != 1 || b.AlreadyEps != 2 {
		t.Errorf("first %+v, second %+v", a, b)
	}
	if m := e.match(t, "root", "Heat (1995)\nDark (2017)"); m.Titles[0].Queued != 1 || m.Titles[1].Queued != 2 ||
		m.Titles[1].Have[1] != 0 || m.Titles[1].Have[2] != 2 {
		t.Errorf("the queue is not reported: %+v", m.Titles)
	}
	if q := e.queue(t); len(q) != 3 {
		t.Errorf("queue = %v", q)
	}
}

func TestBatchLeavesALibraryItemAlone(t *testing.T) {
	e := newBatchEnv(t)
	item := &store.Item{MediaType: "movie", Title: "Heat", Year: "1995", StrmPath: "/a.strm", InfoHash: strings.Repeat("a", 40),
		LibraryName: "Kids movie", Status: "ready", Updated: time.Now().Add(-24 * time.Hour), RequestedBy: "root"}
	item.SetTMDBIdentity(1)
	if err := e.db.Upsert(item); err != nil {
		t.Fatal(err)
	}
	if m := e.match(t, "root", "Heat (1995)"); m.Titles[0].Ready != 1 {
		t.Errorf("not reported as in the library: %+v", m.Titles[0])
	}
	var out batchOutcome
	e.post(t, "root", "/api/batch/request", pick(heat), &out)
	if q := e.queue(t); out.Already != 1 || q != nil {
		t.Errorf("outcome %+v, queued %v; a list must not refresh what is there", out, q)
	}
	// Expired is not there: asking again is how it comes back.
	if err := e.db.MarkStale("/a.strm"); err != nil {
		t.Fatal(err)
	}
	e.post(t, "root", "/api/batch/request", pick(heat), &out)
	if q := e.queue(t); len(q) != 1 {
		t.Errorf("an expired movie was not queued: %v", q)
	}
}

func TestBatchKeepsAHiddenLibraryHidden(t *testing.T) {
	e := newBatchEnv(t)
	item := &store.Item{MediaType: "movie", Title: "Heat", Year: "1995", StrmPath: "/a.strm", InfoHash: strings.Repeat("a", 40),
		LibraryName: "Adults movie", Status: "ready", Updated: time.Now(), RequestedBy: "root"}
	item.SetTMDBIdentity(1)
	if err := e.db.Upsert(item); err != nil {
		t.Fatal(err)
	}
	if m := e.match(t, "kim", "Heat (1995)"); m.Titles[0].Ready != 0 {
		t.Error("the match tells kim about a copy in a library they cannot see")
	}
	for _, body := range []string{
		`{"movie_library":"Adults movie","titles":[` + heat + `]}`,
		`{"movie_library":"No such library","titles":[` + heat + `]}`,
		`{"tv_library":"Adults tv","titles":[` + heat + "," + all(dark) + `]}`,
	} {
		if code := e.post(t, "kim", "/api/batch/request", body, nil); code != http.StatusBadRequest {
			t.Errorf("%s answered %d, want 400", body, code)
		}
	}
	if q := e.queue(t); q != nil {
		t.Errorf("a refused list still queued %v", q)
	}
	var out batchOutcome
	e.post(t, "kim", "/api/batch/request", pick(heat), &out)
	if q := e.queue(t); out.Movies != 1 || !slices.Equal(q, []string{"Heat:Kids movie:kim"}) {
		t.Errorf("outcome %+v, queue %v; want a copy of their own", out, q)
	}
}

// addReady puts a playable copy into a library, as the queue worker would.
func (e *batchEnv) addReady(t *testing.T, tmdbID int, kind, title, lib string, season, episode int) {
	t.Helper()
	item := &store.Item{MediaType: kind, Title: title, InfoHash: strings.Repeat("a", 40),
		StrmPath:    fmt.Sprintf("/%s/%d-%dx%d.strm", lib, tmdbID, season, episode),
		LibraryName: lib, Status: "ready", Updated: time.Now().Add(-24 * time.Hour), RequestedBy: "root",
		Season: season, Episode: episode}
	item.SetTMDBIdentity(tmdbID)
	if err := e.db.Upsert(item); err != nil {
		t.Fatal(err)
	}
}

// An episode kim cannot see is, for them, not there: it is queued like any other, and the
// answer does not count it as one they already have.
func TestBatchQueuesEpisodesThatOnlyAHiddenLibraryHas(t *testing.T) {
	e := newBatchEnv(t)
	e.addReady(t, 2, "tv", "Dark", "Adults tv", 1, 1)
	if _, err := e.db.Enqueue(&store.QueueItem{TMDBID: 2, MediaType: "tv", Title: "Dark", Season: 1, Episode: 2,
		LibraryName: "Adults tv", RequestedBy: "root", Priority: 1}); err != nil {
		t.Fatal(err)
	}
	e.addReady(t, 2, "tv", "Dark", "Kids tv", 2, 1)

	var out batchOutcome
	e.post(t, "kim", "/api/batch/request", pick(all(dark)), &out)
	if out.Episodes != 3 || out.AlreadyEps != 1 {
		t.Errorf("queued %d, already there %d; want 3 and 1 (only 2x1 is in a library kim sees)", out.Episodes, out.AlreadyEps)
	}
	want := []string{"Dark 1x2:Adults tv:root", "Dark 1x1:Kids tv:kim", "Dark 1x2:Kids tv:kim", "Dark 2x2:Kids tv:kim"}
	if q := e.queue(t); !slices.Equal(q, want) {
		t.Errorf("queue = %v\nwant    %v", q, want)
	}

	// The admin sees every library, so for them nothing of that is missing.
	e.post(t, "root", "/api/batch/request", pick(fmt.Sprintf(dark, `,"seasons":[1]`)), &out)
	if out.Episodes != 0 || out.AlreadyEps != 2 {
		t.Errorf("the admin queued %d, already there %d; want 0 and 2", out.Episodes, out.AlreadyEps)
	}
}

// With a copy in both libraries, the hidden one must not stand in front of kim's own.
func TestBatchSeesYourCopyBesideAHiddenOne(t *testing.T) {
	e := newBatchEnv(t)
	e.addReady(t, 1, "movie", "Heat", "Adults movie", 0, 0)
	e.addReady(t, 1, "movie", "Heat", "Kids movie", 0, 0)
	var out batchOutcome
	e.post(t, "kim", "/api/batch/request", pick(heat), &out)
	if q := e.queue(t); out.Already != 1 || q != nil {
		t.Errorf("outcome %+v, queued %v; kim already has this movie", out, q)
	}
}

func TestBatchRefusesNonsense(t *testing.T) {
	e := newBatchEnv(t)
	for _, body := range []string{``, `{}`, `{"titles":[]}`, pick(`{"tmdb_id":0,"type":"movie","title":"x"}`),
		pick(`{"tmdb_id":1,"type":"person","title":"x"}`), pick(`{"tmdb_id":1,"type":"movie"}`),
		pick(fmt.Sprintf(dark, `,"seasons":[0]`)), pick(slices.Repeat([]string{heat}, 201)...)} {
		if code := e.post(t, "root", "/api/batch/request", body, nil); code != http.StatusBadRequest {
			t.Errorf("%.60s answered %d, want 400", body, code)
		}
	}
	e.ready = "Prowlarr is unreachable"
	if code := e.post(t, "root", "/api/batch/request", pick(heat), nil); code != http.StatusServiceUnavailable {
		t.Errorf("answered %d with Prowlarr down, want 503", code)
	}
	if code := e.post(t, "root", "/api/batch/match", `{"text":"`+strings.Repeat("x", batchTextLimit+1)+`"}`, nil); code != http.StatusRequestEntityTooLarge {
		t.Errorf("an oversized list answered %d", code)
	}
	if q := e.queue(t); q != nil {
		t.Errorf("queued %v", q)
	}
}

// A show whose episodes cannot be read is reported, and does not take the rest down.
func TestBatchReportsWhatFailed(t *testing.T) {
	e := newBatchEnv(t)
	var out batchOutcome
	e.post(t, "root", "/api/batch/request", pick(`{"tmdb_id":404,"type":"tv","title":"Gone"}`, heat, fmt.Sprintf(live, `,"seasons":[2]`)), &out)
	if out.Movies != 1 || !slices.Equal(out.Failed, []string{"Gone", "Live"}) {
		t.Errorf("outcome = %+v", out)
	}
}
