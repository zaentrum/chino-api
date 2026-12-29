package store

import "context"

// What one of a person's devices asks of another (14.C12) goes from one
// instance to the other in the message itself, and its answer comes back so:
// neither is written to a table, and neither names a person, a device or a
// title but by its id.

// DeviceAnswer is a device's answer to an ask.
type DeviceAnswer struct {
	// Gone is that the device's connection has closed: its instance says so.
	Gone bool `json:"gone,omitempty"`
	Done bool `json:"done,omitempty"`
	// Reason is why it was not done.
	Reason      string  `json:"reason,omitempty"`
	State       *string `json:"state,omitempty"`
	PositionSec *int    `json:"positionSec,omitempty"`
}

// SendDeviceAsk sends the ask m to the instance m.I, with the time by the
// database's clock.
func (s *Store) SendDeviceAsk(ctx context.Context, m DeviceMessage) error {
	if s == nil || s.p == nil {
		return ErrPlayNoDatabase
	}
	_, err := s.p.Exec(ctx,
		`SELECT pg_notify(`+devicesChannel+`, json_build_object('k', '`+DeviceAsked+`', 'a', $1::text, 'i', $2::text, 'q', $3::text,
		   'to', $4::text, 'from', $5::text, 'at', (extract(epoch FROM clock_timestamp()) * 1000)::bigint, 'v', $6::json)::text)`,
		m.A, m.I, m.Q, m.To, m.From, m.V)
	return err
}

// SendDeviceAnswer sends the answer m.R to the ask m.Q of the account m.A.
func (s *Store) SendDeviceAnswer(ctx context.Context, m DeviceMessage) error {
	if s == nil || s.p == nil {
		return ErrPlayNoDatabase
	}
	_, err := s.p.Exec(ctx,
		`SELECT pg_notify(`+devicesChannel+`, json_build_object('k', '`+DeviceAnswered+`', 'a', $1::text, 'q', $2::text, 'r', $3::json)::text)`,
		m.A, m.Q, m.R)
	return err
}
