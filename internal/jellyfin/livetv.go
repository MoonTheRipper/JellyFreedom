package jellyfin

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// ── Live TV ───────────────────────────────────────────────────────────────────
//
// Jellyfin gets ONE tuner, pointing at JellyFreedom's own playlist. Its M3U reader ignores
// group-title and has no notion of a rating, so ratings are written onto the channel items
// afterwards. They survive a guide refresh (checked against 12.4): the refresh only
// overwrites tags a tuner supplies, and the M3U tuner supplies none.

const (
	liveTVTunerName = "JellyFreedom"
	liveTVTunerPath = "/livetv/playlist.m3u"
	// unratedChannel is Jellyfin's UnratedItem for a channel.
	unratedChannel = "LiveTvChannel"
)

// LiveTVChannel is what Jellyfin has to be told about one channel.
type LiveTVChannel struct {
	Number string
	Name   string
	Rating string
	Genre  string
}

// ExposedUser is an account with a rating limit that can still see an unrated channel.
type ExposedUser struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type tunerHost struct {
	ID   string `json:"Id"`
	URL  string `json:"Url"`
	Type string `json:"Type"`
}

// SyncLiveTV points Jellyfin's tuner at tunerURL, refreshes the guide and sets every
// channel's rating. With no channels it removes the tuner instead. Tuners that are not ours
// are never touched.
func (c *Client) SyncLiveTV(ctx context.Context, tunerURL string, chans []LiveTVChannel) error {
	if !c.Configured() {
		return ErrNotConfigured
	}
	var conf struct{ TunerHosts []tunerHost }
	if err := c.getJSON(ctx, "/System/Configuration/livetv", &conf); err != nil {
		return err
	}
	var ours []tunerHost
	for _, h := range conf.TunerHosts {
		if u, err := url.Parse(h.URL); err == nil && strings.HasSuffix(u.Path, liveTVTunerPath) {
			ours = append(ours, h)
		}
	}
	// More than one means an old address was left behind; keep the first.
	for i, h := range ours {
		if i == 0 && len(chans) > 0 {
			continue
		}
		if err := c.deleteTuner(ctx, h.ID); err != nil {
			return err
		}
	}
	if len(chans) == 0 {
		return nil
	}
	if len(ours) == 0 || ours[0].URL != tunerURL {
		body := map[string]any{
			"Type": "m3u", "Url": tunerURL, "FriendlyName": liveTVTunerName,
			// Off: Jellyfin would hold one connection per channel open and share it, which
			// does nothing for HLS. Everything else stays at Jellyfin's default.
			"AllowStreamSharing": false, "TunerCount": 0,
		}
		if len(ours) > 0 {
			body["Id"] = ours[0].ID
		}
		if err := c.postJSON(ctx, "/LiveTv/TunerHosts", body); err != nil {
			return err
		}
	}
	if err := c.refreshGuide(ctx); err != nil {
		return err
	}
	return c.rateChannels(ctx, chans)
}

func (c *Client) deleteTuner(ctx context.Context, id string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, c.base()+"/LiveTv/TunerHosts?id="+url.QueryEscape(id), nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", c.auth())
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("jellyfin remove tuner: %w", err)
	}
	resp.Body.Close()
	if resp.StatusCode >= 400 {
		return fmt.Errorf("jellyfin remove tuner: status %d", resp.StatusCode)
	}
	return nil
}

// refreshGuide runs Jellyfin's guide task and waits for it, because the channels do not
// exist, and so cannot be rated, until it has finished.
func (c *Client) refreshGuide(ctx context.Context) error {
	type task struct {
		ID, Key, State      string
		LastExecutionResult struct{ StartTimeUtc, Status, ErrorMessage string }
	}
	find := func() (task, error) {
		var tasks []task
		if err := c.getJSON(ctx, "/ScheduledTasks", &tasks); err != nil {
			return task{}, err
		}
		for _, t := range tasks {
			if t.Key == "RefreshGuide" {
				return t, nil
			}
		}
		return task{}, errors.New("Jellyfin has no guide refresh task")
	}
	wait := func() error {
		select {
		case <-ctx.Done():
			return errors.New("Jellyfin did not finish refreshing its channels in time")
		case <-time.After(time.Second):
			return nil
		}
	}
	// One already running started before our change, so its result says nothing about it.
	t, err := find()
	for ; err == nil && t.State != "Idle"; t, err = find() {
		if werr := wait(); werr != nil {
			return werr
		}
	}
	if err != nil {
		return err
	}
	before := t.LastExecutionResult.StartTimeUtc
	if err := c.apiPost("/ScheduledTasks/Running/"+url.PathEscape(t.ID), nil); err != nil {
		return err
	}
	for {
		if err := wait(); err != nil {
			return err
		}
		if t, err = find(); err != nil {
			return err
		}
		if t.State == "Idle" && t.LastExecutionResult.StartTimeUtc != before {
			if s := t.LastExecutionResult.Status; s != "Completed" {
				return fmt.Errorf("Jellyfin's channel refresh ended as %q", s)
			}
			return nil
		}
	}
}

func (c *Client) rateChannels(ctx context.Context, chans []LiveTVChannel) error {
	var admin string
	users, err := c.liveTVUsers(ctx)
	if err != nil {
		return err
	}
	for _, u := range users {
		if p, _ := u["Policy"].(map[string]any); p["IsAdministrator"] == true {
			admin, _ = u["Id"].(string)
			break
		}
	}
	if admin == "" {
		return errors.New("Jellyfin has no administrator account")
	}
	var list struct {
		Items []struct{ ID, Name, ChannelNumber, OfficialRating string }
	}
	if err := c.getJSON(ctx, "/LiveTv/Channels?enableUserData=false&addCurrentProgram=false", &list); err != nil {
		return err
	}
	ids := map[string]string{}
	for _, it := range list.Items {
		ids[it.ChannelNumber+"\x00"+it.Name] = it.ID
	}
	var missing []string
	for _, ch := range chans {
		id := ids[ch.Number+"\x00"+ch.Name]
		if id == "" {
			missing = append(missing, ch.Name)
			continue
		}
		// Decoded generically so every field we do not set goes back as it came.
		path := "/Items/" + url.PathEscape(id)
		var item map[string]any
		if err := c.getJSON(ctx, path+"?userId="+url.QueryEscape(admin), &item); err != nil {
			return err
		}
		tags, _ := item["Tags"].([]any)
		if item["OfficialRating"] == ch.Rating && len(tags) == 1 && tags[0] == ch.Genre {
			continue
		}
		item["OfficialRating"] = ch.Rating
		item["Tags"] = []string{ch.Genre}
		if err := c.postJSON(ctx, path, item); err != nil {
			return fmt.Errorf("set the rating of %s: %w", ch.Name, err)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("Jellyfin did not pick up %d of %d channels, so they have no rating there: %s",
			len(missing), len(chans), strings.Join(missing, ", "))
	}
	return nil
}

func (c *Client) liveTVUsers(ctx context.Context) ([]map[string]any, error) {
	var users []map[string]any
	err := c.getJSON(ctx, "/Users", &users)
	return users, err
}

// LiveTVExposedUsers lists accounts that have a rating limit and Live TV, but still see
// channels with no rating. A channel is unrated from the moment Jellyfin imports it until
// SyncLiveTV rates it, so an adult channel would appear to these accounts in between.
func (c *Client) LiveTVExposedUsers(ctx context.Context) ([]ExposedUser, error) {
	if !c.Configured() {
		return nil, ErrNotConfigured
	}
	users, err := c.liveTVUsers(ctx)
	if err != nil {
		return nil, err
	}
	out := []ExposedUser{}
	for _, u := range users {
		p, _ := u["Policy"].(map[string]any)
		if p["MaxParentalRating"] == nil || p["EnableLiveTvAccess"] != true || blocksUnrated(p) {
			continue
		}
		id, _ := u["Id"].(string)
		name, _ := u["Name"].(string)
		out = append(out, ExposedUser{ID: id, Name: name})
	}
	return out, nil
}

func blocksUnrated(policy map[string]any) bool {
	l, _ := policy["BlockUnratedItems"].([]any)
	for _, v := range l {
		if v == unratedChannel {
			return true
		}
	}
	return false
}

// BlockUnratedChannels makes one account stop seeing unrated channels, leaving the rest of
// its policy as it is.
func (c *Client) BlockUnratedChannels(ctx context.Context, userID string) error {
	if !c.Configured() {
		return ErrNotConfigured
	}
	path := "/Users/" + url.PathEscape(userID)
	var u struct{ Policy map[string]any }
	if err := c.getJSON(ctx, path, &u); err != nil {
		return err
	}
	if u.Policy == nil {
		return errors.New("Jellyfin returned no policy for that account")
	}
	if blocksUnrated(u.Policy) {
		return nil
	}
	l, _ := u.Policy["BlockUnratedItems"].([]any)
	u.Policy["BlockUnratedItems"] = append(l, unratedChannel)
	return c.postJSON(ctx, path+"/Policy", u.Policy)
}
