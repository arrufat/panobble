package listenbrainz

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/arrufat/panobble/internal/scrobble"
)

// ErrNoMSID means the track's recording msid is unknown, so there is
// nothing to attach feedback to.
var ErrNoMSID = errors.New("listenbrainz: recording msid unknown, feedback skipped")

// Love marks the track as loved (feedback score 1).
func (c *Client) Love(ctx context.Context, t scrobble.Track) error {
	return c.feedback(ctx, t, 1)
}

// Unlove removes the track's feedback (score 0).
func (c *Client) Unlove(ctx context.Context, t scrobble.Track) error {
	return c.feedback(ctx, t, 0)
}

// feedback posts recording feedback by msid. Ported from ListenBrainz.kt
// feedback: when the msid is unknown it is looked up with a temporary
// now-playing, on the official server only.
func (c *Client) feedback(ctx context.Context, t scrobble.Track, score int) error {
	msid := c.knownMSID(t)
	if msid == "" {
		if !c.official {
			return ErrNoMSID
		}
		var err error
		if msid, err = c.nowPlaying(ctx, t); err != nil {
			return err
		}
		if msid == "" {
			return ErrNoMSID
		}
	}
	body, err := json.Marshal(struct {
		RecordingMSID string `json:"recording_msid"`
		Score         int    `json:"score"`
	}{msid, score})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		c.BaseURL+"1/feedback/recording-feedback", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	return c.do(req, nil)
}

// knownMSID returns the msid of t if it was the last now-playing track.
func (c *Client) knownMSID(t scrobble.Track) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	np := c.npTrack
	if c.npMSID == "" || np.Artist != t.Artist || np.Title != t.Title || np.Album != t.Album {
		return ""
	}
	return c.npMSID
}
