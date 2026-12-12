package store

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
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

// madeUp is the i-th of the device ids a caller makes up, one for each try.
func madeUp(i int) string { return fmt.Sprintf("%032x", 0xabcdef00+i) }

// quickCodes has t hash its codes at bcrypt's lowest cost: a test that sets
// and checks many is not about the cost. The cost chino-api keeps a code at
// has a test of its own, which does not call it.
func quickCodes(t *testing.T) {
	t.Helper()
	was := lockCost
	lockCost = bcrypt.MinCost
	t.Cleanup(func() { lockCost = was })
}

// slotsFor gives t's hashes n slots, and a caller wait to get one.
func slotsFor(t *testing.T, n int, wait time.Duration) {
	t.Helper()
	slots, was := hashSlots, hashWait
	hashSlots, hashWait = make(chan struct{}, n), wait
	t.Cleanup(func() { hashSlots, hashWait = slots, was })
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

// lockedFor fails t unless err says no try is taken for about want: at most
// want, and no less than a minute under it.
func lockedFor(t *testing.T, what string, err error, want time.Duration) {
	t.Helper()
	if wait := locked(t, what, err); wait > want || wait < want-time.Minute {
		t.Errorf("%s: no try for %v, want %v", what, wait, want)
	}
}

// triesOf is the count kept of userID's wrong tries from device; -1 where no
// row is kept.
func triesOf(t *testing.T, st *Store, userID, device string) int {
	t.Helper()
	var tries int
	if err := st.p.QueryRow(context.Background(),
		`SELECT tries FROM account_lock_tries WHERE user_id = $1 AND device = $2`,
		userID, device).Scan(&tries); err != nil {
		return -1
	}
	return tries
}

// countsOf is how many counts are kept of userID's wrong tries, one a
// device, and the tries they add up to.
func countsOf(t *testing.T, st *Store, userID string) (rows, tries int) {
	t.Helper()
	if err := st.p.QueryRow(context.Background(),
		`SELECT count(*), COALESCE(sum(tries), 0) FROM account_lock_tries WHERE user_id = $1`,
		userID).Scan(&rows, &tries); err != nil {
		t.Fatal(err)
	}
	return rows, tries
}

// later moves every time kept of userID's wrong tries as if d had passed:
// when each device's last one was, and until when none is taken from the
// account.
func later(t *testing.T, st *Store, userID string, d time.Duration) {
	t.Helper()
	ctx := context.Background()
	if _, err := st.p.Exec(ctx,
		`UPDATE account_lock_tries SET tried_at = tried_at - $2::bigint * interval '1 second' WHERE user_id = $1`,
		userID, int64(d/time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := st.p.Exec(ctx,
		`UPDATE account_locks SET locked_until = locked_until - $2::bigint * interval '1 second' WHERE user_id = $1`,
		userID, int64(d/time.Second)); err != nil {
		t.Fatal(err)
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
// the first four leave 4 down to 1 tries, the fifth is itself answered as no
// try taken, for the 15 minutes; a right code is refused then as a wrong one
// is, another device and another account are not held, and when the time is
// up the count starts again. The time is the database's.
func TestPC13FiveWrongTriesThenFifteenMinutes(t *testing.T) {
	quickCodes(t)
	st := testStore(t)
	ctx := context.Background()
	if LockTries != 5 || LockedFor != 15*time.Minute || lockedSeconds != 900 {
		t.Fatalf("%d tries, then %v (%d s); want 5, then 15 minutes", LockTries, LockedFor, lockedSeconds)
	}
	setCode(t, st, "tries-parent", "482913")
	setCode(t, st, "tries-kid", "1234")

	for left := 4; left >= 1; left-- {
		err := st.CheckLock(ctx, "tries-parent", tv, "77777777")
		wrong(t, "a wrong try", err, left)
		// No error of a code says the code.
		if strings.Contains(err.Error(), "77777777") {
			t.Errorf("a wrong code's error says the code: %v", err)
		}
	}
	if wait := locked(t, "the fifth wrong try", st.CheckLock(ctx, "tries-parent", tv, "77777777")); wait != 15*time.Minute {
		t.Errorf("the fifth wrong try: no try for %v, want the 15 minutes", wait)
	}
	for _, sent := range []string{"482913", "0000"} {
		lockedFor(t, "after five wrong tries, "+sent, st.CheckLock(ctx, "tries-parent", tv, sent), 15*time.Minute)
	}
	// A change with the right current code is a try too: none is taken.
	lockedFor(t, "a change after five wrong tries", st.ChangeLock(ctx, "tries-parent", tv, code("9999"), code("482913"), false), 15*time.Minute)
	if tries := triesOf(t, st, "tries-parent", tv); tries != 5 {
		t.Errorf("a count of %d after five wrong tries and four not taken, want 5", tries)
	}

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
	later(t, st, "tries-parent", 14*time.Minute)
	lockedFor(t, "14 minutes later", st.CheckLock(ctx, "tries-parent", tv, "482913"), time.Minute)
	// When the 15 minutes are up the count starts again.
	later(t, st, "tries-parent", time.Minute)
	wrong(t, "the first wrong try after the time is up", st.CheckLock(ctx, "tries-parent", tv, "0000"), 4)
	if err := st.CheckLock(ctx, "tries-parent", tv, "482913"); err != nil {
		t.Errorf("the right code after the time is up: %v", err)
	}
}

// No answer says more than the 15 minutes are left. A try that began before
// the one that used up the tries, and was taken after it, reads the time
// once it holds the account's row, not when it began (the tries at once
// below hold that); and a count stamped after the time a try reads, as a
// database's clock set back leaves it, is said as the 15 minutes.
func TestPC13NoMoreThanFifteenMinutesAreSaid(t *testing.T) {
	quickCodes(t)
	st := testStore(t)
	ctx := context.Background()
	setCode(t, st, "said-parent", "482913")
	for range 4 {
		_ = st.CheckLock(ctx, "said-parent", tv, "0000")
	}
	locked(t, "the fifth wrong try", st.CheckLock(ctx, "said-parent", tv, "0000"))
	// The count as of 5 seconds from now.
	later(t, st, "said-parent", -5*time.Second)
	if wait := locked(t, "a count stamped 5 seconds from now", st.CheckLock(ctx, "said-parent", tv, "482913")); wait != 15*time.Minute {
		t.Errorf("a count stamped 5 seconds from now: no try for %v, want the 15 minutes", wait)
	}
	// And the account's time without tries, ending 15 minutes and 5 seconds
	// from now.
	setCode(t, st, "said-parent", "482913")
	for i := range 9 {
		_ = st.CheckLock(ctx, "said-parent", madeUp(i), "0000")
	}
	locked(t, "the tenth wrong try", st.CheckLock(ctx, "said-parent", madeUp(9), "0000"))
	later(t, st, "said-parent", -5*time.Second)
	if wait := locked(t, "a time without tries that ends 5 seconds late", st.CheckLock(ctx, "said-parent", phone, "482913")); wait != 15*time.Minute {
		t.Errorf("a time without tries that ends 5 seconds late: no try for %v, want the 15 minutes", wait)
	}
	// Whole seconds, rounded up: 10 minutes later, 4 minutes 55 and a bit
	// are left, said as 4 minutes 55 or 56.
	later(t, st, "said-parent", 10*time.Minute+10*time.Second)
	if wait := locked(t, "10 minutes later", st.CheckLock(ctx, "said-parent", phone, "482913")); wait > 4*time.Minute+56*time.Second || wait < 4*time.Minute+50*time.Second || wait%time.Second != 0 {
		t.Errorf("10 minutes later: no try for %v, want 4 minutes 55, in whole seconds", wait)
	}
}

// A count ends with a right code from its device; with every other count of
// the account when the code is changed, set anew or cleared by an admin; and
// by itself 15 minutes after its last wrong try, not after its first. So a
// count of four left from before never leaves a new code with one try. A
// count that ended is no row.
func TestPC13ACountEnds(t *testing.T) {
	quickCodes(t)
	st := testStore(t)
	ctx := context.Background()
	four := func(user string, devices ...string) {
		t.Helper()
		for _, device := range devices {
			for left := 4; left >= 1; left-- {
				wrong(t, "a wrong try", st.CheckLock(ctx, user, device, "0000"), left)
			}
		}
	}
	none := func(what, user string) {
		t.Helper()
		if rows, _ := countsOf(t, st, user); rows != 0 {
			t.Errorf("%s: %d counts of the account are kept, want none", what, rows)
		}
	}

	// A right code.
	setCode(t, st, "ends-right", "482913")
	four("ends-right", tv)
	if err := st.CheckLock(ctx, "ends-right", tv, "482913"); err != nil {
		t.Fatalf("the right code on the last try: %v", err)
	}
	none("after a right code", "ends-right")
	wrong(t, "a wrong try after the right code", st.CheckLock(ctx, "ends-right", tv, "0000"), 4)

	// By itself: 14 minutes after the fourth wrong try the fifth is the
	// fifth; 15 minutes after it, a wrong try is the first again.
	setCode(t, st, "ends-time", "482913")
	four("ends-time", tv, phone)
	later(t, st, "ends-time", 14*time.Minute)
	locked(t, "a fifth wrong try 14 minutes after the fourth", st.CheckLock(ctx, "ends-time", tv, "0000"))
	later(t, st, "ends-time", time.Minute)
	wrong(t, "a wrong try 15 minutes after the fourth", st.CheckLock(ctx, "ends-time", phone, "0000"), 4)
	// The last wrong try counts, not the first: one a minute for four
	// minutes, and the count is still there 14 minutes after the fourth.
	setCode(t, st, "ends-last", "482913")
	for left := 4; left >= 1; left-- {
		wrong(t, "a wrong try a minute after the one before", st.CheckLock(ctx, "ends-last", tv, "0000"), left)
		later(t, st, "ends-last", time.Minute)
	}
	later(t, st, "ends-last", 13*time.Minute)
	locked(t, "a fifth wrong try 14 minutes after the fourth, 17 after the first", st.CheckLock(ctx, "ends-last", tv, "0000"))

	// An admin clears the code: every count of the account ends, and the
	// new code has its five tries.
	setCode(t, st, "ends-cleared", "482913")
	four("ends-cleared", tv, phone)
	if err := st.ClearLock(ctx, "ends-cleared"); err != nil {
		t.Fatal(err)
	}
	none("after an admin's clearing", "ends-cleared")
	if err := st.ChangeLock(ctx, "ends-cleared", phone, code("2468"), nil, false); err != nil {
		t.Fatal(err)
	}
	wrong(t, "the new code's first wrong try on the device that had four", st.CheckLock(ctx, "ends-cleared", tv, "0000"), 4)

	// Set anew by a fresh sign-in, and changed by the current code from
	// another device: every count ends, the one of a device whose tries
	// were used up too.
	for what, change := range map[string]func(user string) error{
		"a fresh sign-in":  func(user string) error { return st.ChangeLock(ctx, user, phone, code("2468"), nil, true) },
		"the current code": func(user string) error { return st.ChangeLock(ctx, user, phone, code("2468"), code("482913"), false) },
		"a removal":        func(user string) error { return st.ChangeLock(ctx, user, phone, nil, code("482913"), false) },
	} {
		user := "ends-" + what
		setCode(t, st, user, "482913")
		four(user, tv, tablet)
		locked(t, "the fifth wrong try", st.CheckLock(ctx, user, tv, "0000"))
		if err := change(user); err != nil {
			t.Fatalf("a change by %s: %v", what, err)
		}
		none("after a change by "+what, user)
		if what == "a removal" {
			continue
		}
		if err := st.CheckLock(ctx, user, tv, "2468"); err != nil {
			t.Errorf("the new code, by %s, on the device whose tries were used up: %v", what, err)
		}
	}
}

// The wrong tries of all an account's devices are counted together: ten of
// them, each from a device its caller made up, and no try is taken from any
// device of the account for 15 minutes, the eleventh device's neither, a
// right code's neither. The tenth is itself answered so. A fresh sign-in
// takes no try: it still sets a new code, which ends every count. The
// account keeps a row for each of the ten, and none for a try not taken.
func TestPC13TenWrongTriesOverMadeUpDevicesLockTheAccount(t *testing.T) {
	quickCodes(t)
	st := testStore(t)
	ctx := context.Background()
	if LockAccountTries != 10 {
		t.Fatalf("%d wrong tries of all its devices lock an account, want 10", LockAccountTries)
	}
	const user = "ten-parent"
	setCode(t, st, user, "482913")
	setCode(t, st, "ten-other", "482913")

	// Each try from a new device: the device has 4 tries left each time,
	// the account 9 down to 1, and the fewer of the two is said.
	for i, left := range []int{4, 4, 4, 4, 4, 4, 3, 2, 1} {
		wrong(t, fmt.Sprintf("wrong try %d, from a device made up for it", i+1), st.CheckLock(ctx, user, madeUp(i), "0000"), left)
	}
	if wait := locked(t, "the tenth wrong try", st.CheckLock(ctx, user, madeUp(9), "0000")); wait != 15*time.Minute {
		t.Errorf("the tenth wrong try: no try for %v, want the 15 minutes", wait)
	}
	for what, err := range map[string]error{
		"the right code from an eleventh device":        st.CheckLock(ctx, user, madeUp(10), "482913"),
		"a wrong code from a twelfth":                   st.CheckLock(ctx, user, madeUp(11), "0000"),
		"the right code from a device that had a try":   st.CheckLock(ctx, user, madeUp(0), "482913"),
		"a change with the current code from the tv":    st.ChangeLock(ctx, user, tv, code("2468"), code("482913"), false),
		"a removal with the current code from the tv":   st.ChangeLock(ctx, user, tv, nil, code("482913"), false),
		"the right code from a thirteenth, made up too": st.CheckLock(ctx, user, madeUp(12), "482913"),
	} {
		lockedFor(t, what, err, 15*time.Minute)
	}
	if rows, tries := countsOf(t, st, user); rows != 10 || tries != 10 {
		t.Errorf("%d counts with %d tries kept of the account, want the ten that were taken", rows, tries)
	}
	if err := st.CheckLock(ctx, "ten-other", madeUp(10), "482913"); err != nil {
		t.Errorf("another account, on a device the first tried from: %v", err)
	}

	// A change with neither the current code nor a fresh sign-in is refused
	// as ever; a fresh sign-in sets a new code, and every count is over.
	if err := st.ChangeLock(ctx, user, madeUp(10), code("2468"), nil, false); !errors.Is(err, ErrCurrentNeeded) {
		t.Errorf("a change with neither, while no try is taken: %v, want ErrCurrentNeeded", err)
	}
	if err := st.ChangeLock(ctx, user, madeUp(10), code("2468"), nil, true); err != nil {
		t.Fatalf("a new code by a fresh sign-in, while no try is taken: %v", err)
	}
	if rows, _ := countsOf(t, st, user); rows != 0 {
		t.Errorf("%d counts kept after the new code, want none", rows)
	}
	if err := st.CheckLock(ctx, user, madeUp(10), "2468"); err != nil {
		t.Errorf("the new code from the eleventh device: %v", err)
	}
	wrong(t, "the old code", st.CheckLock(ctx, user, madeUp(11), "482913"), 4)
}

// The account's time without tries and a device's each end by themselves,
// and the later of the two is the one said; a count that ended is not added
// up, and a right code takes its device's tries out of the sum.
func TestPC13TheAccountsCountEndsAsADevicesDoes(t *testing.T) {
	quickCodes(t)
	st := testStore(t)
	ctx := context.Background()
	const user = "sum-parent"
	setCode(t, st, user, "482913")
	wrongs := func(device string, n int) {
		t.Helper()
		for range n {
			var w *WrongCode
			if err := st.CheckLock(ctx, user, device, "0000"); !errors.As(err, &w) {
				t.Fatalf("a wrong try: %v, want a wrong code", err)
			}
		}
	}

	// The tv's tries are used up; 10 minutes later five more from five
	// other devices are the account's tenth: the tv, with 5 minutes left of
	// its own, waits the account's 15.
	wrongs(tv, 4)
	locked(t, "the tv's fifth wrong try", st.CheckLock(ctx, user, tv, "0000"))
	later(t, st, user, 10*time.Minute)
	lockedFor(t, "the tv, 10 minutes later", st.CheckLock(ctx, user, tv, "482913"), 5*time.Minute)
	for i := range 4 {
		wrongs(madeUp(i), 1)
	}
	if wait := locked(t, "the account's tenth wrong try", st.CheckLock(ctx, user, madeUp(4), "0000")); wait != 15*time.Minute {
		t.Errorf("the account's tenth wrong try: no try for %v, want the 15 minutes", wait)
	}
	lockedFor(t, "the tv, once the account has its ten", st.CheckLock(ctx, user, tv, "482913"), 15*time.Minute)
	// 6 minutes later the tv's own count has ended; the account's has 9
	// minutes left, for the tv as for a device that never tried.
	later(t, st, user, 6*time.Minute)
	lockedFor(t, "the tv, its own time up", st.CheckLock(ctx, user, tv, "482913"), 9*time.Minute)
	lockedFor(t, "a device that never tried", st.CheckLock(ctx, user, tablet, "482913"), 9*time.Minute)
	// And 9 minutes after that every count has ended.
	later(t, st, user, 9*time.Minute)
	if err := st.CheckLock(ctx, user, tv, "482913"); err != nil {
		t.Fatalf("the right code when every time is up: %v", err)
	}
	wrong(t, "a wrong try when every time is up", st.CheckLock(ctx, user, tablet, "0000"), 4)

	// Nine wrong tries, then 15 minutes: the next is the first again.
	setCode(t, st, user, "482913")
	for i := range 9 {
		wrongs(madeUp(i), 1)
	}
	later(t, st, user, 15*time.Minute)
	wrong(t, "a wrong try 15 minutes after the ninth", st.CheckLock(ctx, user, madeUp(9), "0000"), 4)

	// A right code ends its device's count, and those tries are not the
	// account's any more: four wrong and the right one, twice over, and
	// nine wrong tries from other devices are all still taken.
	setCode(t, st, user, "482913")
	for range 2 {
		wrongs(tv, 4)
		if err := st.CheckLock(ctx, user, tv, "482913"); err != nil {
			t.Fatalf("the right code after four wrong: %v", err)
		}
	}
	for i := range 9 {
		wrongs(madeUp(i), 1)
	}
	if rows, tries := countsOf(t, st, user); rows != 9 || tries != 9 {
		t.Errorf("%d counts with %d tries, want the nine of the other devices", rows, tries)
	}
	// The right code as the account's tenth try: taken, twice over, and no
	// time without tries is left behind; a wrong code then is the tenth.
	for _, device := range []string{tablet, tv} {
		if err := st.CheckLock(ctx, user, device, "482913"); err != nil {
			t.Fatalf("the right code as the tenth try: %v", err)
		}
	}
	if wait := locked(t, "a wrong code as the tenth try", st.CheckLock(ctx, user, tablet, "0000")); wait != 15*time.Minute {
		t.Errorf("a wrong code as the tenth try: no try for %v, want the 15 minutes", wait)
	}
}

// A count that ended is deleted by the next try, of any account: an account
// that never comes back leaves no rows.
func TestPC13CountsThatEndedAreDeleted(t *testing.T) {
	quickCodes(t)
	st := testStore(t)
	ctx := context.Background()
	setCode(t, st, "swept-gone", "482913")
	setCode(t, st, "swept-here", "482913")
	for i := range 3 {
		wrong(t, "a wrong try", st.CheckLock(ctx, "swept-gone", madeUp(i), "0000"), 4)
	}
	wrong(t, "a wrong try", st.CheckLock(ctx, "swept-here", tv, "0000"), 4)
	later(t, st, "swept-gone", 14*time.Minute)
	wrong(t, "another account's wrong try, 14 minutes later", st.CheckLock(ctx, "swept-here", tv, "0000"), 3)
	if rows, _ := countsOf(t, st, "swept-gone"); rows != 3 {
		t.Errorf("%d counts kept 14 minutes after their last wrong try, want the 3", rows)
	}
	later(t, st, "swept-gone", time.Minute)
	// Any account's try, a right code's too.
	if err := st.CheckLock(ctx, "swept-here", phone, "482913"); err != nil {
		t.Fatal(err)
	}
	if rows, _ := countsOf(t, st, "swept-gone"); rows != 0 {
		t.Errorf("%d counts kept 15 minutes after their last wrong try, after another account's try", rows)
	}
	if rows, tries := countsOf(t, st, "swept-here"); rows != 1 || tries != 2 {
		t.Errorf("the other account's own count: %d rows, %d tries; want its 2 tries", rows, tries)
	}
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
// code, how many answered that no try is taken, and anything else, among it
// an answer that none is taken for longer than LockedFor, or for no time.
func tally(errs []error) (left []int, lockedOut int, other []error) {
	for _, err := range errs {
		var w *WrongCode
		var l *LockedOut
		switch {
		case errors.As(err, &w):
			left = append(left, w.TriesLeft)
		case errors.As(err, &l) && (l.RetryAfter > LockedFor || l.RetryAfter < time.Second):
			other = append(other, fmt.Errorf("no try taken for %v", l.RetryAfter))
		case errors.As(err, &l):
			lockedOut++
		default:
			other = append(other, err)
		}
	}
	sort.Ints(left)
	return left, lockedOut, other
}

// Tries sent at the same moment get no free try. Of 24 wrong codes at once
// from one device five are taken, each the count's next: four answer their
// tries left, 4 down to 1, and the count stands at five; with one try left,
// one is taken; a wrong current code of a change counts with them. Of 30 at
// once from 30 devices made up for them, ten are taken.
func TestPC13TriesAtOnceGetNoFreeTry(t *testing.T) {
	quickCodes(t)
	// The tries are about their counts: each waits for its hash's slot for
	// as long as a slow machine takes.
	slotsFor(t, runtime.GOMAXPROCS(0), time.Minute)
	st := testStore(t)
	ctx := context.Background()
	check := func(user, device string) func() error {
		return func() error { return st.CheckLock(ctx, user, device, "0000") }
	}
	change := func(user, device string) func() error {
		return func() error {
			return st.ChangeLock(ctx, user, device, code("9999"), code("0000"), false)
		}
	}
	many := func(n int, try ...func() error) []func() error {
		var out []func() error
		for i := range n {
			out = append(out, try[i%len(try)])
		}
		return out
	}

	setCode(t, st, "once-one", "482913")
	left, lockedOut, other := tally(atOnce(many(24, check("once-one", tv))))
	if len(other) != 0 || lockedOut != 20 || fmt.Sprint(left) != "[1 2 3 4]" {
		t.Errorf("24 wrong codes at once: %v tries left, %d answered no try taken, %v; want 1 to 4 left and 20", left, lockedOut, other)
	}
	if rows, tries := countsOf(t, st, "once-one"); rows != 1 || tries != 5 {
		t.Errorf("after them %d counts with %d tries; want the device's 5, the tries taken", rows, tries)
	}
	locked(t, "the right code after them", st.CheckLock(ctx, "once-one", tv, "482913"))

	// One try left: of 12 at once, one is taken.
	setCode(t, st, "once-last", "482913")
	for range 4 {
		_ = st.CheckLock(ctx, "once-last", phone, "0000")
	}
	left, lockedOut, other = tally(atOnce(many(12, check("once-last", phone))))
	if len(other) != 0 || lockedOut != 12 || len(left) != 0 {
		t.Errorf("12 wrong codes at once with one try left: %v, %d answered no try taken, %v; want all 12", left, lockedOut, other)
	}
	if tries := triesOf(t, st, "once-last", phone); tries != 5 {
		t.Errorf("after them a count of %d, want 5: one of the 12 taken", tries)
	}

	// Checks and changes with a wrong current code share the count.
	setCode(t, st, "once-both", "482913")
	left, lockedOut, other = tally(atOnce(many(16, check("once-both", tablet), change("once-both", tablet))))
	if len(other) != 0 || lockedOut != 12 || fmt.Sprint(left) != "[1 2 3 4]" {
		t.Errorf("16 wrong checks and changes at once: %v tries left, %d answered no try taken, %v; want 1 to 4 left and 12", left, lockedOut, other)
	}
	if tries := triesOf(t, st, "once-both", tablet); tries != 5 {
		t.Errorf("after them a count of %d, want 5", tries)
	}
	later(t, st, "once-both", 15*time.Minute)
	if err := st.CheckLock(ctx, "once-both", tablet, "482913"); err != nil {
		t.Errorf("the code after wrong changes: %v, want it unchanged", err)
	}

	// By account: 30 at once, each from a device made up for it. Ten are
	// taken: nine answer their tries left, the tenth and the 20 not taken
	// that none is.
	setCode(t, st, "once-many", "482913")
	var each []func() error
	for i := range 30 {
		each = append(each, check("once-many", madeUp(i)))
	}
	left, lockedOut, other = tally(atOnce(each))
	if len(other) != 0 || lockedOut != 21 || fmt.Sprint(left) != "[1 2 3 4 4 4 4 4 4]" {
		t.Errorf("30 wrong codes at once from 30 devices: %v tries left, %d answered no try taken, %v; want nine, 1 to 4 left, and 21", left, lockedOut, other)
	}
	if rows, tries := countsOf(t, st, "once-many"); rows != 10 || tries != 10 {
		t.Errorf("after them %d counts with %d tries; want 10 of 1, the tries taken", rows, tries)
	}
	locked(t, "the right code from another device after them", st.CheckLock(ctx, "once-many", tv, "482913"))
}

// As many hashes are made or compared at the same time as the process has
// processors, in the whole process. With one slot, and a compare that holds
// it, every other call that would hash waits for it and is answered busy: no
// try is taken, nothing is hashed and nothing changes, and a caller that
// goes is not waited for. What hashes nothing is not held up. Once the slot
// is free the calls go through, never more at once than there are slots.
func TestPC13AsManyHashesAtOnceAsProcessors(t *testing.T) {
	if want := min(runtime.GOMAXPROCS(0), 2); cap(hashSlots) != want || hashWait != 2*time.Second {
		t.Fatalf("%d slots and a wait of %v; want one a processor and two at most, %d, and 2 s", cap(hashSlots), hashWait, want)
	}
	quickCodes(t)
	st := testStore(t)
	ctx := context.Background()
	const user = "slot-parent"
	setCode(t, st, user, "482913")

	slotsFor(t, 1, 100*time.Millisecond)
	bcryptMake, bcryptCompare := makeHash, compareHash
	t.Cleanup(func() { makeHash, compareHash = bcryptMake, bcryptCompare })
	var (
		made    atomic.Int32
		begun   sync.Once
		entered = make(chan struct{})
		letGo   = make(chan struct{})
	)
	makeHash = func(code []byte, cost int) ([]byte, error) {
		made.Add(1)
		return bcryptMake(code, cost)
	}
	compareHash = func(hash, code []byte) error {
		begun.Do(func() { close(entered) })
		<-letGo
		return bcryptCompare(hash, code)
	}
	first := make(chan error, 1)
	go func() { first <- st.CheckLock(ctx, user, tv, "0000") }()
	<-entered // its try is taken, and it holds the one slot

	for what, call := range map[string]func() error{
		"a wrong code from another device": func() error { return st.CheckLock(ctx, user, phone, "0000") },
		"the right code":                   func() error { return st.CheckLock(ctx, user, tablet, "482913") },
		"a change with the current code":   func() error { return st.ChangeLock(ctx, user, phone, code("9999"), code("482913"), false) },
		"a new code by a fresh sign-in":    func() error { return st.ChangeLock(ctx, user, phone, code("9999"), nil, true) },
		"another account's first code":     func() error { return st.ChangeLock(ctx, "slot-other", tv, code("1234"), nil, false) },
	} {
		start := time.Now()
		if err := call(); !errors.Is(err, ErrLockBusy) {
			t.Errorf("%s, the one slot taken: %v, want ErrLockBusy", what, err)
		}
		if took := time.Since(start); took < 100*time.Millisecond || took > 10*time.Second {
			t.Errorf("%s, the one slot taken: answered after %v, want after the wait of 100 ms", what, took)
		}
	}
	// A caller that goes before a slot frees is not waited for.
	hashWait = time.Minute
	leaving, leave := context.WithTimeout(ctx, 50*time.Millisecond)
	start := time.Now()
	if err := st.CheckLock(leaving, user, phone, "0000"); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("a caller that went while it waited: %v, want its context's error", err)
	}
	leave()
	if took := time.Since(start); took > 10*time.Second {
		t.Errorf("a caller that went was waited for, %v", took)
	}
	// No try but the first's, no hash made, no code changed or set.
	if rows, tries := countsOf(t, st, user); rows != 1 || tries != 1 || triesOf(t, st, user, tv) != 1 {
		t.Errorf("%d counts with %d tries, want the one try that holds the slot", rows, tries)
	}
	if n := made.Load(); n != 0 {
		t.Errorf("%d hashes made while the slot was taken, want none", n)
	}
	if state, err := st.LockOf(ctx, "slot-other"); err != nil || state.Set {
		t.Errorf("another account's first code, refused as busy, is set: %+v, %v", state, err)
	}
	// What hashes nothing waits for no slot.
	start = time.Now()
	if err := st.ChangeLock(ctx, user, phone, code("9999"), nil, false); !errors.Is(err, ErrCurrentNeeded) {
		t.Errorf("a change with neither, the one slot taken: %v, want ErrCurrentNeeded", err)
	}
	if state, err := st.LockOf(ctx, user); err != nil || !state.Set {
		t.Errorf("the code's state, the one slot taken: %+v, %v", state, err)
	}
	if took := time.Since(start); took > 10*time.Second {
		t.Errorf("what hashes nothing waited for the slot, %v", took)
	}

	close(letGo)
	wrong(t, "the try that held the slot", <-first, 4)
	if err := st.CheckLock(ctx, user, tablet, "482913"); err != nil {
		t.Errorf("the code, once the slot is free: %v, want it unchanged", err)
	}

	// Two slots, eight right codes at once from eight devices: all go
	// through, two at a time. (Eight: a try is the account's until its
	// code proves right, and ten at once would be its ten.)
	slotsFor(t, 2, time.Minute)
	var now, most atomic.Int32
	compareHash = func(hash, code []byte) error {
		n := now.Add(1)
		for {
			m := most.Load()
			if n <= m || most.CompareAndSwap(m, n) {
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
		now.Add(-1)
		return bcryptCompare(hash, code)
	}
	var eight []func() error
	for i := range 8 {
		eight = append(eight, func() error { return st.CheckLock(ctx, user, madeUp(i), "482913") })
	}
	for i, err := range atOnce(eight) {
		if err != nil {
			t.Errorf("right code %d of eight at once: %v", i, err)
		}
	}
	if m := most.Load(); m != 2 {
		t.Errorf("%d hashes were compared at the same time, want the 2 there are slots for", m)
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
	if tries := triesOf(t, st, user, tv); tries != -1 {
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
	if tries := triesOf(t, st, user, tv); tries != -1 {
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
	if tries := triesOf(t, st, user, tablet); tries != -1 {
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
	slotsFor(t, runtime.GOMAXPROCS(0), time.Minute)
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
		if err := st.p.QueryRow(ctx, `SELECT count(*) FROM account_locks WHERE user_id = $1`, user).Scan(&codes); err != nil {
			t.Fatal(err)
		}
		counts, _ = countsOf(t, st, user)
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
	// Refused before anything is hashed: the bearer of a deleted account
	// costs no hash.
	var hashed atomic.Int32
	bcryptMake, bcryptCompare := makeHash, compareHash
	makeHash = func(code []byte, cost int) ([]byte, error) {
		hashed.Add(1)
		return bcryptMake(code, cost)
	}
	compareHash = func(hash, code []byte) error {
		hashed.Add(1)
		return bcryptCompare(hash, code)
	}
	t.Cleanup(func() { makeHash, compareHash = bcryptMake, bcryptCompare })
	for what, err := range map[string]error{
		"a new code": st.ChangeLock(ctx, "gone-kid", tv, code("1234"), nil, true),
		"a removal":  st.ChangeLock(ctx, "gone-kid", tv, nil, nil, false),
		"a check":    st.CheckLock(ctx, "gone-kid", tv, "482913"),
	} {
		if !errors.Is(err, ErrAccountDeleted) {
			t.Errorf("%s for the deleted account: %v, want ErrAccountDeleted", what, err)
		}
	}
	if n := hashed.Load(); n != 0 {
		t.Errorf("%d hashes made or compared for the deleted account, want none", n)
	}
	if err := st.ClearLock(ctx, "gone-kid"); err != nil {
		t.Errorf("an admin clearing the deleted account's code: %v", err)
	}
	if codes, counts := rows("gone-kid"); codes != 0 || counts != 0 {
		t.Errorf("after writes for the deleted account: %d codes and %d counts kept", codes, counts)
	}
}

// An admin's deletion that fails half-way leaves the account its code. It
// deletes the data before portal-api deletes the account, and keeps the code
// and the counts of its wrong tries: while it goes on they are refused as
// every write is; once it is forgotten (portal-api could not delete the
// account) the code is the account's as before, its count too. A deletion
// that is not forgotten is the account gone: its code and counts go with its
// id, after the hour, at the next write of any account. An admin's clearing
// clears a code so kept.
func TestAnAdminsDeletionKeepsTheCodeUntilTheAccountIsGone(t *testing.T) {
	quickCodes(t)
	st := testStore(t)
	ctx := context.Background()
	rows := func(user string) (codes, counts int) {
		t.Helper()
		if err := st.p.QueryRow(ctx, `SELECT count(*) FROM account_locks WHERE user_id = $1`, user).Scan(&codes); err != nil {
			t.Fatal(err)
		}
		counts, _ = countsOf(t, st, user)
		return codes, counts
	}
	adminDeletes := func(user string) string {
		t.Helper()
		d, err := st.DeleteUserDataBeforeAccount(ctx, user)
		if err != nil {
			t.Fatal(err)
		}
		if err := d.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		return d.ID
	}
	for _, user := range []string{"half-kid", "half-parent", "half-guest", "half-other"} {
		setCode(t, st, user, "482913")
		wrong(t, "a wrong try", st.CheckLock(ctx, user, phone, "0000"), 4)
	}

	// Half-way: the data is deleted, the code and its count are kept and
	// refused until the deletion is forgotten; then the code is the
	// account's, and its count goes on where it was.
	deletion := adminDeletes("half-kid")
	if codes, counts := rows("half-kid"); codes != 1 || counts != 1 {
		t.Errorf("after an admin's deletion: %d codes and %d counts kept, want 1 and 1", codes, counts)
	}
	if err := st.CheckLock(ctx, "half-kid", tv, "482913"); !errors.Is(err, ErrAccountDeleted) {
		t.Errorf("a check while the deletion goes on: %v, want ErrAccountDeleted", err)
	}
	if err := st.ForgetDeletion(ctx, "half-kid", deletion); err != nil {
		t.Fatal(err)
	}
	if state, err := st.LockOf(ctx, "half-kid"); err != nil || !state.Set {
		t.Errorf("after the deletion was forgotten: %+v, %v; want the code set", state, err)
	}
	wrong(t, "a wrong try after the deletion was forgotten", st.CheckLock(ctx, "half-kid", phone, "0000"), 3)
	if err := st.CheckLock(ctx, "half-kid", tv, "482913"); err != nil {
		t.Errorf("the right code after the deletion was forgotten: %v", err)
	}

	// Not forgotten: past the hour the account is gone, and its code and
	// counts go with its id at the next write, of any account.
	adminDeletes("half-parent")
	deletedAgo(t, st, "half-parent", DeletedAccountKept-time.Minute)
	if err := st.CheckAccount(ctx, "half-other"); err != nil {
		t.Fatal(err)
	}
	if codes, counts := rows("half-parent"); codes != 1 || counts != 1 {
		t.Errorf("a minute before the hour's end: %d codes and %d counts kept, want 1 and 1", codes, counts)
	}
	deletedAgo(t, st, "half-parent", DeletedAccountKept+time.Minute)
	if err := st.CheckAccount(ctx, "half-other"); err != nil {
		t.Fatal(err)
	}
	if codes, counts := rows("half-parent"); codes != 0 || counts != 0 {
		t.Errorf("past the hour, not forgotten: %d codes and %d counts kept, want none", codes, counts)
	}
	if codes, counts := rows("half-other"); codes != 1 || counts != 1 {
		t.Errorf("another account's, after the sweep: %d codes and %d counts, want 1 and 1", codes, counts)
	}

	// An admin's clearing while the deletion goes on clears.
	deletion = adminDeletes("half-guest")
	if err := st.ClearLock(ctx, "half-guest"); err != nil {
		t.Fatal(err)
	}
	if codes, counts := rows("half-guest"); codes != 0 || counts != 0 {
		t.Errorf("cleared while the deletion goes on: %d codes and %d counts kept, want none", codes, counts)
	}
	if err := st.ForgetDeletion(ctx, "half-guest", deletion); err != nil {
		t.Fatal(err)
	}
	if state, err := st.LockOf(ctx, "half-guest"); err != nil || state.Set {
		t.Errorf("cleared, and the deletion forgotten: %+v, %v; want no code", state, err)
	}
}

// An admin's clearing removes the code, also where there is none, and
// nobody else's.
func TestPC13AnAdminClearsTheCode(t *testing.T) {
	quickCodes(t)
	st := testStore(t)
	ctx := context.Background()
	setCode(t, st, "clear-parent", "482913")
	setCode(t, st, "clear-other", "482913")
	wrong(t, "a wrong try", st.CheckLock(ctx, "clear-parent", tv, "0000"), 4)
	wrong(t, "another account's wrong try", st.CheckLock(ctx, "clear-other", tv, "0000"), 4)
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
	if state, _ := st.LockOf(ctx, "clear-other"); !state.Set {
		t.Error("clearing one account's code cleared another's")
	}
	if tries := triesOf(t, st, "clear-other", tv); tries != 1 {
		t.Errorf("clearing one account's code left another's count at %d, want its 1", tries)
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
