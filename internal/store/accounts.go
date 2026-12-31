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
// rows of (BeginAccountCount). A migration that adds a table adds it here, or
// names it in the test of this list as one that keeps nothing of an account;
// that test names every table's columns, so that a new one is looked at too
// (TestEveryTableIsCountedOrNamed).
//
// deleted_accounts is none of them: it is the mark a deletion itself writes
// (deleted.go), not something of the account's that is kept.

// accountTable is one of those tables.
type accountTable struct {
	name string
	// at is the latest time a row, r, carries: when it was last written for its
	// account, or, of a watched mark, the day it was set for.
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
	// The devices that are there (devices.go): one deleted loses its
	// connection.
	{name: "devices", at: "r.refreshed_at"},
	// Which titles the person says are the wrong ones, and when they last said so
	// or took it back (wrong.go).
	{name: "wrong_words", at: "r.said_at"},
	{name: "wrong_presses", at: "(SELECT max(p) FROM unnest(r.at) p)"},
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
// latest time they carry.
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
// rows, and the latest time one of them carries. A watched mark carries the day
// it was set for (MarkWatchedOn), not the day it was made.
type AccountData struct {
	UserID       string
	Rows         int64
	LastActivity time.Time
}

// ErrCountRunning: a count of the accounts is under way, of this replica or of
// another.
var ErrCountRunning = errors.New("a count of the accounts is under way")

// BeginAccountCount takes the one count of the accounts there may be at a
// time, of all replicas, until done is called: ErrCountRunning while another
// has it. It answers every account chino-api keeps a row of, the longest
// without activity first, and changes nothing.
//
// The one count is an advisory lock, whose key is apart from the accounts' own
// (accountLock), held by a transaction that writes nothing, so that it goes
// with the connection should the process stop. The accounts are read on that
// same connection, so that a pool of one does not wait for itself. A nil Store
// keeps no account and has nothing to hold.
func (s *Store) BeginAccountCount(ctx context.Context) (accounts []AccountData, done func(), err error) {
	if s == nil || s.p == nil {
		return nil, func() {}, nil
	}
	tx, err := s.p.Begin(ctx)
	if err != nil {
		return nil, nil, err
	}
	// Given back also where the caller's context has ended.
	done = func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }
	accounts, err = countedAccounts(ctx, tx)
	if err != nil {
		done()
		return nil, nil, err
	}
	return accounts, done, nil
}

// countedAccounts takes the count's lock in tx and reads the accounts.
func countedAccounts(ctx context.Context, tx pgx.Tx) ([]AccountData, error) {
	var taken bool
	// The schema is in the key: the tests share one database, each in a
	// schema of its own.
	if err := tx.QueryRow(ctx,
		`SELECT pg_try_advisory_xact_lock(hashtextextended('chino-api account count ' || current_schema(), 0))`).Scan(&taken); err != nil {
		return nil, err
	}
	if !taken {
		return nil, ErrCountRunning
	}
	// Read in a savepoint that is rolled back at once: that lets go of the
	// locks the reading took on the tables, which would else hold up a
	// migration, and every statement behind it, for as long as the count runs.
	// The count's own lock, taken before, stays.
	read, err := tx.Begin(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := read.Query(ctx, accountsQuery())
	if err != nil {
		return nil, err
	}
	accounts, err := pgx.CollectRows(rows, pgx.RowToStructByPos[AccountData])
	if err != nil {
		return nil, err
	}
	return accounts, read.Rollback(ctx)
}
