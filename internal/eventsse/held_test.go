package eventsse

import (
	"context"
	"errors"
	"testing"
	"time"
)

// A note goes to a client that may not know of every title only for one it
// may know of; one of a title removed, and one nobody can decide, goes
// without the title, and one that names none as it is.
func TestANoteIsHeldToWhatItsClientMayKnowOf(t *testing.T) {
	published := time.Now()
	visible := func(_ context.Context, id string, since time.Time) (bool, error) {
		if !since.Equal(published) {
			t.Errorf("%s is asked since %v, want when its note was published", id, since)
		}
		if id == "undecided" {
			return true, errors.New("the catalog does not answer")
		}
		return id == "theirs", nil
	}
	const named, nothing = "the note as it is", `{"type":"catalog.updated"}`
	for _, tc := range []struct {
		note    Note
		visible Visible
		want    string // "" for no note
	}{
		{Note{ItemID: "theirs", Phase: "packaged"}, visible, named},
		{Note{ItemID: "another", Phase: "packaged"}, visible, ""},
		{Note{ItemID: "another", Phase: "extra.packaged"}, visible, ""},
		{Note{ItemID: "another", Phase: "removed"}, visible, nothing},
		{Note{ItemID: "undecided", Phase: "packaged"}, visible, nothing},
		{Note{Phase: "packaged"}, visible, named},
		{Note{ItemID: "another", Phase: "packaged"}, nil, named},
	} {
		payload, ok := heldTo(context.Background(), sent{note: tc.note, payload: []byte(named), at: published}, tc.visible)
		if got := string(payload); ok != (tc.want != "") || ok && got != tc.want {
			t.Errorf("%+v: %q %v, want %q", tc.note, got, ok, tc.want)
		}
	}
}
