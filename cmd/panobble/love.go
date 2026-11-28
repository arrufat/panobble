package main

import (
	"context"
	"log/slog"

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
	lfm lastfmAPI
	log *slog.Logger
}

var _ tracker.Lover = lastfmLover{}

func (l lastfmLover) SetLoved(t scrobble.Track, loved bool) {
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), loveTimeout)
		defer cancel()
		if err := setLoved(ctx, l.lfm, t, loved); err != nil {
			l.log.Warn("love/unlove failed", "love", loved, "err", err,
				"artist", t.Artist, "title", t.Title)
			return
		}
		l.log.Info("love state changed", "loved", loved, "artist", t.Artist, "title", t.Title)
	}()
}
