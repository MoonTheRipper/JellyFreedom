package tmdb

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"testing"
	"time"
)

func TestSearchTitles(t *testing.T) {
	var got *http.Request
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		got = r
		_ = json.NewEncoder(w).Encode(map[string]any{"results": []map[string]any{
			{"id": 1, "media_type": "movie", "title": "Heat", "original_title": "Heat", "release_date": "1995-12-15", "vote_count": 7000, "poster_path": "/h.jpg"},
			{"id": 2, "media_type": "tv", "name": "Dark", "original_name": "Dark", "first_air_date": "2017-12-01", "vote_count": 6000},
			{"id": 3, "media_type": "person", "name": "Al Pacino"},
		}})
	})
	res, err := c.SearchTitles(context.Background(), "heat & co", "", 1995)
	if err != nil {
		t.Fatal(err)
	}
	q := got.URL.Query()
	if got.URL.Path != "/search/multi" || q.Get("query") != "heat & co" || q.Get("api_key") != "testkey" || q.Get("include_adult") != "false" {
		t.Errorf("request = %s", got.URL)
	}
	if len(res) != 2 || res[0].Votes != 7000 || res[0].Year != "1995" || res[0].PosterURL == "" ||
		res[1].MediaType != "tv" || res[1].Title != "Dark" || res[1].Date != "2017-12-01" {
		t.Errorf("results = %+v", res)
	}

	// A search in one kind has no media_type in its rows, and the year goes by another name.
	for kind, key := range map[string]string{"movie": "year", "tv": "first_air_date_year"} {
		if _, err := c.SearchTitles(context.Background(), "x", kind, 1995); err != nil {
			t.Fatal(err)
		}
		if got.URL.Path != "/search/"+kind || got.URL.Query().Get(key) != "1995" {
			t.Errorf("%s: request = %s", kind, got.URL)
		}
	}
}

func TestTitleLookupsWaitWhenTMDBSaysSlowDown(t *testing.T) {
	calls := 0
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if calls++; calls < 3 {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		_, _ = w.Write([]byte(`{"results":[]}`))
	})
	if _, err := c.SearchTitles(context.Background(), "x", "", 0); err != nil || calls != 3 {
		t.Errorf("err = %v after %d calls, want success on the third", err, calls)
	}
	// And not forever, nor past the caller giving up.
	c = newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "10")
		w.WriteHeader(http.StatusTooManyRequests)
	})
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := c.SearchTitles(ctx, "x", "", 0); err == nil || time.Since(start) > 2*time.Second {
		t.Errorf("err = %v after %s, want an error at once", err, time.Since(start))
	}
}

func TestOtherNames(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("append_to_response") != "alternative_titles,translations" {
			t.Errorf("request = %s", r.URL)
		}
		switch r.URL.Path {
		case "/movie/807":
			_, _ = w.Write([]byte(`{"alternative_titles":{"titles":[{"title":"Seven"}]},"translations":{"translations":[{"data":{"title":"Sieben"}},{"data":{"title":""}}]}}`))
		case "/tv/5":
			_, _ = w.Write([]byte(`{"alternative_titles":{"results":[{"title":"Kimi wa Petto"}]},"translations":{"translations":[{"data":{"name":"Mon chéri"}}]}}`))
		}
	})
	if got, err := c.OtherNames(context.Background(), 807, "movie"); err != nil || !slices.Equal(got, []string{"Seven", "Sieben"}) {
		t.Errorf("movie: %v %v", got, err)
	}
	if got, err := c.OtherNames(context.Background(), 5, "tv"); err != nil || !slices.Equal(got, []string{"Kimi wa Petto", "Mon chéri"}) {
		t.Errorf("tv: %v %v", got, err)
	}
}

func TestShowCountsOnlyWhatHasAired(t *testing.T) {
	future := time.Now().AddDate(0, 2, 0).Format("2006-01-02")
	body := `{"status":"Returning Series","last_episode_to_air":{"season_number":2,"episode_number":4},"seasons":[
		{"season_number":0,"episode_count":9,"air_date":"2020-01-01"},
		{"season_number":1,"episode_count":10,"air_date":"2020-01-01"},
		{"season_number":2,"episode_count":10,"air_date":"2021-01-01"},
		{"season_number":3,"episode_count":1,"air_date":"` + future + `"}]}`
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(body)) })
	s, err := c.Show(context.Background(), 1)
	if err != nil {
		t.Fatal(err)
	}
	if !s.Airing || s.Next != 3 || !slices.Equal(s.Seasons, []ShowSeason{{1, 10}, {2, 4}}) {
		t.Errorf("running show = %+v", s)
	}
	// An old show TMDB has no dates for is still all there.
	body = `{"status":"Ended","seasons":[{"season_number":1,"episode_count":12,"air_date":""}]}`
	if s, err = c.Show(context.Background(), 1); err != nil || s.Airing || !slices.Equal(s.Seasons, []ShowSeason{{1, 12}}) {
		t.Errorf("undated show = %+v %v", s, err)
	}
}
