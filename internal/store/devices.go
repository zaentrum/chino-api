package store

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
)

// A person's own devices (14.C11; people.md, A person's own devices): which
// of an account's devices are there (migration 021), and what each plays, for
// the account's other devices.
//
// The instances of chino-api tell each other through the database: a write
// that changes what an account's devices show notifies devicesChannel in its
// own transaction, with the account's id and nothing else, and each instance
// that has a connection of the account's reads it again (AccountDevices). So
// what is told is always what the database holds, a message that comes twice
// changes nothing, and one that is sent and rolled back is never heard.

const (
	// DeviceRefreshEvery is how often an instance refreshes the rows of its
	// connections (RefreshDevices).
	DeviceRefreshEvery = 20 * time.Second
	// DeviceStale is how long a row nobody refreshes counts as there.
	DeviceStale = 45 * time.Second
	// DeviceGrace is how long a device whose connection closed is still there:
	// an app that connects again within it has not left.
	DeviceGrace = 10 * time.Second
	// MaxDevices is how many devices an account has connected at once.
	MaxDevices = 32
)

// ErrTooManyDevices refuses the connection of a device whose account has
// MaxDevices others connected.
var ErrTooManyDevices = errors.New("the account has as many devices connected as may be")

// devicesChannel is the channel the instances notify, as SQL: the schema is
// in its name, as the tests share one database, each in a schema of its own.
// PostgreSQL takes a name of 63 bytes.
const devicesChannel = `left('chino_devices.' || current_schema(), 63)`

// tellAccount is the call that has every instance read the devices of the
// account the expression user names again, once the transaction commits.
func tellAccount(user string) string {
	return `pg_notify(` + devicesChannel + `, json_build_object('k', '` + DeviceChanged + `', 'a', ` + user + `)::text)`
}

// The kinds of message, DeviceMessage's K.
const (
	// DeviceChanged: something of the account A changed.
	DeviceChanged = "c"
	// DevicePulse: the instance I is told that it hears.
	DevicePulse = "p"
	// DeviceAsked: the connection To, at the instance I, is asked for V.
	DeviceAsked = "q"
	// DeviceAnswered: the ask Q has the answer R.
	DeviceAnswered = "r"
)

// DeviceMessage is what the instances send each other: ids, and nothing that
// names a person, a device or a title.
type DeviceMessage struct {
	K string `json:"k"`
	A string `json:"a,omitempty"`
	I string `json:"i,omitempty"`
	// Q is an ask's id, From the connection of the device that asks, "" where
	// that is not known, and At when the request for it arrived, in
	// milliseconds by the database's clock.
	Q    string          `json:"q,omitempty"`
	To   string          `json:"to,omitempty"`
	From string          `json:"from,omitempty"`
	At   int64           `json:"at,omitempty"`
	V    json.RawMessage `json:"v,omitempty"`
	R    *DeviceAnswer   `json:"r,omitempty"`
}

var (
	staleSecs = strconv.Itoa(int(DeviceStale / time.Second))
	graceSecs = strconv.Itoa(int(DeviceGrace / time.Second))
)

// The conditions of a row that is stale, and of one whose device has left. A
// time as far ahead of the database's clock is from before that clock was set
// back, and holds nobody there.
var (
	deviceStale = `(refreshed_at NOT BETWEEN now() - interval '` + staleSecs + ` seconds' AND now() + interval '` + staleSecs + ` seconds')`
	deviceLeft  = `(closed_at IS NOT NULL AND closed_at NOT BETWEEN now() - interval '` + graceSecs + ` seconds' AND now() + interval '` + graceSecs + ` seconds')`
	deviceHere  = `(NOT ` + deviceStale + ` AND NOT ` + deviceLeft + `)`
)

// Device is a device that connects.
type Device struct {
	// ID is the app's installation id. It is never told to another device.
	ID     string
	Name   string
	Kind   string
	Client string
	// Shown is whether the account's other devices are told of it.
	Shown bool
	// Can are the asks it takes.
	Can []string
	// Instance and Conn are the instance and the connection it is there by.
	Instance string
	Conn     string
}

// ConnectDevice says that userID's device d is there by d.Conn, in the place
// of the connection it was there by. ErrTooManyDevices where MaxDevices
// others are; ErrAccountDeleted once the account's deletion has begun.
func (s *Store) ConnectDevice(ctx context.Context, userID string, d Device) error {
	if s == nil || s.p == nil {
		return ErrPlayNoDatabase
	}
	if d.Can == nil {
		d.Can = []string{}
	}
	return s.asAccount(ctx, userID, func(tx pgx.Tx) error {
		// The lock of the account's openings: two devices at once are counted
		// one after the other, and a session opened meanwhile has either taken
		// the device's shown as it was, and is set here, or takes it as it is.
		if _, err := tx.Exec(ctx, playLock, userID); err != nil {
			return err
		}
		var others int
		if err := tx.QueryRow(ctx,
			`SELECT count(*) FROM devices WHERE user_id = $1 AND device_id <> $2 AND closed_at IS NULL AND `+deviceHere,
			userID, d.ID).Scan(&others); err != nil {
			return err
		}
		if others >= MaxDevices {
			return ErrTooManyDevices
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO devices (user_id, device_id, name, kind, client, shown, can, instance, conn)
			 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
			 ON CONFLICT (user_id, device_id) DO UPDATE SET name = EXCLUDED.name, kind = EXCLUDED.kind,
			   client = EXCLUDED.client, shown = EXCLUDED.shown, can = EXCLUDED.can, instance = EXCLUDED.instance,
			   conn = EXCLUDED.conn, since = now(), refreshed_at = now(), closed_at = NULL`,
			userID, d.ID, d.Name, d.Kind, d.Client, d.Shown, d.Can, d.Instance, d.Conn); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx,
			`UPDATE play_sessions SET device_shown = $3
			 WHERE user_id = $1 AND device_id IN ($2::text, $2::text || '/cast') AND ended_at IS NULL AND device_shown IS DISTINCT FROM $3`,
			userID, d.ID, d.Shown); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `SELECT `+tellAccount(`$1::text`), userID)
		return err
	})
}

// CloseDevices says that the connections conns have closed. A device that has
// come back by another since is there by that one.
func (s *Store) CloseDevices(ctx context.Context, conns []string) error {
	if s == nil || s.p == nil || len(conns) == 0 {
		return nil
	}
	_, err := s.p.Exec(ctx,
		`WITH closed AS (UPDATE devices SET closed_at = now() WHERE conn = ANY($1) AND closed_at IS NULL RETURNING user_id)
		 SELECT `+tellAccount(`user_id`)+` FROM (SELECT DISTINCT user_id FROM closed) accounts`, conns)
	return err
}

// RefreshDevices is what an instance says every DeviceRefreshEvery, in one
// statement: its connections conns are there; the rows of devices that are
// gone go, and their accounts are told where the device went without a word;
// and the instance is sent a DevicePulse, so that it knows that it hears. It
// answers those of conns that have a row: one without has been taken for
// gone, or its account is deleted. at is the time by the database's clock.
//
// It waits for no row another transaction holds, as an account's deletion
// does for as long as it is open.
func (s *Store) RefreshDevices(ctx context.Context, instance string, conns []string) (there []string, at time.Time, err error) {
	if s == nil || s.p == nil {
		return nil, at, ErrPlayNoDatabase
	}
	if conns == nil {
		conns = []string{}
	}
	err = s.p.QueryRow(ctx,
		`WITH mine AS (
		   UPDATE devices SET refreshed_at = now() WHERE (user_id, device_id) IN (
		     SELECT user_id, device_id FROM devices WHERE conn = ANY($2) AND closed_at IS NULL FOR UPDATE SKIP LOCKED)),
		 gone AS (
		   DELETE FROM devices WHERE (user_id, device_id) IN (
		     SELECT user_id, device_id FROM devices
		     WHERE NOT (conn = ANY($2) AND closed_at IS NULL) AND NOT `+deviceHere+` FOR UPDATE SKIP LOCKED)
		   RETURNING user_id, closed_at),
		 told AS (
		   SELECT `+tellAccount(`user_id`)+` FROM (SELECT DISTINCT user_id FROM gone WHERE closed_at IS NULL) accounts)
		 SELECT ARRAY(SELECT conn::text FROM devices WHERE conn = ANY($2) AND closed_at IS NULL),
		   now(), (SELECT count(*) FROM told),
		   pg_notify(`+devicesChannel+`, json_build_object('k', '`+DevicePulse+`', 'i', $1::text)::text)::text`,
		instance, conns).Scan(&there, &at, nil, nil)
	return there, at, err
}

// PulseDevices sends instance a DevicePulse, on a connection of the pool's:
// what the instance does not hear on the connection it listens with, it would
// not hear of another's either. It answers the time by the database's clock.
func (s *Store) PulseDevices(ctx context.Context, instance string) (at time.Time, err error) {
	if s == nil || s.p == nil {
		return at, ErrPlayNoDatabase
	}
	err = s.p.QueryRow(ctx, `SELECT now(), pg_notify(`+devicesChannel+`, json_build_object('k', '`+DevicePulse+`', 'i', $1::text)::text)::text`, instance).Scan(&at, nil)
	return at, err
}

// DeviceHere is a device of the account's that is there.
type DeviceHere struct {
	Device
	// Closed is that its connection has closed, less than DeviceGrace ago, and
	// Leaves when it has left then, unless it comes back.
	Closed bool
	Leaves time.Duration
}

// DevicePlay is a session of the kind play that is alive: what a device
// plays.
type DevicePlay struct {
	ID         string
	ItemID     string
	ExtraID    *string
	DeviceID   string
	DeviceName string
	DeviceKind string
	State      *string
	// PositionSec is the position its player last said; PositionAt when, and
	// PositionAge how long ago, by the database's clock.
	PositionSec *int
	PositionAt  *time.Time
	PositionAge time.Duration
	// Said is what its beats said besides, as JSON.
	Said      PlaySaid
	StartedAt time.Time
	// Shown is what its device last said of being shown; nil for one that was
	// never there.
	Shown *bool
	// RunsOut is when the session has run out, unless a beat comes.
	RunsOut time.Duration
}

// PlaySaid is what a session's beats said since 14.C11; nil for what none
// said, or said is none.
type PlaySaid struct {
	DurationSec *int     `json:"durationSec"`
	Rate        *float64 `json:"rate"`
	Audio       *string  `json:"audio"`
	Subtitle    *string  `json:"subtitle"`
	Volume      *int     `json:"volume"`
	Muted       *bool    `json:"muted"`
	Part        *string  `json:"part"`
}

// AccountDevices are userID's devices that are there, and what is played on
// every device of theirs, there or not, as of one moment.
func (s *Store) AccountDevices(ctx context.Context, userID string) (here []DeviceHere, plays []DevicePlay, err error) {
	if s == nil || s.p == nil {
		return nil, nil, ErrPlayNoDatabase
	}
	rows, err := s.p.Query(ctx,
		`SELECT d.device_id, d.name, d.kind, d.client, d.shown, d.can, d.instance, d.conn, d.closed_at IS NOT NULL,
		   COALESCE(extract(epoch FROM d.closed_at + interval '`+graceSecs+` seconds' - now()), 0)::float8,
		   s.id, s.item_id, s.extra_id, s.device_id, s.device_name, s.device_kind, s.state, s.position_sec, s.position_at,
		   COALESCE(extract(epoch FROM now() - s.position_at), 0)::float8, s.said, s.started_at, s.device_shown,
		   COALESCE(extract(epoch FROM LEAST(s.expires_at, s.last_beat_at + interval '`+aliveSecs+` seconds',
		     CASE WHEN `+playPending(`s`)+` AND `+playOutlived(`s`)+` THEN s.waits_until END) - now()), 0)::float8
		 FROM (SELECT * FROM devices WHERE user_id = $1 AND `+deviceHere+`) d
		 FULL JOIN (SELECT * FROM play_sessions WHERE user_id = $1 AND kind = '`+PlayKindPlay+`' AND `+playAlive+`) s
		   ON s.device_id = d.device_id`, userID)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	seconds := func(s float64) time.Duration { return time.Duration(s * float64(time.Second)) }
	for rows.Next() {
		var (
			// A side of the join that is not there is NULL throughout.
			dID, dName, dKind, dClient, dInstance, dConn *string
			dShown, dClosed                              *bool
			can                                          []string
			leaves, age, runsOut                         float64
			sID, sItem, sDevice, sName, sKind            *string
			said                                         []byte
			started                                      *time.Time
			p                                            DevicePlay
		)
		if err := rows.Scan(&dID, &dName, &dKind, &dClient, &dShown, &can, &dInstance, &dConn, &dClosed, &leaves,
			&sID, &sItem, &p.ExtraID, &sDevice, &sName, &sKind, &p.State, &p.PositionSec, &p.PositionAt, &age, &said,
			&started, &p.Shown, &runsOut); err != nil {
			return nil, nil, err
		}
		if dID != nil {
			here = append(here, DeviceHere{Device: Device{ID: *dID, Name: *dName, Kind: *dKind, Client: *dClient, Shown: *dShown,
				Can: can, Instance: *dInstance, Conn: *dConn}, Closed: *dClosed, Leaves: seconds(leaves)})
		}
		if sID != nil {
			p.ID, p.ItemID, p.DeviceID, p.DeviceName, p.DeviceKind = *sID, *sItem, *sDevice, *sName, *sKind
			p.PositionAge, p.StartedAt, p.RunsOut = max(seconds(age), 0), *started, seconds(runsOut)
			if err := json.Unmarshal(said, &p.Said); err != nil {
				return nil, nil, err
			}
			plays = append(plays, p)
		}
	}
	return here, plays, rows.Err()
}

// DevicesListener is a connection that hears what the instances send each
// other. It is none of the pool's: a pooler that hands a connection out for
// each transaction hears nothing.
type DevicesListener struct{ c *pgx.Conn }

// ListenDevices opens one to the database at url: the one the store is in.
func ListenDevices(ctx context.Context, url string) (*DevicesListener, error) {
	cfg, err := pgx.ParseConfig(url)
	if err != nil {
		return nil, err
	}
	inUTC(cfg.RuntimeParams)
	c, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		return nil, err
	}
	var channel string
	if err = c.QueryRow(ctx, `SELECT `+devicesChannel).Scan(&channel); err == nil {
		_, err = c.Exec(ctx, `LISTEN `+pgx.Identifier{channel}.Sanitize())
	}
	if err != nil {
		_ = c.Close(context.WithoutCancel(ctx))
		return nil, err
	}
	return &DevicesListener{c: c}, nil
}

// Next is the next message; one of a later chino-api's that is none here is
// passed over.
func (l *DevicesListener) Next(ctx context.Context) (DeviceMessage, error) {
	for {
		n, err := l.c.WaitForNotification(ctx)
		if err != nil {
			return DeviceMessage{}, err
		}
		var m DeviceMessage
		if json.Unmarshal([]byte(n.Payload), &m) == nil {
			return m, nil
		}
	}
}

// Close ends it.
func (l *DevicesListener) Close() {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_ = l.c.Close(ctx)
}
