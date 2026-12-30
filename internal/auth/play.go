package auth

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strings"
	"time"
)

// Play sessions (P.C7). A player opens a session before it asks for a stream
// and plays with the session's pass: a stream pass with the session's id in
// it, right after the account's id (sessionMark), then the marks of the
// person's rights as in every pass. The pass says which session a request is
// of; whether that session is alive is the store's to say, and the play
// routes ask it (internal/http).
//
// chino-stream and katalog-manager check a pass's signature and expiry, and
// take the mark for a part of the account's id, which they read nothing
// from: neither asks whether the session is alive.
//
// The pass of a download's session is for one title: right after the
// session's mark it has the mark a cast session's upstream pass has
// (itemMark), with the title the session was opened for. The media routes
// hold it to that title (internal/http), and so does chino-stream, which
// reads the mark. A player's has none: a player goes on to the next episode
// or the next zap card with the pass it has, and names the title in its next
// beat.

// sessionMark marks a session's pass: ;sid= and the session's id.
const sessionMark = ";sid="

// playSessionIDLen is the length of a session's id.
const playSessionIDLen = 32

// playSessionID is the shape of a session's id as the store makes it: 16
// bytes in hex.
var playSessionID = regexp.MustCompile(`^[0-9a-f]{32}$`)

// PlaySessionID reports whether id is of the shape of a play session's id.
func PlaySessionID(id string) bool { return playSessionID.MatchString(id) }

// Pass is what a stream pass says: whose it is, the rights its marks carry
// (as VerifyPass answers them), and what the play routes ask of it.
type Pass struct {
	User   string
	Rights Rights
	// Session is the id of the play session it is the pass of; "" for a pass
	// of none.
	Session string
	// Item is the one title a download's pass is for; "" for a pass of any.
	Item string
}

// errPassRunOut is a pass chino-api signed whose time is over.
var errPassRunOut = errors.New("stream token expired")

// MintSession is the pass of the play session id of userID, a person with
// the rights r, good until exp, to the second. ErrPassSubject and
// ErrPassLibraries as MintPass.
func (s *Signer) MintSession(userID, id string, r Rights, exp time.Time) (string, error) {
	return s.mintSession(userID, id, "", r, exp)
}

// MintDownload is MintSession for a download's session, whose pass is for
// the title item alone; ErrCastItem for an item of another shape than the
// catalog's.
func (s *Signer) MintDownload(userID, id, item string, r Rights, exp time.Time) (string, error) {
	if !CastItemID(item) {
		return "", ErrCastItem
	}
	return s.mintSession(userID, id, itemMark+item, r, exp)
}

// mintSession is the pass of the play session id, with mark after the
// session's.
func (s *Signer) mintSession(userID, id, mark string, r Rights, exp time.Time) (string, error) {
	user, err := passUser(userID, r)
	if err != nil {
		return "", err
	}
	if !PlaySessionID(id) {
		return "", errors.New("no stream token for a play session's id that is none")
	}
	return s.mintUntil(userID+sessionMark+id+mark+user[len(userID):], exp), nil
}

// ReadPass checks the pass token as Verify does, and says all it carries. A
// pass that ran out is errPassRunOut, with the id of its play session, where
// it is of one, and nothing else of it.
func (s *Signer) ReadPass(token string) (Pass, error) {
	user, err := s.verify(token)
	if err != nil && !errors.Is(err, errPassRunOut) {
		return Pass{}, err
	}
	var p Pass
	p.User, p.Rights = splitMarks(user)
	// A title's mark is read only straight after a session's: on a cast
	// session's upstream pass it stays, and the pass opens nothing here.
	rest, item := p.User, ""
	if i := strings.LastIndexByte(rest, ';'); i >= 0 {
		if id, ok := strings.CutPrefix(rest[i:], itemMark); ok && CastItemID(id) {
			rest, item = rest[:i], id
		}
	}
	if i := strings.LastIndexByte(rest, ';'); i >= 0 {
		if id, ok := strings.CutPrefix(rest[i:], sessionMark); ok && PlaySessionID(id) {
			p.User, p.Session, p.Item = rest[:i], id, item
		}
	}
	// No pass is minted for an account's id that holds a ";": one that is
	// left with one after these marks is a cast session's upstream pass
	// (MintCast), or of a mark this chino-api does not know, and opens
	// nothing here.
	if strings.ContainsRune(p.User, ';') {
		return Pass{}, errors.New("a pass that is not a stream pass")
	}
	if err != nil {
		return Pass{Session: p.Session}, err
	}
	one := 1
	p.Rights.FromPass, p.Rights.NoDownloads, p.Rights.MaxStreams = true, true, &one
	return p, nil
}

// DeviceRef is what stands for the device whose app has the installation id
// device among the devices of the account userID (14.C11): "d_" and 128 bits
// of an HMAC, in base64url, of both, with a key derived for this alone from
// the stream key. It says nothing of the installation id, is another one for
// another account on the same device, and is the same at every instance and
// after a restart, for as long as STREAM_SIGNING_KEY is. Where that is not
// set the key is the process's own: a device then has another ref after a
// restart and at another instance.
func (s *Signer) DeviceRef(userID, device string) string {
	derive := hmac.New(sha256.New, s.key)
	derive.Write([]byte("chino-api device ref"))
	mac := hmac.New(sha256.New, derive.Sum(nil))
	mac.Write([]byte(userID + "\x00" + device))
	return "d_" + base64.RawURLEncoding.EncodeToString(mac.Sum(nil)[:16])
}

// play is what the play routes ask of a request's credential.
type play struct {
	session string
	item    string
}

// PlaySessionFromContext is the id of the play session whose pass the
// request brought; "" for a request without one. Its person is the
// request's.
func PlaySessionFromContext(ctx context.Context) string {
	p, _ := ctx.Value(playKey).(play)
	return p.session
}

// PlayItemFromContext is the one title the pass the request brought is for, a
// download's; "" for a request that may ask for any.
func PlayItemFromContext(ctx context.Context) string {
	p, _ := ctx.Value(playKey).(play)
	return p.item
}

// sessionEnded is the answer, with 410, to a beat or a play request of a
// play session that ended (people.md, What the servers answer): the code of
// ADR-0023, part 4, by whom it ended, and an admin's name where it is known.
type sessionEnded struct {
	Error string `json:"error"`
	By    string `json:"by"`
	Name  string `json:"name,omitempty"`
	// Moved is that another device took the stream over (14.C13).
	Moved  bool   `json:"moved,omitempty"`
	Detail string `json:"detail"`
}

// WriteSessionEnded answers 410 session_ended: a play session ended by
// "admin", whose name is name where it is known, "self" or "timeout".
func WriteSessionEnded(w http.ResponseWriter, by, name string) {
	writeSessionEnded(w, sessionEnded{By: by, Name: name,
		Detail: "the play session was closed or stopped, or ran out: a player that goes on opens a new one"})
}

// WriteSessionMoved answers 410 session_ended for a session whose stream
// another device has taken over (14.C13): by self, which an app from before
// there were moves reads as stopped from another device, and moved true.
func WriteSessionMoved(w http.ResponseWriter) {
	writeSessionEnded(w, sessionEnded{By: "self", Moved: true,
		Detail: "another device of the person's took the stream over: this player says nothing and opens no new session"})
}

func writeSessionEnded(w http.ResponseWriter, ended sessionEnded) {
	ended.Error = "session_ended"
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusGone)
	_ = json.NewEncoder(w).Encode(ended)
}
