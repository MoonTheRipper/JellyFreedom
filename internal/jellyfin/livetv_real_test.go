package jellyfin

import (
	"context"
	"os"
	"testing"
	"time"
)

// Runs only against a THROWAWAY Jellyfin that has one administrator and one account limited
// to PG: it edits tuners, ratings and that account's policy. JF_LIVETV_URL and JF_LIVETV_KEY
// name the server, JF_LIVETV_PLAYLIST a playlist ending in /livetv/playlist.m3u with
// channels 101 "Test News" and 901 "Test Adult".
func TestSyncLiveTVAgainstARealJellyfin(t *testing.T) {
	base, key, playlist := os.Getenv("JF_LIVETV_URL"), os.Getenv("JF_LIVETV_KEY"), os.Getenv("JF_LIVETV_PLAYLIST")
	if base == "" || key == "" || playlist == "" {
		t.Skip("JF_LIVETV_URL, JF_LIVETV_KEY and JF_LIVETV_PLAYLIST are not set")
	}
	c := New(base, key)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	ex, err := c.LiveTVExposedUsers(ctx)
	if err != nil || len(ex) != 1 {
		t.Fatalf("exposed users: %+v %v", ex, err)
	}
	if err := c.BlockUnratedChannels(ctx, ex[0].ID); err != nil {
		t.Fatal(err)
	}
	if left, err := c.LiveTVExposedUsers(ctx); err != nil || len(left) != 0 {
		t.Fatalf("still exposed: %+v %v", left, err)
	}

	chans := []LiveTVChannel{{"101", "Test News", "PG", "News"}, {"901", "Test Adult", "XXX", "Adult"}}
	seen := func(user string) map[string]string {
		var l struct {
			Items []struct{ Name, OfficialRating string }
		}
		if err := c.getJSON(ctx, "/LiveTv/Channels?userId="+user, &l); err != nil {
			t.Fatal(err)
		}
		m := map[string]string{}
		for _, i := range l.Items {
			m[i.Name] = i.OfficialRating
		}
		return m
	}
	tuners := func() int {
		var conf struct{ TunerHosts []tunerHost }
		if err := c.getJSON(ctx, "/System/Configuration/livetv", &conf); err != nil {
			t.Fatal(err)
		}
		return len(conf.TunerHosts)
	}
	for _, u := range []string{playlist, playlist, playlist + "?t=rotated"} {
		if err := c.SyncLiveTV(ctx, u, chans); err != nil {
			t.Fatalf("sync %s: %v", u, err)
		}
		if n := tuners(); n != 1 {
			t.Fatalf("%d tuners after syncing %s", n, u)
		}
		if got := seen(ex[0].ID); len(got) != 1 || got["Test News"] != "PG" {
			t.Errorf("limited account sees %v", got)
		}
	}
	if err := c.SyncLiveTV(ctx, playlist, append(chans, LiveTVChannel{"102", "Ghost", "PG", "News"})); err == nil {
		t.Error("a channel Jellyfin never imported was not reported")
	}
	if err := c.SyncLiveTV(ctx, playlist, nil); err != nil || tuners() != 0 {
		t.Errorf("removing the tuner: %v, %d left", err, tuners())
	}
}
