package tmdb

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

// Candidate is a search result with what is needed to choose between several titles of the
// same name.
type Candidate struct {
	Result
	OriginalTitle string
	Date          string // release or first air date, YYYY-MM-DD, may be empty
	Votes         int
}

// get fetches a TMDB path into dst. Looking up a pasted list makes many calls in a row, so
// unlike the rest of this client it waits and retries when TMDB says it is too fast.
func (c *Client) get(ctx context.Context, path string, q url.Values, dst any) error {
	if q == nil {
		q = url.Values{}
	}
	q.Set("api_key", c.key())
	for attempt := 0; ; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base()+path+"?"+q.Encode(), nil)
		if err != nil {
			return err
		}
		resp, err := c.httpClient.Do(req)
		if err != nil {
			return err
		}
		if resp.StatusCode == http.StatusTooManyRequests && attempt < 3 {
			resp.Body.Close()
			wait := time.Second
			if s, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil && s >= 0 {
				wait = min(time.Duration(s)*time.Second, 10*time.Second)
			}
			select {
			case <-time.After(wait):
				continue
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("status %d", resp.StatusCode)
		}
		return json.NewDecoder(resp.Body).Decode(dst)
	}
}

// SearchTitles looks a name up. With kind "" it searches movies and shows together and
// year is ignored; with "movie" or "tv" a non-zero year limits the results to that year.
func (c *Client) SearchTitles(ctx context.Context, name, kind string, year int) ([]Candidate, error) {
	q := url.Values{"query": {name}, "include_adult": {"false"}}
	path := "/search/multi"
	if kind != "" {
		path = "/search/" + kind
		if year != 0 {
			key := "year"
			if kind == "tv" {
				key = "first_air_date_year"
			}
			q.Set(key, strconv.Itoa(year))
		}
	}
	var raw struct {
		Results []struct {
			ID            int    `json:"id"`
			MediaType     string `json:"media_type"`
			Title         string `json:"title"`
			Name          string `json:"name"`
			OriginalTitle string `json:"original_title"`
			OriginalName  string `json:"original_name"`
			ReleaseDate   string `json:"release_date"`
			FirstAirDate  string `json:"first_air_date"`
			Overview      string `json:"overview"`
			PosterPath    string `json:"poster_path"`
			VoteCount     int    `json:"vote_count"`
		} `json:"results"`
	}
	if err := c.get(ctx, path, q, &raw); err != nil {
		return nil, fmt.Errorf("tmdb title search: %w", err)
	}
	var out []Candidate
	for _, r := range raw.Results {
		mt := r.MediaType
		if kind != "" {
			mt = kind
		}
		cand := Candidate{Result: Result{TMDBID: r.ID, MediaType: mt, Overview: r.Overview}, Votes: r.VoteCount}
		switch mt {
		case "movie":
			cand.Title, cand.OriginalTitle, cand.Date = r.Title, r.OriginalTitle, r.ReleaseDate
		case "tv":
			cand.Title, cand.OriginalTitle, cand.Date = r.Name, r.OriginalName, r.FirstAirDate
		default:
			continue
		}
		if cand.Title == "" || r.ID == 0 {
			continue
		}
		cand.Year = year4(cand.Date)
		if r.PosterPath != "" {
			cand.PosterURL = "https://image.tmdb.org/t/p/w342" + r.PosterPath
		}
		out = append(out, cand)
	}
	return out, nil
}

func year4(date string) string { return year(date) }

// OtherNames returns the names a title goes by elsewhere: "Seven" for Se7en, and what it is
// called in other languages.
func (c *Client) OtherNames(ctx context.Context, id int, kind string) ([]string, error) {
	if kind != "movie" && kind != "tv" {
		return nil, fmt.Errorf("tmdb names: unknown media type %q", kind)
	}
	type named struct {
		Title string `json:"title"`
		Name  string `json:"name"`
	}
	var raw struct {
		AlternativeTitles struct {
			Titles  []named `json:"titles"`  // movies
			Results []named `json:"results"` // shows
		} `json:"alternative_titles"`
		Translations struct {
			Translations []struct {
				Data named `json:"data"`
			} `json:"translations"`
		} `json:"translations"`
	}
	q := url.Values{"append_to_response": {"alternative_titles,translations"}}
	if err := c.get(ctx, fmt.Sprintf("/%s/%d", kind, id), q, &raw); err != nil {
		return nil, fmt.Errorf("tmdb names: %w", err)
	}
	var out []string
	add := func(n named) {
		if n.Title != "" {
			out = append(out, n.Title)
		}
		if n.Name != "" {
			out = append(out, n.Name)
		}
	}
	for _, n := range raw.AlternativeTitles.Titles {
		add(n)
	}
	for _, n := range raw.AlternativeTitles.Results {
		add(n)
	}
	for _, t := range raw.Translations.Translations {
		add(t.Data)
	}
	return out, nil
}

// Show is what there is to request of a series.
type Show struct {
	Airing  bool         `json:"airing"`
	Seasons []ShowSeason `json:"seasons"` // without specials, only those that have started
	// Next is a season that is announced but has not started, 0 for none.
	Next int `json:"next,omitempty"`
}

// ShowSeason is one season and how many of its episodes have aired.
type ShowSeason struct {
	Number   int `json:"number"`
	Episodes int `json:"episodes"`
}

// Show fetches a series' seasons. The episode counts are for display: the running season's
// is worked out from the last episode that aired.
func (c *Client) Show(ctx context.Context, id int) (*Show, error) {
	var raw struct {
		Status  string `json:"status"`
		Seasons []struct {
			Number       int    `json:"season_number"`
			EpisodeCount int    `json:"episode_count"`
			AirDate      string `json:"air_date"`
		} `json:"seasons"`
		Last *struct {
			Season  int `json:"season_number"`
			Episode int `json:"episode_number"`
		} `json:"last_episode_to_air"`
	}
	if err := c.get(ctx, fmt.Sprintf("/tv/%d", id), nil, &raw); err != nil {
		return nil, fmt.Errorf("tmdb show: %w", err)
	}
	today := time.Now().Format("2006-01-02")
	s := &Show{Airing: (&Details{Status: raw.Status}).IsAiring()}
	for _, r := range raw.Seasons {
		if r.Number == 0 || r.EpisodeCount == 0 {
			continue
		}
		started := r.AirDate != "" && r.AirDate <= today || r.AirDate == "" && !s.Airing
		n := r.EpisodeCount
		if raw.Last != nil {
			switch {
			case r.Number < raw.Last.Season:
				started = true
			case r.Number == raw.Last.Season:
				started = true
				// Some shows number episodes across seasons; the count is right then.
				if raw.Last.Episode > 0 && raw.Last.Episode < n {
					n = raw.Last.Episode
				}
			}
		}
		if !started {
			if s.Next == 0 {
				s.Next = r.Number
			}
			continue
		}
		s.Seasons = append(s.Seasons, ShowSeason{Number: r.Number, Episodes: n})
	}
	return s, nil
}
