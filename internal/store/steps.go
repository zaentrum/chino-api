package store

import (
	"context"
	"errors"
	"time"
)

// The person's own lists read in steps, for a person who may not be served
// every title in them: which rows are theirs is for the catalog to say, so
// the caller reads on until its page is full or the rows end. Each step is
// the StepRows rows after a place in the list, newest first, and of the same
// time by the title's id, so that no row between two steps is left out or
// read twice, whatever is written meanwhile.

// StepRows is how many rows a step reads at most; one of fewer is the last.
const StepRows = 200

// Place is a row's place in such a list: its time and its title. The zero
// Place is before the first row.
type Place struct {
	At     time.Time
	ItemID string
}

// args are p as the parameters of afterPlace.
func (p Place) args() (at *time.Time, itemID string) {
	if p == (Place{}) {
		return nil, ""
	}
	return &p.At, p.ItemID
}

// afterPlace is the end of a list's query: the rows after the place $3, $4,
// at most $2 of them, by the column at of the rows of user $1.
func afterPlace(at string) string {
	return ` AND ($3::timestamp IS NULL OR (` + at + `, item_id) < ($3::timestamp, $4::text))
		 ORDER BY ` + at + ` DESC, item_id DESC LIMIT $2`
}

// ContinueWatchingStep is the rows of ListContinueWatching after a place.
func (s *Store) ContinueWatchingStep(ctx context.Context, userID string, after Place) ([]ProgressRow, error) {
	if s == nil || s.p == nil || userID == "" {
		return nil, nil
	}
	at, item := after.args()
	return s.progressRows(ctx, afterPlace("updated_at"), userID, StepRows, at, item)
}

// WatchedStep is the rows of ListWatched after a place.
func (s *Store) WatchedStep(ctx context.Context, userID string, after Place) ([]WatchedRow, error) {
	if s == nil || s.p == nil || userID == "" {
		return nil, nil
	}
	places, err := s.places(ctx, "watched_history", "watched_at", userID, after)
	if err != nil {
		return nil, err
	}
	out := make([]WatchedRow, len(places))
	for i, p := range places {
		out[i] = WatchedRow{ItemID: p.ItemID, WatchedAt: p.At}
	}
	return out, nil
}

// FlagStep is the titles of ListFlag after a place.
func (s *Store) FlagStep(ctx context.Context, table, userID string, after Place) ([]Place, error) {
	if s == nil || s.p == nil || userID == "" {
		return nil, nil
	}
	switch table {
	case WatchlistTable:
		return s.places(ctx, table, "added_at", userID, after)
	case LikesTable:
		return s.places(ctx, table, "liked_at", userID, after)
	}
	return nil, errors.New("invalid flag table")
}

// places is the rows of table after a place, by its time column at.
func (s *Store) places(ctx context.Context, table, at, userID string, after Place) ([]Place, error) {
	from, item := after.args()
	rows, err := s.p.Query(ctx, `SELECT item_id, `+at+` FROM `+table+` WHERE user_id = $1`+afterPlace(at),
		userID, StepRows, from, item)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Place
	for rows.Next() {
		var p Place
		if err := rows.Scan(&p.ItemID, &p.At); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}
