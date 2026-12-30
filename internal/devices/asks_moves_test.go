package devices

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/zaentrum/chino-api/internal/store"
)

// Nothing an ask carries takes the place of its id, from and until (14.C13:
// the session to take over goes as session, and from stays the asker's name).
func Test14C13AnAsksOwnFieldsAreTheServers(t *testing.T) {
	h, _, _ := testHub(t, func(*Hub) {})
	c := joins(t, h, "d")
	c.Greet(Event{Name: "hello"})
	<-c.Events()
	go func() {
		_, _ = h.Ask(context.Background(), "kid-1", store.Device{Instance: h.ID, Conn: c.ID}, "",
			map[string]any{"do": "start", "id": "theirs", "from": "theirs", "until": 1, "session": "s"}, time.Now(), AskFresh)
	}()
	select {
	case e := <-c.Events():
		// As the app reads it: what an ask carries is kept as it was written.
		written, err := json.Marshal(e.Data())
		if err != nil {
			t.Fatal(err)
		}
		var event map[string]any
		if err := json.Unmarshal(written, &event); err != nil {
			t.Fatal(err)
		}
		id, _ := event["id"].(string)
		if len(id) != 32 || event["from"] != nil || event["until"] != float64(e.Until.UnixMilli()) || event["session"] != "s" || event["do"] != "start" {
			t.Errorf("the ask reaches the app as %s", written)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the ask does not go out")
	}
}
