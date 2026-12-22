package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"jellyfreedom/internal/api"
	"jellyfreedom/internal/jellyfin"
	"jellyfreedom/internal/livetv"
	"jellyfreedom/internal/store"
)

// ── Live TV: the dashboard API and the Jellyfin sync ──────────────────────────

const (
	liveTVPreviewTTL = 2 * time.Hour
	liveTVPreviewMax = 8
	liveTVCheckMax   = 12
	liveTVCheckers   = 4
	// liveTVAdultOKSetting is "true" once no rating-limited account can see an unrated
	// channel. Anything else, including never having been set, holds adult channels back.
	liveTVAdultOKSetting = "livetv.adult_ok"
	liveTVRefreshEvery   = 24 * time.Hour
	// liveTVTunerSetting fingerprints the tuner address Jellyfin was last given.
	liveTVTunerSetting = "livetv.tuner"
)

// liveTVPreview is a playlist that has been read but not saved. The browser refers to its
// channels by position and never learns their addresses.
type liveTVPreview struct {
	url     string
	name    string
	file    []byte // an uploaded playlist, gzipped; nil for one that came from a URL
	entries []livetv.Entry
	at      time.Time

	// silent counts the failures to reach each host. See hostIsDead.
	silentMu sync.Mutex
	silent   map[string]int
}

// liveTVGiveUp is how many channels on one server have to fail to connect before the rest are
// assumed to as well.
const liveTVGiveUp = 3

// hostIsDead reports whether to skip a channel because its server never answers. Old lists
// hold hundreds of channels on one address that is gone, and each would wait out a timeout.
func (p *liveTVPreview) hostIsDead(host string) bool {
	p.silentMu.Lock()
	defer p.silentMu.Unlock()
	return p.silent[host] >= liveTVGiveUp
}

func (p *liveTVPreview) noteProbe(host string, err error) {
	p.silentMu.Lock()
	defer p.silentMu.Unlock()
	if p.silent == nil {
		p.silent = map[string]int{}
	}
	if errors.Is(err, errUnreachable) {
		p.silent[host]++
	} else {
		p.silent[host] = -1 << 20 // it answered once, so it is there
	}
}

// liveTVSync is how the last push to Jellyfin went.
type liveTVSync struct {
	Running bool                   `json:"running"`
	At      *time.Time             `json:"at"`
	Error   string                 `json:"error"`
	Exposed []jellyfin.ExposedUser `json:"exposed"`
	Held    int                    `json:"held"`
}

func (l *liveTV) readPlaylist(ctx context.Context, playlistURL string) (*livetv.Playlist, error) {
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	resp, err := l.fetch(ctx, upstream{URL: playlistURL}, "")
	if err != nil {
		// Never err itself: it carries the address, which often has a password in it.
		return nil, errors.New("could not reach that address (is the VPN up?)")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("that address answered HTTP %d", resp.StatusCode)
	}
	return livetv.Parse(resp.Body, resp.Request.URL.String())
}

// readUpload reads a playlist file that came from the browser. It contacts nobody.
func readUpload(data []byte, fileName string) (*livetv.Playlist, *liveTVPreview, error) {
	p, err := livetv.Parse(bytes.NewReader(data), "")
	if err != nil {
		return nil, nil, err
	}
	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	if _, err := zw.Write(data); err != nil {
		return nil, nil, err
	}
	if err := zw.Close(); err != nil {
		return nil, nil, err
	}
	name := strings.TrimSpace(clampExtracted(strings.TrimSuffix(fileName, path.Ext(fileName))))
	if name == "" {
		name = "Uploaded playlist"
	}
	return p, &liveTVPreview{url: store.LiveTVUploadURL(data), name: name, file: gz.Bytes()}, nil
}

// reopenUpload reads back a playlist file that was saved earlier.
func (l *liveTV) reopenUpload(sourceURL string) (*livetv.Playlist, *liveTVPreview, error) {
	gz, err := l.db.LiveTVFile(sourceURL)
	if err != nil {
		return nil, nil, err
	}
	zr, err := gzip.NewReader(bytes.NewReader(gz))
	if err != nil {
		return nil, nil, err
	}
	p, err := livetv.Parse(zr, "")
	if err != nil {
		return nil, nil, err
	}
	return p, &liveTVPreview{url: sourceURL, name: "Uploaded playlist", file: gz}, nil
}

func (l *liveTV) remember(p *liveTVPreview) (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	id := hex.EncodeToString(b)
	l.previewMu.Lock()
	defer l.previewMu.Unlock()
	oldest := ""
	for k, v := range l.previews {
		if time.Since(v.at) > liveTVPreviewTTL {
			delete(l.previews, k)
		} else if oldest == "" || v.at.Before(l.previews[oldest].at) {
			oldest = k
		}
	}
	if len(l.previews) >= liveTVPreviewMax {
		delete(l.previews, oldest)
	}
	l.previews[id] = p
	return id, nil
}

func (l *liveTV) preview(id string) *liveTVPreview {
	l.previewMu.Lock()
	defer l.previewMu.Unlock()
	if p := l.previews[id]; p != nil && time.Since(p.at) <= liveTVPreviewTTL {
		return p
	}
	return nil
}

// published is what Jellyfin may see now: every kept channel, minus adult ones while they
// are held back.
func (l *liveTV) published() ([]*store.LiveTVChannel, error) {
	chans, err := l.db.ListLiveTVChannels()
	if err != nil {
		return nil, err
	}
	ok, err := l.db.GetSetting(liveTVAdultOKSetting)
	if err != nil {
		return nil, err
	}
	if ok == "true" {
		return chans, nil
	}
	out := make([]*store.LiveTVChannel, 0, len(chans))
	for _, c := range chans {
		if c.Rating != "XXX" {
			out = append(out, c)
		}
	}
	return out, nil
}

// requestSync pushes the current channels to Jellyfin in the background.
func (l *liveTV) requestSync() {
	l.syncMu.Lock()
	defer l.syncMu.Unlock()
	if l.sync.Running {
		l.again = true
		return
	}
	l.sync.Running = true
	go func() {
		for {
			st := l.syncOnce()
			l.syncMu.Lock()
			if l.again {
				l.again = false
				l.syncMu.Unlock()
				continue
			}
			l.sync = st
			l.syncMu.Unlock()
			return
		}
	}()
}

func (l *liveTV) syncOnce() liveTVSync {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	now := time.Now()
	st := liveTVSync{At: &now, Exposed: []jellyfin.ExposedUser{}}
	fail := func(err error) liveTVSync {
		slog.Warn("livetv: Jellyfin sync failed", "err", err)
		st.Error = err.Error()
		return st
	}
	// Decided before Jellyfin reads the playlist: a channel is unrated from the moment it is
	// imported until it is rated, and that gap is when a limited account would see it.
	exposed, err := l.jf.LiveTVExposedUsers(ctx)
	if err != nil {
		return fail(err)
	}
	st.Exposed = exposed
	if err := l.db.SetSetting(liveTVAdultOKSetting, strconv.FormatBool(len(exposed) == 0)); err != nil {
		return fail(err)
	}
	all, err := l.db.ListLiveTVChannels()
	if err != nil {
		return fail(err)
	}
	pub, err := l.published()
	if err != nil {
		return fail(err)
	}
	st.Held = len(all) - len(pub)
	chans := make([]jellyfin.LiveTVChannel, 0, len(pub))
	for _, c := range pub {
		g, _ := store.GenreByID(c.Genre)
		chans = append(chans, jellyfin.LiveTVChannel{
			Number: strconv.Itoa(c.Number), Name: quoteSafe.Replace(c.Name), Rating: c.Rating, Genre: g.Label,
		})
	}
	if err := l.jf.SyncLiveTV(ctx, l.tunerURL(), chans); err != nil {
		return fail(err)
	}
	if err := l.db.SetSetting(liveTVTunerSetting, l.tunerFingerprint()); err != nil {
		return fail(err)
	}
	return st
}

// tunerFingerprint changes when the address in Jellyfin stops being valid: a new public_url,
// or a rotated signing key. A hash, because the address is itself a credential.
func (l *liveTV) tunerFingerprint() string {
	sum := sha256.Sum256([]byte(l.tunerURL()))
	return hex.EncodeToString(sum[:])
}

// run re-reads each playlist once a day, so a channel whose address moved keeps working.
func (l *liveTV) run() {
	if chans, err := l.db.ListLiveTVChannels(); err == nil && len(chans) > 0 {
		if was, err := l.db.GetSetting(liveTVTunerSetting); err == nil && was != l.tunerFingerprint() {
			l.requestSync()
		}
	}
	for range time.Tick(time.Hour) {
		l.refreshAll(liveTVRefreshEvery)
	}
}

// refreshAll re-reads every playlist last read longer ago than age.
func (l *liveTV) refreshAll(age time.Duration) {
	srcs, err := l.db.ListLiveTVSources()
	if err != nil {
		slog.Warn("livetv: could not list playlists", "err", err)
		return
	}
	for _, s := range srcs {
		if store.IsLiveTVUpload(s.URL) {
			continue // nowhere to read a newer one from
		}
		if s.FetchedAt != nil && time.Since(*s.FetchedAt) < age {
			continue
		}
		p, err := l.readPlaylist(context.Background(), s.URL)
		if err != nil {
			_ = l.db.MarkLiveTVSource(s.ID, err.Error())
			continue
		}
		fresh := make([]store.LiveTVChannel, 0, len(p.Entries))
		for _, e := range p.Entries {
			fresh = append(fresh, channelFrom(e))
		}
		if err := l.db.RefreshLiveTVSource(s.ID, fresh); err != nil {
			slog.Warn("livetv: could not refresh a playlist", "id", s.ID, "err", err)
		}
	}
	// No Jellyfin sync: our own channel addresses did not change.
}

func channelFrom(e livetv.Entry) store.LiveTVChannel {
	return store.LiveTVChannel{Name: e.Name, TVGID: e.TVGID, Logo: e.Logo, URL: e.URL, UserAgent: e.UserAgent, Referrer: e.Referrer}
}

func logoOrEmpty(raw string) string {
	if raw == "" {
		return ""
	}
	return logoPath(raw)
}

func registerLiveTVAPI(mux *http.ServeMux, l *liveTV) {
	admin := func(pattern string, h http.HandlerFunc) { mux.Handle(pattern, api.RequireAdmin(h)) }

	admin("GET /api/livetv", func(w http.ResponseWriter, r *http.Request) {
		srcs, err := l.db.ListLiveTVSources()
		if err != nil {
			httpFail(w, r, http.StatusInternalServerError, "could not read the playlists", err)
			return
		}
		chans, err := l.db.ListLiveTVChannels()
		if err != nil {
			httpFail(w, r, http.StatusInternalServerError, "could not read the channels", err)
			return
		}
		type row struct {
			*store.LiveTVChannel
			Logo string `json:"logo"`
			Play string `json:"play"`
		}
		rows := make([]row, 0, len(chans))
		for _, c := range chans {
			rows = append(rows, row{c, logoOrEmpty(c.Logo),
				sealedPath(upstream{URL: c.URL, UserAgent: c.UserAgent, Referrer: c.Referrer}, true)})
		}
		l.syncMu.Lock()
		st := l.sync
		l.syncMu.Unlock()
		if st.Exposed == nil {
			st.Exposed = []jellyfin.ExposedUser{}
		}
		jsonOK(w, map[string]any{
			"genres": store.LiveTVGenres, "ratings": store.LiveTVRatings, "max_channels": l.cfg.LiveTVMaxChannels(),
			"sources": srcs, "channels": rows, "sync": st,
		})
	})

	// open answers with a playlist's channels, and holds it so they can be checked and saved.
	open := func(w http.ResponseWriter, r *http.Request, p *livetv.Playlist, pre *liveTVPreview) {
		if len(p.Entries) == 0 {
			jsonErr(w, "that playlist has no channels JellyFreedom can play", http.StatusUnprocessableEntity)
			return
		}
		pre.entries, pre.at = p.Entries, time.Now()
		id, err := l.remember(pre)
		if err != nil {
			httpFail(w, r, http.StatusInternalServerError, "could not hold the playlist", err)
			return
		}
		out := map[string]any{"preview_id": id, "name": pre.name, "skipped": p.Skipped, "truncated": p.Truncated, "saved": false}
		// An already saved playlist opens with what was kept from it.
		kept := map[string]*store.LiveTVChannel{}
		srcs, err := l.db.ListLiveTVSources()
		if err != nil {
			httpFail(w, r, http.StatusInternalServerError, "could not read the playlists", err)
			return
		}
		for _, s := range srcs {
			if s.URL != pre.url {
				continue
			}
			out["saved"], out["name"], out["genre"], out["rating"] = true, s.Name, s.Genre, s.Rating
			chans, err := l.db.ListLiveTVChannels()
			if err != nil {
				httpFail(w, r, http.StatusInternalServerError, "could not read the channels", err)
				return
			}
			for _, c := range chans {
				if c.SourceID == s.ID {
					kept[c.URL] = c
				}
			}
		}
		type row struct {
			I      int    `json:"i"`
			Name   string `json:"name"`
			Group  string `json:"group"`
			Logo   string `json:"logo"`
			Play   string `json:"play"`
			Kept   bool   `json:"kept"`
			Genre  string `json:"genre,omitempty"`
			Rating string `json:"rating,omitempty"`
		}
		rows := make([]row, 0, len(p.Entries))
		for i, e := range p.Entries {
			v := row{I: i, Name: e.Name, Group: e.Group, Logo: logoOrEmpty(e.Logo),
				Play: sealedPath(upstream{URL: e.URL, UserAgent: e.UserAgent, Referrer: e.Referrer}, true)}
			if c := kept[e.URL]; c != nil {
				v.Kept, v.Name, v.Genre, v.Rating = true, c.Name, c.Genre, c.Rating
			}
			rows = append(rows, v)
		}
		out["channels"] = rows
		jsonOK(w, out)
	}

	admin("POST /api/livetv/preview", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			URL string `json:"url"`
		}
		if err := decodeSmallJSON(w, r, &req); err != nil {
			jsonErr(w, "malformed or oversized request body", http.StatusBadRequest)
			return
		}
		// A saved upload is reopened from here, not fetched.
		if store.IsLiveTVUpload(req.URL) {
			p, pre, err := l.reopenUpload(req.URL)
			if err != nil {
				jsonErr(w, "that file is no longer here; upload it again", http.StatusNotFound)
				return
			}
			open(w, r, p, pre)
			return
		}
		u, err := livetv.ValidateURL(req.URL)
		if err != nil {
			jsonErr(w, err.Error(), http.StatusBadRequest)
			return
		}
		p, err := l.readPlaylist(r.Context(), u)
		if err != nil {
			jsonErr(w, err.Error(), http.StatusBadGateway)
			return
		}
		open(w, r, p, &liveTVPreview{url: u, name: requestHost(u)})
	})

	// The body is the file itself. The name is only used to suggest one for the playlist.
	admin("POST /api/livetv/upload", func(w http.ResponseWriter, r *http.Request) {
		data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, livetv.MaxPlaylistBytes))
		if err != nil {
			var tooBig *http.MaxBytesError
			if errors.As(err, &tooBig) {
				jsonErr(w, fmt.Sprintf("that file is larger than %d MB", livetv.MaxPlaylistBytes>>20), http.StatusRequestEntityTooLarge)
				return
			}
			jsonErr(w, "the upload was interrupted", http.StatusBadRequest)
			return
		}
		p, pre, err := readUpload(data, r.URL.Query().Get("name"))
		if err != nil {
			jsonErr(w, err.Error(), http.StatusUnprocessableEntity)
			return
		}
		open(w, r, p, pre)
	})

	admin("POST /api/livetv/check", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			PreviewID string `json:"preview_id"`
			I         []int  `json:"i"`
		}
		if err := decodeSmallJSON(w, r, &req); err != nil || len(req.I) == 0 || len(req.I) > liveTVCheckMax {
			jsonErr(w, fmt.Sprintf("ask about 1 to %d channels at a time", liveTVCheckMax), http.StatusBadRequest)
			return
		}
		p := l.preview(req.PreviewID)
		if p == nil {
			jsonErr(w, "that playlist is no longer open; read it again", http.StatusGone)
			return
		}
		type result struct {
			I     int    `json:"i"`
			OK    bool   `json:"ok"`
			Error string `json:"error,omitempty"`
		}
		res := make([]result, len(req.I))
		slots := make(chan struct{}, liveTVCheckers)
		var wg sync.WaitGroup
		for n, i := range req.I {
			res[n] = result{I: i, Error: "no such channel"}
			if i < 0 || i >= len(p.entries) {
				continue
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				slots <- struct{}{}
				defer func() { <-slots }()
				e := p.entries[i]
				host := requestHost(e.URL)
				if p.hostIsDead(host) {
					res[n].Error = errUnreachable.Error()
					return
				}
				err := l.probe(r.Context(), upstream{URL: e.URL, UserAgent: e.UserAgent, Referrer: e.Referrer})
				if r.Context().Err() != nil {
					return // the page went away; that says nothing about the channel
				}
				p.noteProbe(host, err)
				if err != nil {
					res[n].Error = err.Error()
					return
				}
				res[n].OK, res[n].Error = true, ""
			}()
		}
		wg.Wait()
		jsonOK(w, res)
	})

	admin("POST /api/livetv/sources", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			PreviewID string `json:"preview_id"`
			Name      string `json:"name"`
			Genre     string `json:"genre"`
			Rating    string `json:"rating"`
			Keep      []struct {
				I      int    `json:"i"`
				Genre  string `json:"genre"`
				Rating string `json:"rating"`
			} `json:"keep"`
		}
		// Larger than decodeSmallJSON allows: this lists every channel kept.
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 256<<10)).Decode(&req); err != nil {
			jsonErr(w, "malformed or oversized request body", http.StatusBadRequest)
			return
		}
		p := l.preview(req.PreviewID)
		if p == nil {
			jsonErr(w, "that playlist is no longer open; read it again", http.StatusGone)
			return
		}
		if len(req.Keep) == 0 {
			jsonErr(w, "keep at least one channel, or remove the playlist instead", http.StatusBadRequest)
			return
		}
		keep := make([]store.LiveTVChannel, 0, len(req.Keep))
		seen := map[int]bool{}
		for _, k := range req.Keep {
			if k.I < 0 || k.I >= len(p.entries) || seen[k.I] {
				jsonErr(w, "that list of channels does not match the playlist", http.StatusBadRequest)
				return
			}
			seen[k.I] = true
			c := channelFrom(p.entries[k.I])
			if c.Genre = k.Genre; c.Genre == "" {
				c.Genre = req.Genre
			}
			if c.Rating = k.Rating; c.Rating == "" {
				c.Rating = req.Rating
			}
			if err := store.CheckGenreRating(c.Genre, c.Rating); err != nil {
				jsonErr(w, err.Error(), http.StatusBadRequest)
				return
			}
			keep = append(keep, c)
		}
		if err := store.CheckGenreRating(req.Genre, req.Rating); err != nil {
			jsonErr(w, err.Error(), http.StatusBadRequest)
			return
		}
		name := strings.TrimSpace(clampExtracted(req.Name))
		if name == "" {
			name = p.name
		}
		by := ""
		if u := api.UserFromContext(r); u != nil {
			by = u.Username
		}
		id, err := l.db.SaveLiveTVSource(store.LiveTVSource{URL: p.url, Name: name, Genre: req.Genre, Rating: req.Rating, AddedBy: by, File: p.file},
			keep, l.cfg.LiveTVMaxChannels())
		if errors.Is(err, store.ErrLiveTVFull) {
			jsonErr(w, err.Error(), http.StatusConflict)
			return
		}
		if err != nil {
			httpFail(w, r, http.StatusInternalServerError, "could not save the channels", err)
			return
		}
		l.requestSync()
		jsonOK(w, map[string]any{"id": id, "channels": len(keep)})
	})

	// done answers an edit of something already saved, and pushes it to Jellyfin.
	done := func(w http.ResponseWriter, r *http.Request, err error) {
		switch {
		case errors.Is(err, store.ErrLiveTVNotFound):
			jsonErr(w, err.Error(), http.StatusNotFound)
		case err != nil:
			httpFail(w, r, http.StatusInternalServerError, "could not save the change", err)
		default:
			l.requestSync()
			jsonOK(w, map[string]any{"ok": true})
		}
	}
	admin("DELETE /api/livetv/sources/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
		if err != nil {
			jsonErr(w, "bad playlist id", http.StatusBadRequest)
			return
		}
		done(w, r, l.db.DeleteLiveTVSource(id))
	})
	admin("DELETE /api/livetv/channels/{id}", func(w http.ResponseWriter, r *http.Request) {
		done(w, r, l.db.DeleteLiveTVChannel(r.PathValue("id")))
	})
	admin("POST /api/livetv/channels/{id}/rating", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Rating string `json:"rating"`
		}
		if err := decodeSmallJSON(w, r, &req); err != nil {
			jsonErr(w, "malformed or oversized request body", http.StatusBadRequest)
			return
		}
		c, err := l.db.GetLiveTVChannel(r.PathValue("id"))
		if err == nil && c == nil {
			err = store.ErrLiveTVNotFound
		}
		if err == nil {
			if verr := store.CheckGenreRating(c.Genre, req.Rating); verr != nil {
				jsonErr(w, verr.Error(), http.StatusBadRequest)
				return
			}
			err = l.db.SetLiveTVChannelRating(c.ID, req.Rating)
		}
		done(w, r, err)
	})
	admin("POST /api/livetv/sync", func(w http.ResponseWriter, r *http.Request) { done(w, r, nil) })

	// Blocks unrated channels on every account the last sync found exposed.
	admin("POST /api/livetv/protect", func(w http.ResponseWriter, r *http.Request) {
		users, err := l.jf.LiveTVExposedUsers(r.Context())
		if err != nil {
			jsonErr(w, err.Error(), http.StatusBadGateway)
			return
		}
		for _, u := range users {
			if err := l.jf.BlockUnratedChannels(r.Context(), u.ID); err != nil {
				jsonErr(w, "could not change "+u.Name+": "+err.Error(), http.StatusBadGateway)
				return
			}
		}
		done(w, r, nil)
	})
}
