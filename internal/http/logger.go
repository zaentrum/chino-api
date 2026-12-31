package http

import (
	"io"
	"log"
	"net/http"
	"regexp"
	"runtime"

	"github.com/go-chi/chi/v5/middleware"

	"github.com/zaentrum/chino-api/internal/redact"
)

// redactingLogFormatter is chi's DefaultLogFormatter logging the request URI
// through redact.Text, so ?token= / ?stream= values never reach the log.
// Which one a client used stays visible: ?token=REDACTED is a client still
// sending its bearer in a URL. Nor does the line name a person's device, or an
// ask (device_asks.go).
type redactingLogFormatter struct {
	middleware.DefaultLogFormatter
}

// A device's ref and an ask's id in an address.
var (
	refInURI = regexp.MustCompile(`(/me/devices/)[^/?#]+(/ask)`)
	askInURI = regexp.MustCompile(`(/me/devices/asks/)[^/?#]+`)
	// The title somebody says is the wrong one (wrong.go), however the address
	// is spelled.
	wrongInURI = regexp.MustCompile(`^((?:https?://[^/]*)?/api/v1/items/)[^/?#]*(/wrong)/?(\?|$)`)
)

// loggedURI is uri as the request log has it.
func loggedURI(uri string) string {
	uri = refInURI.ReplaceAllString(redact.Text(uri), "${1}"+redact.Redacted+"${2}")
	uri = wrongInURI.ReplaceAllString(uri, "${1}"+redact.Redacted+"${2}${3}")
	return askInURI.ReplaceAllString(uri, "${1}"+redact.Redacted)
}

func (f *redactingLogFormatter) NewLogEntry(r *http.Request) middleware.LogEntry {
	wrong := wrongInURI.MatchString(r.RequestURI)
	if red := loggedURI(r.RequestURI); red != r.RequestURI || wrong {
		// A copy for the log line only: the handlers keep the real URI.
		r = r.WithContext(r.Context())
		r.RequestURI = red
		if wrong {
			// Nor from where it was said.
			r.RemoteAddr = redact.Redacted
		}
	}
	return f.DefaultLogFormatter.NewLogEntry(r)
}

// requestLogger is middleware.Logger (same line, same colour rule) writing
// to out, minus the credentials.
func requestLogger(out io.Writer) func(http.Handler) http.Handler {
	return middleware.RequestLogger(&redactingLogFormatter{middleware.DefaultLogFormatter{
		Logger:  log.New(out, "", log.LstdFlags),
		NoColor: runtime.GOOS == "windows",
	}})
}
