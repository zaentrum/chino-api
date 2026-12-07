package store

import (
	"context"
	"errors"
	"math"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"golang.org/x/crypto/bcrypt"
)

// The account lock (migration 009). A person may guard their account with a
// code of 4 to 8 digits, which an app asks for where several accounts share
// a device. chino-api keeps the code as a salted hash, bcrypt at lockCost,
// by the account's subject, with when it was set (account_locks), and counts
// the wrong tries by account and device (account_lock_tries). Both go with
// the account (DeleteUserData), and nothing is kept for one whose deletion
// has begun: every write here runs in asAccount.
//
// Neither the code nor its hash leaves this file. What it answers is whether
// a code is set and since when (LockOf), and whether a code sent is the one
// kept (CheckLock, ChangeLock); its errors name the case and never carry
// what was sent or what is kept.
//
// A try is counted before it is compared (takeTry): it takes the row of its
// account and device and writes the count in one transaction, committed
// before the hash is looked at. So two tries sent at the same moment are the
// count's next two, neither is compared past the last, and a caller who goes
// before the answer has used the try all the same. The code is then compared
// in bcrypt's own constant time, with no transaction and no connection held,
// and a right one sets the count to nothing.
//
// After LockTries wrong tries no try is taken for LockedFor, measured on the
// database's clock: a right code is not compared either, so the answer is
// the same whatever was sent. Then the count starts again.

const (
	// LockTries is how many wrong tries an account's code takes from one
	// device before none is taken for LockedFor.
	LockTries = 5
	// LockedFor is how long no try is taken after LockTries wrong ones.
	LockedFor = 15 * time.Minute
	// lockRounds is how often a change is tried where another change of the
	// same account's code keeps coming between its look and its write.
	lockRounds = 3
)

// lockedSeconds is LockedFor in seconds, as the statements take it.
var lockedSeconds = int64(LockedFor / time.Second)

// lockCost is the cost the code is hashed at, bcrypt's 10. A variable for
// the tests alone, which hash at the lowest cost.
var lockCost = 10

// ErrNoCode: the account has no code, so there is none to check.
var ErrNoCode = errors.New("no code")

// ErrCurrentNeeded: the account has a code, and the change came with neither
// the current code nor a fresh sign-in. No try is taken for it.
var ErrCurrentNeeded = errors.New("the current code is needed")

// errLockMoved: another change of the account's code came between a
// change's look at it and its write. Nothing is written; the change looks
// again.
var errLockMoved = errors.New("the account's code changed meanwhile")

// errNoDatabase is what the lock's writes answer on a Store without a
// database: nothing can be kept or checked.
var errNoDatabase = errors.New("no database")

// WrongCode: the code sent is not the account's. TriesLeft is how many tries
// the device has left before none is taken; 0 for the last one.
type WrongCode struct{ TriesLeft int }

func (*WrongCode) Error() string { return "wrong code" }

// LockedOut: the device has sent LockTries wrong codes, and no try is taken
// for RetryAfter more, in whole seconds, 1 or more.
type LockedOut struct{ RetryAfter time.Duration }

func (*LockedOut) Error() string { return "locked out" }

// LockState is what chino-api says of an account's code: whether one is set,
// and since when.
type LockState struct {
	Set   bool
	SetAt time.Time
}

// LockOf is whether userID has a code, and since when; none with no
// database.
func (s *Store) LockOf(ctx context.Context, userID string) (LockState, error) {
	if s == nil || s.p == nil || userID == "" {
		return LockState{}, nil
	}
	var at time.Time
	err := s.p.QueryRow(ctx, `SELECT set_at FROM account_locks WHERE user_id = $1`, userID).Scan(&at)
	if errors.Is(err, pgx.ErrNoRows) {
		return LockState{}, nil
	}
	if err != nil {
		return LockState{}, err
	}
	return LockState{Set: true, SetAt: at}, nil
}

// CheckLock is nil where code is userID's code, sent from device, and the
// count of that device's wrong tries is nothing again. Else ErrNoCode for an
// account without a code, *WrongCode for another code, and *LockedOut where
// no try is taken, whatever code is: it is not compared then.
func (s *Store) CheckLock(ctx context.Context, userID, device, code string) error {
	if s == nil || s.p == nil || userID == "" {
		return errNoDatabase
	}
	hash, n, err := s.takeTry(ctx, userID, device)
	if err != nil {
		return err
	}
	if !matches(hash, code) {
		return &WrongCode{TriesLeft: LockTries - n}
	}
	return s.asAccount(ctx, userID, func(tx pgx.Tx) error {
		return forgetTries(ctx, tx, userID, device)
	})
}

// ChangeLock sets userID's code to code, or removes it where code is nil.
// While a code is set, the change needs the current one or a sign-in that
// is fresh: a current that is sent is a try from device, counted and
// answered as CheckLock's (*WrongCode, *LockedOut), fresh or not; without
// it, fresh stands in for the code and takes no try, and a change that is
// not fresh is ErrCurrentNeeded. Either sets the count of device to
// nothing, as a right code does. An account without a code takes a first
// one as it comes. ErrAccountDeleted once the account's deletion has begun,
// for a change of nothing too (asAccount).
func (s *Store) ChangeLock(ctx context.Context, userID, device string, code, current *string, fresh bool) error {
	if s == nil || s.p == nil || userID == "" {
		return errNoDatabase
	}
	hash := ""
	for range lockRounds {
		// The code as it is now. A change by the current code is written
		// only over the hash that code was compared with, and a first code
		// only where there is still none: else it looks again.
		var kept string
		err := s.p.QueryRow(ctx, `SELECT code_hash FROM account_locks WHERE user_id = $1`, userID).Scan(&kept)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		set := err == nil
		byCurrent := set && current != nil
		switch {
		case !set:
		case byCurrent:
			var n int
			kept, n, err = s.takeTry(ctx, userID, device)
			if errors.Is(err, ErrNoCode) {
				continue // removed since the look
			}
			if err != nil {
				return err
			}
			if !matches(kept, *current) {
				return &WrongCode{TriesLeft: LockTries - n}
			}
		case !fresh:
			return ErrCurrentNeeded
		}
		if code != nil && hash == "" {
			made, err := bcrypt.GenerateFromPassword([]byte(*code), lockCost)
			if err != nil {
				// Without the error's own text: nothing made of the code
				// goes into an error.
				return errors.New("the code could not be hashed")
			}
			hash = string(made)
		}
		err = s.asAccount(ctx, userID, func(tx pgx.Tx) error {
			if !set {
				if code == nil {
					return nil // no code, and none to remove
				}
				tag, err := tx.Exec(ctx,
					`INSERT INTO account_locks (user_id, code_hash, set_at) VALUES ($1, $2, now())
					 ON CONFLICT (user_id) DO NOTHING`, userID, hash)
				return written(tag, err)
			}
			// By the current code or a fresh sign-in: the device's count is
			// nothing.
			if err := forgetTries(ctx, tx, userID, device); err != nil {
				return err
			}
			switch {
			case byCurrent && code == nil:
				tag, err := tx.Exec(ctx,
					`DELETE FROM account_locks WHERE user_id = $1 AND code_hash = $2`, userID, kept)
				return written(tag, err)
			case byCurrent:
				tag, err := tx.Exec(ctx,
					`UPDATE account_locks SET code_hash = $3, set_at = now()
					 WHERE user_id = $1 AND code_hash = $2`, userID, kept, hash)
				return written(tag, err)
			case code == nil:
				_, err := tx.Exec(ctx, `DELETE FROM account_locks WHERE user_id = $1`, userID)
				return err
			default:
				_, err := tx.Exec(ctx,
					`INSERT INTO account_locks (user_id, code_hash, set_at) VALUES ($1, $2, now())
					 ON CONFLICT (user_id) DO UPDATE
					   SET code_hash = EXCLUDED.code_hash, set_at = EXCLUDED.set_at`, userID, hash)
				return err
			}
		})
		if !errors.Is(err, errLockMoved) {
			return err
		}
	}
	return errors.New("the account's code was changed by another request each time this one looked")
}

// ClearLock removes userID's code, for an admin: nil where there was none
// too, and for an account whose deletion has begun, whose code went with it.
// The counts of wrong tries stay.
func (s *Store) ClearLock(ctx context.Context, userID string) error {
	if s == nil || s.p == nil || userID == "" {
		return errNoDatabase
	}
	err := s.asAccount(ctx, userID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `DELETE FROM account_locks WHERE user_id = $1`, userID)
		return err
	})
	if errors.Is(err, ErrAccountDeleted) {
		return nil
	}
	return err
}

// takeTry counts a try at userID's code from device, before it is compared,
// and answers the hash to compare it with and which try it is, 1 to
// LockTries. ErrNoCode for an account without a code, which counts nothing;
// *LockedOut while no try is taken. The LockTries-th try starts that time as
// it is taken: should it be the right code, the count goes with it.
func (s *Store) takeTry(ctx context.Context, userID, device string) (hash string, n int, err error) {
	err = s.asAccount(ctx, userID, func(tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `SELECT code_hash FROM account_locks WHERE user_id = $1`, userID).Scan(&hash)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNoCode
		}
		if err != nil {
			return err
		}
		// The row of this account and device, made where there is none, and
		// held from here to the transaction's end: a try sent at the same
		// moment waits on it, and reads the count this one leaves.
		var (
			tries int
			timed bool    // a time without tries was set
			left  float64 // what is left of it, in seconds
		)
		if err := tx.QueryRow(ctx,
			`INSERT INTO account_lock_tries AS t (user_id, device, tries) VALUES ($1, $2, 0)
			 ON CONFLICT (user_id, device) DO UPDATE SET tries = t.tries
			 RETURNING tries, locked_until IS NOT NULL,
			           COALESCE(extract(epoch FROM locked_until - now()), 0)::float8`,
			userID, device).Scan(&tries, &timed, &left); err != nil {
			return err
		}
		if left > 0 {
			return &LockedOut{RetryAfter: time.Duration(math.Ceil(left)) * time.Second}
		}
		if timed {
			tries = 0 // the time is up: the count starts again
		}
		n = tries + 1
		_, err = tx.Exec(ctx,
			`UPDATE account_lock_tries
			 SET tries = $3,
			     locked_until = CASE WHEN $4::boolean THEN now() + $5::bigint * interval '1 second' END
			 WHERE user_id = $1 AND device = $2`,
			userID, device, n, n >= LockTries, lockedSeconds)
		return err
	})
	if err != nil {
		return "", 0, err
	}
	return hash, n, nil
}

// forgetTries sets the count of userID's wrong tries from device to nothing.
func forgetTries(ctx context.Context, tx pgx.Tx, userID, device string) error {
	_, err := tx.Exec(ctx, `DELETE FROM account_lock_tries WHERE user_id = $1 AND device = $2`, userID, device)
	return err
}

// written is err, or errLockMoved where the statement of tag wrote no row:
// the code it was to write over was not the one kept any more.
func written(tag pgconn.CommandTag, err error) error {
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return errLockMoved
	}
	return nil
}

// matches reports whether code is the code hash was made of: bcrypt hashes
// code with hash's salt and compares the two in constant time. A hash it
// cannot read matches no code.
func matches(hash, code string) bool {
	return bcrypt.CompareHashAndPassword([]byte(hash), []byte(code)) == nil
}
