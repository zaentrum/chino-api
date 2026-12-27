package http

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strings"

	"github.com/zaentrum/chino-api/internal/auth"
	"github.com/zaentrum/chino-api/internal/store"
)

// The settings an account keeps on the server, the same on every device it
// signs in on, in one store: GET and PATCH /api/v1/me/settings, by the
// person's subject, deleted with the rest of their data (DELETE /api/v1/me).
// It answers the fields it keeps: language, the BCP 47 tag of the language
// the person chose for the apps, null while nothing is chosen (change
// 16.C24); watchlist_by_kind, whether every list shows
// its movies and its shows apart (the lists by kind, watchlists.go), and
// home_rows_hidden, the ids of the home rows the person switched off (change
// 16.C28; store.HomeRows names the ids); and the playback settings (change
// 16.C33), each null while nothing is chosen: audio_language and
// subtitle_language, auto_skip_intro and auto_play_next, and
// countdown_seconds.
//
// A PATCH sets each field its body names. A field the store does not keep,
// or a value a field does not take, refuses the request in the form of
// ADR-0023, part 4 (codeAnswer), and the request changes nothing: the fields
// beside the refused one neither.

// maxSettingsBody bounds what a PATCH of the settings reads: a longer body
// is refused.
const maxSettingsBody = 4096

// maxLanguageTag is the longest language tag kept, in characters.
const maxLanguageTag = 35

// languageTag is the syntax of a BCP 47 language tag (RFC 5646, 2.1): a
// language with its script, region, variants, extensions and private use,
// each where it has one, or private use alone. Which subtags are registered
// is not asked: a tag no app has yet is kept too. The irregular tags of
// before the syntax (i-klingon, en-GB-oed) are not of it.
var languageTag = regexp.MustCompile(`^(?:` +
	`(?:[A-Za-z]{2,3}(?:-[A-Za-z]{3}){0,3}|[A-Za-z]{4,8})` +
	`(?:-[A-Za-z]{4})?` +
	`(?:-(?:[A-Za-z]{2}|[0-9]{3}))?` +
	`(?:-(?:[A-Za-z0-9]{5,8}|[0-9][A-Za-z0-9]{3}))*` +
	`(?:-[0-9A-WYZa-wyz](?:-[A-Za-z0-9]{2,8})+)*` +
	`(?:-[Xx](?:-[A-Za-z0-9]{1,8})+)?` +
	`|[Xx](?:-[A-Za-z0-9]{1,8})+)$`)

// The words of audio_language and subtitle_language that are no language,
// although each has the form of a tag. originalShort is what apps kept on the
// device for the original audio; neither field takes it.
const (
	audioOriginal = "original"
	subtitlesOff  = "off"
	originalShort = "orig"
)

// The countdown's bounds, in seconds.
const (
	minCountdown = 1
	maxCountdown = 15
)

// isLanguageTag is whether s is a language tag that is kept.
func isLanguageTag(s string) bool {
	return len(s) <= maxLanguageTag && languageTag.MatchString(s)
}

// languageChoice is what raw chooses of a field that takes the word own or a
// language: "" for null, which clears the choice. False for anything else,
// the words of the two fields that are not own among them, and any of them in
// another spelling: a tag's letters have no case, so "OFF" is "off".
func languageChoice(raw json.RawMessage, own string) (*string, bool) {
	var value *string
	if err := json.Unmarshal(raw, &value); err != nil {
		return nil, false
	}
	if value == nil {
		return new(string), true
	}
	if *value == own {
		return value, true
	}
	for _, word := range []string{audioOriginal, subtitlesOff, originalShort} {
		if strings.EqualFold(*value, word) {
			return nil, false
		}
	}
	return value, isLanguageTag(*value)
}

// choice is what raw chooses of a field that takes a T or null; false for
// anything else.
func choice[T any](raw json.RawMessage) (*sql.Null[T], bool) {
	var value *T
	if err := json.Unmarshal(raw, &value); err != nil {
		return nil, false
	}
	if value == nil {
		return &sql.Null[T]{}, true
	}
	return &sql.Null[T]{V: *value, Valid: true}, true
}

// settingsJSON is the settings as the store answers them.
type settingsJSON struct {
	Language        *string  `json:"language"`
	WatchlistByKind bool     `json:"watchlist_by_kind"`
	HomeRowsHidden  []string `json:"home_rows_hidden"`
	// null while nothing is chosen.
	AudioLanguage    *string `json:"audio_language"`
	SubtitleLanguage *string `json:"subtitle_language"`
	AutoSkipIntro    *bool   `json:"auto_skip_intro"`
	AutoPlayNext     *bool   `json:"auto_play_next"`
	CountdownSeconds *int    `json:"countdown_seconds"`
}

func toSettingsJSON(s store.Settings) settingsJSON {
	hidden := s.HomeRowsHidden
	if hidden == nil {
		hidden = []string{}
	}
	out := settingsJSON{WatchlistByKind: s.WatchlistByKind, HomeRowsHidden: hidden,
		AudioLanguage: s.AudioLanguage, SubtitleLanguage: s.SubtitleLanguage,
		AutoSkipIntro: s.AutoSkipIntro, AutoPlayNext: s.AutoPlayNext, CountdownSeconds: s.CountdownSeconds}
	if s.Language != "" {
		out.Language = &s.Language
	}
	return out
}

// codeAnswer is a refusal in the form of ADR-0023, part 4: the case's code,
// which an app has its own sentence for; the values that sentence needs,
// numbers and names; and a line of English for the log and an app's
// details, never shown as the message. Message is a sentence for an admin, on
// the routes an admin asks from a terminal alone: zae has no sentences of its
// own and prints it. No answer to an app carries one.
type codeAnswer struct {
	Error   string         `json:"error"`
	Message string         `json:"message,omitempty"`
	Values  map[string]any `json:"values,omitempty"`
	Detail  string         `json:"detail"`
}

// getSettings -> GET /me/settings.
func getSettings(st *store.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		userID, _ := auth.SubjectFromContext(r.Context())
		if userID == "" {
			http.Error(w, "no subject", http.StatusUnauthorized)
			return
		}
		s, err := st.GetSettings(r.Context(), userID)
		if err != nil {
			storeFailed(w, r, err)
			return
		}
		writeJSON(w, http.StatusOK, toSettingsJSON(s))
	}
}

// patchSettings -> PATCH /me/settings {"language": tag|null,
// "watchlist_by_kind": true|false|null,
// "home_rows_hidden": {"add": [row ids], "remove": [row ids]},
// "audio_language": "original"|tag|null, "subtitle_language": "off"|tag|null,
// "auto_skip_intro": true|false|null, "auto_play_next": true|false|null,
// "countdown_seconds": 1 to 15|null}.
// 200 with the settings as kept. Without a database, where nothing is kept,
// a change the store takes is answered as creating, renaming or deleting a
// list is then (listError of store.ErrListNotFound).
func patchSettings(st *store.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		userID, _ := auth.SubjectFromContext(r.Context())
		if userID == "" {
			http.Error(w, "no subject", http.StatusUnauthorized)
			return
		}
		defer r.Body.Close()
		// A body past maxSettingsBody fails to read, and is no JSON object.
		body, ok := jsonObject(http.MaxBytesReader(w, r.Body, maxSettingsBody))
		if !ok {
			// A body that is no JSON object, answered as the lists' routes
			// answer one.
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		change, refused := settingsChange(body)
		if refused != nil {
			writeJSON(w, http.StatusBadRequest, refused)
			return
		}
		if st == nil {
			listError(w, r, store.ErrListNotFound)
			return
		}
		s, err := st.ChangeSettings(r.Context(), userID, change)
		if err != nil {
			storeFailed(w, r, err)
			return
		}
		writeJSON(w, http.StatusOK, toSettingsJSON(s))
	}
}

// jsonObject is the fields of the one JSON object body holds, by name; false
// for a body that holds anything else, a field named twice, or more after the
// object than white space.
func jsonObject(body io.Reader) (map[string]json.RawMessage, bool) {
	dec := json.NewDecoder(body)
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return nil, false
	}
	fields := map[string]json.RawMessage{}
	for dec.More() {
		t, err := dec.Token()
		name, isName := t.(string)
		if err != nil || !isName {
			return nil, false
		}
		if _, twice := fields[name]; twice {
			return nil, false
		}
		var value json.RawMessage
		if err := dec.Decode(&value); err != nil {
			return nil, false
		}
		fields[name] = value
	}
	if t, err := dec.Token(); err != nil || t != json.Delim('}') {
		return nil, false
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, false
	}
	return fields, true
}

// settingsChange is what body changes; or, where the store refuses a field
// of it, the refusal of the first such field in the order of their names.
// Every field is checked before anything is written.
func settingsChange(body map[string]json.RawMessage) (store.SettingsChange, *codeAnswer) {
	var change store.SettingsChange
	for _, name := range slices.Sorted(maps.Keys(body)) {
		switch name {
		case "language":
			var tag *string
			if err := json.Unmarshal(body[name], &tag); err != nil ||
				tag != nil && !isLanguageTag(*tag) {
				return store.SettingsChange{}, &codeAnswer{Error: "language_invalid",
					Detail: "language takes a language tag of at most 35 characters, or null"}
			}
			// null clears the choice.
			if tag == nil {
				tag = new(string)
			}
			change.Language = tag
		case "watchlist_by_kind":
			var on *bool
			if err := json.Unmarshal(body[name], &on); err != nil {
				return store.SettingsChange{}, &codeAnswer{Error: "watchlist_by_kind_invalid",
					Detail: "watchlist_by_kind takes true, false or null"}
			}
			// null puts it back to its first value, false.
			v := on != nil && *on
			change.WatchlistByKind = &v
		case "home_rows_hidden":
			rows, ok := homeRowsChange(body[name])
			if !ok {
				return store.SettingsChange{}, &codeAnswer{Error: "home_rows_hidden_invalid",
					Detail: `home_rows_hidden takes {"add": [home row ids], "remove": [home row ids]}`}
			}
			change.HomeRows = &rows
		case "audio_language":
			value, ok := languageChoice(body[name], audioOriginal)
			if !ok {
				return store.SettingsChange{}, &codeAnswer{Error: "audio_language_invalid",
					Detail: "audio_language takes original, a language tag of at most 35 characters, or null"}
			}
			change.AudioLanguage = value
		case "subtitle_language":
			value, ok := languageChoice(body[name], subtitlesOff)
			if !ok {
				return store.SettingsChange{}, &codeAnswer{Error: "subtitle_language_invalid",
					Detail: "subtitle_language takes off, a language tag of at most 35 characters, or null"}
			}
			change.SubtitleLanguage = value
		case "auto_skip_intro":
			value, ok := choice[bool](body[name])
			if !ok {
				return store.SettingsChange{}, &codeAnswer{Error: "auto_skip_intro_invalid",
					Detail: "auto_skip_intro takes true, false or null"}
			}
			change.AutoSkipIntro = value
		case "auto_play_next":
			value, ok := choice[bool](body[name])
			if !ok {
				return store.SettingsChange{}, &codeAnswer{Error: "auto_play_next_invalid",
					Detail: "auto_play_next takes true, false or null"}
			}
			change.AutoPlayNext = value
		case "countdown_seconds":
			// An int takes a number without a fraction and an exponent: 3, not
			// 3.0. null leaves it not Valid, which clears the choice.
			value, ok := choice[int](body[name])
			if !ok || value.Valid && (value.V < minCountdown || value.V > maxCountdown) {
				return store.SettingsChange{}, &codeAnswer{Error: "countdown_seconds_invalid",
					Detail: "countdown_seconds takes a whole number from 1 to 15, or null"}
			}
			change.CountdownSeconds = value
		default:
			return store.SettingsChange{}, &codeAnswer{Error: "setting_unknown",
				Values: map[string]any{"name": name}, Detail: "the settings store keeps no such field"}
		}
	}
	return change, nil
}

// homeRowsChange is the change raw holds: an object of "add", the rows the
// device switched off, and "remove", the rows it switched on again, each a
// list of ids of store.HomeRows (either may be left out; an id twice in one
// list counts once). False for any other shape, a plain list and null among
// them, an id that is no row, and an id in both lists, which says two things
// of one row.
func homeRowsChange(raw json.RawMessage) (store.HomeRowsChange, bool) {
	var fields map[string]json.RawMessage
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) || json.Unmarshal(raw, &fields) != nil || fields == nil {
		return store.HomeRowsChange{}, false
	}
	var out store.HomeRowsChange
	for name, value := range fields {
		var ids []string
		if bytes.Equal(bytes.TrimSpace(value), []byte("null")) || json.Unmarshal(value, &ids) != nil {
			return store.HomeRowsChange{}, false
		}
		for _, id := range ids {
			if !slices.Contains(store.HomeRows, id) {
				return store.HomeRowsChange{}, false
			}
		}
		switch name {
		case "add":
			out.Add = ids
		case "remove":
			out.Remove = ids
		default:
			return store.HomeRowsChange{}, false
		}
	}
	for _, id := range out.Add {
		if slices.Contains(out.Remove, id) {
			return store.HomeRowsChange{}, false
		}
	}
	return out, true
}
