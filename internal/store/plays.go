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
// known.
type PlayEnd struct {
	By   string
	Name string
}

// aliveSecs is PlayAlive as the statements take it.
var aliveSecs = strconv.Itoa(int(PlayAlive / time.Second))

// playAlive is the condition of a session that is alive; none of its columns
// but ended_at is ever NULL, so its negation is a session that is not.
var playAlive = `(ended_at IS NULL AND expires_at > now()
	AND (kind = '` + PlayKindDownload + `' OR last_beat_at > now() - interval '` + aliveSecs + ` seconds'))`

// runOut is the statement that writes the end of the sessions which matches
// takes and whose time ran out: when it did, and by a timeout. It passes
// over a row another transaction holds and so never waits for one: that
// transaction ends it, deletes it, or leaves it to the next look.
func runOut(matches string) string {
	return `UPDATE play_sessions SET ended_by = '` + PlayEndedByTimeout + `',
		ended_at = CASE WHEN kind = '` + PlayKindDownload + `' THEN expires_at
			ELSE LEAST(expires_at, last_beat_at + interval '` + aliveSecs + ` seconds') END
	 WHERE id IN (SELECT id FROM play_sessions
		WHERE ` + matches + ` AND ended_at IS NULL AND NOT ` + playAlive + `
		FOR UPDATE SKIP LOCKED)`
}

// notAhead is the statement that takes back the last beat of the sessions
// which matches takes where it lies ahead of the database's clock, which was
// set back since: without it such a session, its player gone, would be
// alive for as long as the clock went back, and 90 seconds more.
func notAhead(matches string) string {
	return `UPDATE play_sessions SET last_beat_at = now()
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
// for a player's opening, and downloads for a download's.
func streamsElsewhere(ctx context.Context, tx pgx.Tx, userID, deviceID string, download bool) ([]PlaySession, error) {
	return playSessions(ctx, tx,
		`user_id = $1 AND device_id <> $2 AND (kind = '`+PlayKindDownload+`') = $3 AND `+playAlive, userID, deviceID, download)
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
// player is told by whom (BeatPlaySession, PlaySessionEnd).
func (s *Store) StopPlaySession(ctx context.Context, id, name string) (*PlayEnd, error) {
	if s == nil || s.p == nil {
		return nil, ErrPlayNoDatabase
	}
	// One whose time ran out ended by that, not by the admin.
	if _, err := s.p.Exec(ctx, runOut(`id = $1`), id); err != nil {
		return nil, err
	}
	tag, err := s.p.Exec(ctx,
		`WITH ended AS (UPDATE play_sessions SET ended_at = now(), ended_by = '`+PlayEndedByAdmin+`', ended_by_name = NULLIF($2, '')
		 WHERE id = $1 AND ended_at IS NULL RETURNING user_id)
		 SELECT `+tellAccount(`user_id`)+` FROM ended`, id, name)
	if err != nil || tag.RowsAffected() == 1 {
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
	if s == nil || s.p == nil {
		return "", time.Time{}, ErrPlayNoDatabase
	}
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", time.Time{}, err
	}
	id = hex.EncodeToString(b[:])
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
		var first []string
		if limit != nil {
			first = append(first, holdOpen)
		}
		for _, sql := range append(first, notAhead(`user_id = $1`), runOut(`user_id = $1`)) {
			if _, err := tx.Exec(ctx, sql, userID); err != nil {
				return err
			}
		}
		if limit != nil {
			streams, err := streamsElsewhere(ctx, tx, userID, o.DeviceID, o.Kind == PlayKindDownload)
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
		// The person's other devices are told of it and of the end above. A
		// device that is there says whether it is shown; a cast is by the
		// phone it is of.
		return tx.QueryRow(ctx,
			`WITH opened AS (INSERT INTO play_sessions (id, user_id, user_name, kind, item_id, extra_id,
			   device_id, device_name, device_kind, client, max_height, expires_at, started_at, device_shown)
			 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, now() + $12 * interval '1 second', $13,
			   (SELECT shown FROM devices WHERE user_id = $2 AND device_id = split_part($7::varchar, '/', 1)))
			 RETURNING user_id, expires_at)
			 SELECT expires_at, `+tellAccount(`user_id`)+`::text FROM opened`,
			id, userID, o.Name, o.Kind, o.ItemID, o.ExtraID,
			o.DeviceID, o.DeviceName, o.DeviceKind, o.Client, o.MaxHeight, PlaySessionTTL.Seconds(), asked).Scan(&expires, nil)
	})
	if err == nil && full != nil {
		err = full
	}
	if err != nil {
		return "", time.Time{}, err
	}
	return id, expires, nil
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
		// One statement, the other devices told in it.
		tag, err := tx.Exec(ctx,
			`WITH beat AS (UPDATE play_sessions SET last_beat_at = now(),
			   state = COALESCE($3, state),
			   item_id = CASE WHEN $4::text IS NULL OR kind = '`+PlayKindDownload+`' THEN item_id ELSE $4 END,
			   extra_id = CASE WHEN $4::text IS NULL OR kind = '`+PlayKindDownload+`' THEN extra_id ELSE $5 END,
			   position_sec = CASE WHEN $6::int IS NOT NULL THEN $6::int WHEN `+playChanged+` THEN NULL ELSE position_sec END,
			   position_at = CASE WHEN $6::int IS NOT NULL THEN now() WHEN `+playChanged+` THEN NULL ELSE position_at END,
			   said = CASE WHEN `+playChanged+` THEN said - ARRAY['durationSec', 'audio', 'subtitle', 'part'] ELSE said END || $8::jsonb,
			   height = COALESCE($7, height)
			 WHERE id = $1 AND user_id = $2 AND `+playAlive+`
			 RETURNING user_id, kind)
			 SELECT CASE WHEN kind = '`+PlayKindPlay+`' THEN `+tellAccount(`user_id`)+`::text END FROM beat`,
			id, userID, b.State, b.ItemID, b.ExtraID, b.PositionSec, b.Height, said)
		if err != nil || tag.RowsAffected() == 1 {
			return err
		}
		end, err = playEndOf(ctx, tx, userID, id)
		if err == nil && end == nil {
			// Alive to the second look and not to the first: the clock was
			// set back between them. It was not alive when the beat came.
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

// playEndOf is PlaySessionEnd asked of q: one read for a session that is
// alive or has ended, and the write of its end for one whose time ran out.
func playEndOf(ctx context.Context, q querier, userID, id string) (*PlayEnd, error) {
	var (
		by, name *string
		alive    bool
	)
	err := q.QueryRow(ctx,
		`SELECT ended_by, ended_by_name, `+playAlive+` FROM play_sessions WHERE id = $1 AND user_id = $2`,
		id, userID).Scan(&by, &name, &alive)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return &PlayEnd{By: PlayEndedByTimeout}, nil
	case err != nil:
		return nil, err
	case alive:
		return nil, nil
	case by != nil:
		end := &PlayEnd{By: *by}
		if name != nil {
			end.Name = *name
		}
		return end, nil
	}
	if _, err := q.Exec(ctx, runOut(`id = $1 AND user_id = $2`), id, userID); err != nil {
		return nil, err
	}
	return &PlayEnd{By: PlayEndedByTimeout}, nil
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
