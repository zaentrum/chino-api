package store

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// zurichDatabase makes a database of its own whose default time zone is
// Europe/Zurich, for itself and for the test's role in it, and returns its
// URL. It is dropped at the test's end.
func zurichDatabase(t *testing.T) *url.URL {
	t.Helper()
	dsn := os.Getenv(testDatabase)
	if dsn == "" {
		if os.Getenv("CI") != "" {
			t.Fatalf("CI is set and %s is not: the store's tests would not run", testDatabase)
		}
		t.Skipf("set %s to run the store's tests", testDatabase)
	}
	ctx := context.Background()
	admin, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { admin.Close(context.Background()) })
	name := fmt.Sprintf("chino_zone_test_%d", time.Now().UnixNano())
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := admin.Exec(context.Background(), "DROP DATABASE "+name+" WITH (FORCE)"); err != nil {
			t.Error(err)
		}
	})
	for _, q := range []string{
		"ALTER DATABASE " + name + " SET timezone = 'Europe/Zurich'",
		"ALTER ROLE CURRENT_USER IN DATABASE " + name + " SET timezone = 'Europe/Zurich'",
	} {
		if _, err := admin.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + name
	return u
}

// Against Postgres (CHINO_API_TEST_DATABASE_URL): the columns of a watch's
// time have no zone and hold UTC, so every connection is in UTC, whatever
// the database, its role or the URL says.
func TestEveryConnectionIsInUTC(t *testing.T) {
	base := zurichDatabase(t)
	ctx := context.Background()

	// The database's default is what a connection that asks for none has.
	plain, err := pgx.Connect(ctx, base.String())
	if err != nil {
		t.Fatal(err)
	}
	var zone string
	err = plain.QueryRow(ctx, "SHOW TimeZone").Scan(&zone)
	plain.Close(ctx)
	if err != nil || zone != "Europe/Zurich" {
		t.Fatalf("the test database's default zone is %q (%v), want Europe/Zurich", zone, err)
	}

	for _, tc := range []struct{ name, param, value string }{
		{name: "database and role default"},
		{"URL timezone", "timezone", "Europe/Zurich"},
		{"URL TimeZone", "TimeZone", "Europe/Zurich"},
		{"URL TIMEZONE", "TIMEZONE", "Europe/Zurich"},
		{"URL options", "options", "-c TimeZone=Europe/Zurich"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u := *base
			if tc.param != "" {
				q := u.Query()
				q.Set(tc.param, tc.value)
				u.RawQuery = q.Encode()
			}
			st, err := New(ctx, u.String())
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			var zone string
			if err := st.p.QueryRow(ctx, "SHOW TimeZone").Scan(&zone); err != nil {
				t.Fatal(err)
			}
			if zone != "UTC" {
				t.Fatalf("zone %q, want UTC", zone)
			}
		})
	}
}

// Against Postgres (CHINO_API_TEST_DATABASE_URL): on a database in
// Europe/Zurich a watch time comes back as it was, in winter and in summer,
// and the migrations write UTC too.
func TestAWatchTimeComesBackUnshifted(t *testing.T) {
	ctx := context.Background()
	st, err := New(ctx, zurichDatabase(t).String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	now := func(what string, at time.Time) {
		t.Helper()
		if d := time.Since(at).Abs(); d > time.Minute {
			t.Errorf("%s is %v, %v from now", what, at, d)
		}
	}

	var applied time.Time
	if err := st.p.QueryRow(ctx, `SELECT max(applied_at) FROM schema_migrations`).Scan(&applied); err != nil {
		t.Fatal(err)
	}
	now("a migration's time", applied)

	for item, at := range map[string]time.Time{
		"winter": time.Date(2025, 1, 15, 12, 0, 0, 0, time.UTC),
		"summer": time.Date(2025, 7, 15, 12, 0, 0, 0, time.UTC),
	} {
		if err := st.MarkWatchedOn(ctx, item, at, item); err != nil {
			t.Fatal(err)
		}
		_, times := viewingsOf(t, st, item)
		if len(times) != 1 || !times[0].Equal(at) {
			t.Errorf("%s: viewings at %v, want %v", item, times, at)
		}
		marked, err := st.WatchedAtBatch(ctx, item, []string{item})
		if err != nil {
			t.Fatal(err)
		}
		if !marked[item].Equal(at) {
			t.Errorf("%s: marked at %v, want %v", item, marked[item], at)
		}
	}

	if err := st.MarkWatched(ctx, "u", "m"); err != nil {
		t.Fatal(err)
	}
	_, times := viewingsOf(t, st, "u")
	if len(times) != 1 {
		t.Fatalf("viewings %v", times)
	}
	now("a play's viewing", times[0])
}
