package store

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// The tables that keep rows of an account. One list, for the deletion of an
// account's rows (people.go) and for the count of the accounts chino-api keeps
// rows of (AccountsWithData). A migration that adds a table adds it here, or
// names it in the test of this list as one that keeps nothing of an account
// (TestEveryTableIsCountedOrNamed). deleted_accounts is none of them: it is
// the mark a deletion itself writes (deleted.go), not something of the
// account's that is kept.

// accountTable is one of those tables.
type accountTable struct {
	name string
	// at is when a row, r, was last written for its account.
	at string
	// list: the rows name no account; each belongs to a watchlist, which does.
	list bool
	// deleted is where Deleted counts the rows a deletion took; nil where it
	// counts none.
	deleted func(*Deleted) *int64
	// stays: a deletion before the account itself is gone leaves the rows
	// (DeleteUserDataBeforeAccount).
	stays bool
}

// accountTables, in the order a deletion takes their rows: a list's items
// before the list, the counts of a code's wrong tries before the code.
var accountTables = []accountTable{
	{name: "watchlist_items", at: "r.added_at", list: true, deleted: func(d *Deleted) *int64 { return &d.WatchlistItems }},
	{name: "watchlists", at: "r.created_at", deleted: func(d *Deleted) *int64 { return &d.Watchlists }},
	{name: "playback_progress", at: "r.updated_at", deleted: func(d *Deleted) *int64 { return &d.Progress }},
	{name: "watched_history", at: "r.watched_at", deleted: func(d *Deleted) *int64 { return &d.Watched }},
	// The viewings (ListViewings): Deleted's Watched counts the marks.
	{name: "viewings", at: "r.watched_at"},
	{name: "likes", at: "r.liked_at", deleted: func(d *Deleted) *int64 { return &d.Likes }},
	{name: "watchlist", at: "r.added_at", deleted: func(d *Deleted) *int64 { return &d.LegacyWatchlist }},
	{name: "account_settings", at: "r.updated_at", deleted: func(d *Deleted) *int64 { return &d.Settings }},
	// The cast passes and cast sessions (cast.go) and the play sessions
	// (plays.go): a session deleted ends with it, and its pass plays nothing.
	{name: "cast_passes", at: "GREATEST(r.created_at, r.used_at)"},
	{name: "cast_sessions", at: "r.created_at"},
	{name: "play_sessions", at: "GREATEST(r.started_at, r.last_beat_at)"},
	// The account's code and the counts of its wrong tries (lock.go), and what
	// is kept of the person's own deletion (own_deletions.go). Deleted counts
	// none of them: it says nothing of a code.
	{name: "account_lock_tries", at: "r.tried_at", stays: true},
	{name: "account_locks", at: "r.set_at", stays: true},
	{name: "own_deletions", at: "r.begun_at", stays: true},
}

// deletion is the statement that deletes the rows of the account $1.
func (t accountTable) deletion() string {
	if t.list {
		return "DELETE FROM " + t.name + " WHERE list_id IN (SELECT id FROM watchlists WHERE user_id = $1)"
	}
	return "DELETE FROM " + t.name + " WHERE user_id = $1"
}

// rows is the query of each account's rows: the account, how many, and the
// time of the last.
func (t accountTable) rows() string {
	account, from := "r.user_id", t.name+" r"
	if t.list {
		account, from = "l.user_id", from+" JOIN watchlists l ON l.id = r.list_id"
	}
	// A time without a zone is UTC, as the session is (inUTC).
	return "SELECT " + account + "::text AS account, count(*) AS n, max(" + t.at + ")::timestamptz AS at FROM " + from + " GROUP BY 1"
}

// accountsQuery is every account a table of accountTables has a row of, the
// longest without activity first: a count that ends before it has asked for
// every account has asked for those whose account is likeliest gone.
func accountsQuery() string {
	each := make([]string, len(accountTables))
	for i, t := range accountTables {
		each[i] = t.rows()
	}
	return `SELECT account, sum(n)::bigint, max(at) FROM (` + strings.Join(each, " UNION ALL ") + `) every
		WHERE account <> '' GROUP BY account ORDER BY max(at), account`
}

// AccountData is an account chino-api keeps rows of: its subject, how many
// rows, and when one was last written for it.
type AccountData struct {
	UserID       string
	Rows         int64
	LastActivity time.Time
}

// AccountsWithData is every account chino-api keeps a row of, the longest
// without activity first. It changes nothing. A nil Store keeps none.
func (s *Store) AccountsWithData(ctx context.Context) ([]AccountData, error) {
	if s == nil || s.p == nil {
		return nil, nil
	}
	rows, err := s.p.Query(ctx, accountsQuery())
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[AccountData])
}

// ErrCountRunning: a count of the accounts is under way, of this replica or of
// another.
var ErrCountRunning = errors.New("a count of the accounts is under way")

// BeginAccountCount takes the one count of the accounts there may be at a
// time, of all replicas, until done is called: ErrCountRunning while another
// has it. It is an advisory lock whose key is apart from the accounts' own
// (accountLock), held by a transaction that reads and writes nothing, so that
// it goes with the connection should the process stop. A nil Store has nothing
// to hold.
func (s *Store) BeginAccountCount(ctx context.Context) (done func(), err error) {
	if s == nil || s.p == nil {
		return func() {}, nil
	}
	tx, err := s.p.Begin(ctx)
	if err != nil {
		return nil, err
	}
	// Given back also where the caller's context has ended.
	done = func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }
	var taken bool
	// The schema is in the key: the tests share one database, each in a
	// schema of its own.
	if err := tx.QueryRow(ctx,
		`SELECT pg_try_advisory_xact_lock(hashtextextended('chino-api account count ' || current_schema(), 0))`).Scan(&taken); err != nil {
		done()
		return nil, err
	}
	if !taken {
		done()
		return nil, ErrCountRunning
	}
	return done, nil
}
