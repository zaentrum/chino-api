package store

import (
	"context"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
)

// 6.C28: marking a whole show marks its episodes. The show has a mark of its
// own, set and taken off with theirs, and never a viewing. The request is the
// same for a mark and for "mark again" (16.C30): a show that already has its
// mark is marked again.

// showRetry is how long the same mark of a show, asked again, is a retry and
// writes nothing: without it, a request repeated after a lost answer would
// mark every episode again.
const showRetry = "10 seconds"

// MarkTime is when a show's mark says it was watched: On, the noon of a day
// the viewer chose (as MarkWatchedOn's at); else Ago before now (as
// MarkWatchedPlayed's); else, both nil, now.
type MarkTime struct {
	On  *time.Time
	Ago *time.Duration
}

// sql is the time as a SQL expression, and its $3 if it has one.
func (t MarkTime) sql() (string, []any) {
	switch {
	case t.On != nil:
		return "LEAST($3::timestamptz, now())", []any{*t.On}
	case t.Ago != nil:
		return "now() - ($3::double precision * interval '1 millisecond')", []any{max(*t.Ago, 0).Milliseconds()}
	}
	return "now()", nil
}

// asked names what t asks for, the same for a retry of the request: the age
// of a mark kept without a connection is counted anew each time, so it is not
// part of it.
func (t MarkTime) asked() string {
	switch {
	case t.On != nil:
		return "on " + t.On.UTC().Format(time.RFC3339)
	case t.Ago != nil:
		return "ago"
	}
	return "now"
}

// lockShow serialises, within a transaction, the writes of userID's mark of
// the show: a mark and an unmark at once must not leave the show marked and
// its episodes not.
func lockShow(ctx context.Context, tx pgx.Tx, userID, showID string) error {
	_, err := tx.Exec(ctx,
		`SELECT pg_advisory_xact_lock(hashtextextended('show:' || $1::text || '/' || $2::text, 0))`,
		userID, showID)
	return err
}

// MarkShowWatched marks userID's show and its episodes, all or none. A show
// without a mark: each episode that has none gets one and a viewing at at;
// an episode already marked is left as it is. A show with its mark is marked
// again: every episode gets a viewing at at, one whose mark is of the play it
// already holds too (unlike addViewings), as the viewer asked for another. A
// mark never moves back. The mark of an episode already marked that has a
// later resume position moves to that position's time, with no viewing, so
// that it leaves Continue Watching (ListContinueWatching). The same request
// again within showRetry writes nothing.
func (s *Store) MarkShowWatched(ctx context.Context, userID, showID string, episodeIDs []string, at MarkTime) error {
	episodeIDs = distinct(episodeIDs)
	slices.Sort(episodeIDs) // one order of rows for every write of many
	if s == nil || s.p == nil || userID == "" || showID == "" {
		return nil
	}
	expr, arg := at.sql()
	return s.asAccount(ctx, userID, func(tx pgx.Tx) error {
		if err := lockShow(ctx, tx, userID, showID); err != nil {
			return err
		}
		if err := lockRows(ctx, tx, userID, episodeIDs); err != nil {
			return err
		}
		var again, retry bool
		if err := tx.QueryRow(ctx,
			`SELECT count(*) > 0,
			        COALESCE(bool_or(show_asked = $3 AND show_asked_at > now() - interval '`+showRetry+`'), false)
			   FROM watched_history WHERE user_id = $1 AND item_id = $2`,
			userID, showID, at.asked()).Scan(&again, &retry); err != nil {
			return err
		}
		if retry {
			return nil
		}
		// Before the marks are written: these rows are the marked ones.
		if _, err := tx.Exec(ctx,
			`UPDATE watched_history w SET watched_at = p.updated_at
			   FROM playback_progress p
			  WHERE w.user_id = $1 AND w.item_id = ANY($2::text[])
			    AND p.user_id = w.user_id AND p.item_id = w.item_id
			    AND p.position_sec > $3 AND w.watched_at < p.updated_at`,
			userID, episodeIDs, MinResumeSec); err != nil {
			return err
		}
		marked := episodeIDs
		if !again {
			rows, err := tx.Query(ctx,
				`SELECT t.id FROM unnest($2::text[]) WITH ORDINALITY AS t(id, n)
				  WHERE NOT EXISTS (SELECT 1 FROM watched_history w WHERE w.user_id = $1 AND w.item_id = t.id)
				  ORDER BY t.n`, userID, episodeIDs)
			if err != nil {
				return err
			}
			if marked, err = pgx.CollectRows(rows, pgx.RowTo[string]); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO viewings (user_id, item_id, watched_at)
			 SELECT $1::varchar, t.id, `+expr+` FROM unnest($2::text[]) AS t(id)`,
			append([]any{userID, marked}, arg...)...); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO watched_history AS w (user_id, item_id, watched_at)
			 SELECT $1, t.id, `+expr+` FROM unnest($2::text[]) AS t(id)
			 ON CONFLICT (user_id, item_id) DO UPDATE
			   SET watched_at = GREATEST(w.watched_at, EXCLUDED.watched_at)`,
			append([]any{userID, append([]string{showID}, marked...)}, arg...)...); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx,
			`UPDATE watched_history SET show_asked = $3, show_asked_at = now()
			  WHERE user_id = $1 AND item_id = $2`,
			userID, showID, at.asked()); err != nil {
			return err
		}
		if at.On != nil {
			return nil // the day was chosen (MarkWatchedOn)
		}
		return markJoinsItsPlay(ctx, tx, userID, marked)
	})
}

// UnmarkShowWatched takes the mark off userID's show and its episodes, all or
// none. The viewings kept stay (16.C31).
func (s *Store) UnmarkShowWatched(ctx context.Context, userID, showID string, episodeIDs []string) error {
	ids := distinct(append([]string{showID}, episodeIDs...))
	if s == nil || s.p == nil || userID == "" || showID == "" {
		return nil
	}
	return s.asAccount(ctx, userID, func(tx pgx.Tx) error {
		if err := lockShow(ctx, tx, userID, showID); err != nil {
			return err
		}
		if err := lockRows(ctx, tx, userID, ids); err != nil {
			return err
		}
		_, err := tx.Exec(ctx,
			`DELETE FROM watched_history WHERE user_id = $1 AND item_id = ANY($2)`,
			userID, ids)
		return err
	})
}

// Played reports whether userID has a saved position of itemID: a title that
// was played, which a show never is.
func (s *Store) Played(ctx context.Context, userID, itemID string) (bool, error) {
	if s == nil || s.p == nil {
		return false, nil
	}
	var played bool
	err := s.p.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM playback_progress WHERE user_id = $1 AND item_id = $2)`,
		userID, itemID).Scan(&played)
	return played, err
}
