package store

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
)

// A person's data, deleted: what chino-api keeps of a signed-in person, by
// their subject — playback progress, watch history, named watchlists and
// their items, likes, the legacy single-watchlist rows, which titles they say
// are the wrong ones, the settings their account keeps, and their account's code with its wrong tries (after
// an admin's deletion, once chino-api is told that the account is gone:
// DeleteUserDataBeforeAccount). The bug-report
// ledger (feedback_reports) holds no person's data: a fingerprint and a work
// package. The tables are listed once (accounts.go).
//
// The rows go inside one transaction, all or none. A person's own deletion
// makes it once their account is gone, and is kept until it is committed
// (own_deletions.go); an admin's, before. The same transaction holds the
// account's lock and writes its id to deleted_accounts (deleted.go): from its
// start nothing more is kept for the person, and a rollback takes the id back
// with the rows.

// Deleted counts what a deletion took.
type Deleted struct {
	Progress        int64 `json:"progress"`
	Watched         int64 `json:"watched"`
	Watchlists      int64 `json:"watchlists"`
	WatchlistItems  int64 `json:"watchlistItems"`
	Likes           int64 `json:"likes"`
	LegacyWatchlist int64 `json:"legacyWatchlist"`
	Settings        int64 `json:"settings"`
}

// Deletion is a person's data, deleted in a transaction not yet committed.
// ID is the deletion's own value (newDeletion), kept with the account's id:
// what ForgetDeletion takes to undo this deletion and no other; "" with no
// database. Rows is every row it took, those Deleted does not count among them:
// as many as the count of the accounts said (AccountData.Rows).
type Deletion struct {
	tx      pgx.Tx
	ID      string
	Deleted Deleted
	Rows    int64
	// done is called once it is committed: the catalog is told the lower numbers
	// of who says a title is the wrong one (wrong.go).
	done func()
}

// DeleteUserData begins the deletion of userID's account (markDeleted),
// deletes their rows and answers the open deletion: until it is committed or
// rolled back, a write for userID waits. A nil Store — no database — has
// nothing to delete, and its deletion commits as a no-op. It is the person's
// own deletion, for an account that is gone: the account's code goes with the
// rest, and so does what is kept of the deletion itself (BeginOwnDeletion).
func (s *Store) DeleteUserData(ctx context.Context, userID string) (*Deletion, error) {
	return s.deleteUserData(ctx, userID, true)
}

// DeleteUserDataBeforeAccount is DeleteUserData for an admin's deletion,
// which is committed before portal-api deletes the account itself: it
// deletes every row of the person's but the account's code and the counts of
// its wrong tries. The code stays for as long as the account may: where
// portal-api then cannot delete the account, the person, who still has it,
// still has its code, as a shared device needs it, whether portal-api has
// the deletion forgotten (ForgetDeletion) in time, late or not at all.
// chino-api can't tell an account that is gone from one that stays: the code
// goes when it is told (ClearLock). While the deletion's id is kept a check
// and a change of the code are refused as every write is
// (ErrAccountDeleted); past DeletedAccountKept the code is checked again, and
// the counts, ended by then, go with the id (sweepDeleted).
func (s *Store) DeleteUserDataBeforeAccount(ctx context.Context, userID string) (*Deletion, error) {
	return s.deleteUserData(ctx, userID, false)
}

// deleteUserData is DeleteUserData where gone is true; else what the account
// needs while it may stay is kept, its code and its counts.
func (s *Store) deleteUserData(ctx context.Context, userID string, gone bool) (*Deletion, error) {
	if userID == "" {
		return nil, errors.New("no subject")
	}
	if s == nil || s.p == nil {
		return &Deletion{}, nil
	}
	tx, err := s.p.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return nil, err
	}
	d := &Deletion{tx: tx, ID: newDeletion(), done: s.wrongTold}
	if err := markDeleted(ctx, tx, userID, d.ID); err != nil {
		_ = tx.Rollback(ctx)
		return nil, err
	}
	if err := holdWrongTitles(ctx, tx, userID); err != nil {
		_ = tx.Rollback(ctx)
		return nil, err
	}
	for _, table := range accountTables {
		if table.stays && !gone {
			continue
		}
		tag, err := tx.Exec(ctx, table.deletion(), userID)
		if err != nil {
			_ = tx.Rollback(ctx)
			return nil, err
		}
		d.Rows += tag.RowsAffected()
		if table.deleted != nil {
			*table.deleted(&d.Deleted) = tag.RowsAffected()
		}
	}
	// The connections of the account's devices end once this commits.
	if _, err := tx.Exec(ctx, `SELECT `+tellAccount(`$1::text`), userID); err != nil {
		_ = tx.Rollback(ctx)
		return nil, err
	}
	return d, nil
}

// Commit makes the deletion stick.
func (d *Deletion) Commit(ctx context.Context) error {
	if d == nil || d.tx == nil {
		return nil
	}
	if err := d.tx.Commit(ctx); err != nil {
		return err
	}
	d.done()
	return nil
}

// Rollback puts the rows back, as if nothing was asked.
func (d *Deletion) Rollback(ctx context.Context) error {
	if d == nil || d.tx == nil {
		return nil
	}
	return d.tx.Rollback(ctx)
}
