package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// "This is the wrong movie" (6.C32, K.C52; migration 023): who says it stays
// here, and the catalog is told how many. A word is of the match the title had
// and of the last answer to that match; once either is another, it has ended.
//
// Locks are taken in one order: the account's, its wrong_presses, the titles'
// wrong_titles by their ids, their wrong_words.

const (
	// WrongPresses is how many times an account may say it or take it back
	// within WrongPressesIn.
	WrongPresses   = 20
	WrongPressesIn = 10 * time.Minute
	// WrongKept is how long an ended word is kept.
	WrongKept = 30 * 24 * time.Hour
	// wrongRetry is when a number the catalog did not take is told again.
	wrongRetry = time.Minute
	// wrongSeqMost is the highest seq of the catalog's that a title goes on from:
	// far below the 2^53 the catalog takes, so that no title comes there.
	wrongSeqMost = int64(1) << 52
)

// WrongMatch is which match a title has and when it was last answered, nil for
// never, as katalog-api says it. Of is whose match it is: the title, an episode's
// series.
type WrongMatch struct {
	Of       string
	Revision int
	At       *time.Time
}

// Same reports whether m is o, to the microsecond the database keeps.
func (m WrongMatch) Same(o WrongMatch) bool {
	return m.Of == o.Of && m.Revision == o.Revision && (m.At == nil) == (o.At == nil) &&
		(m.At == nil || m.At.Truncate(time.Microsecond).Equal(o.At.Truncate(time.Microsecond)))
}

// TooManyWrong refuses an account's word past WrongPresses: the next is taken
// after RetryAfter.
type TooManyWrong struct{ RetryAfter time.Duration }

func (e *TooManyWrong) Error() string {
	return fmt.Sprintf("more than %d words in %s", WrongPresses, WrongPressesIn)
}

// SayWrong keeps that userID says the title itemID, whose match is m, is the
// wrong one. Said again of the same match it changes nothing.
func (s *Store) SayWrong(ctx context.Context, userID, itemID string, m WrongMatch) error {
	return s.wrongWord(ctx, userID, func(tx pgx.Tx) error {
		// The row is there and held before the word is looked at.
		if _, err := tx.Exec(ctx, `INSERT INTO wrong_titles (item_id, match_of, revision, answered_at) VALUES ($1, $2, $3, $4)
			ON CONFLICT (item_id) DO UPDATE SET item_id = excluded.item_id`, itemID, m.Of, m.Revision, m.At); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `INSERT INTO wrong_words AS w (user_id, item_id, match_of, revision, answered_at) VALUES ($1, $2, $3, $4, $5)
			ON CONFLICT (user_id, item_id) DO UPDATE SET match_of = excluded.match_of, revision = excluded.revision,
				answered_at = excluded.answered_at, said_at = now(), ended_at = NULL
			WHERE w.ended_at IS NOT NULL OR (w.match_of, w.revision) <> (excluded.match_of, excluded.revision)
				OR w.answered_at IS DISTINCT FROM excluded.answered_at`,
			userID, itemID, m.Of, m.Revision, m.At)
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE wrong_titles SET seq = seq + 1, next_at = now(), match_of = $2, revision = $3, answered_at = $4
			WHERE item_id = $1`, itemID, m.Of, m.Revision, m.At)
		return err
	})
}

// TakeBackWrong deletes userID's word of the title itemID; none is no error.
func (s *Store) TakeBackWrong(ctx context.Context, userID, itemID string) error {
	return s.wrongWord(ctx, userID, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT 1 FROM wrong_titles WHERE item_id = $1 FOR UPDATE`, itemID); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `DELETE FROM wrong_words WHERE user_id = $1 AND item_id = $2`, userID, itemID)
		return err
	})
}

// wrongWord runs change for userID as every write of theirs (asAccount), counted
// against the limit (TooManyWrong), and has the catalog told once it is
// committed.
func (s *Store) wrongWord(ctx context.Context, userID string, change func(pgx.Tx) error) error {
	if userID == "" {
		return errors.New("no subject")
	}
	err := s.asAccount(ctx, userID, func(tx pgx.Tx) error {
		if err := wrongPress(ctx, tx, userID); err != nil {
			return err
		}
		return change(tx)
	})
	if err == nil {
		s.wrongTold()
	}
	return err
}

// wrongPress counts one press of userID's, or refuses it.
func wrongPress(ctx context.Context, tx pgx.Tx, userID string) error {
	if _, err := tx.Exec(ctx, `INSERT INTO wrong_presses (user_id, at) VALUES ($1, '{}')
		ON CONFLICT (user_id) DO UPDATE SET user_id = excluded.user_id`, userID); err != nil {
		return err
	}
	var n int
	var wait *float64
	if err := tx.QueryRow(ctx, `SELECT count(*), extract(epoch FROM min(p) + $2::bigint * interval '1 second' - now())::float8
		FROM wrong_presses, unnest(at) p WHERE user_id = $1 AND p > now() - $2::bigint * interval '1 second'`,
		userID, int64(WrongPressesIn/time.Second)).Scan(&n, &wait); err != nil {
		return err
	}
	if n >= WrongPresses {
		return &TooManyWrong{RetryAfter: max(time.Duration(*wait*float64(time.Second)), time.Second)}
	}
	_, err := tx.Exec(ctx, `UPDATE wrong_presses SET at = array(SELECT p FROM unnest(at) p
			WHERE p > now() - $2::bigint * interval '1 second') || now() WHERE user_id = $1`,
		userID, int64(WrongPressesIn/time.Second))
	return err
}

// WrongWords are the matches userID's words of the titles ids are of, by title;
// one they said nothing of is not in it.
func (s *Store) WrongWords(ctx context.Context, userID string, ids []string) (map[string]WrongMatch, error) {
	rows, err := s.p.Query(ctx, `SELECT item_id, match_of, revision, answered_at FROM wrong_words
		WHERE user_id = $1 AND item_id = ANY($2::text[])`, userID, ids)
	if err != nil {
		return nil, err
	}
	out := map[string]WrongMatch{}
	var id string
	var m WrongMatch
	_, err = pgx.ForEachRow(rows, []any{&id, &m.Of, &m.Revision, &m.At}, func() error {
		out[id] = m
		return nil
	})
	return out, err
}

// WrongNumber is what the catalog is told of a title.
type WrongNumber struct {
	ItemID string
	Seq    int64
	Match  WrongMatch
	Count  int
}

// WrongChanged is ready after words changed here, once for any number of them.
func (s *Store) WrongChanged() <-chan struct{} { return s.wrong }

func (s *Store) wrongTold() {
	select {
	case s.wrong <- struct{}{}:
	default:
	}
}

// NextWrong is the next number the catalog is to be told; false where none is
// due. Whoever takes it has wrongRetry to say what became of it: no lock is
// held meanwhile, and the number's Seq says which of two is the later.
func (s *Store) NextWrong(ctx context.Context) (n WrongNumber, due bool, err error) {
	err = pgx.BeginTxFunc(ctx, s.p, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `UPDATE wrong_titles SET next_at = now() + $1::bigint * interval '1 second'
			WHERE item_id = (SELECT item_id FROM wrong_titles WHERE seq > sent AND next_at <= now()
				ORDER BY next_at LIMIT 1 FOR UPDATE SKIP LOCKED)
			RETURNING item_id, seq, match_of, revision, answered_at`, int64(wrongRetry/time.Second)).
			Scan(&n.ItemID, &n.Seq, &n.Match.Of, &n.Match.Revision, &n.Match.At)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		due = true
		// Counted in a statement of its own, which sees what was committed
		// before the row was held.
		return tx.QueryRow(ctx, `SELECT count(*) FROM wrong_words
			WHERE item_id = $1 AND match_of = $2 AND revision = $3 AND answered_at IS NOT DISTINCT FROM $4`,
			n.ItemID, n.Match.Of, n.Match.Revision, n.Match.At).Scan(&n.Count)
	})
	return n, due && err == nil, err
}

// ofWrong runs change with n's title held, where nothing changed it since n was
// taken.
func (s *Store) ofWrong(ctx context.Context, n WrongNumber, change func(pgx.Tx) error) error {
	return pgx.BeginTxFunc(ctx, s.p, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		var seq int64
		err := tx.QueryRow(ctx, `SELECT seq FROM wrong_titles WHERE item_id = $1 FOR UPDATE`, n.ItemID).Scan(&seq)
		if errors.Is(err, pgx.ErrNoRows) || err == nil && seq != n.Seq {
			return nil
		}
		if err != nil {
			return err
		}
		return change(tx)
	})
}

// WrongTaken: the catalog has n. The words of another match or of before its
// last answer end; a title nobody has a word of is forgotten.
func (s *Store) WrongTaken(ctx context.Context, n WrongNumber) error {
	return s.ofWrong(ctx, n, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `UPDATE wrong_titles SET sent = seq, told_at = now() WHERE item_id = $1`, n.ItemID); err != nil {
			return err
		}
		if err := endWrong(ctx, tx, n.ItemID, n.Match); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `DELETE FROM wrong_titles WHERE item_id = $1
			AND NOT EXISTS (SELECT 1 FROM wrong_words WHERE item_id = $1)`, n.ItemID)
		return err
	})
}

// WrongMatchChanged: the catalog refused n, as the title's match is now.
func (s *Store) WrongMatchChanged(ctx context.Context, n WrongNumber, now WrongMatch) error {
	return s.ofWrong(ctx, n, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `UPDATE wrong_titles SET seq = seq + 1, next_at = now(), match_of = $2, revision = $3, answered_at = $4
			WHERE item_id = $1`, n.ItemID, now.Of, now.Revision, now.At); err != nil {
			return err
		}
		return endWrong(ctx, tx, n.ItemID, now)
	})
}

// endWrong ends the words of itemID that are not of m: with the answer where one
// was given, else now. A word that is of m has not ended.
func endWrong(ctx context.Context, tx pgx.Tx, itemID string, m WrongMatch) error {
	_, err := tx.Exec(ctx, `UPDATE wrong_words SET ended_at = CASE
				WHEN match_of = $2 AND revision = $3 AND answered_at IS NOT DISTINCT FROM $4 THEN NULL
				WHEN match_of = $2 AND revision = $3 THEN COALESCE($4::timestamptz, now())
				ELSE now() END
			WHERE item_id = $1 AND (ended_at IS NULL) <> (match_of = $2 AND revision = $3 AND answered_at IS NOT DISTINCT FROM $4)`,
		itemID, m.Of, m.Revision, m.At)
	return err
}

// WrongOlder: the catalog refused n, as it has the later number seq, of before
// this database's. One past wrongSeqMost is none a title came to: n stays due
// until the catalog, a day after it was last told that one, takes any.
func (s *Store) WrongOlder(ctx context.Context, n WrongNumber, seq int64) error {
	if seq > wrongSeqMost {
		return nil
	}
	_, err := s.p.Exec(ctx, `UPDATE wrong_titles SET seq = $2::bigint + 1, next_at = now() WHERE item_id = $1 AND seq <= $2::bigint`,
		n.ItemID, seq)
	return err
}

// WrongTitleGone: the catalog has no such title. Its words go.
func (s *Store) WrongTitleGone(ctx context.Context, n WrongNumber) error {
	return s.ofWrong(ctx, n, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `DELETE FROM wrong_words WHERE item_id = $1`, n.ItemID); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `DELETE FROM wrong_titles WHERE item_id = $1`, n.ItemID)
		return err
	})
}

// WrongAgain has at most most titles told again whose number the catalog last
// took before the time before, and answers how many.
func (s *Store) WrongAgain(ctx context.Context, before time.Time, most int) (int64, error) {
	tag, err := s.p.Exec(ctx, `UPDATE wrong_titles SET sent = seq - 1, next_at = now()
		WHERE item_id IN (SELECT item_id FROM wrong_titles WHERE seq = sent AND told_at < $1
			ORDER BY told_at LIMIT $2 FOR UPDATE SKIP LOCKED)`, before, most)
	return tag.RowsAffected(), err
}

// WrongClock is the database's time, which told_at is of.
func (s *Store) WrongClock(ctx context.Context) (now time.Time, err error) {
	err = s.p.QueryRow(ctx, `SELECT now()`).Scan(&now)
	return now, err
}

// SweepWrong takes out the presses older than WrongPressesIn and the words that
// ended WrongKept ago.
func (s *Store) SweepWrong(ctx context.Context) error {
	for _, sql := range []string{
		`DELETE FROM wrong_presses WHERE user_id IN (SELECT user_id FROM wrong_presses
			WHERE NOT EXISTS (SELECT 1 FROM unnest(at) p WHERE p > now() - $1::bigint * interval '1 second')
			FOR UPDATE SKIP LOCKED)`,
		`UPDATE wrong_presses SET at = array(SELECT p FROM unnest(at) p WHERE p > now() - $1::bigint * interval '1 second')
			WHERE user_id IN (SELECT user_id FROM wrong_presses
				WHERE EXISTS (SELECT 1 FROM unnest(at) p WHERE p <= now() - $1::bigint * interval '1 second')
				AND EXISTS (SELECT 1 FROM unnest(at) p WHERE p > now() - $1::bigint * interval '1 second')
				FOR UPDATE SKIP LOCKED)`,
	} {
		if _, err := s.p.Exec(ctx, sql, int64(WrongPressesIn/time.Second)); err != nil {
			return err
		}
	}
	return pgx.BeginTxFunc(ctx, s.p, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		kept := int64(WrongKept / time.Second)
		rows, err := tx.Query(ctx, `SELECT item_id FROM wrong_titles WHERE item_id IN
				(SELECT item_id FROM wrong_words WHERE ended_at <= now() - $1::bigint * interval '1 second')
			ORDER BY item_id FOR UPDATE`, kept)
		if err != nil {
			return err
		}
		held, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil || len(held) == 0 {
			return err
		}
		_, err = tx.Exec(ctx, `DELETE FROM wrong_words WHERE item_id = ANY($2::text[])
			AND ended_at <= now() - $1::bigint * interval '1 second'`, kept, held)
		return err
	})
}

// holdWrongTitles holds the titles userID has a word of, before a deletion takes
// the words.
func holdWrongTitles(ctx context.Context, tx pgx.Tx, userID string) error {
	_, err := tx.Exec(ctx, `SELECT 1 FROM wrong_titles WHERE item_id IN (SELECT item_id FROM wrong_words WHERE user_id = $1)
		ORDER BY item_id FOR UPDATE`, userID)
	return err
}
