package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"jellyfreedom/internal/config"
	"jellyfreedom/internal/store"
	"jellyfreedom/internal/tmdb"
)

// followEnv is a household whose show has two aired episodes and one still to come: root is
// the admin, kim may see Kids only, and Kids is not the default library.
type followEnv struct {
	t      *testing.T
	db     *store.Store
	client *tmdb.Client
	cfg    *config.Config
}

func newFollowEnv(t *testing.T) *followEnv {
	t.Helper()
	future := time.Now().AddDate(0, 1, 0).Format("2006-01-02")
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/season/1") {
			fmt.Fprintf(w, `{"episodes":[{"episode_number":1,"air_date":"2020-01-01"},{"episode_number":2,"air_date":"2020-01-08"},{"episode_number":3,"air_date":%q}]}`, future)
			return
		}
		fmt.Fprint(w, `{"id":3,"name":"Live","status":"Returning Series","first_air_date":"2020-01-01"}`)
	}))
	t.Cleanup(up.Close)
	e := &followEnv{t: t, client: tmdb.New("k"), cfg: &config.Config{Libraries: []config.Library{
		{Name: "Adults", Type: "tv", Default: true}, {Name: "Kids", Type: "tv"}}}}
	e.client.SetBaseURL(up.URL)
	var err error
	if e.db, err = store.Open(filepath.Join(t.TempDir(), "t.db")); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { e.db.Close() })
	for _, name := range []string{"root", "kim"} {
		if err := e.db.CreateUser(&store.User{Username: name, IsAdmin: name == "root", AuthSource: "local"}); err != nil {
			t.Fatal(err)
		}
	}
	e.grant("kim", "Kids")
	return e
}

func (e *followEnv) viewer(name string) store.Viewer {
	e.t.Helper()
	u, err := e.db.GetUserByUsername(name)
	if err != nil || u == nil {
		e.t.Fatalf("user %s: %v", name, err)
	}
	return store.ViewerOf(u)
}

func (e *followEnv) grant(name string, libs ...string) {
	e.t.Helper()
	if err := e.db.SetLibraryAccess(e.viewer(name).UserID, libs); err != nil {
		e.t.Fatal(err)
	}
}

func (e *followEnv) follow(name, lib string) {
	e.t.Helper()
	if err := e.db.UpsertSubscription(&store.Subscription{
		TMDBID: 3, Season: 1, Title: "Live", LibraryName: lib, RequestedBy: name}); err != nil {
		e.t.Fatal(err)
	}
}

func (e *followEnv) have(lib, by string, episode int) {
	e.t.Helper()
	it := &store.Item{MediaType: "tv", Title: "Live", InfoHash: strings.Repeat("a", 40),
		StrmPath: fmt.Sprintf("/%s/%d", lib, episode), LibraryName: lib, Status: "ready",
		Updated: time.Now(), RequestedBy: by, Season: 1, Episode: episode}
	it.SetTMDBIdentity(3)
	if err := e.db.Upsert(it); err != nil {
		e.t.Fatal(err)
	}
}

// check runs the job, reports what it queued, and then delivers it as the worker would.
func (e *followEnv) check() (queued []string) {
	e.t.Helper()
	if err := taskSubscriptionCheck(context.Background(), e.db, e.client, e.cfg); err != nil {
		e.t.Fatal(err)
	}
	for {
		q, err := e.db.NextPending()
		if err != nil {
			e.t.Fatal(err)
		}
		if q == nil {
			slices.Sort(queued)
			return queued
		}
		queued = append(queued, fmt.Sprintf("%s E%d for %s", q.LibraryName, q.Episode, q.RequestedBy))
		lib := e.cfg.FindLibrary(q.LibraryName)
		if lib == nil {
			lib = e.cfg.DefaultLibrary("tv")
		}
		e.have(lib.Name, q.RequestedBy, q.Episode)
		q.Status = "done"
		if err := e.db.UpdateQueue(q); err != nil {
			e.t.Fatal(err)
		}
	}
}

func TestFollowedShowsReachEveryAccount(t *testing.T) {
	both := []string{"Adults E1 for root", "Adults E2 for root", "Kids E1 for kim", "Kids E2 for kim"}
	for _, tc := range []struct {
		name  string
		setup func(e *followEnv)
		want  []string
	}{
		{"an episode only a hidden library has", func(e *followEnv) {
			e.follow("kim", "Kids")
			e.have("Adults", "root", 2)
		}, []string{"Kids E1 for kim", "Kids E2 for kim"}},
		{"the admin follows it afterwards", func(e *followEnv) {
			e.follow("kim", "Kids")
			e.follow("root", "Adults")
		}, both},
		{"the admin followed it before", func(e *followEnv) {
			e.follow("root", "Adults")
			e.follow("kim", "Kids")
		}, both},
		{"both into the same library", func(e *followEnv) {
			e.follow("kim", "Kids")
			e.follow("root", "Kids")
		}, []string{"Kids E1 for root", "Kids E2 for root"}},
		{"the admin already has it elsewhere", func(e *followEnv) {
			e.follow("root", "Adults")
			e.have("Kids", "kim", 1)
		}, []string{"Adults E2 for root"}},
		{"following again moves it", func(e *followEnv) {
			e.follow("root", "Adults")
			e.follow("root", "Kids")
		}, []string{"Kids E1 for root", "Kids E2 for root"}},
		{"the owner lost the library", func(e *followEnv) {
			e.follow("kim", "Kids")
			e.grant("kim")
		}, []string{"Kids E1 for kim", "Kids E2 for kim"}},
		{"the account is gone", func(e *followEnv) {
			e.follow("nobody", "Kids")
			e.have("Adults", "root", 1)
		}, []string{"Kids E2 for nobody"}},
		{"the library is gone, and kim cannot see the default", func(e *followEnv) {
			e.follow("kim", "Removed")
		}, []string{"Adults E1 for kim", "Adults E2 for kim"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newFollowEnv(t)
			tc.setup(e)
			if got := e.check(); !slices.Equal(got, tc.want) {
				t.Errorf("queued %q\nwant   %q", got, tc.want)
			}
			// Whatever the owner may see, a run that has nothing new to fetch fetches nothing.
			if again := e.check(); again != nil {
				t.Errorf("the next run queued it all again: %q", again)
			}
		})
	}
}

// Cancelling an episode is a decision about the libraries that person can see.
func TestACancelledEpisodeStaysCancelledOnlyWhereItWas(t *testing.T) {
	cancel := func(e *followEnv, lib, by string) {
		id, err := e.db.Enqueue(&store.QueueItem{TMDBID: 3, MediaType: "tv", Title: "Live", Season: 1, Episode: 2, LibraryName: lib, RequestedBy: by})
		if err != nil {
			e.t.Fatal(err)
		}
		if n, err := e.db.CancelQueueItem(id, e.viewer(by)); err != nil || n != 1 {
			e.t.Fatalf("cancel = %d, %v", n, err)
		}
	}
	e := newFollowEnv(t)
	e.follow("kim", "Kids")
	cancel(e, "Adults", "root")
	if got, want := e.check(), []string{"Kids E1 for kim", "Kids E2 for kim"}; !slices.Equal(got, want) {
		t.Errorf("after a cancel in a hidden library: queued %q, want %q", got, want)
	}
	e = newFollowEnv(t)
	e.follow("kim", "Kids")
	cancel(e, "Kids", "kim")
	if got, want := e.check(), []string{"Kids E1 for kim"}; !slices.Equal(got, want) {
		t.Errorf("after kim's own cancel: queued %q, want %q", got, want)
	}
}
