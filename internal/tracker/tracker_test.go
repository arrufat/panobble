package tracker

import (
	"context"
	"log/slog"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/arrufat/panobble/internal/clean"
	"github.com/arrufat/panobble/internal/config"
	"github.com/arrufat/panobble/internal/mpris"
	"github.com/arrufat/panobble/internal/scrobble"
)

type fakeSubmitter struct {
	mu         sync.Mutex
	nowPlaying []scrobble.Track
	qualified  []scrobble.Track
	scrobbles  []scrobble.Track
}

func (f *fakeSubmitter) NowPlaying(t scrobble.Track) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nowPlaying = append(f.nowPlaying, t)
}

func (f *fakeSubmitter) Qualified(t scrobble.Track) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.qualified = append(f.qualified, t)
}

func (f *fakeSubmitter) qualifiedCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.qualified)
}

func (f *fakeSubmitter) qualifiedTitle(title string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.ContainsFunc(f.qualified, func(t scrobble.Track) bool { return t.Title == title })
}

func (f *fakeSubmitter) Scrobble(t scrobble.Track) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.scrobbles = append(f.scrobbles, t)
}

func (f *fakeSubmitter) counts() (int, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.nowPlaying), len(f.scrobbles)
}

func (f *fakeSubmitter) lastScrobble() scrobble.Track {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.scrobbles) == 0 {
		return scrobble.Track{}
	}
	return f.scrobbles[len(f.scrobbles)-1]
}

type harness struct {
	tr     *Tracker
	sub    *fakeSubmitter
	lst    *fakeListener
	events chan mpris.Event
	cancel context.CancelFunc
}

func newHarness(t *testing.T, mutate func(*config.Config)) *harness {
	t.Helper()
	cfg := config.Default()
	cfg.Players.Allowed = []string{"testplayer"}
	if mutate != nil {
		mutate(&cfg)
	}

	pipeline, err := clean.NewPipeline(cfg.Cleanup, cfg.Rules)
	if err != nil {
		t.Fatal(err)
	}

	sub := &fakeSubmitter{}
	lst := &fakeListener{}
	tr := New(cfg, pipeline, sub, slog.New(slog.DiscardHandler))
	tr.SetListener(lst)
	// millisecond-scale timings
	tr.metaWait = 5 * time.Millisecond
	tr.unknownDelay = 60 * time.Millisecond
	tr.minDelayFloor = 30 * time.Millisecond

	events := make(chan mpris.Event, 16)
	ctx, cancel := context.WithCancel(context.Background())
	go tr.Run(ctx, events)
	t.Cleanup(cancel)

	return &harness{tr: tr, sub: sub, lst: lst, events: events, cancel: cancel}
}

const testBus = "org.mpris.MediaPlayer2.testplayer"

func (h *harness) sendMetadata(md mpris.Metadata) {
	h.events <- mpris.Event{BusName: testBus, AppID: testBus, Metadata: &md, Position: -1, CanGoNext: true}
}

func (h *harness) sendStatus(s mpris.PlaybackStatus, pos time.Duration) {
	h.events <- mpris.Event{BusName: testBus, AppID: testBus, Status: &s, Position: pos, CanGoNext: true}
}

func waitFor(t *testing.T, timeout time.Duration, cond func() bool) bool {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return true
		}
		time.Sleep(2 * time.Millisecond)
	}
	return cond()
}

// duration 0 in these tests → unknownDelay (60ms) is the scrobble point.
var testTrack = mpris.Metadata{Artist: "Artist", Title: "Song", Album: "Album"}

func TestHappyPathScrobble(t *testing.T) {
	h := newHarness(t, nil)
	h.sendMetadata(testTrack)
	h.sendStatus(mpris.StatusPlaying, 0)

	if !waitFor(t, time.Second, func() bool { np, _ := h.sub.counts(); return np == 1 }) {
		t.Fatal("now-playing not sent")
	}
	// Threshold crossed: qualified, but not yet committed.
	if !waitFor(t, time.Second, func() bool { return h.sub.qualifiedCount() == 1 }) {
		t.Fatal("track never qualified")
	}
	time.Sleep(30 * time.Millisecond)
	if _, s := h.sub.counts(); s != 0 {
		t.Fatal("scrobble committed before track end")
	}

	// Track ends (stop): commit.
	h.sendStatus(mpris.StatusStopped, -1)
	if !waitFor(t, time.Second, func() bool { _, s := h.sub.counts(); return s == 1 }) {
		t.Fatal("scrobble not committed on stop")
	}
	got := h.sub.lastScrobble()
	if got.Artist != "Artist" || got.Title != "Song" {
		t.Errorf("unexpected scrobble: %+v", got)
	}
}

func TestCommitOnTrackChange(t *testing.T) {
	h := newHarness(t, nil)
	h.sendMetadata(testTrack)
	h.sendStatus(mpris.StatusPlaying, 0)
	waitFor(t, time.Second, func() bool { return h.sub.qualifiedCount() == 1 })

	// Next track begins: previous commits, new one plays on.
	h.sendMetadata(mpris.Metadata{Artist: "Other", Title: "Next", Album: "Album"})
	if !waitFor(t, time.Second, func() bool { _, s := h.sub.counts(); return s == 1 }) {
		t.Fatal("previous track not committed on change")
	}
	if got := h.sub.lastScrobble(); got.Title != "Song" {
		t.Errorf("committed wrong track: %q", got.Title)
	}
}

func TestCommitOnPlayerExit(t *testing.T) {
	h := newHarness(t, nil)
	h.sendMetadata(testTrack)
	h.sendStatus(mpris.StatusPlaying, 0)
	waitFor(t, time.Second, func() bool { return h.sub.qualifiedCount() == 1 })

	h.events <- mpris.Event{BusName: testBus, AppID: testBus, Removed: true, Position: -1}
	if !waitFor(t, time.Second, func() bool { _, s := h.sub.counts(); return s == 1 }) {
		t.Fatal("scrobble not committed on player exit")
	}
}

func TestCommitOnShutdown(t *testing.T) {
	h := newHarness(t, nil)
	h.sendMetadata(testTrack)
	h.sendStatus(mpris.StatusPlaying, 0)
	waitFor(t, time.Second, func() bool { return h.sub.qualifiedCount() == 1 })

	close(h.events) // daemon shutdown: Run drains
	if !waitFor(t, time.Second, func() bool { _, s := h.sub.counts(); return s == 1 }) {
		t.Fatal("scrobble not committed on shutdown")
	}
}

func TestPauseHoldsCommit(t *testing.T) {
	h := newHarness(t, nil)
	h.sendMetadata(testTrack)
	h.sendStatus(mpris.StatusPlaying, 0)
	waitFor(t, time.Second, func() bool { return h.sub.qualifiedCount() == 1 })

	// A pause holds the scrobble (the user may resume)...
	h.sendStatus(mpris.StatusPaused, 30*time.Second)
	time.Sleep(50 * time.Millisecond)
	if _, s := h.sub.counts(); s != 0 {
		t.Fatal("pause must not commit")
	}
	// ...a stop commits it.
	h.sendStatus(mpris.StatusStopped, -1)
	if !waitFor(t, time.Second, func() bool { _, s := h.sub.counts(); return s == 1 }) {
		t.Fatal("scrobble not committed on stop after pause")
	}
}

func TestSkipBeforeThreshold(t *testing.T) {
	h := newHarness(t, nil)
	h.sendMetadata(testTrack)
	h.sendStatus(mpris.StatusPlaying, 0)

	// Wait for now-playing (meta debounce done), then switch tracks before
	// the 60ms qualification point.
	waitFor(t, time.Second, func() bool { np, _ := h.sub.counts(); return np == 1 })
	h.sendMetadata(mpris.Metadata{Artist: "Other", Title: "Next", Album: "Album"})

	// Second track qualifies; stop commits it. The first must never appear.
	waitFor(t, time.Second, func() bool { return h.sub.qualifiedCount() == 1 })
	h.sendStatus(mpris.StatusStopped, -1)
	if !waitFor(t, time.Second, func() bool { _, s := h.sub.counts(); return s == 1 }) {
		t.Fatal("second track never scrobbled")
	}
	if got := h.sub.lastScrobble(); got.Title != "Next" {
		t.Errorf("first track should have been skipped, scrobbled %q", got.Title)
	}
}

func TestPauseCancelsAndResumeAccounts(t *testing.T) {
	h := newHarness(t, nil)
	h.sendMetadata(testTrack)
	h.sendStatus(mpris.StatusPlaying, 0)
	waitFor(t, time.Second, func() bool { np, _ := h.sub.counts(); return np == 1 })

	h.sendStatus(mpris.StatusPaused, 20*time.Millisecond)
	time.Sleep(100 * time.Millisecond)
	if h.sub.qualifiedCount() != 0 {
		t.Fatal("paused track should not qualify")
	}

	// Resume mid-track (position beyond startPosLimit): still qualifies,
	// and a stop commits it.
	h.sendStatus(mpris.StatusPlaying, 20*time.Millisecond)
	if !waitFor(t, time.Second, func() bool { return h.sub.qualifiedCount() == 1 }) {
		t.Fatal("resumed track never qualified")
	}
	h.sendStatus(mpris.StatusStopped, -1)
	if !waitFor(t, time.Second, func() bool { _, s := h.sub.counts(); return s == 1 }) {
		t.Fatal("resumed track never scrobbled")
	}
}

// Multiple pause/resume cycles must accumulate only actually-played time:
// pause gaps don't count, and earlier segments aren't double-counted (the
// bug would make the track qualify far too early). The committed scrobble
// keeps the original play-start timestamp, not the resume time.
func TestMultiPauseAccounting(t *testing.T) {
	h := newHarness(t, nil)
	h.tr.unknownDelay = 300 * time.Millisecond // threshold for this test

	t0 := time.Now()
	h.sendMetadata(testTrack)
	h.sendStatus(mpris.StatusPlaying, 0)

	time.Sleep(40 * time.Millisecond)
	h.sendStatus(mpris.StatusPaused, 60*time.Second) // played ~40ms
	time.Sleep(200 * time.Millisecond)               // long pause gap
	h.sendStatus(mpris.StatusPlaying, 60*time.Second)

	time.Sleep(40 * time.Millisecond)
	h.sendStatus(mpris.StatusPaused, 60*time.Second) // played ~80ms total
	time.Sleep(50 * time.Millisecond)
	resumedAt := time.Now()
	h.sendStatus(mpris.StatusPlaying, 60*time.Second)

	// ~80ms of 300ms played: needs ~220ms more. With the double-counting
	// bug, timePlayed would already exceed the threshold and qualification
	// would fire at the 30ms floor.
	time.Sleep(120 * time.Millisecond)
	if h.sub.qualifiedCount() != 0 {
		t.Fatal("qualified too early: pause gaps counted as played time")
	}
	if !waitFor(t, time.Second, func() bool { return h.sub.qualifiedCount() == 1 }) {
		t.Fatal("track never qualified after resumes")
	}

	h.sendStatus(mpris.StatusStopped, -1)
	if !waitFor(t, time.Second, func() bool { _, s := h.sub.counts(); return s == 1 }) {
		t.Fatal("never committed")
	}
	got := h.sub.lastScrobble()
	if got.Timestamp.Sub(t0) > 150*time.Millisecond {
		t.Errorf("timestamp should be the original play start (t0+%v), not near a resume (t0+%v)",
			got.Timestamp.Sub(t0), resumedAt.Sub(t0))
	}
}

// Time played on one track must not shorten the next one's threshold. A
// gapless change sends no playback-state event, so only metadataChanged
// can reset the clock; the bug made the next track qualify at the floor.
func TestTrackChangeResetsTimePlayed(t *testing.T) {
	h := newHarness(t, nil)
	h.tr.unknownDelay = 300 * time.Millisecond // threshold for this test

	h.sendMetadata(testTrack)
	h.sendStatus(mpris.StatusPlaying, 0)

	// Pause and resume after ~250ms of the 300ms: that time is banked.
	time.Sleep(250 * time.Millisecond)
	h.sendStatus(mpris.StatusPaused, 60*time.Second)
	time.Sleep(20 * time.Millisecond)
	h.sendStatus(mpris.StatusPlaying, 60*time.Second)

	// The next track starts while playback continues.
	h.sendMetadata(mpris.Metadata{Artist: "Other", Title: "Next", Album: "Album"})

	time.Sleep(200 * time.Millisecond)
	if h.sub.qualifiedTitle("Next") {
		t.Fatal("qualified too early: previous track's played time counted")
	}
	if !waitFor(t, time.Second, func() bool { return h.sub.qualifiedTitle("Next") }) {
		t.Fatal("next track never qualified")
	}
}

func TestDisallowedPlayerIgnored(t *testing.T) {
	h := newHarness(t, nil)
	md := testTrack
	status := mpris.StatusPlaying
	h.events <- mpris.Event{BusName: "org.mpris.MediaPlayer2.other", AppID: "org.mpris.MediaPlayer2.other",
		Metadata: &md, Position: -1}
	h.events <- mpris.Event{BusName: "org.mpris.MediaPlayer2.other", AppID: "org.mpris.MediaPlayer2.other",
		Status: &status, Position: 0}

	time.Sleep(120 * time.Millisecond)
	np, s := h.sub.counts()
	if np != 0 || s != 0 {
		t.Errorf("disallowed player submitted: np=%d s=%d", np, s)
	}
}

func TestRequireAlbumDropsAlbumless(t *testing.T) {
	h := newHarness(t, nil) // require_album is on by default
	h.sendMetadata(mpris.Metadata{Artist: "Artist", Title: "Some Video"})
	h.sendStatus(mpris.StatusPlaying, 0)

	time.Sleep(120 * time.Millisecond)
	np, s := h.sub.counts()
	if np != 0 || s != 0 {
		t.Errorf("albumless track submitted: np=%d s=%d", np, s)
	}

	// With an album it goes through.
	h.sendMetadata(testTrack)
	h.sendStatus(mpris.StatusPlaying, 0)
	if !waitFor(t, time.Second, func() bool { return h.sub.qualifiedCount() == 1 }) {
		t.Fatal("track with album never qualified")
	}
	h.sendStatus(mpris.StatusStopped, -1)
	if !waitFor(t, time.Second, func() bool { _, s := h.sub.counts(); return s == 1 }) {
		t.Fatal("track with album never scrobbled")
	}
}

// Chromium publishes metadata incrementally: title/artist first, album in a
// later update. The albumless intermediate is ignored (require_album), but
// the completed track must still scrobble — without any playback-status
// event in between.
func TestLateArrivingAlbumStillScrobbles(t *testing.T) {
	h := newHarness(t, nil)
	h.sendStatus(mpris.StatusPlaying, 0)
	h.sendMetadata(mpris.Metadata{Artist: "Dire Straits", Title: "Down To The Waterline"})

	time.Sleep(50 * time.Millisecond)
	if np, s := h.sub.counts(); np != 0 || s != 0 {
		t.Fatalf("albumless intermediate submitted: np=%d s=%d", np, s)
	}

	// Album arrives in a later metadata update; no new status event.
	// (No duration, so the test-scale unknownDelay applies.)
	h.sendMetadata(mpris.Metadata{Artist: "Dire Straits", Title: "Down To The Waterline",
		Album: "Dire Straits"})

	if !waitFor(t, time.Second, func() bool { return h.sub.qualifiedCount() == 1 }) {
		t.Fatal("completed track never qualified")
	}
	h.sendStatus(mpris.StatusStopped, -1)
	if !waitFor(t, time.Second, func() bool { _, s := h.sub.counts(); return s == 1 }) {
		t.Fatal("completed track never scrobbled")
	}
	if got := h.sub.lastScrobble(); got.Album != "Dire Straits" {
		t.Errorf("scrobbled without album: %+v", got)
	}
}

func TestBlockedHostnameDropped(t *testing.T) {
	h := newHarness(t, func(c *config.Config) {
		c.Players.BlockedHostnames = []string{"youtube.com"}
	})
	h.sendMetadata(mpris.Metadata{Artist: "A", Title: "T", Album: "L", URLHost: "youtube.com"})
	h.sendStatus(mpris.StatusPlaying, 0)

	time.Sleep(120 * time.Millisecond)
	if np, s := h.sub.counts(); np != 0 || s != 0 {
		t.Errorf("blocked host submitted: np=%d s=%d", np, s)
	}
}

func TestNowPlayingSuppressedOnQuickResume(t *testing.T) {
	h := newHarness(t, nil)
	md := testTrack
	md.Duration = 3 * time.Minute // known duration: window = min(135s, 4min)
	h.sendMetadata(md)
	h.sendStatus(mpris.StatusPlaying, 0)
	waitFor(t, time.Second, func() bool { np, _ := h.sub.counts(); return np == 1 })

	// Pause then resume immediately: NP must not be re-sent.
	h.sendStatus(mpris.StatusPaused, 30*time.Second)
	h.sendStatus(mpris.StatusPlaying, 30*time.Second)
	time.Sleep(50 * time.Millisecond)
	if np, _ := h.sub.counts(); np != 1 {
		t.Errorf("now-playing re-sent on quick resume: %d", np)
	}
}

func TestSpotifyAdIgnored(t *testing.T) {
	h := newHarness(t, func(c *config.Config) {
		c.Players.Allowed = []string{"spotify"}
		// off, so this test exercises the ad heuristic, not the album check
		c.Players.RequireAlbum = false
	})
	bus := "org.mpris.MediaPlayer2.spotify"
	md := mpris.Metadata{Title: "Advertisement", Artist: "Brand", AlbumArtist: "Brand"}
	h.events <- mpris.Event{BusName: bus, AppID: bus, Metadata: &md, Position: -1, CanGoNext: false}
	status := mpris.StatusPlaying
	h.events <- mpris.Event{BusName: bus, AppID: bus, Status: &status, Position: 0, CanGoNext: false}

	time.Sleep(120 * time.Millisecond)
	if np, s := h.sub.counts(); np != 0 || s != 0 {
		t.Errorf("ad submitted: np=%d s=%d", np, s)
	}
}

func TestScrobbleDelayFormula(t *testing.T) {
	const min30 = 30 * time.Second
	cases := []struct {
		duration, timePlayed time.Duration
		want                 time.Duration
	}{
		// 50% of 4min = 2min < 240s cap
		{4 * time.Minute, 0, 2 * time.Minute},
		// 50% of 10min = 5min, capped to 240s
		{10 * time.Minute, 0, 240 * time.Second},
		// 30s track: 50% = 15s, floored at 30s - 600ms
		{30 * time.Second, 0, min30 - 600*time.Millisecond},
		// unknown duration
		{0, 0, 30 * time.Second},
		// played time subtracted
		{4 * time.Minute, time.Minute, time.Minute},
		// floor at 2s
		{4 * time.Minute, 3 * time.Minute, 2 * time.Second},
	}
	for _, c := range cases {
		got := scrobbleDelay(c.duration, c.timePlayed, 50, 240*time.Second, min30,
			30*time.Second, 2*time.Second)
		if got != c.want {
			t.Errorf("scrobbleDelay(dur=%v, played=%v) = %v, want %v",
				c.duration, c.timePlayed, got, c.want)
		}
	}
}

type fakeListener struct {
	mu     sync.Mutex
	events []string // "playing:Title", "qualified:Title", "ended:Title"
}

func (f *fakeListener) record(kind string, t scrobble.Track) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.events = append(f.events, kind+":"+t.Title)
}

func (f *fakeListener) Playing(t scrobble.Track)   { f.record("playing", t) }
func (f *fakeListener) Qualified(t scrobble.Track) { f.record("qualified", t) }
func (f *fakeListener) Ended(t scrobble.Track)     { f.record("ended", t) }

func (f *fakeListener) snapshot() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.events...)
}

func (f *fakeListener) count() int { return len(f.snapshot()) }

func assertEvents(t *testing.T, lst *fakeListener, want ...string) {
	t.Helper()
	if !waitFor(t, time.Second, func() bool { return lst.count() >= len(want) }) {
		t.Fatalf("listener events = %v, want %v", lst.snapshot(), want)
	}
	time.Sleep(20 * time.Millisecond) // catch stragglers
	if got := lst.snapshot(); !slices.Equal(got, want) {
		t.Fatalf("listener events = %v, want %v", got, want)
	}
}

func TestListenerOrdering(t *testing.T) {
	h := newHarness(t, nil)
	h.sendMetadata(testTrack)
	h.sendStatus(mpris.StatusPlaying, 0)
	waitFor(t, time.Second, func() bool { return h.sub.qualifiedCount() == 1 })
	h.sendStatus(mpris.StatusStopped, -1)
	assertEvents(t, h.lst, "playing:Song", "qualified:Song", "ended:Song")
	if _, s := h.sub.counts(); s != 1 {
		t.Fatal("scrobble not committed")
	}
}

func TestListenerTrackChangeBeforeThreshold(t *testing.T) {
	h := newHarness(t, nil)
	h.sendMetadata(testTrack)
	h.sendStatus(mpris.StatusPlaying, 0)
	waitFor(t, time.Second, func() bool { return h.lst.count() == 1 })

	h.sendMetadata(mpris.Metadata{Artist: "Other", Title: "Next", Album: "Album"})
	waitFor(t, time.Second, func() bool { return h.sub.qualifiedCount() == 1 })
	h.sendStatus(mpris.StatusStopped, -1)
	assertEvents(t, h.lst, "playing:Song", "ended:Song", "playing:Next", "qualified:Next", "ended:Next")
	if _, s := h.sub.counts(); s != 1 {
		t.Fatal("skipped track must not scrobble")
	}
}

func TestListenerNoDuplicateOnResume(t *testing.T) {
	h := newHarness(t, nil)
	h.sendMetadata(testTrack)
	h.sendStatus(mpris.StatusPlaying, 0)
	waitFor(t, time.Second, func() bool { return h.lst.count() == 1 })

	h.sendStatus(mpris.StatusPaused, 10*time.Second)
	time.Sleep(10 * time.Millisecond)
	h.sendStatus(mpris.StatusPlaying, 10*time.Second)
	waitFor(t, time.Second, func() bool { return h.sub.qualifiedCount() == 1 })
	h.sendStatus(mpris.StatusStopped, -1)
	assertEvents(t, h.lst, "playing:Song", "qualified:Song", "ended:Song")
}

func TestListenerIgnoredTracksSilent(t *testing.T) {
	h := newHarness(t, func(c *config.Config) {
		c.Players.BlockedHostnames = []string{"blocked.example"}
	})
	h.sendMetadata(mpris.Metadata{Artist: "Artist", Title: "NoAlbum"})
	h.sendStatus(mpris.StatusPlaying, 0)
	h.sendMetadata(mpris.Metadata{Artist: "Artist", Title: "Blocked", Album: "Album", URLHost: "blocked.example"})
	h.sendStatus(mpris.StatusPlaying, 0)
	time.Sleep(150 * time.Millisecond)
	if got := h.lst.snapshot(); len(got) != 0 {
		t.Fatalf("ignored tracks must not notify, got %v", got)
	}
}

func TestListenerEndedOnPlayerExit(t *testing.T) {
	h := newHarness(t, nil)
	h.sendMetadata(testTrack)
	h.sendStatus(mpris.StatusPlaying, 0)
	waitFor(t, time.Second, func() bool { return h.sub.qualifiedCount() == 1 })
	h.events <- mpris.Event{BusName: testBus, AppID: testBus, Removed: true, Position: -1}
	assertEvents(t, h.lst, "playing:Song", "qualified:Song", "ended:Song")
}

func TestListenerEndedOnShutdown(t *testing.T) {
	h := newHarness(t, nil)
	h.sendMetadata(testTrack)
	h.sendStatus(mpris.StatusPlaying, 0)
	waitFor(t, time.Second, func() bool { return h.lst.count() == 1 })
	close(h.events)
	assertEvents(t, h.lst, "playing:Song", "ended:Song")
}

func TestListenerNowPlayingDisabled(t *testing.T) {
	h := newHarness(t, func(c *config.Config) { c.Scrobble.NowPlaying = false })
	h.sendMetadata(testTrack)
	h.sendStatus(mpris.StatusPlaying, 0)
	waitFor(t, time.Second, func() bool { return h.sub.qualifiedCount() == 1 })
	h.sendStatus(mpris.StatusStopped, -1)
	assertEvents(t, h.lst, "playing:Song", "qualified:Song", "ended:Song")
	if np, _ := h.sub.counts(); np != 0 {
		t.Fatal("now-playing must stay disabled")
	}
}

// fastDelay makes any known duration scrobble at the minimum delay floor.
func fastDelay(c *config.Config) {
	c.Scrobble.DelayPercent = 0
	c.Scrobble.DelayMaxSecs = 0
	c.Scrobble.MinDurationSecs = 0
}

// Elisa re-publishes the same track with the duration drifting by tens of
// milliseconds; that must not restart the play clock.
func TestDurationJitterDoesNotRestartPlay(t *testing.T) {
	h := newHarness(t, fastDelay)
	md := testTrack
	md.Duration = 182877 * time.Millisecond
	start := time.Now()
	h.sendMetadata(md)
	h.sendStatus(mpris.StatusPlaying, 0)

	deadline := start.Add(200 * time.Millisecond)
	for time.Now().Before(deadline) {
		md.Duration += 26 * time.Millisecond
		h.sendMetadata(md)
		time.Sleep(5 * time.Millisecond)
	}

	if !waitFor(t, time.Second, func() bool { return h.sub.qualifiedCount() == 1 }) {
		t.Fatal("track never qualified under duration jitter")
	}
	h.sendStatus(mpris.StatusStopped, -1)
	if !waitFor(t, time.Second, func() bool { _, s := h.sub.counts(); return s == 1 }) {
		t.Fatal("scrobble not committed")
	}
	if drift := h.sub.lastScrobble().Timestamp.Sub(start); drift > 100*time.Millisecond {
		t.Errorf("play clock restarted: timestamp drifted %v", drift)
	}
}

// A real duration change (unknown -> known) must still re-arm.
func TestRealDurationUpdateStillRearms(t *testing.T) {
	h := newHarness(t, fastDelay)
	h.sendMetadata(testTrack) // duration unknown
	h.sendStatus(mpris.StatusPlaying, 0)

	md := testTrack
	md.Duration = 4 * time.Minute
	h.sendMetadata(md)

	if !waitFor(t, time.Second, func() bool { return h.sub.qualifiedCount() == 1 }) {
		t.Fatal("track never qualified after duration arrived")
	}
	h.sendStatus(mpris.StatusStopped, -1)
	if !waitFor(t, time.Second, func() bool { _, s := h.sub.counts(); return s == 1 }) {
		t.Fatal("scrobble not committed")
	}
	if got := h.sub.lastScrobble(); got.Duration != 4*time.Minute {
		t.Errorf("scrobbled duration = %v, want 4m", got.Duration)
	}
}

// Seeking back to the start while paused emits no Seeked the tracker acts
// on; resuming at position ~0 must still commit the first play and start a
// second one.
func TestReplayOnResumeAtStart(t *testing.T) {
	h := newHarness(t, fastDelay)
	md := testTrack
	md.Duration = 4 * time.Minute
	h.sendMetadata(md)
	h.sendStatus(mpris.StatusPlaying, 0)
	if !waitFor(t, time.Second, func() bool { return h.sub.qualifiedCount() == 1 }) {
		t.Fatal("first play never qualified")
	}

	h.sendStatus(mpris.StatusPaused, 2*time.Minute)
	h.sendStatus(mpris.StatusPlaying, 0)
	if !waitFor(t, time.Second, func() bool { _, s := h.sub.counts(); return s == 1 }) {
		t.Fatal("first play not committed on replay")
	}
	if !waitFor(t, time.Second, func() bool { return h.sub.qualifiedCount() == 2 }) {
		t.Fatal("replay never qualified")
	}

	h.sendStatus(mpris.StatusStopped, -1)
	if !waitFor(t, time.Second, func() bool { _, s := h.sub.counts(); return s == 2 }) {
		t.Fatal("replay not committed")
	}
}

// Resuming mid-track after qualifying is not a replay.
func TestResumeMidTrackIsNotReplay(t *testing.T) {
	h := newHarness(t, fastDelay)
	md := testTrack
	md.Duration = 4 * time.Minute
	h.sendMetadata(md)
	h.sendStatus(mpris.StatusPlaying, 0)
	if !waitFor(t, time.Second, func() bool { return h.sub.qualifiedCount() == 1 }) {
		t.Fatal("never qualified")
	}

	h.sendStatus(mpris.StatusPaused, 2*time.Minute)
	h.sendStatus(mpris.StatusPlaying, 2*time.Minute)
	time.Sleep(100 * time.Millisecond)
	if _, s := h.sub.counts(); s != 0 || h.sub.qualifiedCount() != 1 {
		t.Fatalf("mid-track resume treated as replay: scrobbles=%d qualified=%d", s, h.sub.qualifiedCount())
	}
}

func (h *harness) sendRemoved() {
	h.events <- mpris.Event{BusName: testBus, AppID: testBus, Removed: true, Position: -1}
}

// playThenExit plays md until qualified, then removes the player so the
// scrobble commits.
func (h *harness) playThenExit(t *testing.T, md mpris.Metadata, wantScrobbles int) {
	t.Helper()
	before := h.sub.qualifiedCount()
	h.sendMetadata(md)
	h.sendStatus(mpris.StatusPlaying, 0)
	if !waitFor(t, time.Second, func() bool { return h.sub.qualifiedCount() == before+1 }) {
		t.Fatal("track never qualified")
	}
	h.sendRemoved()
	if !waitFor(t, time.Second, func() bool { _, s := h.sub.counts(); return s == wantScrobbles }) {
		t.Fatalf("want %d scrobbles", wantScrobbles)
	}
}

func TestStreamReappearingIsNotRescrobbled(t *testing.T) {
	h := newHarness(t, nil)
	h.playThenExit(t, testTrack, 1) // testTrack has no duration, like a stream

	// The player comes back on the same stream metadata.
	h.sendMetadata(testTrack)
	h.sendStatus(mpris.StatusPlaying, 0)
	time.Sleep(150 * time.Millisecond) // > unknownDelay
	if n := h.sub.qualifiedCount(); n != 1 {
		t.Fatalf("reappeared stream qualified again (%d)", n)
	}

	// The stream moves on: the next track scrobbles normally.
	h.sendMetadata(mpris.Metadata{Artist: "Other", Title: "Next", Album: "Album"})
	if !waitFor(t, time.Second, func() bool { return h.sub.qualifiedTitle("Next") }) {
		t.Fatal("next stream track never qualified")
	}
}

func TestPlayerReappearingWithDurationRescrobbles(t *testing.T) {
	h := newHarness(t, fastDelay)
	md := testTrack
	md.Duration = 4 * time.Minute
	h.playThenExit(t, md, 1)

	// A track with a known duration restarting is a new play.
	h.playThenExit(t, md, 2)
}

func TestPlayerReappearingOnOtherTrackScrobbles(t *testing.T) {
	h := newHarness(t, nil)
	h.playThenExit(t, testTrack, 1)
	h.playThenExit(t, mpris.Metadata{Artist: "Other", Title: "Next", Album: "Album"}, 2)
	// The memory is spent: the first track coming back later is new again.
	h.playThenExit(t, testTrack, 3)
}

type fakeLover struct {
	mu    sync.Mutex
	loves []string // "love:Title" / "unlove:Title"
}

func (f *fakeLover) SetLoved(t scrobble.Track, loved bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	kind := "unlove"
	if loved {
		kind = "love"
	}
	f.loves = append(f.loves, kind+":"+t.Title)
}

func (f *fakeLover) snapshot() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.loves...)
}

func rated(md mpris.Metadata, r float64) mpris.Metadata {
	md.UserRating, md.HasUserRating = r, true
	return md
}

func TestRatingChangeLoves(t *testing.T) {
	h := newHarness(t, nil)
	lover := &fakeLover{}
	h.tr.SetLover(lover) // before any event: the Run goroutine hasn't read it yet

	h.sendMetadata(rated(testTrack, 0.2)) // initial state, not a change
	h.sendStatus(mpris.StatusPlaying, 0)
	waitFor(t, time.Second, func() bool { return h.lst.count() == 1 }) // cleaned

	h.sendMetadata(rated(testTrack, 1))
	h.sendMetadata(rated(testTrack, 1)) // republished, unchanged
	h.sendMetadata(rated(testTrack, 0.6))
	h.sendMetadata(testTrack)           // rating dropped
	h.sendMetadata(rated(testTrack, 1)) // reappears: first value again
	h.sendMetadata(rated(mpris.Metadata{Artist: "Other", Title: "Next", Album: "Album"}, 0.9))
	time.Sleep(30 * time.Millisecond)

	if got, want := lover.snapshot(), []string{"love:Song", "unlove:Song"}; !slices.Equal(got, want) {
		t.Fatalf("loves = %v, want %v", got, want)
	}
	if _, s := h.sub.counts(); s != 0 {
		t.Fatal("rating change must not commit the play")
	}
}

func TestRatingIgnoredOnIgnoredTrack(t *testing.T) {
	h := newHarness(t, nil)
	lover := &fakeLover{}
	h.tr.SetLover(lover)

	albumless := mpris.Metadata{Artist: "Artist", Title: "Video"} // require_album drops it
	h.sendMetadata(rated(albumless, 0))
	h.sendStatus(mpris.StatusPlaying, 0)
	h.sendMetadata(rated(albumless, 1))
	time.Sleep(30 * time.Millisecond)
	if got := lover.snapshot(); len(got) != 0 {
		t.Fatalf("ignored track loved: %v", got)
	}
}
