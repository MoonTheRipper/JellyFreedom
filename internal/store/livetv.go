package store

import (
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"time"
)

// ── Live TV ───────────────────────────────────────────────────────────────────
//
// Only the channels the operator KEPT are stored. A public playlist can hold a thousand of
// them; the rest are not remembered as "removed", they are simply not here, so a refresh
// cannot bring one back. To pick a different set, the dashboard reads the playlist again.

// Genre is a channel category with the block of channel numbers it owns. Jellyfin shows one
// flat list sorted by number, so the number is the only grouping a viewer sees.
type Genre struct {
	ID     string `json:"id"`
	Label  string `json:"label"`
	Base   int    `json:"base"`
	Rating string `json:"default_rating"`
}

// LiveTVGenres is the fixed list, in channel-number order.
var LiveTVGenres = []Genre{
	{"news", "News", 100, "PG"},
	{"kids", "Kids", 200, "G"},
	{"documentary", "Documentaries", 300, "PG"},
	{"music", "Music", 400, "PG-13"},
	{"comedy", "Comedy", 500, "PG-13"},
	{"movies", "Movies & series", 600, "R"},
	{"sports", "Sports", 700, "PG"},
	{"general", "General", 800, "PG-13"},
	{"adult", "Adult", 900, "XXX"},
}

// LiveTVRatings are names Jellyfin's own rating table knows, mildest first. A name it does
// not know would count as unrated, and an unrated channel is visible to limited users.
var LiveTVRatings = []string{"G", "PG", "PG-13", "R", "XXX"}

// genreBlock is how many channel numbers each genre owns.
const genreBlock = 100

var (
	ErrLiveTVNotFound = errors.New("no such playlist or channel")
	ErrLiveTVFull     = errors.New("that would be more channels than the limit")
)

// liveTVUpload starts the URL of a playlist that was uploaded rather than fetched.
const liveTVUpload = "upload:"

// LiveTVUploadURL names an uploaded playlist by its contents. The file name would not do:
// half of them are called playlist.m3u, and saving one would replace another.
func LiveTVUploadURL(content []byte) string {
	sum := sha256.Sum256(content)
	return liveTVUpload + base64.RawURLEncoding.EncodeToString(sum[:16])
}

// IsLiveTVUpload reports whether a source URL names an uploaded file.
func IsLiveTVUpload(sourceURL string) bool { return strings.HasPrefix(sourceURL, liveTVUpload) }

// LiveTVSource is one playlist.
type LiveTVSource struct {
	ID int64 `json:"id"`
	// URL is where the playlist is read from, or an "upload:" name.
	URL       string     `json:"url"`
	Name      string     `json:"name"`
	Genre     string     `json:"genre"`
	Rating    string     `json:"rating"`
	AddedBy   string     `json:"added_by"`
	AddedAt   time.Time  `json:"added_at"`
	FetchedAt *time.Time `json:"fetched_at"`
	LastError string     `json:"last_error"`
	// File is an uploaded playlist's gzipped contents. It is only set when saving one.
	File []byte `json:"-"`
}

// LiveTVChannel is one kept channel.
type LiveTVChannel struct {
	ID        string     `json:"id"`
	SourceID  int64      `json:"source_id"`
	Number    int        `json:"number"`
	Name      string     `json:"name"`
	TVGID     string     `json:"tvg_id"`
	Logo      string     `json:"-"`
	URL       string     `json:"-"`
	UserAgent string     `json:"-"`
	Referrer  string     `json:"-"`
	Genre     string     `json:"genre"`
	Rating    string     `json:"rating"`
	LastOK    *time.Time `json:"last_ok"`
	LastError string     `json:"last_error"`
}

// GenreByID finds a genre.
func GenreByID(id string) (Genre, bool) {
	for _, g := range LiveTVGenres {
		if g.ID == id {
			return g, true
		}
	}
	return Genre{}, false
}

// CheckGenreRating validates the pair. Adult is only ever XXX: a lower rating on it would
// put it in front of the accounts the rating exists to keep it from.
func CheckGenreRating(genre, rating string) error {
	if _, ok := GenreByID(genre); !ok {
		return fmt.Errorf("unknown genre %q", genre)
	}
	for _, r := range LiveTVRatings {
		if r == rating {
			if genre == "adult" && rating != "XXX" {
				return errors.New("adult channels are always rated XXX")
			}
			return nil
		}
	}
	return fmt.Errorf("unknown rating %q", rating)
}

// liveTVChannelID is stable for as long as the row lives, even when a refresh gives the
// channel a new address: Jellyfin keys its channel, favourites included, on our URL.
func liveTVChannelID(sourceURL, channelURL string) string {
	sum := sha256.Sum256([]byte(sourceURL + "\n" + channelURL))
	return base64.RawURLEncoding.EncodeToString(sum[:16])
}

const liveTVChannelCols = `id, source_id, number, name, tvg_id, logo, url, user_agent, referrer,
	genre, rating, last_ok_at, last_error`

func scanLiveTVChannel(sc interface{ Scan(...any) error }) (*LiveTVChannel, error) {
	var c LiveTVChannel
	var ok sql.NullTime
	if err := sc.Scan(&c.ID, &c.SourceID, &c.Number, &c.Name, &c.TVGID, &c.Logo, &c.URL,
		&c.UserAgent, &c.Referrer, &c.Genre, &c.Rating, &ok, &c.LastError); err != nil {
		return nil, err
	}
	if ok.Valid {
		c.LastOK = &ok.Time
	}
	return &c, nil
}

// SaveLiveTVSource stores a playlist and exactly the channels in keep, replacing what was
// kept from it before. A channel that was already kept retains its id and number. max bounds
// the total across every playlist; nothing is written when it would be exceeded.
func (s *Store) SaveLiveTVSource(src LiveTVSource, keep []LiveTVChannel, max int) (int64, error) {
	if err := CheckGenreRating(src.Genre, src.Rating); err != nil {
		return 0, err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()

	if _, err := tx.Exec(`INSERT INTO livetv_sources (url, name, genre, rating, added_by, fetched_at)
		VALUES (?, ?, ?, ?, ?, CURRENT_TIMESTAMP)
		ON CONFLICT(url) DO UPDATE SET name = excluded.name, genre = excluded.genre,
			rating = excluded.rating, fetched_at = CURRENT_TIMESTAMP, last_error = ''`,
		src.URL, src.Name, src.Genre, src.Rating, src.AddedBy); err != nil {
		return 0, err
	}
	if len(src.File) > 0 {
		if _, err := tx.Exec(`INSERT OR REPLACE INTO livetv_files (source_url, data) VALUES (?, ?)`, src.URL, src.File); err != nil {
			return 0, err
		}
	}
	var id int64
	if err := tx.QueryRow(`SELECT id FROM livetv_sources WHERE url = ?`, src.URL).Scan(&id); err != nil {
		return 0, err
	}

	old := map[string]*LiveTVChannel{}
	used := map[int]bool{}
	rows, err := tx.Query(`SELECT ` + liveTVChannelCols + ` FROM livetv_channels`)
	if err != nil {
		return 0, err
	}
	others := 0
	for rows.Next() {
		c, err := scanLiveTVChannel(rows)
		if err != nil {
			rows.Close()
			return 0, err
		}
		if c.SourceID == id {
			old[c.URL] = c
		} else {
			used[c.Number] = true
			others++
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	if others+len(keep) > max {
		return 0, fmt.Errorf("%w: %d kept here and %d elsewhere, the limit is %d", ErrLiveTVFull, len(keep), others, max)
	}

	if _, err := tx.Exec(`DELETE FROM livetv_channels WHERE source_id = ?`, id); err != nil {
		return 0, err
	}
	// Channels that keep their number claim it before any new one is handed out.
	for i := range keep {
		c := &keep[i]
		if err := CheckGenreRating(c.Genre, c.Rating); err != nil {
			return 0, fmt.Errorf("%s: %w", c.Name, err)
		}
		c.Number = 0
		if o := old[c.URL]; o != nil {
			c.ID, c.LastOK, c.LastError = o.ID, o.LastOK, o.LastError
			if o.Genre == c.Genre {
				c.Number = o.Number
				used[o.Number] = true
			}
		} else {
			c.ID = liveTVChannelID(src.URL, c.URL)
		}
	}
	for i := range keep {
		c := &keep[i]
		if c.Number == 0 {
			if c.Number = freeNumber(c.Genre, used); c.Number == 0 {
				return 0, fmt.Errorf("%w: no channel numbers left for %s", ErrLiveTVFull, c.Genre)
			}
			used[c.Number] = true
		}
		if _, err := tx.Exec(`INSERT INTO livetv_channels (`+liveTVChannelCols+`)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			c.ID, id, c.Number, c.Name, c.TVGID, c.Logo, c.URL, c.UserAgent, c.Referrer,
			c.Genre, c.Rating, c.LastOK, c.LastError); err != nil {
			return 0, err
		}
	}
	return id, tx.Commit()
}

func freeNumber(genre string, used map[int]bool) int {
	g, ok := GenreByID(genre)
	if !ok {
		return 0
	}
	for n := g.Base + 1; n < g.Base+genreBlock; n++ {
		if !used[n] {
			return n
		}
	}
	return 0
}

// ListLiveTVSources returns every playlist, oldest first.
func (s *Store) ListLiveTVSources() ([]*LiveTVSource, error) {
	rows, err := s.db.Query(`SELECT id, url, name, genre, rating, added_by, added_at, fetched_at, last_error
		FROM livetv_sources ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*LiveTVSource{}
	for rows.Next() {
		var v LiveTVSource
		var f sql.NullTime
		if err := rows.Scan(&v.ID, &v.URL, &v.Name, &v.Genre, &v.Rating, &v.AddedBy, &v.AddedAt, &f, &v.LastError); err != nil {
			return nil, err
		}
		if f.Valid {
			v.FetchedAt = &f.Time
		}
		out = append(out, &v)
	}
	return out, rows.Err()
}

// LiveTVFile returns an uploaded playlist as it was saved, still gzipped.
func (s *Store) LiveTVFile(sourceURL string) ([]byte, error) {
	var data []byte
	err := s.db.QueryRow(`SELECT data FROM livetv_files WHERE source_url = ?`, sourceURL).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrLiveTVNotFound
	}
	return data, err
}

// ListLiveTVChannels returns every kept channel in channel-number order.
func (s *Store) ListLiveTVChannels() ([]*LiveTVChannel, error) {
	rows, err := s.db.Query(`SELECT ` + liveTVChannelCols + ` FROM livetv_channels ORDER BY number`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*LiveTVChannel{}
	for rows.Next() {
		c, err := scanLiveTVChannel(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// GetLiveTVChannel returns (nil, nil) for an unknown id, like the other getters here.
func (s *Store) GetLiveTVChannel(id string) (*LiveTVChannel, error) {
	c, err := scanLiveTVChannel(s.db.QueryRow(`SELECT `+liveTVChannelCols+` FROM livetv_channels WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return c, err
}

// DeleteLiveTVSource removes a playlist and its channels.
func (s *Store) DeleteLiveTVSource(id int64) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DELETE FROM livetv_channels WHERE source_id = ?`, id); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM livetv_files WHERE source_url = (SELECT url FROM livetv_sources WHERE id = ?)`, id); err != nil {
		return err
	}
	res, err := tx.Exec(`DELETE FROM livetv_sources WHERE id = ?`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrLiveTVNotFound
	}
	return tx.Commit()
}

// DeleteLiveTVChannel removes one kept channel.
func (s *Store) DeleteLiveTVChannel(id string) error {
	return affectOne(s.db.Exec(`DELETE FROM livetv_channels WHERE id = ?`, id))
}

// SetLiveTVChannelRating changes one channel's rating.
func (s *Store) SetLiveTVChannelRating(id, rating string) error {
	c, err := s.GetLiveTVChannel(id)
	if err != nil {
		return err
	}
	if c == nil {
		return ErrLiveTVNotFound
	}
	if err := CheckGenreRating(c.Genre, rating); err != nil {
		return err
	}
	return affectOne(s.db.Exec(`UPDATE livetv_channels SET rating = ? WHERE id = ?`, rating, id))
}

// MarkLiveTVChannel records whether a channel answered. An empty problem means it did.
func (s *Store) MarkLiveTVChannel(id, problem string) error {
	if problem == "" {
		return affectOne(s.db.Exec(`UPDATE livetv_channels SET last_ok_at = CURRENT_TIMESTAMP, last_error = '' WHERE id = ?`, id))
	}
	return affectOne(s.db.Exec(`UPDATE livetv_channels SET last_error = ? WHERE id = ?`, problem, id))
}

// RefreshLiveTVSource applies a re-read playlist to the channels kept from it. Providers
// change a channel's address without changing the channel, so one whose address is gone is
// looked up again by guide id, then by name. Channels are never added here.
func (s *Store) RefreshLiveTVSource(id int64, fresh []LiveTVChannel) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	rows, err := tx.Query(`SELECT `+liveTVChannelCols+` FROM livetv_channels WHERE source_id = ?`, id)
	if err != nil {
		return err
	}
	var kept []*LiveTVChannel
	taken := map[string]bool{}
	for rows.Next() {
		c, err := scanLiveTVChannel(rows)
		if err != nil {
			rows.Close()
			return err
		}
		kept = append(kept, c)
		taken[c.URL] = true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	byURL := map[string]bool{}
	for _, f := range fresh {
		byURL[f.URL] = true
	}
	for _, c := range kept {
		if byURL[c.URL] {
			continue
		}
		var hit *LiveTVChannel
		for _, match := range []func(LiveTVChannel) bool{
			func(f LiveTVChannel) bool { return c.TVGID != "" && f.TVGID == c.TVGID },
			func(f LiveTVChannel) bool { return strings.EqualFold(f.Name, c.Name) },
		} {
			for i := range fresh {
				if hit == nil && !taken[fresh[i].URL] && match(fresh[i]) {
					hit = &fresh[i]
				}
			}
		}
		if hit == nil {
			if _, err := tx.Exec(`UPDATE livetv_channels SET last_error = 'no longer in the playlist' WHERE id = ?`, c.ID); err != nil {
				return err
			}
			continue
		}
		taken[hit.URL] = true
		if _, err := tx.Exec(`UPDATE livetv_channels SET url = ?, logo = ?, user_agent = ?, referrer = ?, last_error = '' WHERE id = ?`,
			hit.URL, hit.Logo, hit.UserAgent, hit.Referrer, c.ID); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`UPDATE livetv_sources SET fetched_at = CURRENT_TIMESTAMP, last_error = '' WHERE id = ?`, id); err != nil {
		return err
	}
	return tx.Commit()
}

// MarkLiveTVSource records why a playlist could not be read. Its channels are left alone.
func (s *Store) MarkLiveTVSource(id int64, problem string) error {
	return affectOne(s.db.Exec(`UPDATE livetv_sources SET last_error = ? WHERE id = ?`, problem, id))
}

func affectOne(res sql.Result, err error) error {
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrLiveTVNotFound
	}
	return nil
}
