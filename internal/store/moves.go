package store

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// Moving a stream (14.C13; people.md, A person's own devices, Moving). A
// second device opens a session of its own with from, the one to take over:
// that session waits for it (waits_for, migration 022), for PlayWait, and the
// two count as one for the limit of streams. A take then ends the old one and
// marks it moved (moved_to).
//
// Whether a waiting session is alive is read from what is written, as every
// session's life is, never from who looked when: it has run out at
// waits_until, unless it has taken over, or the one it waits for had ended
// before that moment.
//
// Locks are taken in one order: the account's (asAccount), the person's lock
// of openings (playLock), then the sessions' rows by their ids (holdOpen),
// and last the row of an old one that has ended (movingOf). No take holds any
// of them while the old device is asked.

const (
	// PlayWait is how long a session opened with from waits to take over.
	PlayWait = 20 * time.Second
	// PlayHandover is how long the old device has to hand over, from the
	// arrival of the take.
	PlayHandover = 2 * time.Second
	// playTakeRoom is how long a waiting session stays at least from the
	// arrival of its take: longer than the take needs.
	playTakeRoom = 5 * time.Second
	// PlayTakeUnderWay is how long after the arrival of a take that asks the
	// old device another one of the same session waits for what that one
	// writes, and asks nothing.
	PlayTakeUnderWay = 2500 * time.Millisecond
	// PlayHandoverAsk is the ask that has a device hand a stream over. It is
	// chino-api's own: no device can ask it.
	PlayHandoverAsk = "handover"
)

// How a take went, as it is counted.
const (
	PlayTakeHandedOver  = "handed_over"
	PlayTakeCountedOn   = "counted_on"
	PlayTakeEndedBefore = "ended_before"
	PlayTakeOtherTitle  = "other_title"
	PlayTakeRefused     = "refused"
)

var (
	// PlayWait and PlayAlive as the statements take them.
	waitFor  = "interval '" + strconv.Itoa(int(PlayWait/time.Second)) + " seconds'"
	aliveFor = "interval '" + aliveSecs + " seconds'"
)

// playLasts is when the player's session of the table or alias t runs out, or
// ran out, if nothing ends it before.
func playLasts(t string) string {
	return `LEAST(` + t + `.expires_at, ` + t + `.last_beat_at + ` + aliveFor + `)`
}

// playPending is that the session t was opened to take another over, and has
// not.
func playPending(t string) string {
	return `(` + t + `.waits_for IS NOT NULL AND ` + t + `.took_at IS NULL)`
}

// playOutlived is that the one t waits for had not ended before t stopped
// waiting.
func playOutlived(t string) string {
	return `EXISTS (SELECT 1 FROM play_sessions o WHERE o.id = ` + t + `.waits_for AND o.user_id = ` + t + `.user_id
		AND COALESCE(o.ended_at, ` + playLasts("o") + `) >= ` + t + `.waits_until)`
}

// playForfeit is that t was not taken over in time: it has run out by that.
func playForfeit(t string) string {
	return `(` + playPending(t) + ` AND ` + t + `.waits_until <= now() AND ` + playOutlived(t) + `)`
}

// playWaits is that t waits to take over, the one it waits for alive, and that
// one as and says where and is not "": two such are one stream.
func playWaits(t, and string) string {
	return `(` + playPending(t) + ` AND EXISTS (SELECT 1 FROM play_sessions o WHERE o.id = ` + t + `.waits_for AND o.user_id = ` + t + `.user_id
		AND o.ended_at IS NULL AND o.expires_at > now() AND o.last_beat_at > now() - ` + aliveFor + and + `))`
}

// PlayTaken is what a take answers with: where the new device goes on, nil
// where the old one never said, and whether it plays or stays paused there.
type PlayTaken struct {
	PositionSec *int
	State       string
}

// PlayHandOver is the old device of a take, to be asked: the device (for a
// cast the phone that casts), the connection of the device that takes over,
// "" where that is not known or not shown, and what it is asked about.
type PlayHandOver struct {
	To      Device
	From    string
	ItemID  string
	ExtraID *string
	Cast    bool
}

// PlayTake is what a step of a take leaves. One of the fields is set but for
// Outcome: the take is done (Taken); or refused: the session that takes over
// has ended (Ended), does not wait for that one (NotWaiting), or the old one
// plays another title (OtherTitle); or the old device is to be asked (Ask), or
// another take of the session is under way, for at most Wait. After the last
// two comes FinishPlayTake.
type PlayTake struct {
	Taken      *PlayTaken
	Ended      *PlayEnd
	NotWaiting bool
	OtherTitle bool
	Ask        *PlayHandOver
	Wait       time.Duration
	// Outcome is what the step counts as; "" for none: a repeat, or a step
	// that is not the take's last.
	Outcome string
}

// taking is the session that takes over, as a step of its take reads it.
type taking struct {
	alive     bool
	waitsFor  *string
	took      bool
	position  *int
	state     *string
	itemID    string
	extraID   *string
	deviceID  string
	firstAt   *time.Time
	underLeft float64
}

// moving is the session a take takes over, as a step reads it.
type moving struct {
	alive      bool
	ended      bool
	itemID     string
	extraID    *string
	deviceID   string
	state      *string
	position   *int
	positionAt *time.Time
	age        float64
	said       PlaySaid
	startedAt  time.Time
}

// takingOf reads userID's session id that takes over; nil for none.
func takingOf(ctx context.Context, tx pgx.Tx, userID, id string) (*taking, error) {
	var t taking
	err := tx.QueryRow(ctx,
		`SELECT `+playAlive+`, waits_for, took_at IS NOT NULL, took_position, took_state, item_id, extra_id, device_id, take_first_at,
		   CASE WHEN take_at <= clock_timestamp()
		     THEN extract(epoch FROM take_at + $3 * interval '1 second' - clock_timestamp()) ELSE 0 END::float8
		 FROM play_sessions WHERE id = $1 AND user_id = $2`, id, userID, PlayTakeUnderWay.Seconds()).
		Scan(&t.alive, &t.waitsFor, &t.took, &t.position, &t.state, &t.itemID, &t.extraID, &t.deviceID, &t.firstAt, &t.underLeft)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return &t, err
}

// movingOf reads userID's session id that is taken over, and holds its row,
// also where it has ended (holdOpen holds the open ones): a place being saved
// with it holds it too, so it is waited for, and the take reads it. That
// can't deadlock: a save takes its titles' locks first and the session's row
// last, and a take takes no title's lock. nil for none.
func movingOf(ctx context.Context, tx pgx.Tx, userID, id string) (*moving, error) {
	var (
		m    moving
		said []byte
	)
	err := tx.QueryRow(ctx,
		`SELECT `+playAlive+`, ended_at IS NOT NULL, item_id, extra_id, device_id, state, position_sec, position_at,
		   COALESCE(extract(epoch FROM now() - position_at), 0)::float8, said, started_at
		 FROM play_sessions WHERE id = $1 AND user_id = $2 FOR UPDATE`, id, userID).
		Scan(&m.alive, &m.ended, &m.itemID, &m.extraID, &m.deviceID, &m.state, &m.position, &m.positionAt, &m.age, &said, &m.startedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &m, json.Unmarshal(said, &m.said)
}

// sameTitle is that two sessions have one title: the item and the extra.
func sameTitle(item string, extra *string, other string, otherExtra *string) bool {
	return item == other && (extra == nil) == (otherExtra == nil) && (extra == nil || *extra == *otherExtra)
}

// takeStep runs step for a take of userID's in a transaction under the
// person's lock, with their open sessions held and those that ran out ended.
func (s *Store) takeStep(ctx context.Context, userID string, step func(tx pgx.Tx) error) error {
	return s.asAccount(ctx, userID, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, playLock, userID); err != nil {
			return err
		}
		for _, sql := range []string{holdOpen, notAhead(`user_id = $1`), runOut(`user_id = $1`)} {
			if _, err := tx.Exec(ctx, sql, userID); err != nil {
				return err
			}
		}
		return step(tx)
	})
}

// BeginPlayTake is the first step of a take that arrived at arrived: userID's
// session own takes over their session old. It is done at once where the old
// device is not asked: it has ended, is not connected or can't hand over.
func (s *Store) BeginPlayTake(ctx context.Context, userID, own, old string, arrived time.Time) (PlayTake, error) {
	if s == nil || s.p == nil {
		return PlayTake{}, ErrPlayNoDatabase
	}
	var out PlayTake
	err := s.takeStep(ctx, userID, func(tx pgx.Tx) error {
		t, m, done, err := takeOf(ctx, tx, userID, own, old, false, &out)
		if err != nil || done {
			return err
		}
		// The old one has ended before the take: nothing is asked.
		if m.ended || !m.alive {
			return finishTake(ctx, tx, userID, own, old, t, m, nil, &out)
		}
		// The time for this take, and the state the old one is in before it is
		// asked: what it says while it hands over is not read.
		since := time.Since(arrived).Seconds()
		var at time.Time
		err = tx.QueryRow(ctx,
			`UPDATE play_sessions SET
			   waits_until = GREATEST(waits_until, clock_timestamp() - $3 * interval '1 second' + $4 * interval '1 second'),
			   take_first_at = COALESCE(take_first_at, clock_timestamp() - $3 * interval '1 second'),
			   take_at = CASE WHEN $5 THEN take_at ELSE clock_timestamp() - $3 * interval '1 second' END,
			   took_state = COALESCE(took_state, $6)
			 WHERE id = $1 AND user_id = $2 RETURNING take_first_at`,
			own, userID, since, playTakeRoom.Seconds(), t.underLeft > 0, playedState(m.state)).Scan(&at)
		if err != nil {
			return err
		}
		t.firstAt = &at
		if t.state == nil {
			state := playedState(m.state)
			t.state = &state
		}
		if t.underLeft > 0 {
			out.Wait = min(time.Duration(t.underLeft*float64(time.Second)), PlayTakeUnderWay)
			return nil
		}
		to, err := connectedDevice(ctx, tx, userID, m.deviceID)
		if err != nil {
			return err
		}
		if to == nil || !slices.Contains(to.Can, PlayHandoverAsk) {
			return finishTake(ctx, tx, userID, own, old, t, m, nil, &out)
		}
		asker, err := connectedDevice(ctx, tx, userID, t.deviceID)
		if err != nil {
			return err
		}
		from := ""
		if asker != nil && asker.Shown {
			from = asker.Conn
		}
		out.Ask = &PlayHandOver{To: *to, From: from, ItemID: m.itemID, ExtraID: m.extraID, Cast: strings.HasSuffix(m.deviceID, "/cast")}
		return nil
	})
	if err != nil {
		return PlayTake{}, err
	}
	return out, nil
}

// FinishPlayTake is the last step of a take that did not end in its first:
// answer is what the old device said when it was asked, nil where it said
// nothing or was not asked. Everything is read again.
func (s *Store) FinishPlayTake(ctx context.Context, userID, own, old string, answer *DeviceAnswer) (PlayTake, error) {
	if s == nil || s.p == nil {
		return PlayTake{}, ErrPlayNoDatabase
	}
	var out PlayTake
	err := s.takeStep(ctx, userID, func(tx pgx.Tx) error {
		handed := answer != nil && answer.Done
		t, m, done, err := takeOf(ctx, tx, userID, own, old, handed, &out)
		if err != nil {
			return err
		}
		if done {
			// The new one has ended while the old device was asked: an old
			// device that handed over has closed its player all the same,
			// and its session holds no place.
			closed := handed && out.Ended != nil
			if closed && t != nil && t.waitsFor != nil && *t.waitsFor == old {
				at, state := handedOver(answer)
				return moveOld(ctx, tx, userID, own, old, at, state)
			}
			return nil
		}
		return finishTake(ctx, tx, userID, own, old, t, m, answer, &out)
	})
	if err != nil {
		return PlayTake{}, err
	}
	return out, nil
}

// PlayTakeWritten reports whether the take of userID's session own has been
// written, one way or the other: it has taken over, or has ended. One read,
// on a connection of the pool's that is given back at once.
func (s *Store) PlayTakeWritten(ctx context.Context, userID, own string) (bool, error) {
	if s == nil || s.p == nil {
		return false, ErrPlayNoDatabase
	}
	var written bool
	err := s.p.QueryRow(ctx, `SELECT took_at IS NOT NULL OR ended_at IS NOT NULL FROM play_sessions WHERE id = $1 AND user_id = $2`,
		own, userID).Scan(&written)
	if errors.Is(err, pgx.ErrNoRows) {
		return true, nil
	}
	return written, err
}

// takeOf is what every step of a take looks at first, in the order the
// answers go: done is that out has the step's end. handed is that the old
// device has handed over, asked about the take's title.
func takeOf(ctx context.Context, tx pgx.Tx, userID, own, old string, handed bool, out *PlayTake) (t *taking, m *moving, done bool, err error) {
	if t, err = takingOf(ctx, tx, userID, own); err != nil {
		return nil, nil, false, err
	}
	if t == nil || !t.alive {
		if out.Ended, err = playEndOf(ctx, tx, userID, own); err != nil {
			return t, nil, false, err
		}
		if out.Ended == nil {
			out.Ended = &PlayEnd{By: PlayEndedByTimeout}
		}
		out.Outcome = PlayTakeRefused
		return t, nil, true, nil
	}
	if t.waitsFor == nil || *t.waitsFor != old {
		out.NotWaiting, out.Outcome = true, PlayTakeRefused
		return t, nil, true, nil
	}
	if t.took {
		out.Taken = &PlayTaken{PositionSec: t.position, State: playedState(t.state)}
		return t, nil, true, nil
	}
	if m, err = movingOf(ctx, tx, userID, old); err != nil {
		return t, nil, false, err
	}
	// The one waited for is kept a day after its end, and a session lasts six
	// hours: it is there.
	if m == nil {
		return t, nil, false, errors.New("the session that is waited for is not there")
	}
	// One that handed over has given the stream up, and one that has ended
	// plays nothing, whatever title either has by now: the take goes on
	// (finishTake).
	if m.alive && !handed && !sameTitle(t.itemID, t.extraID, m.itemID, m.extraID) {
		out.OtherTitle, out.Outcome = true, PlayTakeOtherTitle
		_, err = tx.Exec(ctx,
			`WITH ended AS (UPDATE play_sessions SET ended_at = now(), ended_by = '`+PlayEndedBySelf+`'
			 WHERE id = $1 AND user_id = $2 AND ended_at IS NULL RETURNING user_id)
			 SELECT `+tellAccount(`user_id`)+` FROM ended`, own, userID)
		return t, m, true, err
	}
	return t, m, false, nil
}

// handedOver is where a device that handed over said it was, and its state;
// nil where it did not say.
func handedOver(answer *DeviceAnswer) (position *int, state *string) {
	if answer.State != nil {
		played := playedState(answer.State)
		state = &played
	}
	return answer.PositionSec, state
}

// finishTake ends the old session and writes on the new one that it has taken
// over, and at what.
func finishTake(ctx context.Context, tx pgx.Tx, userID, own, old string, t *taking, m *moving, answer *DeviceAnswer, out *PlayTake) error {
	handed := answer != nil && answer.Done
	// Where the old one has another title than the take's (takeOf lets that
	// pass where it has handed over or ended), what its row says is of that
	// one: neither its position nor its state counts.
	other := !sameTitle(t.itemID, t.extraID, m.itemID, m.extraID)
	var position *int
	// noted is the state before the old device was asked.
	noted := playedState(t.state)
	if t.state == nil && !other {
		noted = playedState(m.state)
	}
	state := noted
	// The state it handed over with counts whether it said a place or not.
	if handed && answer.State != nil {
		state = playedState(answer.State)
	}
	switch {
	case handed && answer.PositionSec != nil:
		position = answer.PositionSec
		out.Outcome = PlayTakeHandedOver
	default:
		ended := m.ended || !m.alive
		to, err := connectedDevice(ctx, tx, userID, m.deviceID)
		if err != nil {
			return err
		}
		if position, err = placeOf(ctx, tx, userID, t, m, other, !ended && to != nil); err != nil {
			return err
		}
		switch {
		case handed:
			out.Outcome = PlayTakeHandedOver
		case ended:
			out.Outcome = PlayTakeEndedBefore
		default:
			out.Outcome = PlayTakeCountedOn
		}
	}
	out.Taken = &PlayTaken{PositionSec: position, State: state}
	// One that went on to another title and ended without handing over is
	// left as it ended, not marked moved: a late place of that title is to be
	// written.
	if !other || handed {
		var saidAt *int
		var saidState *string
		if handed {
			saidAt, saidState = position, &state
		}
		if err := moveOld(ctx, tx, userID, own, old, saidAt, saidState); err != nil {
			return err
		}
	}
	_, err := tx.Exec(ctx,
		`UPDATE play_sessions SET took_at = now(), took_position = $3, took_state = $4 WHERE id = $1 AND user_id = $2`,
		own, userID, position, state)
	return err
}

// placeOf is where the new device goes on where the old one said no place,
// nil where nothing says one; other is that the old one has another title by
// now, there that it has not ended and its device is connected. An extra has
// no saved place.
func placeOf(ctx context.Context, tx pgx.Tx, userID string, t *taking, m *moving, other, there bool) (*int, error) {
	saved := func(since time.Time) (*int, error) {
		if t.extraID != nil {
			return nil, nil
		}
		return savedSince(ctx, tx, userID, t.itemID, since)
	}
	switch {
	case other:
		// Saved since the take began, else since that session did: there is
		// one row an item, so the second says both.
		return saved(m.startedAt)
	case there:
		// It was asked to save its place as the take began. Else it is where
		// it last said, by now. A beat's place stays before an older saved
		// one; where it never said one, the place it saved counts, as it is.
		if t.firstAt != nil {
			if position, err := saved(*t.firstAt); position != nil || err != nil {
				return position, err
			}
		}
		if position := countedOn(m); position != nil {
			return position, nil
		}
		return saved(m.startedAt)
	}
	// The later of what it last said and a place saved since, not counted on.
	since := m.startedAt
	if m.positionAt != nil {
		since = *m.positionAt
	}
	if position, err := saved(since); position != nil || err != nil {
		return position, err
	}
	return m.position, nil
}

// moveOld ends userID's session old, where it has not ended, and marks it
// moved to the session own, with what its device handed over where it did.
// That is of own's title: a row that has another one by now keeps its
// position and state. One an admin stopped stays as that left it. The
// person's devices are told.
func moveOld(ctx context.Context, tx pgx.Tx, userID, own, old string, position *int, state *string) error {
	const same = `(o.item_id, o.extra_id) IS NOT DISTINCT FROM (n.item_id, n.extra_id)`
	_, err := tx.Exec(ctx,
		`WITH moved AS (UPDATE play_sessions o SET ended_at = COALESCE(o.ended_at, now()), ended_by = COALESCE(o.ended_by, '`+PlayEndedBySelf+`'),
		   moved_to = $3,
		   position_sec = CASE WHEN `+same+` THEN COALESCE($4::int, o.position_sec) ELSE o.position_sec END,
		   position_at = CASE WHEN $4::int IS NOT NULL AND `+same+` THEN now() ELSE o.position_at END,
		   state = CASE WHEN `+same+` THEN COALESCE($5, o.state) ELSE o.state END
		 FROM play_sessions n
		 WHERE o.id = $1 AND o.user_id = $2 AND n.id = $3 AND n.user_id = $2
		   AND o.ended_by IS DISTINCT FROM '`+PlayEndedByAdmin+`' RETURNING o.user_id)
		 SELECT `+tellAccount(`user_id`)+` FROM moved`, old, userID, own, position, state)
	return err
}

// connectedDevice is userID's device that is connected and plays the session
// of the device id deviceID, a cast's by its phone; nil for none.
func connectedDevice(ctx context.Context, tx pgx.Tx, userID, deviceID string) (*Device, error) {
	id, _, _ := strings.Cut(deviceID, "/")
	d := Device{ID: id}
	err := tx.QueryRow(ctx,
		`SELECT instance, conn, can, shown FROM devices WHERE user_id = $1 AND device_id = $2 AND closed_at IS NULL AND `+deviceHere,
		userID, id).Scan(&d.Instance, &d.Conn, &d.Can, &d.Shown)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &d, nil
}

// savedSince is the position userID's place for the item was saved at after
// since; nil where none was.
func savedSince(ctx context.Context, tx pgx.Tx, userID, itemID string, since time.Time) (*int, error) {
	var position int
	err := tx.QueryRow(ctx,
		`SELECT position_sec FROM playback_progress WHERE user_id = $1 AND item_id = $2 AND updated_at > $3::timestamptz`,
		userID, itemID, since).Scan(&position)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &position, nil
}

// countedOn is where a device that said nothing is by now: the position it
// last said, and while it was playing or loading the time since, at its speed,
// at most the title's length. nil where it never said one.
func countedOn(m *moving) *int {
	if m.position == nil {
		return nil
	}
	at := float64(*m.position)
	if m.state != nil && (*m.state == "playing" || *m.state == PlayStateLoading) {
		rate := 1.0
		if m.said.Rate != nil {
			rate = *m.said.Rate
		}
		at += math.Max(m.age, 0) * rate
	}
	if d := m.said.DurationSec; d != nil && *d > 0 {
		at = math.Min(at, float64(*d))
	}
	position := int(math.Min(at, math.MaxInt32))
	return &position
}

// playedState is the state a take answers with for a player's: paused, or
// playing, which a player that loads is too, and one that never said.
func playedState(state *string) string {
	if state != nil && *state == "paused" {
		return "paused"
	}
	return "playing"
}
