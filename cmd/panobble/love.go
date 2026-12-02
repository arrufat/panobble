package main

import (
	"context"
	"log/slog"
	"sync/atomic"

	"github.com/arrufat/panobble/internal/lastfm"
	"github.com/arrufat/panobble/internal/scrobble"
	"github.com/arrufat/panobble/internal/tracker"
)

// setLoved loves or unloves t on Last.fm.
func setLoved(ctx context.Context, lfm lastfmAPI, t scrobble.Track, loved bool) error {
	if loved {
		return lfm.Love(ctx, t.Artist, t.Title)
	}
	return lfm.Unlove(ctx, t.Artist, t.Title)
}

// lastfmLover links player ratings to Last.fm loves when the notifier,
// which otherwise does it, is not running.
type lastfmLover struct {
	lfm      lastfmAPI
	log      *slog.Logger
	disabled atomic.Bool // set on "Pro required"
}

var _ tracker.Lover = (*lastfmLover)(nil)

func (l *lastfmLover) SetLoved(t scrobble.Track, loved bool) {
	if l.disabled.Load() {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), loveTimeout)
		defer cancel()
		err := setLoved(ctx, l.lfm, t, loved)
		if lastfm.ProRequired(err) {
			if !l.disabled.Swap(true) {
				l.log.Warn("love/unlove needs a Last.fm API key whose owner has Pro; disabling link_rating_to_loved", "err", err)
			}
			return
		}
		if err != nil {
			l.log.Warn("love/unlove failed", "love", loved, "err", err,
				"artist", t.Artist, "title", t.Title)
			return
		}
		l.log.Info("love state changed", "loved", loved, "artist", t.Artist, "title", t.Title)
	}()
}
