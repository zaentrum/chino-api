package auth

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"
)

// sayAgain has each claim gone wrong said once more, the next time it comes,
// for a test that counts those lines: an earlier test of the process, or the
// same test run before (-count, -shuffle), may have said them already.
func sayAgain() { saidOnce.Clear() }

// A claim gone wrong is said once in the process for each claim, whatever
// value it has and however often it comes: the cap's and each of the four
// rights'. The test counts only its own lines, so it holds when it runs
// twice, or after any other test that sent a claim gone wrong.
func TestAClaimGoneWrongIsSaidOnceForEachClaim(t *testing.T) {
	var logged bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	sayAgain()

	wrong := map[string][]string{
		MaxRatingClaim:  {`"12"`, `12.5`, `-1`},
		LibrariesClaim:  {`"kids"`, `[]`, `["Kids"]`},
		DownloadsClaim:  {`"false"`, `0`, `null`},
		MaxHeightClaim:  {`1000`, `"1080"`, `true`},
		MaxStreamsClaim: {`0`, `1.5`, `"2"`},
	}
	lines := map[string]string{
		MaxRatingClaim:  "a max_rating claim is no whole number of years",
		LibrariesClaim:  "a libraries claim is not what the realm puts there",
		DownloadsClaim:  "a downloads claim is not what the realm puts there",
		MaxHeightClaim:  "a max_height claim is not what the realm puts there",
		MaxStreamsClaim: "a max_streams claim is not what the realm puts there",
	}
	send := func() {
		for claim, values := range wrong {
			for _, v := range values {
				for range 2 {
					rightsIn(map[string]json.RawMessage{claim: json.RawMessage(v)}, "kid-1")
				}
			}
		}
	}
	count := func(want int) {
		t.Helper()
		for claim, line := range lines {
			if n := strings.Count(logged.String(), line); n != want {
				t.Errorf("a %s claim gone wrong said %d times, want %d:\n%s", claim, n, want, logged.String())
			}
		}
	}
	send()
	count(1)
	send()
	count(1)
	// Said again only once the test clears what was said.
	sayAgain()
	send()
	count(2)
}
