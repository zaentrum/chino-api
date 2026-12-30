package http

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"regexp"
	"strings"
	"time"
	"unicode"

	"github.com/go-chi/chi/v5"

	"github.com/zaentrum/chino-api/internal/auth"
	"github.com/zaentrum/chino-api/internal/devices"
	"github.com/zaentrum/chino-api/internal/katalog"
	"github.com/zaentrum/chino-api/internal/store"
)

// Play sessions (P.C7; people.md, A play session). A session is one player on
// one device, from its opening to its end:
//
//   - POST /api/v1/play/sessions opens one for the bearer's account, before
//     the player asks for a stream, and answers its pass;
//   - POST /api/v1/play/sessions/{sessionId}/beat says every 30 seconds, and
//     at every change (14.C11), that it is alive, and what it plays: 204, or
//     410 session_ended. The person's other devices are told (devices.go);
//   - DELETE /api/v1/play/sessions/{sessionId} ends one of the bearer's own: 204.
//
// The three take the bearer in the Authorization header alone
// (bearerInHeader), and hold a session to its own account: another's is
// answered as one there is not, which ran out.
//
// The session's pass (auth.Signer.MintSession) is a stream pass that names
// its session. The play routes ask the database, on every request that
// brings one, whether the session is alive (playGate): a session ended on
// one replica plays nothing on any other from its next request on. A request
// that brings no session's pass is served as before there were sessions, and
// asks the database nothing.

// playCheckLimit is how long a play request waits to hear whether its
// session is alive: without a limit, a database that does not answer holds
// every connection of the pool, and with them every other read.
const playCheckLimit = 3 * time.Second

// playUnchecked is the answer, with 503, to a play request whose session
// could not be asked about within playCheckLimit: the session has not ended.
var playUnchecked = codeAnswer{Error: "session_unchecked",
	Detail: "the play session could not be checked in time: send the request again"}

// maxPlayBody bounds what the session's routes read of a body.
const maxPlayBody = 4096

// maxPlayText is the most characters kept of a name: a person's, a device's,
// an app's.
const maxPlayText = 128

// playDevice is an app's installation id, as the account lock takes it
// (deviceForm), or a screen's that plays what the phone of that id casts to
// it.
var playDevice = regexp.MustCompile(`^[0-9a-f]{32}(/cast)?$`)

// The refusals of the session's routes that need no values.
var (
	playTitleNotFound = codeAnswer{Error: "title_not_found",
		Detail: "there is no such title, or the account may not see it"}
	playDownloadsOff = codeAnswer{Error: "downloads_off",
		Detail: "downloads are switched off for this account"}
	// downloadOtherTitle is the answer, with 403, to a media request with a
	// download's pass for another title than its own (heldToTitle).
	downloadOtherTitle = codeAnswer{Error: "download_other_title",
		Detail: "the pass is for the title its download was opened for: open a session for each title"}
)

// playEpisodeCovered is the answer, with 409, to the opening of a download for
// an episode whose file another holds: the app opens it with holder's id.
func playEpisodeCovered(holder string) codeAnswer {
	return codeAnswer{Error: "episode_covered", Values: map[string]any{"coveredBy": holder},
		Detail: "the episode is in another's file: open the download with the id of coveredBy"}
}

// The answers, as plain text: 400 to a body that is not what the route takes,
// and 503 on a server without a database, which keeps no sessions.
const (
	errPlayKind     = "kind is play, zap or download"
	errPlayDevice   = "device is id (32 hex digits, or those and /cast), name, and kind: tv, phone, tablet or computer"
	errPlayTitle    = "itemId and extraId are ids of the catalog's"
	errPlayFrom     = "from is for a session of the kind play"
	errPlayBeat     = "state is playing, paused or loading; positionSec, height and durationSec are whole numbers from 0 up"
	errPlaySaid     = "rate is a number over 0 and up to 16; volume a whole number from 0 to 100; audio and subtitle name a track; part is intro, recap or credits"
	errNoPlayStores = "no database: this server keeps no play sessions"
)

// playOpening is the body of POST /api/v1/play/sessions.
type playOpening struct {
	Kind    string  `json:"kind"`
	ItemID  string  `json:"itemId"`
	ExtraID *string `json:"extraId"`
	Device  struct {
		ID   string `json:"id"`
		Name string `json:"name"`
		Kind string `json:"kind"`
	} `json:"device"`
	Client string `json:"client"`
	// From is a session of the bearer's to take over (14.C13); only a player's
	// opening may name one.
	From *string `json:"from"`
}

// playOpened is its answer. maxHeight is null for a person without the
// right. from is there where the opening named one: the session this one waits
// to take over, or null where it waits for none.
type playOpened struct {
	ID          string   `json:"id"`
	Stream      string   `json:"stream"`
	ExpiresAt   string   `json:"expiresAt"`
	BeatSeconds int      `json:"beatSeconds"`
	MaxHeight   *int     `json:"maxHeight"`
	From        **string `json:"from,omitempty"`
}

// writeEnd answers 410 session_ended for end.
func writeEnd(w http.ResponseWriter, end *store.PlayEnd) {
	if end.Moved {
		auth.WriteSessionMoved(w)
		return
	}
	auth.WriteSessionEnded(w, end.By, end.Name)
}

// playBeat is the body of POST /api/v1/play/sessions/{sessionId}/beat. A field left
// out or null leaves what the session said before; extraId goes with itemId.
type playBeat struct {
	State       *string `json:"state"`
	ItemID      *string `json:"itemId"`
	ExtraID     *string `json:"extraId"`
	PositionSec *int    `json:"positionSec"`
	Height      *int    `json:"height"`

	// What the person's other devices are told besides (14.C11). A subtitle
	// and a part that are null are none; one left out leaves what was said.
	DurationSec *int          `json:"durationSec"`
	Rate        *float64      `json:"rate"`
	Audio       *string       `json:"audio"`
	Subtitle    given[string] `json:"subtitle"`
	Volume      *int          `json:"volume"`
	Muted       *bool         `json:"muted"`
	Part        given[string] `json:"part"`
}

// given is a field of a body that tells null from left out: named is that the
// body has it, and value is nil for null.
type given[T any] struct {
	named bool
	value *T
}

func (g *given[T]) UnmarshalJSON(b []byte) error {
	g.named = true
	return json.Unmarshal(b, &g.value)
}

// playTrack is what the players name an audio track or a subtitle by.
var playTrack = regexp.MustCompile(`^[A-Za-z0-9._:/-]{1,64}$`)

// playPart reports whether part is one of a title's that can be skipped.
func playPart(part string) bool { return part == "intro" || part == "recap" || part == "credits" }

// said are the fields of b that a session keeps in one (store.PlaySaid);
// false where one is not what the route takes.
func (b playBeat) said() (map[string]any, bool) {
	said := map[string]any{}
	if b.DurationSec != nil {
		said["durationSec"] = *b.DurationSec
	}
	if b.Rate != nil {
		if !(*b.Rate > 0 && *b.Rate <= 16) {
			return nil, false
		}
		said["rate"] = *b.Rate
	}
	if b.Audio != nil {
		if !playTrack.MatchString(*b.Audio) {
			return nil, false
		}
		said["audio"] = *b.Audio
	}
	if b.Subtitle.named {
		if b.Subtitle.value != nil && !playTrack.MatchString(*b.Subtitle.value) {
			return nil, false
		}
		said["subtitle"] = b.Subtitle.value
	}
	if b.Volume != nil {
		if *b.Volume < 0 || *b.Volume > 100 {
			return nil, false
		}
		said["volume"] = *b.Volume
	}
	if b.Muted != nil {
		said["muted"] = *b.Muted
	}
	if b.Part.named {
		if b.Part.value != nil && !playPart(*b.Part.value) {
			return nil, false
		}
		said["part"] = b.Part.value
	}
	return said, true
}

// playText is s as a session keeps it: without control characters or bytes
// that are no text, which the database takes none of, and cut to
// maxPlayText characters.
func playText(s string) string {
	s = strings.TrimSpace(strings.Map(func(c rune) rune {
		if unicode.IsControl(c) {
			return -1
		}
		return c
	}, strings.ToValidUTF8(s, "")))
	if c := []rune(s); len(c) > maxPlayText {
		s = string(c[:maxPlayText])
	}
	return s
}

// playBody reads r's body, one JSON value, into v; else it has answered "bad
// json", with 400.
func playBody(w http.ResponseWriter, r *http.Request, v any) bool {
	defer r.Body.Close()
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxPlayBody))
	if dec.Decode(v) == nil {
		if _, err := dec.Token(); err == io.EOF {
			return true
		}
	}
	http.Error(w, "bad json", http.StatusBadRequest)
	return false
}

// playIDs reports whether item and extra, where there is one, are of the
// shape of the catalog's ids.
func playIDs(item string, extra *string) bool {
	return auth.CastItemID(item) && (extra == nil || extraID.MatchString(*extra))
}

// postPlaySession -> POST /api/v1/play/sessions. In this order: 400 for a
// body it does not take, from with a kind other than play among it; 503
// without a database; 404 title_not_found for a
// title there is not or the person may not see, asked of the catalog with
// their bearer; 403 downloads_off for a download of a person whose downloads
// are switched off; 409 episode_covered for a download of an episode whose
// file another holds (playEpisodeCovered); 403, as plain text, for an account
// no pass can be made for (passRefused); 401 account_deleted; 409
// too_many_streams for a player of a person at their limit of streams, with
// those that count (playRefusedStreams), and too_many_downloads for a download of an account
// that has store.MaxDownloadSessions. Else 201 with the session, which ends
// the one the person had on the same device (store.OpenPlaySession), and its
// pass, good until the session runs out, a download's for its title alone.
//
// The catalog can take longer for one opening than for the next, so a
// player's opening is ordered by when it arrived, not by when it is written:
// one that a later one of its device overtook is 410 session_ended by self,
// before the limit is asked, and nothing is kept of it. It is no 503 with a
// Retry-After: what an app sends again arrives as the newest. A client that
// has gone ends r's context, and nothing is written for it.
//
// A player's opening with from waits to take that session over
// (store.OpenPlaySessionFrom), where devices are told of each other here, as
// a take needs that; the answer names it in from, else from is null.
func postPlaySession(st *store.Store, kc *katalog.Client, signer *auth.Signer, hub *devices.Hub) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// First of all: what orders the openings of one device.
		arrived := time.Now()
		w.Header().Set("Cache-Control", "no-store")
		userID, _ := auth.SubjectFromContext(r.Context())
		if userID == "" {
			http.Error(w, "no subject", http.StatusUnauthorized)
			return
		}
		var body playOpening
		if !playBody(w, r, &body) {
			return
		}
		device := strings.ToLower(body.Device.ID)
		switch {
		case body.Kind != store.PlayKindPlay && body.Kind != store.PlayKindZap && body.Kind != store.PlayKindDownload:
			http.Error(w, errPlayKind, http.StatusBadRequest)
			return
		case !playDevice.MatchString(device) || !playDeviceKind(body.Device.Kind):
			http.Error(w, errPlayDevice, http.StatusBadRequest)
			return
		case !playIDs(body.ItemID, body.ExtraID):
			http.Error(w, errPlayTitle, http.StatusBadRequest)
			return
		case body.From != nil && body.Kind != store.PlayKindPlay:
			http.Error(w, errPlayFrom, http.StatusBadRequest)
			return
		}
		// A from that is no session's id names nothing.
		from := ""
		if body.From != nil && auth.PlaySessionID(*body.From) && hub.Proven() {
			from = *body.From
		}
		if st == nil {
			http.Error(w, errNoPlayStores, http.StatusServiceUnavailable)
			return
		}
		it, err := kc.GetItem(r.Context(), bearerFrom(r), body.ItemID)
		if err != nil {
			catalogFailedCode(w, r, err)
			return
		}
		if it == nil {
			writeJSON(w, http.StatusNotFound, playTitleNotFound)
			return
		}
		rights := auth.RightsFromContext(r.Context())
		if body.Kind == store.PlayKindDownload && rights.NoDownloads {
			writeJSON(w, http.StatusForbidden, playDownloadsOff)
			return
		}
		// The subtitles and fonts of a file of several episodes are its
		// holder's: a download's pass for another of them would not open
		// them. An extra is its own episode's.
		if body.Kind == store.PlayKindDownload && body.ExtraID == nil && it.CoveredBy != "" && it.CoveredBy != body.ItemID {
			writeJSON(w, http.StatusConflict, playEpisodeCovered(it.CoveredBy))
			return
		}
		// A person no pass can be made for opens no session: asked before
		// there is one, with an id of none.
		mint := func(id string, exp time.Time) (string, error) {
			if body.Kind == store.PlayKindDownload {
				return signer.MintDownload(userID, id, body.ItemID, rights, exp)
			}
			return signer.MintSession(userID, id, rights, exp)
		}
		if _, err := mint(strings.Repeat("0", 32), time.Now()); passRefused(w, r, userID, err) {
			return
		}
		opened, err := st.OpenPlaySessionFrom(r.Context(), userID, store.PlayOpening{
			From:       from,
			Arrived:    arrived,
			Name:       playText(auth.NameFromContext(r.Context())),
			Kind:       body.Kind,
			ItemID:     body.ItemID,
			ExtraID:    body.ExtraID,
			DeviceID:   device,
			DeviceName: playText(body.Device.Name),
			DeviceKind: body.Device.Kind,
			Client:     playText(body.Client),
			MaxHeight:  rights.MaxHeight,
			MaxStreams: rights.MaxStreams,
		})
		if errors.Is(err, store.ErrPlaySuperseded) {
			auth.WriteSessionEnded(w, store.PlayEndedBySelf, "")
			return
		}
		var full *store.TooManyStreams
		if errors.As(err, &full) {
			writeJSON(w, http.StatusConflict, playRefusedStreams(r, kc, body.Kind, full))
			return
		}
		if err != nil {
			storeFailed(w, r, err)
			return
		}
		pass, err := mint(opened.ID, opened.Expires)
		if passRefused(w, r, userID, err) {
			return
		}
		out := playOpened{
			ID:          opened.ID,
			Stream:      pass,
			ExpiresAt:   opened.Expires.UTC().Format(time.RFC3339),
			BeatSeconds: int(store.PlayBeatEvery / time.Second),
			MaxHeight:   rights.MaxHeight,
		}
		if body.From != nil {
			var waitsFor *string
			if opened.From != "" {
				waitsFor = &opened.From
			}
			out.From = &waitsFor
		}
		writeJSON(w, http.StatusCreated, out)
	}
}

// playDeviceKind reports whether kind is one of a device's.
func playDeviceKind(kind string) bool {
	switch kind {
	case "tv", "phone", "tablet", "computer":
		return true
	}
	return false
}

// postPlayBeat -> POST /api/v1/play/sessions/{sessionId}/beat: 204 where the session
// is alive, now for another store.PlayAlive, and a download's keeps its title
// whichever the beat names; 410 session_ended with by whom
// where it is not, which the beat does not change; 400 for a body it does not
// take; 401 account_deleted; 503 without a database.
func postPlayBeat(st *store.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		userID, _ := auth.SubjectFromContext(r.Context())
		if userID == "" {
			http.Error(w, "no subject", http.StatusUnauthorized)
			return
		}
		var body playBeat
		if !playBody(w, r, &body) {
			return
		}
		number := func(n *int) bool { return n == nil || *n >= 0 && *n <= math.MaxInt32 }
		switch {
		case body.State != nil && *body.State != "playing" && *body.State != "paused" && *body.State != store.PlayStateLoading,
			!number(body.PositionSec), !number(body.Height), !number(body.DurationSec):
			http.Error(w, errPlayBeat, http.StatusBadRequest)
			return
		case body.ItemID != nil && !playIDs(*body.ItemID, body.ExtraID), body.ItemID == nil && body.ExtraID != nil:
			http.Error(w, errPlayTitle, http.StatusBadRequest)
			return
		}
		said, ok := body.said()
		if !ok {
			http.Error(w, errPlaySaid, http.StatusBadRequest)
			return
		}
		if st == nil {
			http.Error(w, errNoPlayStores, http.StatusServiceUnavailable)
			return
		}
		// An id that is no session's is of none, which ran out; the database
		// takes no such bytes as a path can carry.
		id := chi.URLParam(r, "sessionId")
		if !auth.PlaySessionID(id) {
			auth.WriteSessionEnded(w, store.PlayEndedByTimeout, "")
			return
		}
		end, err := st.BeatPlaySession(r.Context(), userID, id, store.PlayBeat{State: body.State, ItemID: body.ItemID, ExtraID: body.ExtraID,
			PositionSec: body.PositionSec, Height: body.Height, Said: said})
		if err != nil {
			storeFailed(w, r, err)
			return
		}
		if end != nil {
			writeEnd(w, end)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

// deletePlaySession -> DELETE /api/v1/play/sessions/{sessionId}: a session of the
// bearer's own account ends, the player's own as it leaves or another of the
// person's. 204, also where it had ended, or is none of theirs, which it
// leaves as it is; 401 account_deleted; 503 without a database.
func deletePlaySession(st *store.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		userID, _ := auth.SubjectFromContext(r.Context())
		if userID == "" {
			http.Error(w, "no subject", http.StatusUnauthorized)
			return
		}
		if st == nil {
			http.Error(w, errNoPlayStores, http.StatusServiceUnavailable)
			return
		}
		// An id that is no session's names nothing to end.
		if id := chi.URLParam(r, "sessionId"); auth.PlaySessionID(id) {
			if err := st.EndPlaySession(r.Context(), userID, id); err != nil {
				storeFailed(w, r, err)
				return
			}
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

// notPlayed are the routes of the media group that are no play routes:
// pictures, subtitles and their fonts, which take a pass as they did before
// there were sessions, and the two lists zap is dealt from, which a player
// reads before it has the title it opens its session with. Every other route
// of the group is a play route, one added later too.
var notPlayed = func() map[string]bool {
	routes := map[string]bool{
		"/api/v1/items/{id}/poster":                                  true,
		"/api/v1/items/{id}/backdrop":                                true,
		"/api/v1/collections/{id}/poster":                            true,
		"/api/v1/collections/{id}/backdrop":                          true,
		"/api/v1/people/{id}/profile":                                true,
		"/api/v1/items/{id}/play/subtitles/{streamIndex:[0-9]+}.vtt": true,
		"/api/v1/play/subs/{id}.vtt":                                 true,
		"/api/v1/play/subs/{id}.ass":                                 true,
		"/api/v1/play/subs/{id}.sub":                                 true,
		"/api/v1/play/packaged-ids":                                  true,
		"/api/v1/play/zap-feed":                                      true,
	}
	for _, ext := range fontExtensions {
		routes["/api/v1/play/fonts/{id}."+ext] = true
	}
	return routes
}()

// isPlayRoute reports whether r, a request of the media group, is of a play
// route.
func isPlayRoute(r *http.Request) bool {
	return !notPlayed[chi.RouteContext(r.Context()).RoutePattern()]
}

// pictures are the routes of the media group a download's pass opens for every
// title: an episode's download keeps its series' poster. What a person may
// not see of them the title gate holds back, as for every pass, and of a
// collection's katalog-manager.
var pictures = map[string]bool{
	"/api/v1/items/{id}/poster":         true,
	"/api/v1/items/{id}/backdrop":       true,
	"/api/v1/collections/{id}/poster":   true,
	"/api/v1/collections/{id}/backdrop": true,
	"/api/v1/people/{id}/profile":       true,
}

// heldToTitle is the middleware of the media group that holds a download's
// pass to the title it is for: a route of one title answers it for that title
// alone, its extras among it, and a route of none (zap's two lists) does not.
// A subtitle's and a font's title is the catalog's to say: their gate asks
// (gate.owned). Any other title is 403 download_other_title, the same whether
// there is such a title or not, and nothing goes upstream. The ids are
// compared byte for byte, as chino-stream compares them after it. A route
// added to the group is held too.
func heldToTitle(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		item := auth.PlayItemFromContext(r.Context())
		route := chi.RouteContext(r.Context()).RoutePattern()
		switch {
		case item == "", pictures[route],
			strings.HasPrefix(route, "/api/v1/play/subs/"), strings.HasPrefix(route, "/api/v1/play/fonts/"),
			strings.HasPrefix(route, "/api/v1/items/{id}/") && chi.URLParam(r, "id") == item:
			next.ServeHTTP(w, r)
		default:
			writeOtherTitle(w)
		}
	})
}

// writeOtherTitle answers 403 download_other_title.
func writeOtherTitle(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusForbidden, downloadOtherTitle)
}

// playGate is the middleware of the media group that holds a play route's
// request to its play session: with the pass of a session that ended it is
// 410 session_ended, before anything is asked of the catalog or of
// chino-stream. Where the database does not say, nothing is played, so that
// a session that was stopped does not play on for that: 503
// session_unchecked where it did not answer within playCheckLimit, else 500.
// A request without a session's pass goes on untouched.
func playGate(st *store.Store) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			session := auth.PlaySessionFromContext(r.Context())
			if session == "" || !isPlayRoute(r) {
				next.ServeHTTP(w, r)
				return
			}
			userID, _ := auth.SubjectFromContext(r.Context())
			// The limit is the question's alone: the request goes on with its
			// own context.
			ctx, cancel := context.WithTimeout(r.Context(), playCheckLimit)
			end, err := st.PlaySessionEnd(ctx, userID, session)
			late := errors.Is(ctx.Err(), context.DeadlineExceeded)
			cancel()
			if err != nil {
				logFailure(r, "the database", "whether a play session is alive", err)
				if late {
					w.Header().Set("Retry-After", "1")
					w.Header().Set("Cache-Control", "no-store")
					writeJSON(w, http.StatusServiceUnavailable, playUnchecked)
					return
				}
				http.Error(w, errDatabase, http.StatusInternalServerError)
				return
			}
			if end != nil {
				writeEnd(w, end)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}
