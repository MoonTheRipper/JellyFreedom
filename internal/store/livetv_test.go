package store

import (
	"errors"
	"path/filepath"
	"testing"
)

func liveTVStore(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func ch(name, url, genre, rating string) LiveTVChannel {
	return LiveTVChannel{Name: name, URL: url, Genre: genre, Rating: rating}
}

func saveTV(t *testing.T, s *Store, url string, keep ...LiveTVChannel) int64 {
	t.Helper()
	id, err := s.SaveLiveTVSource(LiveTVSource{URL: url, Genre: "news", Rating: "PG"}, keep, 60)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func byName(t *testing.T, s *Store) map[string]*LiveTVChannel {
	t.Helper()
	l, err := s.ListLiveTVChannels()
	if err != nil {
		t.Fatal(err)
	}
	m := map[string]*LiveTVChannel{}
	for _, c := range l {
		m[c.Name] = c
	}
	return m
}

func TestLiveTVSaveKeepsIdentityAcrossEdits(t *testing.T) {
	s := liveTVStore(t)
	a, b := ch("A", "http://x/a", "news", "PG"), ch("B", "http://x/b", "news", "PG")
	id := saveTV(t, s, "http://l/1", a, b)
	saveTV(t, s, "http://l/2", ch("K", "http://x/k", "kids", "G"))
	before := byName(t, s)
	if before["A"].Number != 101 || before["B"].Number != 102 || before["K"].Number != 201 {
		t.Fatalf("numbers: %d %d %d", before["A"].Number, before["B"].Number, before["K"].Number)
	}
	// Drop A, add C ahead of B. B must not move: Jellyfin favourites hang off it.
	if got := saveTV(t, s, "http://l/1", ch("C", "http://x/c", "news", "PG"), b); got != id {
		t.Fatalf("source id changed %d -> %d", id, got)
	}
	after := byName(t, s)
	if after["A"] != nil || after["B"].Number != 102 || after["B"].ID != before["B"].ID || after["C"].Number != 101 || after["K"] == nil {
		t.Fatalf("after: %+v %+v", after["B"], after["C"])
	}
}

func TestLiveTVLimitWritesNothing(t *testing.T) {
	s := liveTVStore(t)
	saveTV(t, s, "http://l/1", ch("A", "http://x/a", "news", "PG"))
	_, err := s.SaveLiveTVSource(LiveTVSource{URL: "http://l/2", Genre: "news", Rating: "PG"},
		[]LiveTVChannel{ch("B", "http://x/b", "news", "PG"), ch("C", "http://x/c", "news", "PG")}, 2)
	if !errors.Is(err, ErrLiveTVFull) {
		t.Fatalf("got %v", err)
	}
	if src, _ := s.ListLiveTVSources(); len(src) != 1 {
		t.Errorf("a refused save left %d playlists", len(src))
	}
}

func TestLiveTVAdultIsAlwaysXXX(t *testing.T) {
	s := liveTVStore(t)
	if _, err := s.SaveLiveTVSource(LiveTVSource{URL: "http://l/1", Genre: "adult", Rating: "XXX"},
		[]LiveTVChannel{ch("A", "http://x/a", "adult", "PG")}, 60); err == nil {
		t.Error("saved an adult channel rated PG")
	}
	saveTV(t, s, "http://l/2", ch("B", "http://x/b", "adult", "XXX"))
	if err := s.SetLiveTVChannelRating(byName(t, s)["B"].ID, "R"); err == nil {
		t.Error("lowered an adult channel's rating")
	}
	for _, g := range LiveTVGenres {
		if err := CheckGenreRating(g.ID, g.Rating); err != nil {
			t.Errorf("default rating of %s: %v", g.ID, err)
		}
	}
}

func TestLiveTVRefreshFollowsAMovedChannelAndAddsNone(t *testing.T) {
	s := liveTVStore(t)
	a := ch("A", "http://x/a?tok=1", "news", "PG")
	a.TVGID = "a.uk"
	id := saveTV(t, s, "http://l/1", a, ch("B", "http://x/b", "news", "PG"), ch("Gone", "http://x/g", "news", "PG"))
	was := byName(t, s)
	fresh := []LiveTVChannel{
		{Name: "A renamed", TVGID: "a.uk", URL: "http://x/a?tok=2"},
		{Name: "B", URL: "http://x/b"}, {Name: "Removed earlier", URL: "http://x/r"},
	}
	if err := s.RefreshLiveTVSource(id, fresh); err != nil {
		t.Fatal(err)
	}
	now := byName(t, s)
	if len(now) != 3 || now["A"].URL != "http://x/a?tok=2" || now["A"].ID != was["A"].ID || now["B"].LastError != "" {
		t.Fatalf("after refresh: %+v", now)
	}
	if now["Gone"].LastError == "" {
		t.Error("a channel missing from the playlist was not flagged")
	}
	if err := s.DeleteLiveTVSource(id); err != nil || len(byName(t, s)) != 0 {
		t.Errorf("delete: %v, %d left", err, len(byName(t, s)))
	}
	if err := s.DeleteLiveTVSource(id); !errors.Is(err, ErrLiveTVNotFound) {
		t.Errorf("second delete: %v", err)
	}
}
