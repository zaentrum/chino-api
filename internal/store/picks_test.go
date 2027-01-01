package store

import (
	"context"
	"encoding/json"
	"testing"
	"time"
)

// picksOf is userID's resume point of item as its two picks, "-" for none.
func picksOf(t *testing.T, st *Store, userID, item string) string {
	t.Helper()
	res, err := st.GetResume(context.Background(), userID, item)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, pick := range []json.RawMessage{res.Audio, res.Subtitle} {
		var p struct{ Language string }
		if pick == nil {
			p.Language = "-"
		} else if err := json.Unmarshal(pick, &p); err != nil {
			t.Fatal(err)
		}
		out = append(out, p.Language)
	}
	return out[0] + " " + out[1]
}

func pickOf(language string) json.RawMessage {
	return json.RawMessage(`{"language":"` + language + `"}`)
}

// A pick is kept with the resume point of every episode of the file, stays
// through a save that names none, and goes with the resume point: in the first
// 30 seconds, in the finished end, by the longest length the row was told, and
// when the title is taken off Continue Watching.
func Test11C56APickIsKeptAndForgottenWithTheResumePoint(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	file := []string{"e15", "e16"}
	save := func(pos, dur int, picks Picks) {
		t.Helper()
		if err := st.SaveProgressFrom(ctx, "anna", "", file, pos, dur, picks); err != nil {
			t.Fatal(err)
		}
	}
	want := func(what, picks string) {
		t.Helper()
		for _, id := range file {
			if got := picksOf(t, st, "anna", id); got != picks {
				t.Errorf("%s: %s has %q, want %q", what, id, got, picks)
			}
		}
	}
	held := Picks{Audio: pickOf("de"), Subtitle: pickOf("off")}

	save(600, 3000, held)
	want("saved", "de off")
	save(700, 3000, Picks{})
	want("a save without a pick", "de off")
	save(710, 3000, Picks{Subtitle: pickOf("en")})
	want("a save of the subtitles alone", "de en")

	for _, end := range []struct {
		what     string
		pos, dur int
		picks    Picks
	}{
		{"30 seconds in", 30, 3000, held},
		{"finished", 2900, 3000, held},
		{"finished by the length kept", 2900, 0, held},
		{"taken off Continue Watching", 600, 3000, Picks{Audio: held.Audio, Forget: true}},
	} {
		save(600, 3000, held)
		save(end.pos, end.dur, end.picks)
		// Back past the start, what is read is what is kept.
		save(600, 3000, Picks{})
		want(end.what, "- -")
	}
	save(31, 3000, held)
	want("31 seconds in", "de off")

	// A first save that leaves no resume point keeps no pick either.
	if err := st.SaveProgressFrom(ctx, "ben", "", []string{"m1"}, 10, 3000, held); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveProgress(ctx, "ben", []string{"m1"}, 600, 3000); err != nil {
		t.Fatal(err)
	}
	if got := picksOf(t, st, "ben", "m1"); got != "- -" {
		t.Errorf("a first save in the start: %q", got)
	}
}

// A position kept on a phone brings its pick where it is written, over an
// older row, and nowhere else.
func Test11C56ALatePickIsWrittenOnlyWithItsPosition(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	late := func(item string, pos int, ago time.Duration, picks Picks) {
		t.Helper()
		if _, err := st.SaveProgressPlayedFrom(ctx, "anna", "", []string{item}, pos, 3000, ago, picks); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.SaveProgressFrom(ctx, "anna", "", []string{"m1"}, 900, 3000, Picks{Audio: pickOf("de")}); err != nil {
		t.Fatal(err)
	}
	// An hour older than the row: neither its pick nor its end counts.
	late("m1", 600, time.Hour, Picks{Audio: pickOf("fr")})
	late("m1", 2990, time.Hour, Picks{Audio: pickOf("fr")})
	if got := picksOf(t, st, "anna", "m1"); got != "de -" {
		t.Errorf("an older position: %q", got)
	}
	if _, err := st.p.Exec(ctx, `UPDATE playback_progress SET updated_at = now() - interval '2 hours'`); err != nil {
		t.Fatal(err)
	}
	late("m1", 700, time.Hour, Picks{Subtitle: pickOf("en")})
	if got := picksOf(t, st, "anna", "m1"); got != "de en" {
		t.Errorf("a newer position: %q", got)
	}
	late("m2", 700, time.Hour, Picks{Audio: pickOf("fr")})
	if got := picksOf(t, st, "anna", "m2"); got != "fr -" {
		t.Errorf("a first position: %q", got)
	}
	late("m1", 2990, time.Minute, Picks{})
	late("m1", 700, 0, Picks{})
	if got := picksOf(t, st, "anna", "m1"); got != "- -" {
		t.Errorf("after a newer finished position: %q", got)
	}
}

// A row an earlier chino-api saved in the start or in the finished end still
// holds its picks: a later save brings none of them back, and keeps its own.
func Test11C56APickBesideNoResumePointIsNotBroughtBack(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	save := func(item string, pos int, picks Picks) {
		t.Helper()
		if err := st.SaveProgressFrom(ctx, "anna", "", []string{item}, pos, 3000, picks); err != nil {
			t.Fatal(err)
		}
	}
	for item, earlier := range map[string]int{"start": 30, "end": 2900} {
		for _, late := range []bool{false, true} {
			save(item, 600, Picks{Audio: pickOf("de"), Subtitle: pickOf("en")})
			// The earlier chino-api writes the position and leaves the picks.
			playExec(t, st, `UPDATE playback_progress SET position_sec = $2, updated_at = now() - interval '1 hour' WHERE item_id = $1`, item, earlier)
			if late {
				if _, err := st.SaveProgressPlayedFrom(ctx, "anna", "", []string{item}, 600, 3000, 0, Picks{Subtitle: pickOf("fr")}); err != nil {
					t.Fatal(err)
				}
			} else {
				save(item, 600, Picks{Subtitle: pickOf("fr")})
			}
			if got := picksOf(t, st, "anna", item); got != "- fr" {
				t.Errorf("after a save at %d by an earlier server (late %v): %q", earlier, late, got)
			}
		}
	}
}

// Finished is judged by the length the row keeps: a save that tells a shorter
// one takes no pick from a title that still has its resume point.
func Test11C56AShorterLengthTakesNoPickFromAResumePoint(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	for i, late := range []bool{false, true} {
		item := []string{"m1", "m2"}[i]
		save := func(pos, dur int, picks Picks) {
			t.Helper()
			var err error
			if late {
				_, err = st.SaveProgressPlayedFrom(ctx, "anna", "", []string{item}, pos, dur, 0, picks)
			} else {
				err = st.SaveProgressFrom(ctx, "anna", "", []string{item}, pos, dur, picks)
			}
			if err != nil {
				t.Fatal(err)
			}
		}
		save(600, 6000, Picks{Audio: pickOf("de")})
		save(2900, 3000, Picks{})
		if got := picksOf(t, st, "anna", item); got != "de -" {
			t.Errorf("a shorter length (late %v): %q", late, got)
		}
		save(2910, 3000, Picks{Subtitle: pickOf("en")})
		if got := picksOf(t, st, "anna", item); got != "de en" {
			t.Errorf("a pick beside a shorter length (late %v): %q", late, got)
		}
	}
	// A first save in the finished end keeps none.
	if err := st.SaveProgressFrom(ctx, "ben", "", []string{"m1"}, 2900, 3000, Picks{Audio: pickOf("de")}); err != nil {
		t.Fatal(err)
	}
	var kept int
	if err := st.p.QueryRow(ctx, `SELECT count(audio_pick) FROM playback_progress WHERE user_id = 'ben'`).Scan(&kept); err != nil || kept != 0 {
		t.Errorf("a first save in the finished end: %d picks (%v)", kept, err)
	}
}
