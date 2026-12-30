package store

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
)

// Play sessions (P.C7): one player on one device, or one phone taking titles
// along, from its opening until its end (migration 016). Whether a session
// is alive is the database's to say, by its own clock, on every request, so
// every replica of chino-api says the same and none keeps an answer.
//
// An end is for good. It is written once (ended_at), by whoever gets there
// first: the person's own (EndPlaySession, or an opening on the same
// device), an admin's, or the time run out, which nobody writes as it
// happens and the first to look at the session writes (runOut). So a session
// seen ended does not come back with a beat that comes late, or with a clock
// set back.

const (
	// PlaySessionTTL is how long a session lasts at most, and its pass.
	PlaySessionTTL = 6 * time.Hour
	// PlayBeatEvery is how often a player sends a beat.
	PlayBeatEvery = 30 * time.Second
	// PlayAlive is how long a session is alive after its last beat, or its
	// opening; a download's is alive without one.
	PlayAlive = 90 * time.Second
	// PlayKept is how long a session that ended is kept, so that its player
	// can be told why it ended.
	PlayKept = 24 * time.Hour
	// PlaySweepEvery is how often SweepPlaySessions runs, besides at the
	// start.
	PlaySweepEvery = time.Hour
	// MaxDownloadSessions is how many sessions of the kind download an
	// account has alive at once. A device has one at a time, so it is how
	// many of the account's phones and tablets take titles along at once,
	// with room for one that was never closed: that one holds its place for
	// up to PlaySessionTTL, as a download sends no beat.
	MaxDownloadSessions = 5
)

// The kinds of a session.
const (
	PlayKindPlay     = "play"
	PlayKindZap      = "zap"
	PlayKindDownload = "download"
)

// Who ended a session.
const (
	PlayEndedByAdmin   = "admin"
	PlayEndedBySelf    = "self"
	PlayEndedByTimeout = "timeout"
)

// PlayStateLoading is the state of a player that has a title and does not
// play it yet (14.C11). The person's own devices are told of it; the lists of
// streams, which knew playing and paused before it, say no state then.
const PlayStateLoading = "loading"

// ErrPlayNoDatabase: play sessions are kept in the database, and there is
// none.
var ErrPlayNoDatabase = errors.New("play sessions need the database")

// ErrPlaySuperseded refuses a player's opening that is written after one of
// the same device that was asked for later. Nothing is opened or ended.
var ErrPlaySuperseded = errors.New("a later opening of the device was written first")

// PlayOpening is what a session is opened with.
type PlayOpening struct {
	// Arrived is when the request for the session arrived, as time.Now() read
	// it in this process; zero for one asked for as it is written. Of the
	// player's openings of one device, the one that arrived last is the one
	// that stays, whichever is written last.
	Arrived time.Time

	// Name is the person's, as their bearer gives it; "" for none.
	Name       string
	Kind       string
	ItemID     string
	ExtraID    *string
	DeviceID   string
	DeviceName string
	DeviceKind string
	Client     string
	// MaxHeight is the highest quality the person plays; nil for no limit.
	MaxHeight *int
	// MaxStreams is how many streams the person plays at once; nil for no
	// limit. A download's opening is held to MaxDownloadSessions instead.
	MaxStreams *int
	// From is the session a player's opening takes over (14.C13, moves.go),
	// "" for none. It counts for a player's alone.
	From string
}

// PlayOpened is a session as it was opened.
type PlayOpened struct {
	ID string
	// Expires is when it runs out at the latest.
	Expires time.Time
	// From is the session it waits for; "" where it waits for none, also where
	// the opening named one there was nothing to take over from.
	From string
}

// PlaySession is a session that is alive, as it is listed.
type PlaySession struct {
	ID string
	// UserID and UserName are the account's, as its bearer gave them at the
	// opening; UserName is "" where it gave none.
	UserID     string
	UserName   string
	Kind       string
	ItemID     string
	ExtraID    *string
	DeviceName string
	DeviceKind string
	Client     string
	// State and Height are what the last beat that said one said: playing or
	// paused, and the height playing; nil before one, and State while the
	// player loads.
	State  *string
	Height *int
	// StartedAt is when the session was asked for.
	StartedAt time.Time
}

// selectPlaySessions reads PlaySessions; the condition follows it.
const selectPlaySessions = `SELECT id, user_id, user_name, kind, item_id, extra_id,
	device_name, device_kind, client, NULLIF(state, '` + PlayStateLoading + `'), height, started_at FROM play_sessions `

// playSessions are the sessions the condition where takes, newest first.
func playSessions(ctx context.Context, q interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}, where string, args ...any) ([]PlaySession, error) {
	rows, err := q.Query(ctx, selectPlaySessions+`WHERE `+where+` ORDER BY started_at DESC, id`, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (PlaySession, error) {
		var p PlaySession
		err := row.Scan(&p.ID, &p.UserID, &p.UserName, &p.Kind, &p.ItemID, &p.ExtraID,
			&p.DeviceName, &p.DeviceKind, &p.Client, &p.State, &p.Height, &p.StartedAt)
		return p, err
	})
}

// TooManyStreams refuses an opening of a person who is at their limit of
// streams (P.C8; people.md, Streams at once), or, of a download, whose
// account has MaxDownloadSessions. Limit is the one reached; Streams are
// those that count, newest first.
type TooManyStreams struct {
	Limit   int
	Streams []PlaySession
}

func (*TooManyStreams) Error() string {
	return "the person has as many streams or downloads at once as they may"
}

// PlayBeat is what a beat says of its session; a field that is nil was not
// said. A beat that names a title names its extra too, or none; a download's
// session keeps the title it was opened for, which its pass is for alone.
//
// With another title, what was said of the one before is said no more: its
// position, length, tracks and part. The speed and the level are the
// player's, and stay.
type PlayBeat struct {
	State       *string
	ItemID      *string
	ExtraID     *string
	PositionSec *int
	Height      *int
	// Said are the other fields the beat said (PlaySaid), by their names
	// there, a null among them: a beat says so that there are no subtitles.
	Said map[string]any
}

// playChanged is whether a beat names another title ($4, $5) than its
// session had.
const playChanged = `($4::text IS NOT NULL AND kind <> '` + PlayKindDownload + `' AND (item_id, extra_id) IS DISTINCT FROM ($4::text, $5::text))`

// PlayEnd is how a session ended: by whom, and an admin's name where it is
// known. Moved is that another device took its stream over (14.C13): By is
// self then, whatever else is written of its end.
type PlayEnd struct {
	By    string
	Name  string
	Moved bool
}

// aliveSecs is PlayAlive as the statements take it.
var aliveSecs = strconv.Itoa(int(PlayAlive / time.Second))

// playAlive is the condition of a session that is alive, of the table
// play_sessions by that name. Its negation is a session that is not: no part
// of it is ever NULL. A session that was opened to take another over and was
// not in time is none that is alive (playForfeit, moves.go).
var playAlive = `(ended_at IS NULL AND expires_at > now()
	AND (kind = '` + PlayKindDownload + `' OR last_beat_at > now() - interval '` + aliveSecs + ` seconds')
	AND NOT ` + playForfeit(`play_sessions`) + `)`

// runOut is the statement that writes the end of the sessions which matches
// takes and whose time ran out: when it did, and by a timeout. It passes
// over a row another transaction holds and so never waits for one: that
// transaction ends it, deletes it, or leaves it to the next look.
func runOut(matches string) string {
	return `UPDATE play_sessions SET ended_by = '` + PlayEndedByTimeout + `',
		ended_at = CASE WHEN kind = '` + PlayKindDownload + `' THEN expires_at
			ELSE LEAST(expires_at, last_beat_at + interval '` + aliveSecs + ` seconds',
				CASE WHEN ` + playForfeit(`play_sessions`) + ` THEN waits_until END) END
	 WHERE id IN (SELECT id FROM play_sessions
		WHERE ` + matches + ` AND ended_at IS NULL AND NOT ` + playAlive + `
		FOR UPDATE SKIP LOCKED)`
}

// notAhead is the statement that takes back the last beat of the sessions
// which matches takes where it lies ahead of the database's clock, which was
// set back since: without it such a session, its player gone, would be
// alive for as long as the clock went back, and 90 seconds more. One that
// waits to take another over waits no longer than PlayWait from now; a beat,
// which would hide the clock's step from here, brings its wait down to that
// itself (BeatPlaySession).
func notAhead(matches string) string {
	return `UPDATE play_sessions SET last_beat_at = now(),
	 waits_until = CASE WHEN waits_until IS NOT NULL THEN LEAST(waits_until, now() + ` + waitFor + `) END
	 WHERE id IN (SELECT id FROM play_sessions
		WHERE ` + matches + ` AND ended_at IS NULL AND last_beat_at > now()
		FOR UPDATE SKIP LOCKED)`
}

// playLock serialises, within a transaction, the openings of userID's
// sessions, so that of two at once on one device the later finds the
// earlier's and ends it, and of two at the limit of streams the later counts
// the earlier's.
const playLock = `SELECT pg_advisory_xact_lock(hashtextextended('play:' || $1, 0))`

// holdOpen locks userID's sessions that have not ended until the transaction
// ends, waiting for a beat or an end that is writing one of them: the count
// that follows reads each as that left it, and none changes under it.
const holdOpen = `SELECT id FROM play_sessions WHERE user_id = $1 AND ended_at IS NULL ORDER BY id FOR UPDATE`

// streamsElsewhere are the sessions of userID's that count against the limit
// of an opening on the device deviceID: those that are alive on other
// devices, newest first; of the kinds play and zap, paused ones among them,
// for a player's opening, and downloads for a download's. The session from,
// which the opening takes over, is left out, and so is one that waits to take
// over a session that is alive: the two are one stream. Not where that one is
// on the opening's own device, as the opening ends it, and the one that
// waits is a stream of its own from then on.
func streamsElsewhere(ctx context.Context, tx pgx.Tx, userID, deviceID string, download bool, from string) ([]PlaySession, error) {
	return playSessions(ctx, tx,
		`user_id = $1 AND device_id <> $2 AND (kind = '`+PlayKindDownload+`') = $3 AND id <> $4 AND `+playAlive+`
		 AND NOT `+playWaits(`play_sessions`, ` AND o.device_id <> $2`), userID, deviceID, download, from)
}

// playsFrom is whether o's From is a session there is something to take over
// from: a player of the same account, alive, on another device, with the same
// title, and none that waits to take over itself.
func playsFrom(ctx context.Context, tx pgx.Tx, userID string, o PlayOpening) (is bool, err error) {
	err = tx.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM play_sessions
		 WHERE id = $1 AND user_id = $2 AND kind = '`+PlayKindPlay+`' AND device_id <> $3
		   AND item_id = $4 AND extra_id IS NOT DISTINCT FROM $5 AND `+playAlive+` AND NOT `+playWaits(`play_sessions`, ``)+`)`,
		o.From, userID, o.DeviceID, o.ItemID, o.ExtraID).Scan(&is)
	return is, err
}

// ListPlaySessions are the sessions that are alive, of every account and of
// every kind, newest first: what an admin is shown. ErrPlayNoDatabase without
// one.
func (s *Store) ListPlaySessions(ctx context.Context) ([]PlaySession, error) {
	if s == nil || s.p == nil {
		return nil, ErrPlayNoDatabase
	}
	return playSessions(ctx, s.p, playAlive)
}

// StopPlaySession ends the session id, of whichever account, by an admin
// named name ("" where it is not known): nil where this ended it, and how it
// had ended where it had, which stays; one there is none of ran out. Its
// player is told by whom (BeatPlaySession, PlaySessionEnd). A session that
// waits to take it over ends with it, the same way: the two are one stream
// (14.C13).
func (s *Store) StopPlaySession(ctx context.Context, id, name string) (*PlayEnd, error) {
	if s == nil || s.p == nil {
		return nil, ErrPlayNoDatabase
	}
	// One whose time ran out ended by that, not by the admin.
	if _, err := s.p.Exec(ctx, runOut(`id = $1`), id); err != nil {
		return nil, err
	}
	stopped, err := s.stopOpen(ctx, id, name)
	if err != nil || stopped {
		return nil, err
	}
	var by, byName *string
	err = s.p.QueryRow(ctx, `SELECT ended_by, ended_by_name FROM play_sessions WHERE id = $1`, id).Scan(&by, &byName)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return &PlayEnd{By: PlayEndedByTimeout}, nil
	case err != nil:
		return nil, err
	}
	end := &PlayEnd{By: PlayEndedByTimeout}
	if by != nil {
		end.By = *by
	}
	if byName != nil {
		end.Name = *byName
	}
	return end, nil
}

// stopOpen is StopPlaySession's write: it ends the session id, where it has
// not ended, and whatever waits to take it over, in one statement, under the
// locks of its account and person. false where id had ended, or its account
// is deleted.
func (s *Store) stopOpen(ctx context.Context, id, name string) (stopped bool, err error) {
	var userID string
	err = s.p.QueryRow(ctx, `SELECT user_id FROM play_sessions WHERE id = $1 AND ended_at IS NULL`, id).Scan(&userID)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	err = s.takeStep(ctx, userID, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx,
			`WITH old AS (SELECT user_id FROM play_sessions WHERE id = $1 AND ended_at IS NULL),
			 ended AS (UPDATE play_sessions SET ended_at = now(), ended_by = '`+PlayEndedByAdmin+`', ended_by_name = NULLIF($2, '')
			 WHERE ended_at IS NULL AND (id = $1 OR (waits_for = $1 AND took_at IS NULL AND user_id = (SELECT user_id FROM old)))
			 RETURNING id, user_id)
			 SELECT `+tellAccount(`user_id`)+` FROM ended WHERE id = $1`, id, name)
		stopped = err == nil && tag.RowsAffected() == 1
		return err
	})
	if errors.Is(err, ErrAccountDeleted) {
		return false, nil
	}
	return stopped, err
}

// playAsked is when the session o was asked for, on the database's clock, and
// whether its opening is late: a player's, with a session of the player on its
// device asked for since and written already. A download's is never late.
//
// The time is the database's now, less what passed in this process since the
// request arrived. So the openings of every replica are compared on one clock,
// a replica's own playing no part, and it is off only by what this statement
// takes to reach the database.
//
// A session of the device, one that has ended meanwhile too, is a later one
// where it began after this one was asked for, and by now. One whose start
// lies ahead of the database's clock is from before that clock was set back,
// and orders nothing.
func playAsked(ctx context.Context, tx pgx.Tx, userID string, o PlayOpening) (asked time.Time, late bool, err error) {
	var since time.Duration
	if !o.Arrived.IsZero() {
		since = time.Since(o.Arrived)
	}
	err = tx.QueryRow(ctx,
		`SELECT asked.at, $3::boolean AND EXISTS (SELECT 1 FROM play_sessions
		   WHERE user_id = $1 AND device_id = $2 AND kind <> '`+PlayKindDownload+`'
		     AND started_at > asked.at AND started_at <= clock_timestamp())
		 FROM (SELECT clock_timestamp() - $4 * interval '1 second' AS at) AS asked`,
		userID, o.DeviceID, o.Kind != PlayKindDownload, since.Seconds()).Scan(&asked, &late)
	return asked, late, err
}

// OpenPlaySession opens a session of userID's and answers its id, 16 random
// bytes in hex, and when it runs out at the latest. It ends the one the
// person had on the same device, by the person themselves: the player's
// (play or zap) for a player, the download's for a download, so that a
// phone plays while it takes titles along. A player's opening that is late
// (playAsked) is refused with ErrPlaySuperseded, and one of a person with
// MaxStreams with *TooManyStreams where that many count already
// (streamsElsewhere), as a download is at MaxDownloadSessions; then nothing
// is opened or ended. ErrAccountDeleted once the account's deletion has begun.
func (s *Store) OpenPlaySession(ctx context.Context, userID string, o PlayOpening) (id string, expires time.Time, err error) {
	opened, err := s.OpenPlaySessionFrom(ctx, userID, o)
	return opened.ID, opened.Expires, err
}

// OpenPlaySessionFrom is OpenPlaySession that says whether the session waits
// to take over o.From (14.C13): where that is a player of the person's, alive,
// on another device and with the same title (playsFrom), it waits for it, for
// PlayWait; the two count as one for the limit, and an earlier opening that
// waited for the same one ends, by the person themselves. Else it is a
// session like any other.
func (s *Store) OpenPlaySessionFrom(ctx context.Context, userID string, o PlayOpening) (opened PlayOpened, err error) {
	if s == nil || s.p == nil {
		return PlayOpened{}, ErrPlayNoDatabase
	}
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return PlayOpened{}, err
	}
	id, from := hex.EncodeToString(b[:]), ""
	var expires time.Time
	limit := o.MaxStreams
	if o.Kind == PlayKindDownload {
		most := MaxDownloadSessions
		limit = &most
	}
	var full *TooManyStreams
	err = s.asAccount(ctx, userID, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, playLock, userID); err != nil {
			return err
		}
		// Under the lock, so that a later opening is either written and seen
		// here, or comes after this one and ends it. Before the limit: a late
		// opening is not refused for that.
		asked, late, err := playAsked(ctx, tx, userID, o)
		if err != nil {
			return err
		}
		if late {
			return ErrPlaySuperseded
		}
		takes := o.From != "" && o.Kind == PlayKindPlay
		var first []string
		if limit != nil || takes {
			first = append(first, holdOpen)
		}
		for _, sql := range append(first, notAhead(`user_id = $1`), runOut(`user_id = $1`)) {
			if _, err := tx.Exec(ctx, sql, userID); err != nil {
				return err
			}
		}
		from = ""
		if takes {
			is, err := playsFrom(ctx, tx, userID, o)
			if err != nil {
				return err
			}
			if is {
				from = o.From
			}
		}
		if limit != nil {
			streams, err := streamsElsewhere(ctx, tx, userID, o.DeviceID, o.Kind == PlayKindDownload, from)
			if err != nil {
				return err
			}
			if len(streams) >= *limit {
				// No error here: the transaction commits, and with it what
				// notAhead and runOut repaired. Rolled back, a clock set
				// back would hold a gone player's place at every retry.
				full = &TooManyStreams{Limit: *limit, Streams: streams}
				return nil
			}
		}
		if _, err := tx.Exec(ctx,
			`UPDATE play_sessions SET ended_at = now(), ended_by = '`+PlayEndedBySelf+`'
			 WHERE user_id = $1 AND device_id = $2 AND ended_at IS NULL
			   AND (kind = '`+PlayKindDownload+`') = $3`,
			userID, o.DeviceID, o.Kind == PlayKindDownload); err != nil {
			return err
		}
		// One waits for a session: the later ends the earlier, unless that has
		// taken over.
		if from != "" {
			if _, err := tx.Exec(ctx,
				`UPDATE play_sessions SET ended_at = now(), ended_by = '`+PlayEndedBySelf+`'
				 WHERE user_id = $1 AND waits_for = $2 AND took_at IS NULL AND ended_at IS NULL`,
				userID, from); err != nil {
				return err
			}
		}
		// The person's other devices are told of it and of the ends above. A
		// device that is there says whether it is shown; a cast is by the
		// phone it is of.
		return tx.QueryRow(ctx,
			`WITH opened AS (INSERT INTO play_sessions (id, user_id, user_name, kind, item_id, extra_id,
			   device_id, device_name, device_kind, client, max_height, expires_at, started_at, device_shown,
			   waits_for, waits_until)
			 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, now() + $12 * interval '1 second', $13,
			   (SELECT shown FROM devices WHERE user_id = $2 AND device_id = split_part($7::varchar, '/', 1)),
			   NULLIF($14::text, ''), CASE WHEN $14::text <> '' THEN clock_timestamp() + `+waitFor+` END)
			 RETURNING user_id, expires_at)
			 SELECT expires_at, `+tellAccount(`user_id`)+`::text FROM opened`,
			id, userID, o.Name, o.Kind, o.ItemID, o.ExtraID,
			o.DeviceID, o.DeviceName, o.DeviceKind, o.Client, o.MaxHeight, PlaySessionTTL.Seconds(), asked, from).Scan(&expires, nil)
	})
	if err == nil && full != nil {
		err = full
	}
	if err != nil {
		return PlayOpened{}, err
	}
	return PlayOpened{ID: id, Expires: expires, From: from}, nil
}

// BeatPlaySession says userID's session id is alive, and what it plays, but
// for a download's title, which stays (PlayBeat): nil where it is, and how it
// ended where it is not, which a beat does not change. A session there is
// none of (deleted a day after its end, or another person's) ran out.
// ErrAccountDeleted once the account's deletion has begun.
func (s *Store) BeatPlaySession(ctx context.Context, userID, id string, b PlayBeat) (*PlayEnd, error) {
	if s == nil || s.p == nil {
		return nil, ErrPlayNoDatabase
	}
	var end *PlayEnd
	err := s.asAccount(ctx, userID, func(tx pgx.Tx) error {
		said := b.Said
		if said == nil {
			said = map[string]any{}
		}
		// One statement, the other devices told in it. false where it found
		// no session alive.
		beat := func() (bool, error) {
			tag, err := tx.Exec(ctx,
				`WITH beat AS (UPDATE play_sessions SET last_beat_at = now(),
				   state = COALESCE($3, state),
				   item_id = CASE WHEN $4::text IS NULL OR kind = '`+PlayKindDownload+`' THEN item_id ELSE $4 END,
				   extra_id = CASE WHEN $4::text IS NULL OR kind = '`+PlayKindDownload+`' THEN extra_id ELSE $5 END,
				   position_sec = CASE WHEN $6::int IS NOT NULL THEN $6::int WHEN `+playChanged+` THEN NULL ELSE position_sec END,
				   position_at = CASE WHEN $6::int IS NOT NULL THEN now() WHEN `+playChanged+` THEN NULL ELSE position_at END,
				   said = CASE WHEN `+playChanged+` THEN said - ARRAY['durationSec', 'audio', 'subtitle', 'part'] ELSE said END || $8::jsonb,
				   height = COALESCE($7, height),
				   waits_until = CASE WHEN waits_until > now() + `+waitFor+` THEN now() + `+waitFor+` ELSE waits_until END
				 WHERE id = $1 AND user_id = $2 AND `+playAlive+`
				 RETURNING user_id, kind)
				 SELECT CASE WHEN kind = '`+PlayKindPlay+`' THEN `+tellAccount(`user_id`)+`::text END FROM beat`,
				id, userID, b.State, b.ItemID, b.ExtraID, b.PositionSec, b.Height, said)
			return err == nil && tag.RowsAffected() == 1, err
		}
		if beaten, err := beat(); beaten || err != nil {
			return err
		}
		var err error
		if end, err = playEndOf(ctx, tx, userID, id); err != nil || end != nil {
			return err
		}
		// Alive to the second look and not to the first: what kept the row
		// has written, as a take that began in time does, and the beat goes
		// again. Where that one finds nothing alive either, the clock was set
		// back between the two: it was not alive when the beat came.
		beaten, err := beat()
		if err == nil && !beaten {
			end = &PlayEnd{By: PlayEndedByTimeout}
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	return end, nil
}

// EndPlaySession ends userID's session id, by the person themselves: the
// player's own as it leaves, or another of the person's. One that ended
// already, one there is none of and another person's are left as they are.
// ErrAccountDeleted once the account's deletion has begun.
func (s *Store) EndPlaySession(ctx context.Context, userID, id string) error {
	if s == nil || s.p == nil {
		return ErrPlayNoDatabase
	}
	return s.asAccount(ctx, userID, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, runOut(`id = $1 AND user_id = $2`), id, userID); err != nil {
			return err
		}
		_, err := tx.Exec(ctx,
			`WITH ended AS (UPDATE play_sessions SET ended_at = now(), ended_by = '`+PlayEndedBySelf+`'
			 WHERE id = $1 AND user_id = $2 AND ended_at IS NULL RETURNING user_id)
			 SELECT `+tellAccount(`user_id`)+` FROM ended`, id, userID)
		return err
	})
}

// PlaySessionEnd is nil where userID's session id is alive, and how it ended
// where it is not: what a play request that brings the session's pass is
// held to. A session there is none of ran out, and so has every one where
// there is no database.
func (s *Store) PlaySessionEnd(ctx context.Context, userID, id string) (*PlayEnd, error) {
	if s == nil || s.p == nil {
		return &PlayEnd{By: PlayEndedByTimeout}, nil
	}
	return playEndOf(ctx, s.p, userID, id)
}

// rowWaiter is a querier that can also wait for a row and give it back: the
// pool, or a transaction.
type rowWaiter interface {
	querier
	Begin(ctx context.Context) (pgx.Tx, error)
}

// playEndOf is PlaySessionEnd asked of q: one read for a session that is
// alive or has its end written, and the write of its end for one whose time
// ran out.
//
// Where that write wrote nothing, another transaction holds the row or has
// just written it: a take that began before the session's time was over gives
// it more. So the answer then is what the row says once nobody writes it.
func playEndOf(ctx context.Context, q rowWaiter, userID, id string) (*PlayEnd, error) {
	end, ranOut, err := playEndRead(ctx, q, userID, id)
	if err != nil || !ranOut {
		return end, err
	}
	tag, err := q.Exec(ctx, runOut(`id = $1 AND user_id = $2`), id, userID)
	if err != nil {
		return nil, err
	}
	if tag.RowsAffected() == 0 {
		if err := awaitPlayRow(ctx, q, userID, id); err != nil {
			return nil, err
		}
		if end, ranOut, err = playEndRead(ctx, q, userID, id); err != nil || !ranOut {
			return end, err
		}
	}
	return &PlayEnd{By: PlayEndedByTimeout}, nil
}

// playEndRead is one look at userID's session id: how it ended, nil where it
// is alive; ranOut is that its time ran out and its end is not written.
func playEndRead(ctx context.Context, q querier, userID, id string) (end *PlayEnd, ranOut bool, err error) {
	var (
		by, name     *string
		moved, alive bool
	)
	err = q.QueryRow(ctx,
		`SELECT ended_by, ended_by_name, moved_to IS NOT NULL, `+playAlive+` FROM play_sessions WHERE id = $1 AND user_id = $2`,
		id, userID).Scan(&by, &name, &moved, &alive)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return &PlayEnd{By: PlayEndedByTimeout}, false, nil
	case err != nil:
		return nil, false, err
	case moved:
		return &PlayEnd{By: PlayEndedBySelf, Moved: true}, false, nil
	case alive:
		return nil, false, nil
	case by != nil:
		end = &PlayEnd{By: *by}
		if name != nil {
			end.Name = *name
		}
		return end, false, nil
	}
	return nil, true, nil
}

// awaitPlayRow waits until no transaction writes userID's session id, holding
// it FOR SHARE, and gives it back at once, in a transaction of its own (a
// savepoint where q is one): of two that waited and then both write it, each
// would else wait for the other to let go.
func awaitPlayRow(ctx context.Context, q rowWaiter, userID, id string) error {
	tx, err := q.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	_, err = tx.Exec(ctx, `SELECT 1 FROM play_sessions WHERE id = $1 AND user_id = $2 FOR SHARE`, id, userID)
	return err
}

// SweepPlaySessions writes the end of every session whose time ran out, and
// deletes those that ended more than PlayKept ago, of every account. It
// answers how many it deleted. Run at the start and every PlaySweepEvery
// (cmd/server).
func (s *Store) SweepPlaySessions(ctx context.Context) (int64, error) {
	if s == nil || s.p == nil {
		return 0, ErrPlayNoDatabase
	}
	for _, sql := range []string{notAhead(`true`), runOut(`true`)} {
		if _, err := s.p.Exec(ctx, sql); err != nil {
			return 0, err
		}
	}
	tag, err := s.p.Exec(ctx,
		`DELETE FROM play_sessions WHERE ended_at < now() - $1 * interval '1 second'`, PlayKept.Seconds())
	return tag.RowsAffected(), err
}
