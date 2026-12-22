package auth

import (
	"context"
	"encoding/json"
	"log/slog"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/coreos/go-oidc/v3/oidc"

	"github.com/zaentrum/chino-api/internal/logline"
)

// A person's rights (people.md, Rights; ADR-0018) are five values on their
// account that the identity provider puts into the access token as claims:
// the libraries they see, their rating cap (rating.go), whether they may
// download, the highest quality they play and how many streams they play at
// once. chino-api reads all five from every bearer and says them in
// GET /api/v1/me; the stream pass carries the libraries, the height and the
// cap for the requests that carry no bearer (passMarks). A claim the token does not carry limits nothing. A
// claim that is not what the realm puts there counts as the strictest value,
// so a claim gone wrong shows less, never more, and chino-api says so once
// for each claim:
//
//   - libraries, a list of library ids, at least one: anything else (no
//     list, an empty one, one that holds anything but a library id) lets no
//     library through;
//   - max_rating, an age: anything but a whole number of years caps at 0;
//   - downloads, false: anything but true or false switches downloads off;
//   - max_height, 480, 720, 1080 or 2160: anything else counts as 480;
//   - max_streams, a whole number from 1 up: anything else counts as 1.

// The claims of an access token that hold the rights besides MaxRatingClaim.
const (
	LibrariesClaim  = "libraries"
	DownloadsClaim  = "downloads"
	MaxHeightClaim  = "max_height"
	MaxStreamsClaim = "max_streams"
)

// NameClaim is the claim of an access token that names its person.
const NameClaim = "name"

// The heights a quality is named by, the strictest first.
var heights = []int{480, 720, 1080, 2160}

// libraryID is a library's id as the catalog gives it: 1 to 32 lowercase
// letters, digits and hyphens, starting with a letter.
var libraryID = regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}$`)

// Rights are what a person may do, as their bearer or their stream pass says
// it. The zero value limits nothing.
type Rights struct {
	// Libraries are the ids of the libraries the person sees; nil for every
	// library, empty for none.
	Libraries []string
	// MaxRating is the person's rating cap, an age; nil for none.
	MaxRating *int
	// NoDownloads is true where downloads are switched off.
	NoDownloads bool
	// MaxHeight is the highest quality the person plays; nil for no limit.
	MaxHeight *int
	// MaxStreams is how many streams the person plays at once; nil for no
	// limit.
	MaxStreams *int
	// FromPass is true where the rights are a stream pass's
	// (Signer.VerifyPass), not a bearer's. A pass carries no downloads and
	// no streams: NoDownloads and MaxStreams are then the strictest values,
	// true and 1, not the person's, and are not to be read as theirs.
	FromPass bool
}

// RightsFromContext are the rights of the request's person: those of the
// bearer it was verified with, or those its stream pass carries (FromPass:
// no downloads or streams of the person's); none with OIDC off.
func RightsFromContext(ctx context.Context) Rights {
	r, _ := ctx.Value(rightsKey).(Rights)
	r.MaxRating = nil
	if age, capped := MaxRatingFromContext(ctx); capped {
		r.MaxRating = &age
	}
	return r
}

// withRights is ctx for a person with the rights r, the cap among them
// (WithMaxRating).
func withRights(ctx context.Context, r Rights) context.Context {
	if r.MaxRating != nil {
		ctx = WithMaxRating(ctx, *r.MaxRating)
	}
	return context.WithValue(ctx, rightsKey, r)
}

// NameFromContext is the name of the request's person as their bearer gives
// it, its claim name; empty where it gives none, for a stream pass, and with
// OIDC off.
func NameFromContext(ctx context.Context) string {
	name, _ := ctx.Value(nameKey).(string)
	return name
}

// claimsOf are the claims of a verified token, each as JSON; false where
// they cannot be read.
func claimsOf(tok *oidc.IDToken) (map[string]json.RawMessage, bool) {
	var claims map[string]json.RawMessage
	if err := tok.Claims(&claims); err != nil {
		return nil, false
	}
	return claims, true
}

// rightsOf reads the five rights of a verified token, sub's, from its
// claims; claims that could not be read (readable false) count as five
// claims gone wrong.
func rightsOf(claims map[string]json.RawMessage, readable bool, sub string) Rights {
	if !readable {
		strictest := func(n int) *int { return &n }
		return Rights{Libraries: []string{}, MaxRating: strictest(0), NoDownloads: true,
			MaxHeight: strictest(heights[0]), MaxStreams: strictest(1)}
	}
	return rightsIn(claims, sub)
}

// rightsIn reads the five rights of a token's claims, sub's: each by its
// rule, a claim gone wrong said once (wrongClaim).
func rightsIn(claims map[string]json.RawMessage, sub string) Rights {
	var r Rights
	if age, capped := maxRatingIn(claims, sub); capped {
		r.MaxRating = &age
	}
	if raw, ok := claims[LibrariesClaim]; ok {
		ids, ok := libraryIDs(raw)
		if !ok {
			wrongClaim(LibrariesClaim, sub, raw, "no library")
			ids = []string{}
		}
		r.Libraries = ids
	}
	if raw, ok := claims[DownloadsClaim]; ok {
		allowed, ok := boolean(raw)
		if !ok {
			wrongClaim(DownloadsClaim, sub, raw, "no downloads")
		}
		r.NoDownloads = !allowed
	}
	if raw, ok := claims[MaxHeightClaim]; ok {
		h, ok := height(raw)
		if !ok {
			wrongClaim(MaxHeightClaim, sub, raw, "480")
			h = heights[0]
		}
		r.MaxHeight = &h
	}
	if raw, ok := claims[MaxStreamsClaim]; ok {
		n, ok := wholeYears(raw)
		if !ok || n < 1 {
			wrongClaim(MaxStreamsClaim, sub, raw, "1")
			n = 1
		}
		r.MaxStreams = &n
	}
	return r
}

// nameIn is the name a token's claims give its person: the claim name, a
// string; empty without one.
func nameIn(claims map[string]json.RawMessage) string {
	var name string
	if raw, ok := claims[NameClaim]; !ok || len(raw) == 0 || raw[0] != '"' || json.Unmarshal(raw, &name) != nil {
		return ""
	}
	return name
}

// libraryIDs reads a JSON value as a list of library ids, at least one;
// false for anything else.
func libraryIDs(raw json.RawMessage) ([]string, bool) {
	var items []json.RawMessage
	if len(raw) == 0 || raw[0] != '[' || json.Unmarshal(raw, &items) != nil || len(items) == 0 {
		return nil, false
	}
	ids := make([]string, 0, len(items))
	for _, item := range items {
		var id string
		if len(item) == 0 || item[0] != '"' || json.Unmarshal(item, &id) != nil || !libraryID.MatchString(id) {
			return nil, false
		}
		ids = append(ids, id)
	}
	return ids, true
}

// boolean reads a JSON value as true or false; false and not ok for
// anything else.
func boolean(raw json.RawMessage) (value, ok bool) {
	var v any
	if json.Unmarshal(raw, &v) != nil {
		return false, false
	}
	b, ok := v.(bool)
	return b && ok, ok
}

// height reads a JSON value as one of the heights a quality is named by: a
// number, exactly 480, 720, 1080 or 2160 (wholeNumber).
func height(raw json.RawMessage) (int, bool) {
	n, ok := wholeNumber(raw, int64(heights[len(heights)-1]))
	if !ok || !slices.Contains(heights, int(n)) {
		return 0, false
	}
	return int(n), true
}

// saidOnce holds a sync.Once for each claim gone wrong, by its name: the
// five rights' (wrongClaim) and the cap's (maxRatingIn), each said once in
// the process.
var saidOnce sync.Map

// sayOnce runs say the first time it is asked for the claim name, and never
// again in the process; a test that counts those lines clears saidOnce
// first (sayAgain, in the package's tests).
func sayOnce(name string, say func()) {
	once, _ := saidOnce.LoadOrStore(name, new(sync.Once))
	once.(*sync.Once).Do(say)
}

// wrongClaim says once, for the claim name, that sub's token carries raw,
// which is not what the realm puts there, and what the person is held to.
func wrongClaim(name, sub string, raw json.RawMessage, held string) {
	sayOnce(name, func() {
		slog.Warn("a "+name+" claim is not what the realm puts there: its person is held to the strictest value, "+held+" (said once)",
			"sub", sub, "claim", logline.Quote(string(raw)))
	})
}

// The marks of a stream pass. Its user part is the account's id and then a
// mark for each of these rights the person has, in this order: ;libraries=
// and the ids joined by commas, ;max_height= and the height, and
// ;max_rating= and the age, the cap's last, as built (rating.go). The mark
// for limited streams or downloads switched off, ;play=session, comes with
// the play sessions that need it (P.C8). No mark's
// value holds a ";", so each is read from the end of the user part as the
// part after its last ";", the cap's first; what is left is the account's
// id. chino-stream reads the height's mark and a cast session's item mark
// (cast.go), and not the rest; katalog-manager reads the cap's mark and the
// libraries' (one from before the libraries the cap's alone, and takes the
// rest for the account's id).
const (
	librariesMark = ";" + LibrariesClaim + "="
	maxHeightMark = ";" + MaxHeightClaim + "="
)

// passMarks are the marks of a stream pass for a person with the rights r,
// in their order.
func passMarks(r Rights) string {
	var b strings.Builder
	if r.Libraries != nil {
		b.WriteString(librariesMark + strings.Join(r.Libraries, ","))
	}
	if r.MaxHeight != nil {
		b.WriteString(maxHeightMark + strconv.Itoa(*r.MaxHeight))
	}
	if r.MaxRating != nil {
		b.WriteString(streamCapMark + strconv.Itoa(max(*r.MaxRating, 0)))
	}
	return b.String()
}

// splitMarks splits the user part of a stream pass into the account's id
// and the rights its marks carry. A mark whose value is not what chino-api
// writes counts as the strictest value: the cap 0, no library, the height
// 480.
func splitMarks(user string) (string, Rights) {
	var r Rights
	// last is the value of the part of user from its last ";" where that
	// part starts with mark, which is then cut off user.
	last := func(mark string) (string, bool) {
		i := strings.LastIndexByte(user, ';')
		if i < 0 || !strings.HasPrefix(user[i:], mark) {
			return "", false
		}
		value := user[i+len(mark):]
		user = user[:i]
		return value, true
	}
	if v, ok := last(streamCapMark); ok {
		age, err := strconv.Atoi(v)
		if err != nil || age < 0 {
			age = 0
		}
		r.MaxRating = &age
	}
	if v, ok := last(maxHeightMark); ok {
		h := heights[0]
		if n, err := strconv.Atoi(v); err == nil && slices.Contains(heights, n) {
			h = n
		}
		r.MaxHeight = &h
	}
	if v, ok := last(librariesMark); ok {
		r.Libraries = []string{}
		ids := strings.Split(v, ",")
		if v != "" && !slices.ContainsFunc(ids, func(id string) bool { return !libraryID.MatchString(id) }) {
			r.Libraries = ids
		}
	}
	return user, r
}
