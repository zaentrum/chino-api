package auth

import (
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// chino-api signs the one request it makes to katalog-manager for itself, how
// many people say that a title is the wrong one (change K.C52): it has no
// account to sign in with.
//
// The key is derived from STREAM_SIGNING_KEY, which both services have, with a
// label of its own: a stream token is no such signature, and such a signature no
// stream token. chino-stream has STREAM_SIGNING_KEY as well.
//
// The header WrongSignatureHeader is "v1 <seconds since 1970> <signature>", the
// signature the unpadded base64url of the HMAC-SHA256 of
//
//	v1\n<method>\n<path and query as sent>\n<seconds>\n<the body's SHA-256 in hex>
//
// katalog-manager has the same (internal/auth/wrongsign.go), takes it five
// minutes either side of its time, and both hold one example in their tests.

const (
	// WrongSignatureHeader carries the signature.
	WrongSignatureHeader = "Zaentrum-Wrong-Signature"
	wrongSignLabel       = "zaentrum chino-api to katalog-manager: wrong counts v1"
	wrongSignVersion     = "v1"
)

// WrongSigner signs those requests.
type WrongSigner struct{ key []byte }

// NewWrongSigner derives the key from STREAM_SIGNING_KEY; nil without one: a key
// made up at the start, as the stream tokens' is then, is nobody else's.
func NewWrongSigner(streamKeyB64 string) (*WrongSigner, error) {
	if streamKeyB64 == "" {
		return nil, nil
	}
	stream, err := NewSigner(streamKeyB64)
	if err != nil {
		return nil, err
	}
	key, err := hkdf.Key(sha256.New, stream.key, nil, wrongSignLabel, sha256.Size)
	if err != nil {
		return nil, err
	}
	return &WrongSigner{key: key}, nil
}

// Sign signs r, whose whole body is body, as of now.
func (s *WrongSigner) Sign(r *http.Request, body []byte, now time.Time) {
	at := strconv.FormatInt(now.Unix(), 10)
	sum := sha256.Sum256(body)
	mac := hmac.New(sha256.New, s.key)
	mac.Write([]byte(strings.Join([]string{wrongSignVersion, r.Method, r.URL.RequestURI(), at, hex.EncodeToString(sum[:])}, "\n")))
	r.Header.Set(WrongSignatureHeader, wrongSignVersion+" "+at+" "+base64.RawURLEncoding.EncodeToString(mac.Sum(nil)))
}
