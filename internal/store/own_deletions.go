package store

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
)

// A person's own deletion, from before portal-api is asked to delete the
// account until the account's rows are deleted (migration 018). Its row is
// committed by itself, and nothing of the person's is touched before the
// account is gone: a deletion refused or not answered has changed nothing,
// and one whose end failed, or whose chino-api stopped, is found here again.
//
// Every deletion here is taken by one at a time: BeginOwnDeletion takes it
// for the request, ClaimOwnDeletion for a later try, of one replica among
// all, each for ownDeletionClaim, longer than either runs. One not ended by
// then is free again. DeleteUserData ends it with the account's rows, in the
// same transaction.

const (
	// ownDeletionClaim is how long a deletion is one taker's: longer than a
	// request's deletion (http, deletionFinish, 55 s) and than one later try.
	ownDeletionClaim = 2 * time.Minute
	// OwnDeletionEnds is after how long a deletion asked for has surely ended
	// at portal-api and at the identity provider: an account still there
	// then stays.
	OwnDeletionEnds = 10 * time.Minute
	// The wait between two tries is as long as the deletion is old, from
	// ownDeletionTriesMin to ownDeletionTriesMax.
	ownDeletionTriesMin = time.Minute
	ownDeletionTriesMax = time.Hour
	// ownDeletionAhead is further ahead than any wait here: a deletion that
	// waits for longer was written while the database's clock was ahead.
	ownDeletionAhead = 2 * time.Hour
)

// OwnDeletion is a person's own deletion of the account UserID; ID is its own
// value, a new one each time the person asks.
type OwnDeletion struct{ UserID, ID string }

// BeginOwnDeletion keeps that userID's person asked for the deletion of their
// account, and takes it for the caller. first is false where an earlier one
// of the account was still kept, whose place it takes. A nil Store keeps
// nothing.
func (s *Store) BeginOwnDeletion(ctx context.Context, userID string) (o OwnDeletion, first bool, err error) {
	if userID == "" {
		return OwnDeletion{}, false, errors.New("no subject")
	}
	o = OwnDeletion{UserID: userID, ID: newDeletion()}
	if s == nil || s.p == nil {
		return o, true, nil
	}
	// xmax is 0 in a row this statement inserted, and not in one it updated.
	err = s.p.QueryRow(ctx,
		`INSERT INTO own_deletions (user_id, deletion, begun_at, try_after)
		 VALUES ($1, $2, now(), now() + make_interval(secs => $3))
		 ON CONFLICT (user_id) DO UPDATE
		   SET deletion = EXCLUDED.deletion, begun_at = EXCLUDED.begun_at, try_after = EXCLUDED.try_after
		 RETURNING xmax = 0`,
		o.UserID, o.ID, ownDeletionClaim.Seconds()).Scan(&first)
	return o, first, err
}

// CountOwnDeletions is how many deletions are kept.
func (s *Store) CountOwnDeletions(ctx context.Context) (n int, err error) {
	if s == nil || s.p == nil {
		return 0, nil
	}
	err = s.p.QueryRow(ctx, `SELECT count(*) FROM own_deletions`).Scan(&n)
	return n, err
}

// ClaimOwnDeletion takes the deletion longest free, false where none is. One
// from a clock that was ahead is free too, and counts as begun now.
func (s *Store) ClaimOwnDeletion(ctx context.Context) (OwnDeletion, bool, error) {
	var o OwnDeletion
	if s == nil || s.p == nil {
		return o, false, nil
	}
	err := s.p.QueryRow(ctx,
		`WITH due AS MATERIALIZED (
		   SELECT user_id FROM own_deletions
		   WHERE try_after <= now() OR try_after > now() + make_interval(secs => $2)
		   ORDER BY try_after, user_id LIMIT 1 FOR UPDATE SKIP LOCKED)
		 UPDATE own_deletions o
		 SET try_after = now() + make_interval(secs => $1), begun_at = LEAST(o.begun_at, now())
		 FROM due WHERE o.user_id = due.user_id
		 RETURNING o.user_id, o.deletion`, ownDeletionClaim.Seconds(), ownDeletionAhead.Seconds()).Scan(&o.UserID, &o.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		return OwnDeletion{}, false, nil
	}
	return o, err == nil, err
}

// LaterOwnDeletion leaves o to a later try, behind those free before it. One
// the person asked for again since stays as it is.
func (s *Store) LaterOwnDeletion(ctx context.Context, o OwnDeletion) error {
	if s == nil || s.p == nil {
		return nil
	}
	_, err := s.p.Exec(ctx,
		`UPDATE own_deletions
		 SET try_after = now() + LEAST(GREATEST(now() - begun_at, make_interval(secs => $3)), make_interval(secs => $4))
		 WHERE user_id = $1 AND deletion = $2`,
		o.UserID, o.ID, ownDeletionTriesMin.Seconds(), ownDeletionTriesMax.Seconds())
	return err
}

// DropOwnDeletion stops keeping o, whose account stays, with every row of it;
// not one the person asked for again since.
func (s *Store) DropOwnDeletion(ctx context.Context, o OwnDeletion) error {
	_, err := s.dropOwnDeletion(ctx, o, 0)
	return err
}

// DropEndedOwnDeletion is DropOwnDeletion where o is OwnDeletionEnds old, and
// answers whether it was: a younger one may still be under way.
func (s *Store) DropEndedOwnDeletion(ctx context.Context, o OwnDeletion) (bool, error) {
	return s.dropOwnDeletion(ctx, o, OwnDeletionEnds)
}

func (s *Store) dropOwnDeletion(ctx context.Context, o OwnDeletion, old time.Duration) (bool, error) {
	if s == nil || s.p == nil {
		return false, nil
	}
	tag, err := s.p.Exec(ctx,
		`DELETE FROM own_deletions
		 WHERE user_id = $1 AND deletion = $2 AND ($3::float8 = 0 OR begun_at <= now() - make_interval(secs => $3))`,
		o.UserID, o.ID, old.Seconds())
	return err == nil && tag.RowsAffected() > 0, err
}
