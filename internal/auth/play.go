package auth

import (
	"context"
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
// A person whose downloads are switched off is served the play routes with a
// session's pass alone, whose opening says what it is for: the pass they get
// without a session says so in a mark of its own (playMark).

// sessionMark marks a session's pass: ;sid= and the session's id.
const sessionMark = ";sid="

// playMark marks the pass, made without a session, of a person the play
// routes serve with a session's alone. It is in the place of sessionMark,
// straight after the account's id.
const playMark = ";play=session"

// needsSession reports whether the play routes serve a person with the
// rights r, a bearer's, with a session's pass alone: one whose downloads are
// switched off.
func needsSession(r Rights) bool { return r.NoDownloads && !r.FromPass }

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
	// NeedsSession is true for a pass of none whose person the play routes
	// serve with a session's pass alone (playMark).
	NeedsSession bool
}

// errPassRunOut is a pass chino-api signed whose time is over.
var errPassRunOut = errors.New("stream token expired")

// MintSession is the pass of the play session id of userID, a person with
// the rights r, good until exp, to the second. ErrPassSubject and
// ErrPassLibraries as MintPass.
func (s *Signer) MintSession(userID, id string, r Rights, exp time.Time) (string, error) {
	user, err := passUser(userID, r)
	if err != nil {
		return "", err
	}
	if !PlaySessionID(id) {
		return "", errors.New("no stream token for a play session's id that is none")
	}
	return s.mintUntil(userID+sessionMark+id+user[len(userID):], exp), nil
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
	if i := strings.LastIndexByte(p.User, ';'); i >= 0 {
		if id, ok := strings.CutPrefix(p.User[i:], sessionMark); ok && PlaySessionID(id) {
			p.User, p.Session = p.User[:i], id
		} else if u, ok := strings.CutSuffix(p.User, playMark); ok {
			p.User, p.NeedsSession = u, true
		}
	}
	// No pass is minted for an account's id that holds a ";": one that is
	// left with one after its marks is a cast session's upstream pass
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

// play is what the play routes ask of a request's credential.
type play struct {
	session string
	needed  bool
}

// PlaySessionFromContext is the id of the play session whose pass the
// request brought; "" for a request without one. Its person is the
// request's.
func PlaySessionFromContext(ctx context.Context) string {
	p, _ := ctx.Value(playKey).(play)
	return p.session
}

// PlaySessionNeeded reports whether the play routes serve the request's
// person with a session's pass alone, and the request brought none: the
// person's downloads are switched off, as their bearer says, or as the pass
// minted for them does (playMark).
func PlaySessionNeeded(ctx context.Context) bool {
	p, _ := ctx.Value(playKey).(play)
	return p.needed
}

// sessionEnded is the answer, with 410, to a beat or a play request of a
// play session that ended (people.md, What the servers answer): the code of
// ADR-0023, part 4, by whom it ended, and an admin's name where it is known.
type sessionEnded struct {
	Error  string `json:"error"`
	By     string `json:"by"`
	Name   string `json:"name,omitempty"`
	Detail string `json:"detail"`
}

// WriteSessionEnded answers 410 session_ended: a play session ended by
// "admin", whose name is name where it is known, "self" or "timeout".
func WriteSessionEnded(w http.ResponseWriter, by, name string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusGone)
	_ = json.NewEncoder(w).Encode(sessionEnded{Error: "session_ended", By: by, Name: name,
		Detail: "the play session was closed or stopped, or ran out: a player that goes on opens a new one"})
}
