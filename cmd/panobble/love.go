package main

import (
	"context"
	"errors"
	"log/slog"
	"sync/atomic"

	"github.com/arrufat/panobble/internal/lastfm"
	"github.com/arrufat/panobble/internal/listenbrainz"
	"github.com/arrufat/panobble/internal/scrobble"
	"github.com/arrufat/panobble/internal/tracker"
)

// loveTarget is one service that can love and unlove tracks.
type loveTarget struct {
	name     string
	set      func(ctx context.Context, t scrobble.Track, loved bool) error
	disabled atomic.Bool // set on last.fm "Pro required"
}

func lastfmTarget(api lastfmAPI) *loveTarget {
	return &loveTarget{name: "lastfm", set: func(ctx context.Context, t scrobble.Track, loved bool) error {
		if loved {
			return api.Love(ctx, t.Artist, t.Title)
		}
		return api.Unlove(ctx, t.Artist, t.Title)
	}}
}

func listenbrainzTarget(c *listenbrainz.Client) *loveTarget {
	return &loveTarget{name: "listenbrainz", set: func(ctx context.Context, t scrobble.Track, loved bool) error {
		if loved {
			return c.Love(ctx, t)
		}
		return c.Unlove(ctx, t)
	}}
}

// lovers sends love/unlove to every configured service that supports it,
// like upstream ScrobbleEverywhere.loveOrUnlove. Safe for concurrent use.
type lovers struct {
	targets []*loveTarget
	log     *slog.Logger
}

// newLovers picks the love-capable services among the scrobble targets;
// nil when there are none.
func newLovers(clients []scrobble.Scrobbler, log *slog.Logger) *lovers {
	var ts []*loveTarget
	for _, c := range clients {
		switch c := c.(type) {
		case *lastfm.Client:
			ts = append(ts, lastfmTarget(c))
		case *listenbrainz.Client:
			ts = append(ts, listenbrainzTarget(c))
		}
	}
	if len(ts) == 0 {
		return nil
	}
	return &lovers{targets: ts, log: log}
}

// available reports whether any service can still take a love.
func (l *lovers) available() bool {
	if l == nil {
		return false
	}
	for _, t := range l.targets {
		if !t.disabled.Load() {
			return true
		}
	}
	return false
}

// set loves or unloves t everywhere, concurrently, and reports whether any
// service accepted it. A last.fm key without Pro disables last.fm for the
// rest of the session.
func (l *lovers) set(ctx context.Context, t scrobble.Track, loved bool) bool {
	type result struct {
		target *loveTarget
		err    error
	}
	results := make(chan result)
	n := 0
	for _, tg := range l.targets {
		if tg.disabled.Load() {
			continue
		}
		n++
		go func() { results <- result{tg, tg.set(ctx, t, loved)} }()
	}
	ok := false
	for range n {
		r := <-results
		switch {
		case r.err == nil:
			ok = true
			l.log.Info("love state changed", "service", r.target.name, "loved", loved,
				"artist", t.Artist, "title", t.Title)
		case lastfm.ProRequired(r.err):
			if !r.target.disabled.Swap(true) {
				l.log.Warn("last.fm love/unlove needs an API key whose owner has Pro; disabling it",
					"err", r.err)
			}
		case errors.Is(r.err, listenbrainz.ErrNoMSID):
			l.log.Info("listenbrainz feedback skipped: recording unknown", "artist", t.Artist, "title", t.Title)
		default:
			l.log.Warn("love/unlove failed", "service", r.target.name, "love", loved, "err", r.err,
				"artist", t.Artist, "title", t.Title)
		}
	}
	return ok
}

// ratingLover links player ratings to loves when the notifier, which
// otherwise does it, is not running.
type ratingLover struct{ l *lovers }

var _ tracker.Lover = ratingLover{}

func (r ratingLover) SetLoved(t scrobble.Track, loved bool) {
	if !r.l.available() {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), loveTimeout)
		defer cancel()
		r.l.set(ctx, t, loved)
	}()
}
