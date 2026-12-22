package store

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"
)

// Every table of the migrated database is one of accountTables, or is named
// here with its columns as one that keeps nothing of an account. So a later
// migration that adds a table, or a column to one named here, fails this test
// until its author has said which it is: a table of an account's rows left out
// of accountTables would be neither deleted with the account nor counted.
func TestEveryTableIsCountedOrNamed(t *testing.T) {
	st := testStore(t)
	other := map[string][]string{
		// The mark a deletion writes, by the account's id, for an hour: not
		// something of the account's that is kept (deleted.go).
		"deleted_accounts":  {"deleted_at", "deletion", "user_id"},
		"feedback_reports":  {"count", "fingerprint", "first_seen", "last_seen", "project_id", "tracker", "work_package_id"},
		"schema_migrations": {"applied_at", "version"},
	}

	rows, err := st.p.Query(context.Background(),
		`SELECT table_name::text, column_name::text FROM information_schema.columns
		 WHERE table_schema = current_schema() ORDER BY 1, 2`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	tables := map[string][]string{}
	for rows.Next() {
		var table, column string
		if err := rows.Scan(&table, &column); err != nil {
			t.Fatal(err)
		}
		tables[table] = append(tables[table], column)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}

	listed := map[string]accountTable{}
	for _, a := range accountTables {
		if _, twice := listed[a.name]; twice {
			t.Errorf("%s is listed twice", a.name)
		}
		listed[a.name] = a
		if tables[a.name] == nil {
			t.Errorf("%s is listed, and there is no such table", a.name)
		}
	}
	for table, columns := range tables {
		a, counted := listed[table]
		named, isOther := other[table]
		switch {
		case counted && isOther:
			t.Errorf("%s is listed and named as keeping nothing of an account", table)
		case counted && !a.list && !slices.Contains(columns, "user_id"):
			t.Errorf("%s is listed and has no user_id", table)
		case !counted && !isOther:
			t.Errorf("the table %s (%v) is new: where it keeps rows of an account, add it to accountTables; else name it here", table, columns)
		case isOther && !slices.Equal(columns, named):
			t.Errorf("%s has the columns %v, named here with %v: where one holds an account's id, add the table to accountTables", table, columns, named)
		}
	}
}

// withData is what a count reads of st, the count given back at once.
func withData(ctx context.Context, st *Store) ([]AccountData, error) {
	accounts, done, err := st.BeginAccountCount(ctx)
	if err != nil {
		return nil, err
	}
	done()
	return accounts, nil
}

// Each table counts: an account with a row in one of them alone is one with
// data, with its rows and the time of the last. What the count finds a
// deletion takes.
func TestAccountsWithData(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	start := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	later := 72 * time.Hour // past the row's first time, within none of the others'
	const hash = `sha256(convert_to($1, 'UTF8'))`
	// A row of the account $1, written at $2.
	row := map[string]string{
		"playback_progress": `INSERT INTO playback_progress (user_id, item_id, position_sec, duration_sec, updated_at) VALUES ($1, 'm', 60, 600, $2)`,
		"watched_history":   `INSERT INTO watched_history (user_id, item_id, watched_at) VALUES ($1, 'm', $2)`,
		"viewings":          `INSERT INTO viewings (user_id, item_id, watched_at) VALUES ($1, 'm', $2)`,
		"likes":             `INSERT INTO likes (user_id, item_id, liked_at) VALUES ($1, 'm', $2)`,
		"watchlist":         `INSERT INTO watchlist (user_id, item_id, added_at) VALUES ($1, 'm', $2)`,
		"account_settings":  `INSERT INTO account_settings (user_id, updated_at) VALUES ($1, $2)`,
		"watchlists":        `INSERT INTO watchlists (id, user_id, name, created_at) VALUES ('w-' || $1, $1, 'n', $2)`,
		// An item's list is of an earlier time: the item's is the account's last.
		"watchlist_items": `WITH list AS (INSERT INTO watchlists (id, user_id, name, created_at) VALUES ('i-' || $1, $1, 'n', '2025-01-01') RETURNING id)
			INSERT INTO watchlist_items (list_id, item_id, added_at) SELECT id, 'm', $2 FROM list`,
		// Used, and beaten, after it was made: the later of the two counts.
		"cast_passes": `INSERT INTO cast_passes (pass_hash, user_id, item_id, file_ids, subtitle_ids, font_ids, marks, created_at, used_at)
			VALUES (` + hash + `, $1, 'm', '{}', '{}', '{}', '', '2025-01-01', $2)`,
		// A session's end, ahead of it, is no activity.
		"cast_sessions": `INSERT INTO cast_sessions (session_hash, user_id, item_id, file_ids, subtitle_ids, font_ids, marks, created_at, expires_at)
			VALUES (` + hash + `, $1, 'm', '{}', '{}', '{}', '', $2, '2099-01-01')`,
		"play_sessions": `INSERT INTO play_sessions (id, user_id, user_name, kind, item_id, device_id, device_name, device_kind, client, started_at, last_beat_at, expires_at)
			VALUES ('p', $1, 'n', 'play', 'm', 'd', 'n', 'tv', 'c', '2025-01-01', $2, '2099-01-01')`,
		"account_lock_tries": `INSERT INTO account_lock_tries (user_id, device, tries, tried_at) VALUES ($1, 'd', 1, $2)`,
		"account_locks":      `INSERT INTO account_locks (user_id, code_hash, set_at) VALUES ($1, 'h', $2)`,
		"own_deletions":      `INSERT INTO own_deletions (user_id, deletion, begun_at, try_after) VALUES ($1, 'x', $2, '2099-01-01')`,
	}

	var want []AccountData
	for i, table := range accountTables {
		insert, ok := row[table.name]
		if !ok {
			t.Fatalf("no row to count here for the table %s", table.name)
		}
		a := AccountData{UserID: "only-" + table.name, Rows: 1, LastActivity: start.Add(time.Duration(i) * later)}
		if table.list {
			a.Rows = 2 // the item and its list
		}
		if _, err := st.p.Exec(ctx, insert, a.UserID, a.LastActivity); err != nil {
			t.Fatalf("%s: %v", table.name, err)
		}
		want = append(want, a)
	}
	// The mark of a deletion alone is no data.
	if _, err := st.p.Exec(ctx, `INSERT INTO deleted_accounts (user_id, deleted_at, deletion) VALUES ('marked', now(), 'x')`); err != nil {
		t.Fatal(err)
	}

	same := func(t *testing.T, got []AccountData) {
		t.Helper()
		if !slices.EqualFunc(got, want, func(a, b AccountData) bool {
			return a.UserID == b.UserID && a.Rows == b.Rows && a.LastActivity.Equal(b.LastActivity)
		}) {
			t.Errorf("accounts with data:\n%v\nwant\n%v", got, want)
		}
	}
	got, err := withData(ctx, st)
	if err != nil {
		t.Fatal(err)
	}
	same(t, got)

	// One account over many tables is counted once, with all its rows.
	seedUser(t, st, "full")
	all := 0
	for _, n := range rowsOf(t, st, "full") {
		all += n
	}
	// full is the account written for last: it is the last of the list, and
	// listed once.
	full := func(t *testing.T, rows int) {
		t.Helper()
		got, err := withData(ctx, st)
		if err != nil {
			t.Fatal(err)
		}
		times := 0
		for _, a := range got {
			if a.UserID == "full" {
				times++
			}
		}
		last := got[len(got)-1]
		if times != 1 || last.UserID != "full" || last.Rows != int64(rows) || time.Since(last.LastActivity).Abs() > time.Minute {
			t.Errorf("an account over many tables, with %d rows: listed %d times, last %+v", rows, times, last)
		}
	}
	full(t, all)

	// An admin's deletion of its data leaves the account's code and counts.
	deleted := func(d *Deletion, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		if err := d.Commit(ctx); err != nil {
			t.Fatal(err)
		}
	}
	deleted(st.DeleteUserDataBeforeAccount(ctx, "full"))
	code := rowsOf(t, st, "full")
	if n := code["account_locks"] + code["account_lock_tries"]; n == 0 {
		t.Error("an admin's deletion left no row of the code")
	} else {
		full(t, n)
	}

	// What is counted, the deletion of an account that is gone takes: nothing
	// is left to count.
	deleted(st.DeleteUserData(ctx, "full"))
	for _, a := range want {
		deleted(st.DeleteUserData(ctx, a.UserID))
	}
	if got, err = withData(ctx, st); err != nil || len(got) != 0 {
		t.Errorf("after every account's deletion: %v, %v", got, err)
	}

	var none *Store
	if got, err := withData(ctx, none); err != nil || len(got) != 0 {
		t.Errorf("no database: %v, %v", got, err)
	}
}

// The count reads on the connection that holds its lock: with a pool of one it
// does not wait for a second.
func TestACountWithAPoolOfOne(t *testing.T) {
	st := testStoreSized(t, 1)
	seedUser(t, st, "one")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	got, err := withData(ctx, st)
	if err != nil || len(got) != 1 || got[0].UserID != "one" {
		t.Fatalf("with a pool of one: %v, %v", got, err)
	}
}

// While a count runs it holds no lock of the tables it has read: a migration's
// lock on one is had at once, and so no statement waits behind it.
func TestACountHoldsNoTableWhileItRuns(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	_, done, err := st.BeginAccountCount(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer done()
	for _, a := range accountTables {
		tx, err := st.p.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, "LOCK TABLE "+a.name+" IN ACCESS EXCLUSIVE MODE NOWAIT"); err != nil {
			t.Errorf("%s is held while a count runs: %v", a.name, err)
		}
		if err := tx.Rollback(ctx); err != nil {
			t.Fatal(err)
		}
	}
}

// One count at a time, until it is done, also by a caller whose context has
// ended meanwhile.
func TestOneAccountCountAtATime(t *testing.T) {
	st := testStore(t)
	ctx, cancel := context.WithCancel(context.Background())
	_, done, err := st.BeginAccountCount(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, second, err := st.BeginAccountCount(context.Background()); !errors.Is(err, ErrCountRunning) {
		t.Errorf("a second count: %v, want ErrCountRunning", err)
		if err == nil {
			second() // or the store can't be closed
		}
	}
	cancel()
	done()
	_, done, err = st.BeginAccountCount(context.Background())
	if err != nil {
		t.Fatalf("after the first was done: %v", err)
	}
	done()

	var none *Store
	if _, done, err := none.BeginAccountCount(context.Background()); err != nil {
		t.Errorf("no database: %v", err)
	} else {
		done()
	}
}
