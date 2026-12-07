package store

import (
	"context"
	"errors"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"
)

// The tests of the account lock (P.C13) run against Postgres
// (CHINO_API_TEST_DATABASE_URL), but the last. Each test's people are its
// own.

// Three devices: an app's installation id is 16 random bytes in hex.
const (
	tv     = "0f1e2d3c4b5a69788796a5b4c3d2e1f0"
	phone  = "00112233445566778899aabbccddeeff"
	tablet = "ffeeddccbbaa99887766554433221100"
)

// quickCodes has t hash its codes at bcrypt's lowest cost: a test that sets
// and checks many is not about the cost. The cost chino-api keeps a code at
// has a test of its own, which does not call it.
func quickCodes(t *testing.T) {
	t.Helper()
	was := lockCost
	lockCost = bcrypt.MinCost
	t.Cleanup(func() { lockCost = was })
}

func code(c string) *string { return &c }

// setCode gives userID the code c, as a fresh sign-in may whatever was set.
func setCode(t *testing.T, st *Store, userID, c string) {
	t.Helper()
	if err := st.ChangeLock(context.Background(), userID, tv, code(c), nil, true); err != nil {
		t.Fatal(err)
	}
}

// wrong fails t unless err is a wrong code's with left tries left.
func wrong(t *testing.T, what string, err error, left int) {
	t.Helper()
	var w *WrongCode
	if !errors.As(err, &w) || w.TriesLeft != left {
		t.Fatalf("%s: %v (%+v), want a wrong code with %d tries left", what, err, w, left)
	}
}

// locked fails t unless err says no try is taken, and answers for how long.
func locked(t *testing.T, what string, err error) time.Duration {
	t.Helper()
	var l *LockedOut
	if !errors.As(err, &l) {
		t.Fatalf("%s: %v, want no try taken", what, err)
	}
	return l.RetryAfter
}

// triesOf is the count kept of userID's wrong tries from device, and whether
// a time without tries is set; -1 where no row is kept.
func triesOf(t *testing.T, st *Store, userID, device string) (tries int, timed bool) {
	t.Helper()
	err := st.p.QueryRow(context.Background(),
		`SELECT tries, locked_until IS NOT NULL FROM account_lock_tries WHERE user_id = $1 AND device = $2`,
		userID, device).Scan(&tries, &timed)
	if err != nil {
		return -1, false
	}
	return tries, timed
}

// later moves the time without tries of userID's device as if d had passed.
func later(t *testing.T, st *Store, userID, device string, d time.Duration) {
	t.Helper()
	tag, err := st.p.Exec(context.Background(),
		`UPDATE account_lock_tries SET locked_until = locked_until - $3::bigint * interval '1 second'
		 WHERE user_id = $1 AND device = $2 AND locked_until IS NOT NULL`,
		userID, device, int64(d/time.Second))
	if err != nil || tag.RowsAffected() != 1 {
		t.Fatalf("no time without tries to move: %v", err)
	}
}

// The code is kept as bcrypt's hash at cost 10, salted, by the account, with
// when it was set; what is read back of it is whether one is set and since
// when.
func TestPC13TheCodeIsKeptAsASaltedHash(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	if lockCost != 10 {
		t.Fatalf("the cost a code is hashed at is %d, want 10", lockCost)
	}
	began := time.Now()
	hashes := map[string]string{}
	for _, user := range []string{"hash-parent", "hash-other"} {
		// A first code takes neither a current one nor a fresh sign-in.
		if err := st.ChangeLock(ctx, user, tv, code("482913"), nil, false); err != nil {
			t.Fatal(err)
		}
		var hash string
		if err := st.p.QueryRow(ctx, `SELECT code_hash FROM account_locks WHERE user_id = $1`, user).Scan(&hash); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(hash, "482913") {
			t.Errorf("%s: the code is in what is kept", user)
		}
		if cost, err := bcrypt.Cost([]byte(hash)); err != nil || cost != 10 {
			t.Errorf("%s: kept at cost %d, %v; want bcrypt's 10", user, cost, err)
		}
		hashes[user] = hash
	}
	if hashes["hash-parent"] == hashes["hash-other"] {
		t.Error("two accounts with the same code keep the same hash: no salt")
	}
	if err := st.CheckLock(ctx, "hash-parent", tv, "482913"); err != nil {
		t.Errorf("the code that was set: %v", err)
	}

	state, err := st.LockOf(ctx, "hash-parent")
	if err != nil || !state.Set || state.SetAt.Before(began.Add(-time.Minute)) || state.SetAt.After(time.Now().Add(time.Minute)) {
		t.Errorf("the code's state: %+v, %v; want set, just now", state, err)
	}
	if state, err := st.LockOf(ctx, "hash-nobody"); err != nil || state.Set || !state.SetAt.IsZero() {
		t.Errorf("an account without a code: %+v, %v", state, err)
	}
}

// Five wrong tries, then fifteen minutes without one, by account and device:
// a right code is refused then as a wrong one is, another device and another
// account are not held, and when the time is up the count starts again. The
// time is the database's.
func TestPC13FiveWrongTriesThenFifteenMinutes(t *testing.T) {
	quickCodes(t)
	st := testStore(t)
	ctx := context.Background()
	if LockTries != 5 || LockedFor != 15*time.Minute || lockedSeconds != 900 {
		t.Fatalf("%d tries, then %v (%d s); want 5, then 15 minutes", LockTries, LockedFor, lockedSeconds)
	}
	setCode(t, st, "tries-parent", "482913")
	setCode(t, st, "tries-kid", "1234")

	for left := 4; left >= 0; left-- {
		err := st.CheckLock(ctx, "tries-parent", tv, "77777777")
		wrong(t, "a wrong try", err, left)
		// No error of a code says the code.
		if strings.Contains(err.Error(), "77777777") {
			t.Errorf("a wrong code's error says the code: %v", err)
		}
	}
	for _, sent := range []string{"482913", "0000"} {
		wait := locked(t, "after five wrong tries, "+sent, st.CheckLock(ctx, "tries-parent", tv, sent))
		if wait > 15*time.Minute || wait < 14*time.Minute {
			t.Errorf("after five wrong tries, %s: no try for %v, want 15 minutes", sent, wait)
		}
	}
	// A change with the right current code is a try too: none is taken.
	locked(t, "a change after five wrong tries", st.ChangeLock(ctx, "tries-parent", tv, code("9999"), code("482913"), false))

	// By device: the same account's phone has its own count.
	wrong(t, "the phone's first wrong try", st.CheckLock(ctx, "tries-parent", phone, "0000"), 4)
	if err := st.CheckLock(ctx, "tries-parent", phone, "482913"); err != nil {
		t.Errorf("the right code from another device: %v", err)
	}
	// By account: another account on the same device has its own.
	if err := st.CheckLock(ctx, "tries-kid", tv, "1234"); err != nil {
		t.Errorf("another account's right code on the same device: %v", err)
	}

	// 14 minutes later it is still held, for the minute that is left.
	later(t, st, "tries-parent", tv, 14*time.Minute)
	if wait := locked(t, "14 minutes later", st.CheckLock(ctx, "tries-parent", tv, "482913")); wait > time.Minute || wait < 50*time.Second {
		t.Errorf("14 minutes later: no try for %v, want the minute left", wait)
	}
	// When the 15 minutes are up the count starts again.
	later(t, st, "tries-parent", tv, time.Minute)
	wrong(t, "the first wrong try after the time is up", st.CheckLock(ctx, "tries-parent", tv, "0000"), 4)
	if err := st.CheckLock(ctx, "tries-parent", tv, "482913"); err != nil {
		t.Errorf("the right code after the time is up: %v", err)
	}
}

// A right code sets the count to nothing.
func TestPC13ARightCodeSetsTheCountToNothing(t *testing.T) {
	quickCodes(t)
	st := testStore(t)
	ctx := context.Background()
	setCode(t, st, "right-parent", "482913")
	for left := 4; left >= 1; left-- {
		wrong(t, "a wrong try", st.CheckLock(ctx, "right-parent", tv, "0000"), left)
	}
	if tries, _ := triesOf(t, st, "right-parent", tv); tries != 4 {
		t.Fatalf("%d wrong tries counted, want 4", tries)
	}
	if err := st.CheckLock(ctx, "right-parent", tv, "482913"); err != nil {
		t.Fatalf("the right code on the last try: %v", err)
	}
	if tries, _ := triesOf(t, st, "right-parent", tv); tries != -1 {
		t.Errorf("after the right code a count of %d is kept, want none", tries)
	}
	wrong(t, "a wrong try after the right code", st.CheckLock(ctx, "right-parent", tv, "0000"), 4)
}

// atOnce runs each of tries at the same moment and answers what they
// returned.
func atOnce(tries []func() error) []error {
	out := make([]error, len(tries))
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i, try := range tries {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			out[i] = try()
		}()
	}
	close(start)
	wg.Wait()
	return out
}

// tally sorts what tries at once returned: the tries left of each wrong
// code, how many were taken for no try, and anything else.
func tally(errs []error) (left []int, lockedOut int, other []error) {
	for _, err := range errs {
		var w *WrongCode
		var l *LockedOut
		switch {
		case errors.As(err, &w):
			left = append(left, w.TriesLeft)
		case errors.As(err, &l):
			lockedOut++
		default:
			other = append(other, err)
		}
	}
	sort.Ints(left)
	return left, lockedOut, other
}

// Tries sent at the same moment get no free try: of 24 wrong codes at once
// five are compared, each the count's next, and the rest are taken for no
// try; with one try left, one; a wrong current code of a change counts with
// them.
func TestPC13TriesAtOnceGetNoFreeTry(t *testing.T) {
	quickCodes(t)
	st := testStore(t)
	ctx := context.Background()
	setCode(t, st, "once-parent", "482913")

	check := func(device string) func() error {
		return func() error { return st.CheckLock(ctx, "once-parent", device, "0000") }
	}
	change := func(device string) func() error {
		return func() error {
			return st.ChangeLock(ctx, "once-parent", device, code("9999"), code("0000"), false)
		}
	}
	many := func(n int, try ...func() error) []func() error {
		var out []func() error
		for i := range n {
			out = append(out, try[i%len(try)])
		}
		return out
	}

	left, lockedOut, other := tally(atOnce(many(24, check(tv))))
	if len(other) != 0 || lockedOut != 19 || len(left) != 5 || left[0] != 0 || left[1] != 1 || left[2] != 2 || left[3] != 3 || left[4] != 4 {
		t.Errorf("24 wrong codes at once: compared with %v tries left, %d not taken, %v; want five compared, 0 to 4 left, and 19 not taken", left, lockedOut, other)
	}
	if tries, timed := triesOf(t, st, "once-parent", tv); tries != 5 || !timed {
		t.Errorf("after them a count of %d, timed %v; want 5 and a time without tries", tries, timed)
	}
	locked(t, "the right code after them", st.CheckLock(ctx, "once-parent", tv, "482913"))

	// One try left on the phone: of 12 at once, one is compared.
	for range 4 {
		_ = st.CheckLock(ctx, "once-parent", phone, "0000")
	}
	left, lockedOut, other = tally(atOnce(many(12, check(phone))))
	if len(other) != 0 || lockedOut != 11 || len(left) != 1 || left[0] != 0 {
		t.Errorf("12 wrong codes at once with one try left: compared with %v left, %d not taken, %v; want one, and 11 not taken", left, lockedOut, other)
	}

	// Checks and changes with a wrong current code share the count.
	left, lockedOut, other = tally(atOnce(many(16, check(tablet), change(tablet))))
	if len(other) != 0 || lockedOut != 11 || len(left) != 5 {
		t.Errorf("16 wrong checks and changes at once: %v compared, %d not taken, %v; want 5 and 11", left, lockedOut, other)
	}
	if err := st.CheckLock(ctx, "once-parent", "0123456789abcdef0123456789abcdef", "482913"); err != nil {
		t.Errorf("the code after wrong changes: %v, want it unchanged", err)
	}
}

// While a code is set, a change takes the current code or a fresh sign-in: a
// wrong current code is a wrong try and changes nothing, one that is sent is
// checked with a fresh sign-in too, and a change with neither is refused
// without a try. A fresh sign-in takes no try, so it passes where the
// device's tries are used up.
func TestPC13AChangeTakesTheCurrentCodeOrAFreshSignIn(t *testing.T) {
	quickCodes(t)
	st := testStore(t)
	ctx := context.Background()
	const user = "change-parent"
	is := func(what, c string) {
		t.Helper()
		if err := st.CheckLock(ctx, user, phone, c); err != nil {
			t.Fatalf("%s: the code is not %s: %v", what, c, err)
		}
	}

	// No code: a first one takes nothing, and a current one sent is not
	// looked at.
	if err := st.ChangeLock(ctx, user, tv, code("1234"), code("9999"), false); err != nil {
		t.Fatalf("a first code: %v", err)
	}
	is("a first code", "1234")

	// Neither the current code nor a fresh sign-in: refused, no try taken.
	for what, to := range map[string]*string{"a change": code("5678"), "a removal": nil} {
		if err := st.ChangeLock(ctx, user, tv, to, nil, false); !errors.Is(err, ErrCurrentNeeded) {
			t.Errorf("%s with neither: %v, want ErrCurrentNeeded", what, err)
		}
	}
	if tries, _ := triesOf(t, st, user, tv); tries != -1 {
		t.Errorf("a change with neither counted %d tries", tries)
	}
	is("after a change with neither", "1234")

	// A wrong current code: a wrong try, counted with the check's, and
	// nothing changes; with a fresh sign-in too.
	wrong(t, "a wrong current code", st.ChangeLock(ctx, user, tv, code("5678"), code("0000"), false), 4)
	wrong(t, "a wrong code to the check after it", st.CheckLock(ctx, user, tv, "0000"), 3)
	wrong(t, "a wrong current code with a fresh sign-in", st.ChangeLock(ctx, user, tv, nil, code("0000"), true), 2)
	is("after wrong current codes", "1234")

	// The right current code: changed, and the count is nothing.
	before, _ := st.LockOf(ctx, user)
	if err := st.ChangeLock(ctx, user, tv, code("5678"), code("1234"), false); err != nil {
		t.Fatalf("a change with the current code: %v", err)
	}
	if tries, _ := triesOf(t, st, user, tv); tries != -1 {
		t.Errorf("after the right current code a count of %d is kept", tries)
	}
	if after, _ := st.LockOf(ctx, user); !after.Set || after.SetAt.Before(before.SetAt) {
		t.Errorf("set at %v after a change, before it %v", after.SetAt, before.SetAt)
	}
	wrong(t, "the old code", st.CheckLock(ctx, user, tv, "1234"), 4)
	is("after the change", "5678")

	// The device's tries used up: the right current code is no try either,
	// and a fresh sign-in, which takes none, passes and ends the count.
	for range 4 {
		_ = st.CheckLock(ctx, user, tv, "0000")
	}
	locked(t, "a change with the current code, the tries used up", st.ChangeLock(ctx, user, tv, code("2468"), code("5678"), false))
	is("after it", "5678")
	if err := st.ChangeLock(ctx, user, tv, code("2468"), nil, true); err != nil {
		t.Fatalf("a change with a fresh sign-in, the tries used up: %v", err)
	}
	if err := st.CheckLock(ctx, user, tv, "2468"); err != nil {
		t.Errorf("the new code on the device whose tries were used up: %v", err)
	}

	// Removed with the current code; then there is none to check, which
	// counts nothing, and none to remove.
	if err := st.ChangeLock(ctx, user, tv, nil, code("2468"), false); err != nil {
		t.Fatalf("a removal with the current code: %v", err)
	}
	if state, _ := st.LockOf(ctx, user); state.Set {
		t.Error("a code is set after its removal")
	}
	if err := st.CheckLock(ctx, user, tablet, "2468"); !errors.Is(err, ErrNoCode) {
		t.Errorf("a check without a code: %v, want ErrNoCode", err)
	}
	if tries, _ := triesOf(t, st, user, tablet); tries != -1 {
		t.Errorf("a check without a code counted %d tries", tries)
	}
	if err := st.ChangeLock(ctx, user, tv, nil, nil, false); err != nil {
		t.Errorf("a removal without a code: %v", err)
	}
	// Removed with a fresh sign-in.
	setCode(t, st, user, "1357")
	if err := st.ChangeLock(ctx, user, tv, nil, nil, true); err != nil {
		t.Fatalf("a removal with a fresh sign-in: %v", err)
	}
	if state, _ := st.LockOf(ctx, user); state.Set {
		t.Error("a code is set after its removal with a fresh sign-in")
	}
}

// Changes sent at the same moment do not write over a code they did not
// see: of four first codes at once one is set and the others, which came
// with neither the current code nor a fresh sign-in, are refused; of three
// changes with the same current code one is written, and the others' is the
// current code no more.
func TestPC13ChangesAtOnceWriteOverNoCodeUnseen(t *testing.T) {
	quickCodes(t)
	st := testStore(t)
	ctx := context.Background()
	const user = "moved-parent"

	firsts := []string{"1111", "2222", "3333", "4444"}
	var tries []func() error
	for _, c := range firsts {
		tries = append(tries, func() error { return st.ChangeLock(ctx, user, tv, code(c), nil, false) })
	}
	set := ""
	for i, err := range atOnce(tries) {
		switch {
		case err == nil && set == "":
			set = firsts[i]
		case err == nil:
			t.Errorf("two first codes at once were both set: %s and %s", set, firsts[i])
		case !errors.Is(err, ErrCurrentNeeded):
			t.Errorf("a first code that came second: %v, want ErrCurrentNeeded", err)
		}
	}
	if set == "" {
		t.Fatal("of four first codes at once none was set")
	}
	if err := st.CheckLock(ctx, user, phone, set); err != nil {
		t.Errorf("the code is not the one that was set, %s: %v", set, err)
	}

	seconds := []string{"5555", "6666", "7777"}
	tries = nil
	for _, c := range seconds {
		tries = append(tries, func() error { return st.ChangeLock(ctx, user, tv, code(c), code(set), false) })
	}
	changed := ""
	for i, err := range atOnce(tries) {
		var w *WrongCode
		switch {
		case err == nil && changed == "":
			changed = seconds[i]
		case err == nil:
			t.Errorf("two changes with the same current code were both written: %s and %s", changed, seconds[i])
		case !errors.As(err, &w):
			t.Errorf("a change whose current code was changed meanwhile: %v, want a wrong code", err)
		}
	}
	if changed == "" {
		t.Fatal("of three changes at once none was written")
	}
	if err := st.CheckLock(ctx, user, phone, changed); err != nil {
		t.Errorf("the code is not the one that was written, %s: %v", changed, err)
	}
}

// The code and the counts of its wrong tries go with the account: all of
// them when the deletion is committed, none when it is rolled back, and
// nobody else's. After it nothing is kept or checked for the account.
func TestPC13TheCodeGoesWithTheAccount(t *testing.T) {
	quickCodes(t)
	st := testStore(t)
	ctx := context.Background()
	rows := func(user string) (codes, counts int) {
		t.Helper()
		if err := st.p.QueryRow(ctx, `SELECT (SELECT count(*) FROM account_locks WHERE user_id = $1),
			(SELECT count(*) FROM account_lock_tries WHERE user_id = $1)`, user).Scan(&codes, &counts); err != nil {
			t.Fatal(err)
		}
		return codes, counts
	}
	for _, user := range []string{"gone-kid", "gone-parent"} {
		setCode(t, st, user, "482913")
		wrong(t, "a wrong try", st.CheckLock(ctx, user, tv, "0000"), 4)
		wrong(t, "a wrong try", st.CheckLock(ctx, user, phone, "0000"), 4)
	}

	d := deleting(t, st, "gone-kid")
	if err := d.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if codes, counts := rows("gone-kid"); codes != 1 || counts != 2 {
		t.Errorf("a deletion rolled back: %d codes and %d counts kept, want 1 and 2", codes, counts)
	}
	if err := deleting(t, st, "gone-kid").Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if codes, counts := rows("gone-kid"); codes != 0 || counts != 0 {
		t.Errorf("after the deletion: %d codes and %d counts of the account kept", codes, counts)
	}
	if codes, counts := rows("gone-parent"); codes != 1 || counts != 2 {
		t.Errorf("another account's: %d codes and %d counts, want 1 and 2", codes, counts)
	}
	if state, err := st.LockOf(ctx, "gone-kid"); err != nil || state.Set {
		t.Errorf("the deleted account's code: %+v, %v", state, err)
	}
	for what, err := range map[string]error{
		"a new code": st.ChangeLock(ctx, "gone-kid", tv, code("1234"), nil, true),
		"a removal":  st.ChangeLock(ctx, "gone-kid", tv, nil, nil, false),
		"a check":    st.CheckLock(ctx, "gone-kid", tv, "482913"),
	} {
		if !errors.Is(err, ErrAccountDeleted) {
			t.Errorf("%s for the deleted account: %v, want ErrAccountDeleted", what, err)
		}
	}
	if err := st.ClearLock(ctx, "gone-kid"); err != nil {
		t.Errorf("an admin clearing the deleted account's code: %v", err)
	}
	if codes, counts := rows("gone-kid"); codes != 0 || counts != 0 {
		t.Errorf("after writes for the deleted account: %d codes and %d counts kept", codes, counts)
	}
}

// An admin's clearing removes the code, also where there is none; the counts
// of wrong tries stay.
func TestPC13AnAdminClearsTheCode(t *testing.T) {
	quickCodes(t)
	st := testStore(t)
	ctx := context.Background()
	setCode(t, st, "clear-parent", "482913")
	setCode(t, st, "clear-other", "482913")
	wrong(t, "a wrong try", st.CheckLock(ctx, "clear-parent", tv, "0000"), 4)
	for range 2 {
		if err := st.ClearLock(ctx, "clear-parent"); err != nil {
			t.Fatalf("clearing: %v", err)
		}
		if state, err := st.LockOf(ctx, "clear-parent"); err != nil || state.Set {
			t.Errorf("after clearing: %+v, %v", state, err)
		}
	}
	if err := st.CheckLock(ctx, "clear-parent", tv, "482913"); !errors.Is(err, ErrNoCode) {
		t.Errorf("a check after clearing: %v, want ErrNoCode", err)
	}
	if tries, _ := triesOf(t, st, "clear-parent", tv); tries != 1 {
		t.Errorf("after clearing a count of %d is kept, want the 1 there was", tries)
	}
	if state, _ := st.LockOf(ctx, "clear-other"); !state.Set {
		t.Error("clearing one account's code cleared another's")
	}
	// The person sets a new one, with nothing: there is none.
	if err := st.ChangeLock(ctx, "clear-parent", tv, code("2468"), nil, false); err != nil {
		t.Errorf("a new code after clearing: %v", err)
	}
}

// Without a database no code is set, and none is kept, checked or cleared.
func TestPC13WithoutADatabaseNoCodeIsKept(t *testing.T) {
	var none *Store
	ctx := context.Background()
	if state, err := none.LockOf(ctx, "parent"); err != nil || state.Set {
		t.Errorf("the code's state: %+v, %v", state, err)
	}
	for what, err := range map[string]error{
		"a new code": none.ChangeLock(ctx, "parent", tv, code("1234"), nil, true),
		"a check":    none.CheckLock(ctx, "parent", tv, "1234"),
		"a clearing": none.ClearLock(ctx, "parent"),
	} {
		if err == nil {
			t.Errorf("%s without a database went through", what)
		}
	}
}
