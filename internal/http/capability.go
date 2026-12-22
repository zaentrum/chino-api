package http

import (
	_ "embed"
	"net/http"
)

// capabilityPath is where chino-api serves its capability descriptor of
// version 2 (docs/extending/cli.md of zaentrum/zaentrum): the commands an
// admin runs here with the zae command line. A portal-api that knows chino-api
// as a service that declares reads it in the cluster, without a sign-in, and
// hands it to zae, which then makes the calls it names with the admin's own
// bearer. It holds the names of routes and no data.
const capabilityPath = "/.well-known/zaentrum-capability-v2.json"

//go:embed capability.json
var capability []byte

func serveCapability(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(capability)
}
