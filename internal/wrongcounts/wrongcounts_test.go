package wrongcounts

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zaentrum/chino-api/internal/store"
)

// testStore is a migrated store in a schema of its own on the database that
// CHINO_API_TEST_DATABASE_URL names, and a pool on the same; as in internal/http.
func testStore(t *testing.T) (*store.Store, *pgxpool.Pool) {
	t.Helper()
	dsn := os.Getenv("CHINO_API_TEST_DATABASE_URL")
	if dsn == "" {
		if os.Getenv("CI") != "" {
			t.Fatal("CI is set and CHINO_API_TEST_DATABASE_URL is not")
		}
		t.Skip("set CHINO_API_TEST_DATABASE_URL to run this")
	}
	ctx := context.Background()
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	schema := fmt.Sprintf("chino_api_test_%d", time.Now().UnixNano())
	q := u.Query()
	q.Set("search_path", schema)
	q.Set("timezone", "UTC")
	u.RawQuery = q.Encode()
	db, err := pgxpool.New(ctx, u.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	if _, err := db.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := db.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE"); err != nil {
			t.Error(err)
		}
	})
	st, err := store.New(ctx, u.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	return st, db
}

// within waits until is, and fails where it is not in time.
func within(t *testing.T, what string, is func() bool) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); !is(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal(what)
		}
	}
}

// 6.C32: every number the catalog has taken is told again each hour, by which it
// keeps it, and so nothing changed here has to be waited for.
func Test6C32EachNumberIsToldAgainEachHour(t *testing.T) {
	st, _ := testStore(t)
	var told atomic.Int32
	catalog := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			told.Add(1)
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer catalog.Close()
	s, err := New(st, "MDEyMzQ1Njc4OTAxMjM0NTY3ODkwMTIzNDU2Nzg5MDE=", catalog.URL)
	if err != nil {
		t.Fatal(err)
	}
	s.again = 50 * time.Millisecond // the hour
	ctx, stop := context.WithCancel(context.Background())
	over := make(chan struct{})
	go func() { defer close(over); s.Run(ctx) }()
	defer func() { stop(); <-over }()
	if err := st.SayWrong(ctx, "one", "film", store.WrongMatch{Of: "film", Revision: 1}); err != nil {
		t.Fatal(err)
	}
	within(t, "the number is not told again", func() bool { return told.Load() >= 4 })
}

// 6.C32: what has had its time goes each minute, not at the start alone.
func Test6C32ItIsSweptEachMinute(t *testing.T) {
	st, db := testStore(t)
	ctx, stop := context.WithCancel(context.Background())
	over := make(chan struct{})
	go func() { defer close(over); sweep(ctx, st, 20*time.Millisecond) }()
	defer func() { stop(); <-over }()
	for i := range 3 {
		if _, err := db.Exec(ctx, `INSERT INTO wrong_presses (user_id, at) VALUES ($1, ARRAY[now() - interval '11 minutes'])`, fmt.Sprint("p", i)); err != nil {
			t.Fatal(err)
		}
		within(t, fmt.Sprintf("the %d. press is kept", i+1), func() bool {
			var n int
			if err := db.QueryRow(ctx, `SELECT count(*) FROM wrong_presses`).Scan(&n); err != nil {
				t.Fatal(err)
			}
			return n == 0
		})
	}
}
