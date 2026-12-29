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

// The hub is tested by its route (internal/http, Test14C11…); here is what no
// request shows: a server whose connection stays open and brings nothing.

// An instance that no longer hears what it sends itself closes its
// connections, though the connection it listens with is open and the refresh
// works.
func Test14C11AnInstanceThatMissesItsOwnMessageClosesItsConnections(t *testing.T) {
	const testDatabase = "CHINO_API_TEST_DATABASE_URL"
	base := os.Getenv(testDatabase)
	if base == "" {
		if os.Getenv("CI") != "" {
			t.Fatalf("CI is set and %s is not", testDatabase)
		}
		t.Skipf("set %s to run it", testDatabase)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	admin, err := pgx.Connect(ctx, base)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close(context.Background())
	schema := fmt.Sprintf("chino_api_test_%d", time.Now().UnixNano())
	exec := func(sql string) {
		t.Helper()
		if _, err := admin.Exec(context.Background(), sql); err != nil {
			t.Fatal(err)
		}
	}
	exec("CREATE SCHEMA " + schema)
	defer exec("DROP SCHEMA " + schema + " CASCADE")
	// The schema before it in the path is made later: from then on the
	// messages go to its channel, where nobody listens, and the tables are
	// found as before.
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
	defer st.Close()
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}

	h := New(st, u.String())
	h.every, h.late = 50*time.Millisecond, 400*time.Millisecond
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		h.Run(ctx)
	}()
	defer func() { cancel(); <-ended }()
	var c *Conn
	for end := time.Now().Add(10 * time.Second); c == nil; time.Sleep(10 * time.Millisecond) {
		if c, err = h.Join(ctx, "kid-1", store.Device{ID: "d", Name: "TV", Kind: "tv", Shown: true}); err != nil && time.Now().After(end) {
			t.Fatal(err)
		}
	}
	defer h.Leave(c)
	select {
	case <-c.Done():
		t.Fatalf("a connection of an instance that hears was closed: %s", c.Why())
	case <-time.After(time.Second):
	}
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
