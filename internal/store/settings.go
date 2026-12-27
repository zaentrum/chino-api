package store

import (
	"context"
	"database/sql"
	"errors"

	"github.com/jackc/pgx/v5"
)

// The settings an account keeps (migration 006): what goes with the account
// to every device it signs in on, by the person's subject. What depends on
// the device stays on the device. A person without a row has each setting at
// its first value, or nothing chosen. The rows go with the rest of the
// person's data (DeleteUserData).

// Settings are an account's settings, as the store keeps them.
type Settings struct {
	// Language is the BCP 47 tag of the language the person chose for the
	// apps; "" while nothing is chosen.
	Language string
	// WatchlistByKind is whether every list shows its movies and its shows
	// apart; false at first.
	WatchlistByKind bool
	// HomeRowsHidden are the ids of the home rows the person switched off
	// (HomeRows); empty (or nil) at first, which shows every row.
	HomeRowsHidden []string
	// The playback settings (change 16.C33), each nil while nothing is
	// chosen: an app has its own first value for them.

	// AudioLanguage is "original" or a language tag.
	AudioLanguage *string
	// SubtitleLanguage is "off" or a language tag.
	SubtitleLanguage *string
	AutoSkipIntro    *bool
	AutoPlayNext     *bool
	// CountdownSeconds is 1 to 15.
	CountdownSeconds *int
}

// settingsColumns are the columns scanSettings reads, in its order.
const settingsColumns = `COALESCE(language, ''), watchlist_by_kind, home_rows_hidden,
	audio_language, subtitle_language, auto_skip_intro, auto_play_next, countdown_seconds`

// scanSettings is the settings of a row of settingsColumns.
func scanSettings(row pgx.Row) (Settings, error) {
	var s Settings
	err := row.Scan(&s.Language, &s.WatchlistByKind, &s.HomeRowsHidden,
		&s.AudioLanguage, &s.SubtitleLanguage, &s.AutoSkipIntro, &s.AutoPlayNext, &s.CountdownSeconds)
	return s, err
}

// HomeRows are the ids of the rows of home that a person can switch off, in
// the order home shows them (section 4.6.2).
var HomeRows = []string{
	"continue-watching",
	"next-up",
	"recently-added-movies",
	"recently-added-shows",
	"top-rated",
}

// SettingsChange is what one request changes of an account's settings: a
// field left nil stays as it is.
type SettingsChange struct {
	// Language is the tag chosen; a pointer to "" clears the choice.
	Language        *string
	WatchlistByKind *bool
	// HomeRows changes the switched-off home rows by the rows a device
	// changed, applied to the list the store holds.
	HomeRows *HomeRowsChange
	// AudioLanguage and SubtitleLanguage are what is chosen; a pointer to ""
	// clears the choice.
	AudioLanguage    *string
	SubtitleLanguage *string
	// AutoSkipIntro, AutoPlayNext and CountdownSeconds are what is chosen;
	// one that is not Valid clears the choice.
	AutoSkipIntro    *sql.Null[bool]
	AutoPlayNext     *sql.Null[bool]
	CountdownSeconds *sql.Null[int]
}

// HomeRowsChange are the home rows a device switched off (Add) and on again
// (Remove), ids of HomeRows; no id is in both.
type HomeRowsChange struct {
	Add, Remove []string
}

// GetSettings is userID's settings: the first values for a person who has
// set none, and with no database.
func (s *Store) GetSettings(ctx context.Context, userID string) (Settings, error) {
	if s == nil || s.p == nil || userID == "" {
		return Settings{}, nil
	}
	out, err := scanSettings(s.p.QueryRow(ctx,
		`SELECT `+settingsColumns+` FROM account_settings WHERE user_id = $1`, userID))
	if errors.Is(err, pgx.ErrNoRows) {
		return Settings{}, nil
	}
	if err != nil {
		return Settings{}, err
	}
	return out, nil
}

// ChangeSettings writes change for userID, in one statement, and answers the
// settings as kept after it; a change of nothing reads them. With no
// database nothing is kept, and the answer is the first values. A change,
// one of nothing too, is ErrAccountDeleted once the account's deletion has
// begun (asAccount).
func (s *Store) ChangeSettings(ctx context.Context, userID string, change SettingsChange) (Settings, error) {
	if s == nil || s.p == nil || userID == "" {
		return s.GetSettings(ctx, userID)
	}
	var out Settings
	err := s.asAccount(ctx, userID, func(tx pgx.Tx) error {
		var err error
		if change == (SettingsChange{}) {
			out, err = scanSettings(tx.QueryRow(ctx,
				`SELECT `+settingsColumns+` FROM account_settings WHERE user_id = $1`, userID))
			if errors.Is(err, pgx.ErrNoRows) {
				out = Settings{}
				return nil
			}
			return err
		}
		// A field the change leaves nil (NULL here) stays as it is, or at its
		// first value for a person without a row. The home rows are applied in
		// the same statement to the list the row holds (it is locked by the
		// upsert), so a change from an older copy of the list keeps what
		// another device changed meanwhile: the rows of HomeRows that are in
		// the list or in add, and not in remove, in the order of HomeRows.
		changed, add, remove := change.HomeRows != nil, []string{}, []string{}
		if changed {
			add = append(add, change.HomeRows.Add...)
			remove = append(remove, change.HomeRows.Remove...)
		}
		// Of the playback settings, a flag says whether the change names the
		// field, as NULL is a value of it: nothing chosen.
		skip, skipNamed := named(change.AutoSkipIntro)
		next, nextNamed := named(change.AutoPlayNext)
		countdown, countdownNamed := named(change.CountdownSeconds)
		out, err = scanSettings(tx.QueryRow(ctx,
			`INSERT INTO account_settings (user_id, language, watchlist_by_kind, home_rows_hidden, updated_at,
			   audio_language, subtitle_language, auto_skip_intro, auto_play_next, countdown_seconds)
			 VALUES ($1, NULLIF($7::text, ''), COALESCE($2::boolean, false),
			   (SELECT COALESCE(array_agg(r ORDER BY o), '{}') FROM unnest($6::text[]) WITH ORDINALITY AS u(r, o)
			     WHERE r = ANY($4::text[]) AND NOT r = ANY($5::text[])), now(),
			   NULLIF($8::text, ''), NULLIF($9::text, ''), $11::boolean, $13::boolean, $15::integer)
			 ON CONFLICT (user_id) DO UPDATE
			   SET language          = CASE WHEN $7::text IS NULL THEN account_settings.language ELSE NULLIF($7::text, '') END,
			       watchlist_by_kind = COALESCE($2::boolean, account_settings.watchlist_by_kind),
			       home_rows_hidden  = CASE WHEN $3::boolean THEN
			         (SELECT COALESCE(array_agg(r ORDER BY o), '{}') FROM unnest($6::text[]) WITH ORDINALITY AS u(r, o)
			           WHERE (r = ANY(account_settings.home_rows_hidden) OR r = ANY($4::text[])) AND NOT r = ANY($5::text[]))
			         ELSE account_settings.home_rows_hidden END,
			       audio_language    = CASE WHEN $8::text IS NULL THEN account_settings.audio_language ELSE NULLIF($8::text, '') END,
			       subtitle_language = CASE WHEN $9::text IS NULL THEN account_settings.subtitle_language ELSE NULLIF($9::text, '') END,
			       auto_skip_intro   = CASE WHEN $10::boolean THEN $11::boolean ELSE account_settings.auto_skip_intro END,
			       auto_play_next    = CASE WHEN $12::boolean THEN $13::boolean ELSE account_settings.auto_play_next END,
			       countdown_seconds = CASE WHEN $14::boolean THEN $15::integer ELSE account_settings.countdown_seconds END,
			       updated_at        = now()
			 RETURNING `+settingsColumns,
			userID, change.WatchlistByKind, changed, add, remove, HomeRows, change.Language,
			change.AudioLanguage, change.SubtitleLanguage,
			skipNamed, skip, nextNamed, next, countdownNamed, countdown))
		return err
	})
	if err != nil {
		return Settings{}, err
	}
	return out, nil
}

// named is what change writes of a field, nil for nothing chosen, and whether
// it names the field at all.
func named[T any](change *sql.Null[T]) (*T, bool) {
	if change == nil {
		return nil, false
	}
	if !change.Valid {
		return nil, true
	}
	return &change.V, true
}
