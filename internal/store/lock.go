package store

import (
	"context"
	"errors"
	"runtime"
	"time"

	"github.com/jackc/pgx/v5"
	"golang.org/x/crypto/bcrypt"
)

// The account lock (migration 009). A person may guard their account with a
// code of 4 to 8 digits, which an app asks for where several accounts share
// a device. chino-api keeps the code as a salted hash, bcrypt at lockCost,
// by the account's subject, with when it was set (account_locks), and counts
// the wrong tries (account_lock_tries). The code goes with the account and at
// no other moment: with the person's own deletion (DeleteUserData), and,
// after an admin's, once chino-api is told that the account is gone
// (ClearLock; DeleteUserDataBeforeAccount). Nothing is kept for an account
// whose deletion has begun: every write of a person's here runs in asAccount.
//
// Neither the code nor its hash leaves this file. What it answers is whether
// a code is set and since when (LockOf), and whether a code sent is the one
// kept (CheckLock, ChangeLock); its errors name the case and never carry
// what was sent or what is kept.
//
// The counts. Wrong tries are counted by account and device: how many, and
// when the last was. A count ends, and its row goes,
//
//   - with a right code from its device;
//   - with every other count of the account, when the code is set, changed
//     or removed, or an admin clears it;
//   - by itself, LockedFor after its last wrong try: from then it counts as
//     none, and the next try of any account deletes it (sweepTries).
//
// After LockTries wrong tries from a device no try from it is taken until
// its count ends, LockedFor after the last of them. The counts of an
// account's devices that have not ended are also added up: when they are
// LockAccountTries, no try is taken from any device of the account for
// LockedFor (account_locks.locked_until). So a caller who makes up a device
// for each try has ten tries, not five for each device; an account leaves at
// most ten rows here, and has at most ten wrong codes compared, before it
// waits. Every time is the database's.
//
// A try is counted before it is compared (takeTry): one transaction holds
// the account's row, reads its counts and writes the try into them, and is
// committed before the hash is looked at. So tries sent at the same moment,
// from one device or from many, are the counts' next ones, none is compared
// past the last, and a caller who goes before the answer has used the try
// all the same. The code is then compared in bcrypt's own constant time,
// with no transaction and no connection held. While no try is taken, a right
// code is not compared either: the answer is the same whatever was sent.
//
// Every transaction here takes the account's row before the rows of its
// counts, so that two of them never wait on each other.
//
// The hashes. bcrypt at lockCost keeps a processor busy for some tens of
// milliseconds, and the same process proxies every stream. So each hash
// made and each one compared, of the whole process, takes one of hashSlots
// first, as many as the process has processors and two at most (hashSlot),
// as a pod's limit of a fraction of a processor isn't seen by the Go of this
// module (GOMAXPROCS is the machine's); the rest wait,
// and a caller for whom none frees within hashWait is answered ErrLockBusy,
// before any try is taken and with nothing changed.

const (
	// LockTries is how many wrong tries an account's code takes from one
	// device before none is taken from it until its count ends.
	LockTries = 5
	// LockAccountTries is how many wrong tries an account's code takes from
	// all its devices together before none is taken from any of them.
	LockAccountTries = 10
	// LockedFor is how long after its last wrong try a count ends, and so how
	// long no try is taken after the last one a device or an account had.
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

// hashSlots holds a token for each hash that is being made or compared: as
// many at the same time as the process has processors (GOMAXPROCS), and two
// at most, in the whole process. hashWait is how long a caller waits for one. makeHash and
// compareHash are bcrypt's. All four are variables for the tests alone.
var (
	hashSlots   = make(chan struct{}, min(runtime.GOMAXPROCS(0), 2))
	hashWait    = 2 * time.Second
	makeHash    = bcrypt.GenerateFromPassword
	compareHash = bcrypt.CompareHashAndPassword
)

// ErrLockBusy: as many hashes as the process has processors were being made
// or compared, and none ended within hashWait. No try was taken and nothing
// changed; the request may be sent again.
var ErrLockBusy = errors.New("the account lock is busy")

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
// are left before none is taken, from this device or from the account's
// devices together, whichever is fewer: 1 or more.
type WrongCode struct{ TriesLeft int }

func (*WrongCode) Error() string { return "wrong code" }

// LockedOut: no try is taken for RetryAfter more, in whole seconds, 1 or
// more: the device has sent LockTries wrong codes, or the account's devices
// LockAccountTries together. It is also the answer to the wrong code that
// was the last of them, with LockedFor.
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
// account without a code, *WrongCode for another code, and *LockedOut for
// the wrong code that is the last one taken and wherever no try is taken,
// whatever code is: it is not compared then.
func (s *Store) CheckLock(ctx context.Context, userID, device, code string) error {
	if s == nil || s.p == nil || userID == "" {
		return errNoDatabase
	}
	// A slot first: the try is taken only where its code is compared.
	release, err := hashSlot(ctx)
	if err != nil {
		return err
	}
	t, err := s.takeTry(ctx, userID, device)
	if err != nil {
		release()
		return err
	}
	right := matches(t.hash, code)
	release()
	if !right {
		return t.wrong()
	}
	return s.asAccount(ctx, userID, func(tx pgx.Tx) error {
		// The account's row, held as takeTry holds it: a try taken at the
		// same moment reads the counts this leaves. A right code is no wrong
		// try, so the account's time without tries, where this try began
		// it, is taken back.
		if _, err := tx.Exec(ctx,
			`UPDATE account_locks
			 SET locked_until = CASE WHEN locked_until = $2::timestamptz THEN NULL ELSE locked_until END
			 WHERE user_id = $1`, userID, t.until); err != nil {
			return err
		}
		_, err := tx.Exec(ctx,
			`DELETE FROM account_lock_tries WHERE user_id = $1 AND device = $2`, userID, device)
		return err
	})
}

// ChangeLock sets userID's code to code, or removes it where code is nil.
// While a code is set, the change needs the current one or a sign-in that
// is fresh: a current that is sent is a try from device, counted and
// answered as CheckLock's (*WrongCode, *LockedOut), fresh or not; without
// it, fresh stands in for the code and takes no try, so it passes while none
// is taken, and a change that is not fresh is ErrCurrentNeeded. An account
// without a code takes a first one as it comes. A change that is written
// ends every count of the account. ErrAccountDeleted once the account's
// deletion has begun, for a change of nothing too (asAccount).
func (s *Store) ChangeLock(ctx context.Context, userID, device string, code, current *string, fresh bool) error {
	if s == nil || s.p == nil || userID == "" {
		return errNoDatabase
	}
	// Nothing is hashed for an account whose deletion has begun: its bearer,
	// still valid, is refused before a first code or a fresh sign-in's new
	// one costs a hash.
	if err := s.CheckAccount(ctx, userID); err != nil {
		return err
	}
	// The slot of this change's hashes, taken before the first of them and
	// kept to its end.
	var release func()
	defer func() {
		if release != nil {
			release()
		}
	}()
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
		if set && !byCurrent && !fresh {
			return ErrCurrentNeeded
		}
		if (byCurrent || code != nil) && release == nil {
			// Before the current code's try is taken: a change that finds
			// no slot has used none.
			if release, err = hashSlot(ctx); err != nil {
				return err
			}
		}
		if byCurrent {
			t, err := s.takeTry(ctx, userID, device)
			if errors.Is(err, ErrNoCode) {
				continue // removed since the look
			}
			if err != nil {
				return err
			}
			if !matches(t.hash, *current) {
				return t.wrong()
			}
			kept = t.hash
		}
		if code != nil && hash == "" {
			made, err := makeHash([]byte(*code), lockCost)
			if err != nil {
				// Without the error's own text: nothing made of the code
				// goes into an error.
				return errors.New("the code could not be hashed")
			}
			hash = string(made)
		}
		// The write, and whether it is only for the code that was looked
		// at: one that writes no row then has found another.
		var (
			write string
			args  = []any{userID}
			seen  bool
		)
		switch {
		case !set && code == nil:
			// No code, and none to remove.
		case !set:
			write, args, seen = `INSERT INTO account_locks (user_id, code_hash, set_at) VALUES ($1, $2, now())
				ON CONFLICT (user_id) DO NOTHING`, append(args, hash), true
		case byCurrent && code == nil:
			write, args, seen = `DELETE FROM account_locks WHERE user_id = $1 AND code_hash = $2`, append(args, kept), true
		case byCurrent:
			write, args, seen = `UPDATE account_locks SET code_hash = $3, set_at = now(), locked_until = NULL
				WHERE user_id = $1 AND code_hash = $2`, append(args, kept, hash), true
		case code == nil:
			write = `DELETE FROM account_locks WHERE user_id = $1`
		default:
			write, args = `INSERT INTO account_locks (user_id, code_hash, set_at) VALUES ($1, $2, now())
				ON CONFLICT (user_id) DO UPDATE
				  SET code_hash = EXCLUDED.code_hash, set_at = EXCLUDED.set_at, locked_until = NULL`, append(args, hash)
		}
		err = s.asAccount(ctx, userID, func(tx pgx.Tx) error {
			if write == "" {
				return nil
			}
			tag, err := tx.Exec(ctx, write, args...)
			if err != nil {
				return err
			}
			if seen && tag.RowsAffected() == 0 {
				return errLockMoved
			}
			return endCounts(ctx, tx, userID)
		})
		if !errors.Is(err, errLockMoved) {
			return err
		}
	}
	return errors.New("the account's code was changed by another request each time this one looked")
}

// ClearLock removes userID's code, for an admin, and ends every count of the
// account: nil where there was none too. For an account whose deletion has
// begun it removes them all the same, as it only removes: an admin's
// deletion keeps them until the account is gone
// (DeleteUserDataBeforeAccount), and this is how chino-api is told that it
// is; a clearing answered nil has cleared.
func (s *Store) ClearLock(ctx context.Context, userID string) error {
	if s == nil || s.p == nil || userID == "" {
		return errNoDatabase
	}
	clear := func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `DELETE FROM account_locks WHERE user_id = $1`, userID); err != nil {
			return err
		}
		return endCounts(ctx, tx, userID)
	}
	err := s.asAccount(ctx, userID, clear)
	if errors.Is(err, ErrAccountDeleted) {
		return pgx.BeginTxFunc(ctx, s.p, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, clear)
	}
	return err
}

// endCounts ends every count of userID's wrong tries. The account's time
// without tries goes with the row of its code, or is taken off it by the
// statement that wrote the new one.
func endCounts(ctx context.Context, tx pgx.Tx, userID string) error {
	_, err := tx.Exec(ctx, `DELETE FROM account_lock_tries WHERE user_id = $1`, userID)
	return err
}

// sweepTries deletes the counts that ended, those whose last wrong try is $1
// seconds ago or more, of every account, passing over a row another
// transaction holds: it never waits.
const sweepTries = `DELETE FROM account_lock_tries
	WHERE (user_id, device) IN (
	  SELECT user_id, device FROM account_lock_tries
	  WHERE tried_at <= now() - $1::bigint * interval '1 second'
	  FOR UPDATE SKIP LOCKED)`

// taken is a try that was taken: the hash to compare it with; how many tries
// are left after it, should it be wrong, 0 where it is the last one; and the
// account's time without tries, where this try began it.
type taken struct {
	hash  string
	left  int
	until *time.Time
}

// wrong is what a taken try that was not the code answers: the tries left,
// or, for the last one, that none is taken for LockedFor from it.
func (t taken) wrong() error {
	if t.left <= 0 {
		return &LockedOut{RetryAfter: LockedFor}
	}
	return &WrongCode{TriesLeft: t.left}
}

// takeTry counts a try at userID's code from device, before it is compared.
// ErrNoCode for an account without a code, which counts nothing; *LockedOut
// while no try is taken, from the device or from the account, with the time
// to the later end of the two. The try that is the device's LockTries-th or
// the account's LockAccountTries-th starts that time as it is taken: should
// it be the right code, CheckLock and ChangeLock take it back.
func (s *Store) takeTry(ctx context.Context, userID, device string) (taken, error) {
	// The counts that ended go, in a statement of its own: it holds no row
	// while this try waits for another.
	if _, err := s.p.Exec(ctx, sweepTries, lockedSeconds); err != nil {
		return taken{}, err
	}
	var (
		t    taken
		wait time.Duration // for which no try is taken; 0 where this one is
	)
	err := s.asAccount(ctx, userID, func(tx pgx.Tx) error {
		// The account's row, held from here to the transaction's end: a try
		// sent at the same moment, from any device, waits on it, and reads
		// the counts this one leaves.
		var until *time.Time // the end of the account's time without tries
		err := tx.QueryRow(ctx,
			`SELECT code_hash, locked_until FROM account_locks WHERE user_id = $1 FOR UPDATE`,
			userID).Scan(&t.hash, &until)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNoCode
		}
		if err != nil {
			return err
		}
		// The time, read once the row is held, and the one this try is
		// counted at. Not the transaction's own (now()), which is when it
		// began: a try that began earlier and got the row later would read
		// a count stamped after its own time, and say more than LockedFor
		// is left of it. Read here, the times of an account's tries are in
		// the order the tries were taken in.
		var at time.Time
		if err := tx.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&at); err != nil {
			return err
		}
		// The counts that have not ended: of all the account's devices, and
		// of this one, with the end of its time.
		var (
			all, mine int
			last      *time.Time // this device's last wrong try
		)
		if err := tx.QueryRow(ctx,
			`SELECT COALESCE(sum(tries), 0)::int,
			        COALESCE(sum(tries) FILTER (WHERE device = $2), 0)::int,
			        max(tried_at) FILTER (WHERE device = $2)
			 FROM account_lock_tries
			 WHERE user_id = $1 AND tried_at > $3::timestamptz - $4::bigint * interval '1 second'`,
			userID, device, at, lockedSeconds).Scan(&all, &mine, &last); err != nil {
			return err
		}
		if until != nil {
			wait = until.Sub(at)
		}
		if mine >= LockTries && last != nil {
			wait = max(wait, last.Add(LockedFor).Sub(at))
		}
		if wait > 0 {
			return nil
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO account_lock_tries (user_id, device, tries, tried_at) VALUES ($1, $2, $3, $4)
			 ON CONFLICT (user_id, device) DO UPDATE
			   SET tries = EXCLUDED.tries, tried_at = EXCLUDED.tried_at`,
			userID, device, mine+1, at); err != nil {
			return err
		}
		t.left = min(LockTries-(mine+1), LockAccountTries-(all+1))
		if all+1 < LockAccountTries {
			return nil
		}
		var ends time.Time
		if err := tx.QueryRow(ctx,
			`UPDATE account_locks SET locked_until = $2::timestamptz + $3::bigint * interval '1 second'
			 WHERE user_id = $1 RETURNING locked_until`, userID, at, lockedSeconds).Scan(&ends); err != nil {
			return err
		}
		t.until = &ends
		return nil
	})
	if err != nil {
		return taken{}, err
	}
	if wait > 0 {
		// In whole seconds, rounded up, and never more than LockedFor,
		// whatever the database's clock did meanwhile.
		return taken{}, &LockedOut{RetryAfter: min((wait + time.Second - 1).Truncate(time.Second), LockedFor)}
	}
	return t, nil
}

// hashSlot takes one of hashSlots for a hash to be made or compared, and
// answers what gives it back. Where none is free it waits, for hashWait at
// most (ErrLockBusy past it) and no longer than its caller does (ctx's
// error).
func hashSlot(ctx context.Context) (release func(), err error) {
	slots := hashSlots
	select {
	case slots <- struct{}{}:
	default:
		wait := time.NewTimer(hashWait)
		defer wait.Stop()
		select {
		case slots <- struct{}{}:
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-wait.C:
			return nil, ErrLockBusy
		}
	}
	return func() { <-slots }, nil
}

// matches reports whether code is the code hash was made of: bcrypt hashes
// code with hash's salt and compares the two in constant time. A hash it
// cannot read matches no code. Its caller holds a slot (hashSlot).
func matches(hash, code string) bool {
	return compareHash([]byte(hash), []byte(code)) == nil
}
