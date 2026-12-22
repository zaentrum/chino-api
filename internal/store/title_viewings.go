package store

import "context"

// ViewingsOf is the account's viewings of itemIDs, oldest first (6.C27).
func (s *Store) ViewingsOf(ctx context.Context, userID string, itemIDs []string) ([]Viewing, error) {
	if s == nil || s.p == nil || userID == "" || len(itemIDs) == 0 {
		return nil, nil
	}
	rows, err := s.p.Query(ctx,
		`SELECT id, item_id, watched_at
		 FROM viewings
		 WHERE user_id = $1 AND item_id = ANY($2::text[])
		 ORDER BY watched_at, id`,
		userID, itemIDs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Viewing
	for rows.Next() {
		var v Viewing
		if err := rows.Scan(&v.ID, &v.ItemID, &v.WatchedAt); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}
