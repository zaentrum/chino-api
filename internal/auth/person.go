package auth

import (
	"context"
	"encoding/json"
	"strings"
)

// serviceAccount begins the name of the user a client signs in as by itself
// (the client credentials grant).
const serviceAccount = "service-account-"

// isService reports whether a token's claims are a client's own, not a
// person's.
func isService(claims map[string]json.RawMessage) bool {
	var name string
	return json.Unmarshal(claims["preferred_username"], &name) == nil && strings.HasPrefix(name, serviceAccount)
}

// IsPerson reports whether the request's bearer is a person's: neither a
// client's own nor an addon's, which carries the realm role addonRole.
func IsPerson(ctx context.Context, addonRole string) bool {
	service, _ := ctx.Value(serviceKey).(bool)
	return !service && !HasRole(ctx, addonRole)
}
