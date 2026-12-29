package store

import "context"

// 5.C23: how many times each title was watched, which orders the most watched
// lists. Numbers alone: no account and no time goes with them.

// ViewingCounts is how many viewings each title of userID has, by id. A nil
// store or no user is none: never every account's.
func (s *Store) ViewingCounts(ctx context.Context, userID string) (map[string]int64, error) {
	if s == nil || s.p == nil || userID == "" {
		return map[string]int64{}, nil
	}
	return s.counts(ctx, `SELECT item_id, count(*) FROM viewings WHERE user_id = $1 GROUP BY item_id`, userID)
}

// ViewingCountsOfAll is how many viewings each title has of all accounts
// together, by id.
func (s *Store) ViewingCountsOfAll(ctx context.Context) (map[string]int64, error) {
	if s == nil || s.p == nil {
		return map[string]int64{}, nil
	}
	return s.counts(ctx, `SELECT item_id, count(*) FROM viewings GROUP BY item_id`)
}

// ViewingCountsOfAllFor is ViewingCountsOfAll of itemIDs alone, what a title's
// page says (6.C29). A title without a viewing is not in the answer.
func (s *Store) ViewingCountsOfAllFor(ctx context.Context, itemIDs []string) (map[string]int64, error) {
	if s == nil || s.p == nil || len(itemIDs) == 0 {
		return map[string]int64{}, nil
	}
	return s.counts(ctx, `SELECT item_id, count(*) FROM viewings WHERE item_id = ANY($1::text[]) GROUP BY item_id`, itemIDs)
}

func (s *Store) counts(ctx context.Context, query string, args ...any) (map[string]int64, error) {
	rows, err := s.p.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int64{}
	for rows.Next() {
		var (
			id string
			n  int64
		)
		if err := rows.Scan(&id, &n); err != nil {
			return nil, err
		}
		out[id] = n
	}
	return out, rows.Err()
}
