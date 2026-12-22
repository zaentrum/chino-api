package http

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"syscall"

	"github.com/zaentrum/chino-api/internal/portal"
)

// unheard is why a count stopped, for the log: the status portal-api answered
// with, or what kept an answer from coming. Never the error's own words, which
// name portal-api's address and the account asked for.
func unheard(err error) error {
	var (
		answered *portal.Answered
		name     *net.DNSError
		errno    syscall.Errno
		timed    net.Error
		sent     *url.Error
	)
	switch {
	case errors.As(err, &answered):
		return answered
	case errors.As(err, &name):
		return errors.New("no answer: its name was not resolved")
	case errors.As(err, &errno):
		return fmt.Errorf("no answer: %w", errno)
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &timed) && timed.Timeout():
		return errors.New("no answer in time")
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		return errors.New("no answer: the connection was closed")
	case errors.As(err, &sent):
		return fmt.Errorf("no answer (%T)", sent.Err)
	}
	return errors.New("no answer")
}
