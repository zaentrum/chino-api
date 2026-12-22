package auth

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"math"
	"regexp"
	"strconv"
	"strings"
)

// A kid's account is capped at an age: its access token carries the claim
// max_rating, a whole number of years, and the kid is served no title rated
// above it. A token without the claim is not capped (an admin, an adult).
// One whose claim is no whole number of years is held to the strictest cap,
// 0, so a claim gone wrong shows less, never more, and chino-api says so
// once. A stream token minted for a capped viewer carries the cap, signed
// with the rest (Signer.MintCapped), so the media routes hold the viewer to
// it too.

// MaxRatingClaim is the claim of an access token that caps its viewer at an
// age.
const MaxRatingClaim = "max_rating"

// MaxRatingFromContext is the age the request's viewer is capped at: the
// max_rating claim of the bearer it was verified with, or the cap of its
// stream token; capped is false for a viewer without one, and with OIDC off.
func MaxRatingFromContext(ctx context.Context) (age int, capped bool) {
	age, capped = ctx.Value(ratingKey).(int)
	return age, capped
}

// WithMaxRating is ctx for a viewer capped at age.
func WithMaxRating(ctx context.Context, age int) context.Context {
	return context.WithValue(ctx, ratingKey, age)
}

// maxRatingIn reads the max_rating claim of a verified token's claims,
// sub's: the age of a whole number of years; 0, said once, for any other
// value; capped false without the claim.
func maxRatingIn(claims map[string]json.RawMessage, sub string) (age int, capped bool) {
	raw, ok := claims[MaxRatingClaim]
	if !ok {
		return 0, false
	}
	if age, ok := wholeYears(raw); ok {
		return age, true
	}
	sayOnce(MaxRatingClaim, func() {
		slog.Warn("a max_rating claim is no whole number of years: its viewer is held to the strictest cap, 0 (said once)",
			"sub", sub, "claim", string(raw))
	})
	return 0, true
}

// wholeYears reads a JSON value as a whole number of years: a number without
// a fraction, 0 or more, up to math.MaxInt32 (wholeNumber). A string, a
// fraction, a negative number, null and anything else are not.
func wholeYears(raw json.RawMessage) (int, bool) {
	n, ok := wholeNumber(raw, math.MaxInt32)
	return int(n), ok
}

// jsonNumber is a JSON number's text: its sign, its whole part, its
// fraction and its exponent.
var jsonNumber = regexp.MustCompile(`^(-?)([0-9]+)(?:\.([0-9]+))?(?:[eE]([+-]?[0-9]+))?$`)

// wholeNumber reads a JSON value as a whole number from 0 to most, from its
// text, exactly: a number whose fraction is anything but zeros, however far
// down (12.0000000000000001, which a float64 reads as 12), is none, nor is a
// negative number, one past most, a string, null or anything else. 12.0,
// 1.2e1 and 120e-1 are 12.
func wholeNumber(raw json.RawMessage, most int64) (int64, bool) {
	m := jsonNumber.FindStringSubmatch(string(bytes.TrimSpace(raw)))
	if m == nil {
		return 0, false
	}
	// The digits, and where the point stands in them once the exponent has
	// moved it.
	digits := strings.TrimLeft(m[2]+m[3], "0")
	point := len(m[2]) - (len(m[2]+m[3]) - len(digits))
	if digits == "" {
		return 0, true // a zero, with a sign or an exponent or not
	}
	if m[1] == "-" {
		return 0, false
	}
	if m[4] != "" {
		exp, err := strconv.Atoi(m[4])
		if err != nil || exp > 64 || exp < -64 {
			// Far past any value read here, or a fraction far down.
			return 0, false
		}
		point += exp
	}
	if point <= 0 || strings.Trim(digits[min(point, len(digits)):], "0") != "" {
		return 0, false // a fraction
	}
	whole := digits[:min(point, len(digits))] + strings.Repeat("0", max(point-len(digits), 0))
	n, err := strconv.ParseInt(whole, 10, 64)
	if err != nil || n > most {
		return 0, false
	}
	return n, true
}

// streamCapMark joins the subject and the cap in the user part of a capped
// viewer's stream token: "<subject>;max_rating=<age>|<expiry>", the last of
// the pass's marks (rights.go). katalog-manager reads the cap after the last
// mark; chino-stream reads the height's and the item's marks, not the cap
// (their verifiers parse the expiry after the first "|", which the marks
// leave where it was).
const streamCapMark = ";" + MaxRatingClaim + "="
