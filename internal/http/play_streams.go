package http

import (
	"net/http"
	"time"

	"github.com/zaentrum/chino-api/internal/katalog"
	"github.com/zaentrum/chino-api/internal/store"
)

// Streams at once (P.C8; people.md, Streams at once). A person with the right
// max_streams opens no session of the kind play or zap while that many of
// theirs are alive on other devices (store.OpenPlaySession): the opening is
// refused with 409 too_many_streams and those streams, which the player lists
// and can end (DELETE /api/v1/play/sessions/{sessionId}) before it opens its
// own again. The limit is asked at the opening alone, never while a title
// plays.
//
// It holds for players that open a session. A play request without a
// session's pass, with a stream token or a bearer, is served as before and is
// counted nowhere.
//
// A download is no stream, and has a limit of its own, the same for every
// account: store.MaxDownloadSessions, refused as too_many_downloads.

// playTooMany is the answer, with 409, to an opening at a limit: of streams
// the code of ADR-0023, part 4, with maxStreams; of downloads
// too_many_downloads with maxDownloads. Both with the sessions that count, all
// of the bearer's own account.
type playTooMany struct {
	Error        string          `json:"error"`
	MaxStreams   int             `json:"maxStreams,omitempty"`
	MaxDownloads int             `json:"maxDownloads,omitempty"`
	Sessions     []playCountedIn `json:"sessions"`
	Detail       string          `json:"detail"`
}

// playCountedIn is a stream that counts, as the player that was refused lists
// it: by device, title and time. A title the catalog does not give the person
// is left out, and so is the state before a beat said one.
type playCountedIn struct {
	ID        string         `json:"id"`
	Device    playListDevice `json:"device"`
	Title     string         `json:"title,omitempty"`
	State     *string        `json:"state,omitempty"`
	StartedAt string         `json:"startedAt"`
}

// playListDevice is a session's device as the lists name it, without the
// app's installation id.
type playListDevice struct {
	Name string `json:"name"`
	Kind string `json:"kind"`
}

// playRefusedStreams is the refusal of r's opening of the kind for the
// sessions of full, their titles asked of the catalog with r's bearer.
func playRefusedStreams(r *http.Request, kc *katalog.Client, kind string, full *store.TooManyStreams) playTooMany {
	titles, done := newPlayTitles(r, kc)
	defer done()
	out := playTooMany{Error: "too_many_streams", MaxStreams: full.Limit,
		Detail: "the account plays as many streams at once as it may: end one of them, then open again"}
	if kind == store.PlayKindDownload {
		out = playTooMany{Error: "too_many_downloads", MaxDownloads: full.Limit,
			Detail: "as many devices of the account download at once as may: end one of the downloads, then open again"}
	}
	out.Sessions = make([]playCountedIn, 0, len(full.Streams))
	for _, s := range full.Streams {
		c := playCountedIn{ID: s.ID, Device: playListDevice{Name: s.DeviceName, Kind: s.DeviceKind},
			State: s.State, StartedAt: s.StartedAt.UTC().Format(time.RFC3339)}
		if s.Kind == store.PlayKindZap {
			// A visit to zap is named so, whatever card it is on.
			c.Title = store.PlayKindZap
		} else if t := titles.of(s.ItemID, s.ExtraID); t != nil {
			c.Title = t.line()
		}
		out.Sessions = append(out.Sessions, c)
	}
	return out
}
