package devices

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zaentrum/chino-api/internal/store"
)

// The hub is tested by its route (internal/http, Test14C11… and Test14C12…);
// here is what no request shows.

// testHub is a hub that runs until the test ends, tuned before it does, on a
// schema of its own, which it finds behind schema_first in the path; exec runs
// SQL.
func testHub(t *testing.T, tune func(*Hub)) (h *Hub, schema string, exec func(sql string)) {
	t.Helper()
	const testDatabase = "CHINO_API_TEST_DATABASE_URL"
	base := os.Getenv(testDatabase)
	if base == "" {
		if os.Getenv("CI") != "" {
			t.Fatalf("CI is set and %s is not", testDatabase)
		}
		t.Skipf("set %s to run it", testDatabase)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	admin, err := pgx.Connect(ctx, base)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { admin.Close(context.Background()) })
	schema = fmt.Sprintf("chino_api_test_%d", time.Now().UnixNano())
	exec = func(sql string) {
		t.Helper()
		if _, err := admin.Exec(context.Background(), sql); err != nil {
			t.Fatal(err)
		}
	}
	exec("CREATE SCHEMA " + schema)
	t.Cleanup(func() { exec("DROP SCHEMA " + schema + " CASCADE") })
	u, err := url.Parse(base)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	q.Set("search_path", schema+"_first,"+schema)
	u.RawQuery = q.Encode()
	st, err := store.New(ctx, u.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	h = New(st, u.String())
	tune(h)
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		h.Run(ctx)
	}()
	t.Cleanup(func() { cancel(); <-ended })
	return h, schema, exec
}

// joins is the connection of kid-1's device id, once h takes one.
func joins(t *testing.T, h *Hub, id string) *Conn {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		c, err := h.Join(context.Background(), "kid-1", store.Device{ID: id, Name: "TV", Kind: "tv", Shown: true})
		if err == nil {
			t.Cleanup(func() { h.Leave(c) })
			return c
		}
		if time.Now().After(end) {
			t.Fatal(err)
		}
	}
}

// An instance that no longer hears what it sends itself closes its
// connections, though the connection it listens with is open and the refresh
// works.
func Test14C11AnInstanceThatMissesItsOwnMessageClosesItsConnections(t *testing.T) {
	h, schema, exec := testHub(t, func(h *Hub) { h.every, h.late = 50*time.Millisecond, 400*time.Millisecond })
	c := joins(t, h, "d")
	select {
	case <-c.Done():
		t.Fatalf("a connection of an instance that hears was closed: %s", c.Why())
	case <-time.After(time.Second):
	}
	// The schema before it in the path is made now: from here on the messages
	// go to its channel, where nobody listens, and the tables are found as
	// before.
	exec("CREATE SCHEMA " + schema + "_first")
	defer exec("DROP SCHEMA " + schema + "_first CASCADE")
	select {
	case <-c.Done():
		if c.Why() != WhyServer {
			t.Errorf("the connection was closed for %q", c.Why())
		}
	case <-time.After(10 * time.Second):
		t.Error("an instance that hears nothing keeps its connections")
	}
}
