# chino-api

Backend BFF for the **chino** product of the zaentrum platform. A read-only
Go API that fronts the catalog and streaming services for the chino web, mobile,
and TV clients: browse, search, continue-watching, watchlists, playback
progress, telemetry, and a bug-report pipeline into OpenProject or a GitLab
project.

## Stack

- Go + chi router + `slog`
- OIDC JWT validation via `go-oidc`
- Postgres (pgx) for user-state (playback progress, watch history, watchlists)
- Prometheus metrics
- Distroless container image

chino-api is a pure read consumer: it talks to the catalog service for metadata
and `chino-stream` for playback bytes. Writes never originate here.

## Endpoints

The full surface is the embedded OpenAPI spec, served at `GET /api/openapi.yaml`
and rendered from `internal/http/openapi.yaml`. Highlights:

| Path | Auth | Notes |
|---|---|---|
| `GET /api/healthz` | none | liveness / readiness |
| `GET /api/openapi.yaml` | none | OpenAPI 3 spec |
| `GET /api/config` | none | client app config |
| `GET /api/v1/me` | bearer JWT | the person: their account's id and name, their rights and whether the account has a code ([below](#a-persons-rights)) |
| `DELETE /api/v1/me` | bearer JWT (in the header) | deletes the signed-in person's data and their account ([below](#deleting-an-account)) |
| `GET /api/v1/items` | bearer JWT | catalog browse; with `unwatched=true` (home's rows) it leaves out what the caller has finished and fills the page from the titles after it, four pages at most, so movies and shows, which ask without it, keep a watched title findable; `sort=watched_by_me`, `watched_here` ([below](#most-watched)) |
| `GET /api/v1/items/{id}` | bearer JWT | item detail, cast and crew by role, its trailers and extras, and the collections it is in |
| `PUT /api/v1/items/{id}/wrong` · `DELETE /api/v1/items/{id}/wrong` | bearer JWT of a person | the person says that a movie, a series or an episode is the wrong one, or takes it back ([below](#the-wrong-movie)) |
| `GET /api/v1/collections` · `GET /api/v1/collections/{id}` | bearer JWT | the catalog's collections by name, and one with its titles in order ([below](#collections)) |
| `GET /api/v1/collections/{id}/poster` · `/backdrop` | bearer JWT or stream token | a collection's pictures (`poster_url`, `backdrop_url`) |
| `GET /api/v1/search` | bearer JWT | one search: films, series and episodes ranked together, and people apart ([below](#search)) |
| `GET /api/v1/people` | bearer JWT | people search by name |
| `GET /api/v1/people/{id}` | bearer JWT | a person, their details and filmography |
| `GET /api/v1/people/{id}/profile` | bearer JWT or stream token | a person's portrait (`profile_url`) |
| `GET /api/v1/me/continue-watching` | bearer JWT | resume list |
| `GET /api/v1/me/items/{id}/viewings?tz=` | bearer JWT | how many times a title was watched, and on which days; a series' full run-throughs and its episodes' viewings; how often all accounts watched it ([below](#watch-counts)) |
| `GET /api/v1/me/viewings/most-watched?period=&kind=&tz=` | bearer JWT | the watch history's titles by how often the caller watched each ([below](#most-watched-history)) |
| `POST /api/v1/me/available` | bearer JWT | which of the titles a client keeps the viewer may watch now, in one request ([below](#downloads)) |
| `GET /api/v1/me/settings` · `PATCH /api/v1/me/settings` | bearer JWT | the settings the account keeps ([below](#the-accounts-settings)) |
| `PUT /api/v1/me/lock` · `POST /api/v1/me/lock/check` | bearer JWT | the code that guards the account on a device several accounts share: set, changed or removed, and checked ([below](#the-account-lock)) |
| `GET /api/v1/me/watchlists` | bearer JWT | named watchlists; with `include=counts` each list's titles by kind ([below](#lists-by-kind)) |
| `GET /api/v1/me/watchlists/{listId}` | bearer JWT | a list's titles; with `kind=movie` or `kind=series` those of that kind |
| `GET/POST /api/v1/items/{id}/progress` | bearer JWT | playback progress, a file's ([below](#one-file-several-episodes)); the resume point, none for a finished title ([below](#finished-titles)); a late position never over a newer one ([below](#downloads)) |
| `GET /api/v1/items/{id}/subtitles` | bearer JWT | an item's sidecar subtitles at their URLs, a VobSub one's pictures and a styled one's script beside it, and the fonts of its package ([below](#styled-subtitles)) |
| `GET /api/v1/play/subs/{id}.vtt` · `.ass` · `.sub` | bearer JWT or stream token | a subtitle's file; its styled original (ASS or SSA); a VobSub subtitle's pictures ([below](#vobsub-subtitles)) |
| `GET /api/v1/play/fonts/{id}.{ext}` | bearer JWT or stream token | a font of the package, for a player that draws styled subtitles |
| `GET /api/v1/subtitles/languages` | bearer JWT | the instance's subtitle languages, from katalog-manager, kept 5 minutes ([below](#subtitle-languages)) |
| `POST /api/v1/play/events` | bearer JWT or stream token | playback telemetry (the stream token for `sendBeacon`) |
| `POST /api/v1/me/items/{id}/cast-pass` | bearer JWT | a cast pass for one title, good once and for 60 seconds, which the phone hands the TV it casts to ([below](#casting-to-the-tv-app)) |
| `DELETE /api/v1/me/cast-sessions` | bearer JWT | the phone stops casting: every cast session of the person's ends, or with `?item={id}` those of one title ([below](#casting-to-the-tv-app)) |
| `POST /api/v1/cast/session` | a cast pass, in the body | the TV's session of the sender's for that title alone; the routes under `/api/v1/cast/` take it ([below](#casting-to-the-tv-app)) |
| `POST /api/v1/play/sessions` · `POST /api/v1/play/sessions/{sessionId}/beat` · `DELETE /api/v1/play/sessions/{sessionId}` | bearer JWT (in the header) | a play session: opened before a player asks for a stream, which answers its pass; its beat; its end ([below](#play-sessions)) |
| `POST /api/v1/play/sessions/{sessionId}/take` | bearer JWT (in the header) | a session takes over the stream another of the person's devices plays ([below](#moving-a-stream)) |
| `POST /api/v1/me/devices/connect` | bearer JWT (in the header) | the device is there while the request is open, and is told of the person's others (SSE, [below](#a-persons-own-devices)) |
| `POST /api/v1/me/devices/{ref}/ask` · `POST /api/v1/me/devices/asks/{askId}` | bearer JWT (in the header) | what one of the person's devices asks of another, and the other's answer ([below](#a-persons-own-devices)) |
| `GET /api/v1/events` | bearer JWT or stream token | live catalog notifications (SSE) |
| `GET /api/v1/notices` | bearer JWT | what addons told the signed-in person, from portal-api — best effort ([below](#notices)) |
| `POST /api/v1/notices/{noticeId}/read` · `POST /api/v1/notices/read-all` · `DELETE /api/v1/notices/{noticeId}` | bearer JWT | one notice read, all read, one deleted — forwarded to portal-api |
| `POST /api/v1/feedback` | bearer JWT | bug report → an OpenProject work package or a GitLab issue (503 when unconfigured) |
| `POST /api/v1/admin/items/{id}/package` | bearer JWT with the admin role | an item's packaging, forwarded to katalog-manager with the bearer |
| `GET /api/v1/admin/items/{id}/package` | bearer JWT with the admin role | the item's processing steps, from katalog-manager |
| `GET /api/v1/admin/play/sessions` · `DELETE /api/v1/admin/play/sessions/{sessionId}` | bearer JWT with the admin role (in the header) | the streams playing now, and stopping one ([below](#the-streams-playing-now)) |
| `GET /api/v1/admin/accounts/gone` | bearer JWT with the admin role (in the header) | the accounts chino keeps data of that are gone, counted and listed; nothing is changed ([below](#deleting-an-account)) |
| `DELETE /api/v1/admin/accounts/{sub}/gone` | bearer JWT with the admin role (in the header) | deletes the data of one account that is gone, asked for again right before ([below](#deleting-an-account)) |
| `GET /.well-known/zaentrum-capability-v2.json` | none | the commands chino-api declares to `zae` ([below](#deleting-an-account)) |
| `DELETE /api/v1/admin/accounts/{sub}/data` | bearer JWT with the admin role and the account deletion token | what chino keeps of an account an admin deletes on the portal's People page, for portal-api |
| `DELETE /api/v1/admin/accounts/{sub}/deleted?deletion=…` | bearer JWT with the admin role and the account deletion token | that deletion, forgotten, where portal-api then cannot delete the account: the person writes again at once ([below](#deleting-an-account)) |
| `GET /api/v1/admin/accounts/{sub}/lock` · `DELETE /api/v1/admin/accounts/{sub}/lock` | bearer JWT with the admin role | whether an account has a code and since when, never the code; the code cleared ([below](#the-account-lock)) |
| `GET /api/v1/items/{id}/play/info` | bearer JWT or stream token | how the item plays for the client's `caps`; a packaged title's `qualities` |
| `GET /api/v1/items/{id}/play/master.m3u8` | bearer JWT or stream token | the HLS master for the client's `caps` and `q` |
| `POST /api/v1/items/{id}/play/prewarm` | bearer JWT or stream token | warm the variant the client starts on |
| `GET /api/v1/items/{id}/play/{vN\|aN\|sN}/playlist.m3u8` | bearer JWT or stream token | packaged video / audio / WebVTT rendition, its segments next to it |
| `GET /api/v1/items/{id}/extras/{extraId}/play/master.m3u8` | bearer JWT or stream token | an extra's HLS master, its `play_path` ([below](#extras)) |
| `GET /api/v1/items/{id}/extras/{extraId}/play/info` | bearer JWT or stream token | how an extra plays for the client's `caps`, as a title's `/play/info` |
| `GET /api/v1/items/{id}/extras/{extraId}/play/{vN\|aN\|sN}/playlist.m3u8` | bearer JWT or stream token | an extra's renditions, as a packaged title's |

### Search

`GET /api/v1/search?q=` is katalog-api's search for the viewer: the titles
(films, series and episodes) ranked together by how they match the query,
best first, and the people whose names match it, ranked apart, in one
response: `{"items": [...], "people": [...]}`. `types=` names the types of
title (`movie,series,episode` by default; a client that shows no episode
results asks for `movie,series`), `limit=` how many titles (30, at most 100),
`people=` how many people (12, at most 50; 0 none). Each title comes as the
lists send it, poster URLs and `watched_at` included, with `match`: how it
matched (`exact`, `prefix`, `words`, `alternative`, `similar`, `plot`; the
plot only when no title matched). An episode names its `series` (`id`,
`title`, `poster_url`, and `matched`: the series matched by its own title
too), so that a client can show the two as one card. A person comes as
`/api/v1/people` sends them, with `match`. Against a katalog-api without the
search, the types' lists of the query come one after the other, each of up
to `limit` titles, and the people as `/api/v1/people` finds them.

### Collections

A collection is a set of titles everyone shares, in an order: the films of a
series of films, or a theme an admin put together. The catalog keeps them;
they are not a person's lists. chino-api answers what katalog-api gives the
viewer, from their bearer, their rating cap and their libraries, as for every
list: a viewer is given a collection only when they may see two or more of its
titles, and its count, the total and a title's place in it are of those.

- `GET /api/v1/collections?limit=&offset=`: `{"collections": [...], "total",
  "limit", "offset"}`, by name, 50 at a time and 200 at most. Each has `id`,
  `name`, `count`, `has_poster`, `has_backdrop`, and `poster_url` and
  `backdrop_url` where it has the picture.
- `GET /api/v1/collections/{id}`: the same fields, the `description` where it
  has one, and `items`, its titles in order, each as a list answers one, with
  `poster_url` and `watched_at`. A collection the viewer is not given is `404`,
  as one there is not.
- `GET /api/v1/items/{id}` has `collections`: for each `id`, `name`, `count`
  and the title's `position`; omitted when the title is in none.
- `GET /api/v1/collections/{id}/poster` and `/backdrop`: the picture, from
  katalog-manager, which is asked with the request's own bearer or stream pass
  and gives it to whom it gives the collection, and to an admin with no cap and
  no library limit whatever the collection holds. It is taken as a title's
  poster is: `?stream=`, a play session's pass, and a download's, which opens
  pictures of every title. It is for the caller alone, never for a cache
  several people share. A cast session opens no collection.

A katalog-api from before the collections has none: the list is empty, one
collection is `404` and a title is in none. One that fails or does not answer
is `502` `catalog unavailable`, the list's as its code, as for the other lists.

### Most watched

`GET /api/v1/items?type=movie|series&sort=watched_by_me` orders movies or
shows by how often the caller watched them, `sort=watched_here` by how often
all accounts did. Every item then carries `times_watched`, the number it is
ranked by, `0` included:

| `type` | `times_watched` |
|---|---|
| `movie` | its viewings: `0`, `1`, `3` |
| `series` | its episodes' viewings divided by its number of episodes, to one decimal: `0`, `0.7`, `1.5`; specials (season 0) left out of both, as is every episode the caller may not see |

- The most comes first, titles never watched follow at the end, ties go by
  title. Series that show the same number are tied; a show watched so little
  that its number is `0` still comes before those never watched.
- `genre`, `title_contains`, `year_min`, `year_max`, `rating_min`, `q`,
  `limit`, `offset` and `total` are as for any sort.
- With `unwatched=true`, the titles the caller marked watched are left out of
  the ranked list; `offset` counts in what is left, and there is no `total`.
- A number is all that is said of other accounts: no name, no date.
- `type=episode` and `album` have no such order: title order, no number.
- `GET /api/config` says `features.most_watched` where the server keeps
  viewings (a database, sign-in on) and its `katalog-api` ranks by them; an app
  offers the two sorts only then. Behind an older `katalog-api` the list is in
  title order and no item has `times_watched`.

The viewings are chino-api's and the catalog is `katalog-api`'s, so chino-api
counts the viewings of each title and sends the counts, ids and numbers alone,
with a `POST` of the list; `katalog-api` filters, ranks and pages. Every such
request counts anew, so a page is never stale, and a viewing made between two
pages can move a title from one to the other. It reads all viewings of the
account, or of all accounts for `watched_here`, for each page.

### Most watched history

`GET /api/v1/me/viewings/most-watched?period=&kind=&tz=&limit=&offset=`
(16.C32) lists each title the caller watched in a period once, by its number
of viewings, the most first, ties by title.

- `period`: `this_year`, `last_year` or `all_time` (the default). `tz`, the
  viewer's IANA time zone, is required: years and days are its.
- `kind`: `all` (the default), `movies` or `shows`.
- `limit` (60, at most 200) and `offset` page the list.
- The answer is `{"count": n, "items": [...]}`: `count` is the number of titles
  across all pages. Each item is a title as the lists give it, with
  `times_watched` and `last_watched_at`, its last viewing in the period.
- A show is one entry, its `times_watched` that of `sort=watched_by_me` for the
  period ([above](#most-watched)). Specials count neither for the number nor
  for `last_watched_at`; a show of which only specials were watched is not
  listed, and one whose number rounds to `0` is.
- Titles the caller may not see are neither listed nor counted.
- `GET /api/config` says `features.history_most_watched` where
  `features.most_watched` is true. An older server has no such field (and
  answers the route `405`): an app then offers the watch history by date alone.
  Behind an older `katalog-api` the route answers `501`; where `katalog-api`
  fails, `502`.

Every request ranks anew: it reads the period's viewings, asks `katalog-api`
for its ranking and, where a viewing is no movie's, the episode lists of the
shows, which are kept for a minute for viewers of the same limits.

### Parental controls

A viewer whose access token carries `max_rating`, a whole number of years, is
capped at that age (a kid's account); a token without the claim is not, and a
claim that is no whole number of years holds its viewer to the strictest cap,
0 (chino-api says so once in its log). chino-api passes the cap to katalog-api
as `max_rating` on every catalog request, so the lists, search, people,
continue watching and history are served what the cap allows. A stream token
minted for a capped viewer carries the cap in its user part
(`<subject>;max_rating=<age>`, signed with the rest; chino-stream and
katalog-manager verify it as before), so the media routes hold the viewer to
it too.

Every route of one title (detail, segments, more like this, subtitles, a
series' episodes and next episode, artwork, playback, trickplay, a sidecar
subtitle, its styled original and a package's font by the title they belong
to, and the viewer's own progress, watched,
watchlist and like of the title) answers a capped viewer 404 "not found" for a
title its cap does not allow, and for an id that names none, before anything
goes upstream: it asks katalog-api's `GET /api/v1/visible`, kept for 30
seconds. The lists chino-api keeps (watchlists and their counts, likes,
memberships) and chino-stream's Zap feed and packaged ids leave such titles
out. Continue Watching, `GET /api/v1/me/watched` and the likes fill a page with
titles the cap allows, however many others were watched or liked since, and
`offset` counts these alone: chino-api reads on in steps of 200 rows, asking
once for each. When katalog-api cannot say what a cap allows, a capped viewer is served
nothing (502). A viewer without a cap is served as before. Items carry
`min_age`, `certification` and `certification_country` as katalog-api sends
them, for a badge.

chino-stream's packaged ids name every packaged title, so what katalog-api says
of that list is kept apart from the answers of single titles, as one set for
the person's cap and libraries, for 30 seconds from when it was asked: a call
within them asks only about ids the set does not hold, and the long list pushes
out nobody else's answers. A title rated anew or moved to another library shows
in it within those 30 seconds, a change of the person's own rights at once. The
sets hold at most 200,000 ids between them.

chino-stream keeps one pool of 8 Zap cards for everyone, of which a limited
person is left their own, often none. Their feed is filled up, after those,
with titles picked at random from the packaged ids they may see, until it holds
as many cards as `limit` asked for or there are none left. A title the person
has marked watched is not added; one that plays another's file, or lasts 150
seconds or less, is looked at and left out. At most 32 titles are looked at,
and while the feed has no card at all up to 200, as for a library of mostly
short clips. An added card has the title's poster and backdrop and no second to
start at. A request with a stream pass and no bearer gets what of the pool is
the person's, as the catalog gives a title to a bearer alone. Where the feed
cannot be filled and has no card, it is 502. A person without a limit gets
chino-stream's answer as it is.

### A person's libraries

A viewer whose access token carries `libraries`, a list of library ids, sees
the titles of those libraries alone; a token without the claim sees every
library, and an empty list, or a claim that is no list of library ids, sees
none. Where this document says that a capped viewer is held to its cap, a
viewer limited to some libraries is held to them in the same place, and one
with both to both: every route of one title answers a title of another
library as one there is not, byte for byte, the lists and their counts and
totals leave it out, and a genre or a person of such titles alone is not
named. chino-api passes the ids to katalog-api as `libraries`, joined by
commas, on every catalog request and on `GET /api/v1/visible`; which titles
they hold is katalog-api's to say. A `libraries` parameter of the client's
own is never passed on. A title moved to another library follows at once in
the catalog's lists, and within 30 seconds on the routes of one title.

A katalog-api from before the libraries would take no notice of the parameter
and answer with every title. One that holds an answer to the libraries of its
request says so in the header `X-Katalog-Held-To: libraries`, and chino-api
takes an answer to a request that names libraries only with it: in front of an
older katalog-api a limited viewer is served nothing (502), and everyone else
is served as before. So the order of an update is katalog-api first, for the
sake of the limited viewers alone.

`GET /api/v1/events` sends a viewer with an age cap, or limited to some
libraries, the notes of the titles those allow alone; a note of a title removed
comes without its id, type and phase, as the catalog no longer says whose it
was. That a title is not theirs, kept from before a note of it, does not decide
that note: the catalog is asked again, once for all who see the same, so that a
title that becomes theirs while its package gets ready is announced. The stream
is held to the rights of the credential it was opened with, and ends when that
runs out, for everyone, with or without a limit: an app connects again with a
renewed one, so that a change of the person's rights reaches the stream as soon
as their access token is renewed, 5 minutes at most with the bundled identity
provider. One opened with a stream pass ends with the pass, 6 hours at most. A
person's portrait is served to everyone, as under a cap. What the media routes pass on
of a title (a picture, a segment) is `Cache-Control: private` with `Vary:
Authorization`, so that no shared cache hands one viewer's to another.
`libraryRoutes` in `internal/http/libraries_test.go` names every route with how
it is held to the libraries or why it is not; a route without a line fails the
tests.

### A person's rights

An access token says what its person may do in five claims
([what a person may do](https://github.com/zaentrum/zaentrum/blob/main/spec/portal/people.md#rights)):
`libraries`, a list of library ids; `max_rating`, the cap above; `downloads`,
`false` to switch them off; `max_height`, 480, 720, 1080 or 2160; and
`max_streams`, a whole number from 1 up. chino-api reads all five from every
bearer and answers them in `GET /api/v1/me`, as `rights`, beside `sub`, the
token's `name` and `lock.set`, whether the account has a code (false without
a database). A claim the token does not carry limits nothing and is `null`
there (`downloads` is `true`); one gone wrong counts as the strictest value
(no library, 0, no downloads, 480, 1 stream) and is said once in the log. A
number is read from its text, exactly: one with a fraction, however far down
(`1080.0000000000001`, `12.0000000000000001`), is no whole number and has gone
wrong; `12.0` and `1.2e1` are 12. Of
the five, the cap and the libraries hold a person to what they see,
`downloads` refuses a [play session](#play-sessions) of kind `download`,
`max_streams` one too many, and `max_height` goes with every play request to
chino-stream.

chino-api puts `max_height=<height>` on every request it proxies to
chino-stream for a person with the right, as their bearer or their stream pass
says it (a cast session: its sender's), and takes out a `max_height` a client
sent, with the right or without. chino-stream serves no rendition that is
taller. It reads the claim of a bearer and the mark of a pass itself as well,
so an address used at chino-stream directly is held too. A chino-stream that
does not know the parameter ignores it and limits nothing: update chino-stream
first.

The stream token
carries three of them: its user part is the subject and a mark for each the
person has, in this order: `;libraries=` and the ids joined by commas,
`;max_height=` and the height, then `;max_rating=` and the age, the cap's
last, as chino-stream and katalog-manager read it, each library once and at
most 64 of them ([stream tokens](#stream-tokens)). None is minted for a
subject that holds a `;`, which would read back as a shorter subject with
marks of its own, or a `|`, which ends the user part, or that is longer than
255 bytes: `POST /api/v1/me/stream-token` answers `403` then, as plain text
(an identity provider's subjects are UUIDs). A request made with a stream token has no
downloads or streams of the person's: chino-api holds it to the strictest of
both, downloads off and one stream.

The tests of chino-api's own lists need a PostgreSQL in which they may create
and drop schemas, named by `CHINO_API_TEST_DATABASE_URL`, and are skipped
without it; where `CI` is set, as in the workflow, they fail without it
instead.

### Deleting an account

A person deletes their own account from the app — the app stores ask every
app that makes accounts to offer it — with `DELETE /api/v1/me` and their
bearer, in the `Authorization` header (a `?token=` bearer is refused: a link
someone could be sent). chino-api deletes what it keeps of them — playback
progress, watch history, named watchlists and their items, likes, the legacy
watchlist rows, the settings their account keeps, their account's code and the
counts of its wrong tries, their play sessions and devices, and which titles
they say are the wrong ones — once portal-api, asked with the person's bearer and the
account deletion token (`ACCOUNT_DELETION_TOKEN`, sent as
`X-Account-Deletion-Token`), has deleted their account in the platform's realm
(`DELETE /api/portal/me`), or found it gone already. Until then nothing of
theirs is touched and no transaction is open: what a device sends meanwhile is
written, and goes with the rest or stays with the account. Once
portal-api has been asked, the deletion goes to its end even where the app
goes before its answer. Where portal-api gives no answer within 20 seconds,
or a 5xx, it is asked once more, and an account it deleted then is answered
gone; a 4xx is not asked again. The two asks and the rows' deletion
after them take at most 55 seconds:

| Answer | When | Deleted |
|---|---|---|
| `200 {"account":"deleted","deleted":{…}}` | portal-api deleted the account | the data and the account; `deleted` counts the rows |
| `200 {"account":"gone",…}` | the account was gone already | the data |
| `200 {"account":"deleted","data":"pending",…}` | the account is deleted, or `gone`, and the database failed after it | the account; the data follows by itself |
| `409 {"error":"account_last_admin","detail":…}` | portal-api refuses and names the case `last_admin` | nothing |
| `409 {"error":"account_identity_admin","detail":…}` | portal-api refuses and names the case `identity_admin`: an administrator of Keycloak itself | nothing |
| `409 {"error":"refused","message":…}` | portal-api refuses and names no case chino-api knows | nothing; `message` says why, for the person |
| `502 {"error":"account_not_deleted",…}` | portal-api did not answer, or refused the token | nothing of the data: asking again starts over |
| `500 {"error":"data_not_deleted",…}` | the database failed before portal-api was asked | nothing |
| `501 {"error":"account_deletion_unavailable",…}` | no token: accounts here live in an identity provider the platform does not manage | nothing |

**A deletion that did not come to its end.** Before portal-api is asked,
chino-api keeps that the person asked, by the account's id alone (migration
018, `own_deletions`), and takes it out in the transaction that deletes the
rows, or when portal-api refuses. So one stays where the rows' deletion failed
after the account was gone, where chino-api stopped in between, where
portal-api's answer never came, and where a restored backup of the database
brings it back. The person cannot sign in any more, and no sign-in is kept:
chino-api asks portal-api `GET /api/portal/accounts/{sub}` with the account
deletion token whether the account is gone, at its start and every minute, each
account again after as long as it has waited, between a minute and an hour.

| portal-api answers | What follows |
|---|---|
| `200 {"account":"<that id>","state":"gone"}` | the rows are deleted, as they would have been |
| `200 {"account":"<that id>","state":"there"}` | from 10 minutes after the person asked, the deletion is forgotten; the account and its rows stay |
| anything else, or nothing | nothing is deleted; asked again later |

One account portal-api cannot tell about holds up no other, and of several
replicas one asks about an account at a time. A portal-api from before that
route answers `404`: the deletion then stays open, with a line in the log each
time, until portal-api is newer. Of the answers to `DELETE /api/portal/me` only
`204` says that the account is deleted, and only a `404` with the body
`{"account":"gone"}` that it was gone. A chino-api that has lost the token or
portal-api's address ends none, and says at its start how many are kept.

**After a restore of the database.** A backup from before a person asked for
their deletion brings their data back without the deletion: their account is
gone, their rows are here again, and nothing tells chino-api so: they stay.
The same holds for a person an admin deleted. A deletion that was begun and not
ended when the backup was made comes back with it, and is ended as above.

An admin finds the others with `GET /api/v1/admin/accounts/gone`, their bearer
in the header. It counts the accounts chino-api keeps a row of, and lists those
that are gone and those it could not be told of, each with its id, its last
activity and the number of its rows, no name and no title. It changes nothing,
and it runs only when asked, not at a start and not on a timer.

```json
{"complete": true, "accounts": 12, "there": 10, "gone": 1, "unknown": 1, "notAsked": 0,
 "goneAccounts": [{"sub": "…", "lastActivity": "2026-10-04T19:12:00Z", "rows": 214}],
 "unknownAccounts": [{"sub": "…", "lastActivity": "2026-09-30T07:45:00Z", "rows": 9}]}
```

Each account is asked for by its own id, `GET /api/portal/accounts/{sub}` with
the account deletion token: no list of accounts is compared. Only a `200` that
names the account and says `gone` counts as gone. A `200` that does not say it,
a `500` or a `502` is one account's failure: it is `unknown`, and the count
goes on. After any other answer, or none, the next account would get the same:
the count stops, `complete` is `false`, `notAsked` says how many were left, and
`stopped` says why, `portal_cannot_tell` with portal-api's `status` (`503`:
portal-api can't reach or manage the identity provider) or `time_up`. It asks
for 8 accounts at a time, those longest without activity first, so that a count
that ends early has asked for the likeliest ones; it ends with the request and
after 100 seconds. Each list names 500 accounts at most, those longest without
activity, and leaves out the latest; the numbers count all. One count runs at a
time, of all replicas: a second is `409` `count_running`. Without the token or
portal-api it is `501` `account_deletion_unavailable`: with an outside identity
provider chino-api is given no token, and there is no count. Without a database
it is `503`. A thousand accounts that are each answered in 50 ms take under 7
seconds.

**Before deleting.** Gone is what the identity provider in use says. Where no
account, or only few, are there, delete nothing: the provider may have been set
up anew or filled with new ids, also after a change of provider. Where the
identity provider was restored too, from a backup older than chino-api's, the
accounts made since are gone there and their people are not. A gone account
with activity after the provider's backup is the sign: delete none then. A
`lastActivity` is the latest time a row of the account carries, and a watched
mark carries the day it was set for, not the day it was made: an old date
proves nothing.

**Deleting.** A second step, for one account a request; nothing is deleted in
bulk. An admin, their bearer in the header, sends `DELETE
/api/v1/admin/accounts/{sub}/gone` with the `sub` the count lists. chino-api
asks portal-api for that account again, whatever the count said, and then
deletes every row it keeps of it, its code among them, in one transaction:

| Answer | When | Deleted |
|---|---|---|
| `200 {"account":"gone","rows":214,"deleted":{…}}` | the account is gone | its data; `rows` counts every row, as the count does |
| `409 {"error":"account_there",…}` | the account is there, also where it was gone at the count | nothing |
| `502 {"error":"portal_cannot_tell",…}` | portal-api gave no answer, or one that does not name the account and say `gone` or `there`; `values.status` is its status | nothing |
| `500` | the database failed | not known: the deletion may have been kept and its answer lost. Ask again, which is harmless: `rows` is 0 where it was |
| `501 {"error":"account_deletion_unavailable",…}` | no token or no portal-api, as with an outside identity provider | nothing |

The `409`, the `502` and the `501` have a `message` too, a sentence for the
admin, which `zae` prints; so has the count's `501`.

So after a restore of chino-api's database alone:

1. count, and read the numbers as above;
2. delete the data of each account that is to go;
3. count again: `gone` is what is left, `unknown` what portal-api couldn't
   tell of, whose data stays.

A restore of the whole platform brings accounts and data back from one backup,
and needs none of this.

chino-api declares both steps to the `zae` command line, as the service
`chino`, in its capability descriptor (`internal/http/capability.json`):
`zae chino accounts gone` counts, and `zae chino accounts gone delete <account>`
deletes the data of one account, once its id is typed again. Both say that
after a restore of the identity provider from an older backup the newer
accounts read as gone. `zae` offers them
where the platform's portal-api reads chino-api's descriptor; no portal-api
does yet, and until one does the two requests are sent by hand.

The other direction: an admin deleting someone on the portal's People page has
portal-api ask for that person's data first, with the admin's bearer and the
same token: `DELETE /api/v1/admin/accounts/{sub}/data`. On it, as on
`…/deleted` below and the lock's two routes, the account is named by its
subject as it is, also where the caller escaped an `@`, a colon, `=` or `+`
of it in the path, and the bearer comes in the `Authorization` header alone: a
`?token=` bearer is `401`. Bug reports already
sent to the tracker are not deleted with an account, and the request log keeps
no bearer (it shows `REDACTED`).

Once the deletion of an account's rows has begun, by either route, nothing more is kept
for it. That holds for every write of the person's: one that adds a watch
position, a watched mark, a like, a title to a list or a list; one that
removes any of them or renames a list; a change of the settings, one that
changes nothing too; a play session's opening, beat and end; and a read of
the lists, which makes the default one. It
holds for a bug report and a new stream token as well. One sent while the
deletion is open waits for its end, up to 3 seconds; past them it answers
`503` `account busy`, with `Retry-After: 5`, so that the requests waiting on
one account do not hold the database's connections from every other. A
deletion can stay open for 15 seconds where the database is slow, so a request sent again can be
busy again. A statement timeout of the database below these 3 seconds would
turn such a wait into a failure, `500`, instead of `503`; the platform's
charts set none. Once
the deletion is committed, that one and any after it with a bearer that is
still valid add nothing and answer `401`
`{"error": "account_deleted", "detail": "…"}`, a code without values. Reads
answer as before. A stream token minted before the deletion runs out by
itself, in 6 hours, and a play session's pass plays nothing from the deletion
on; a stream token reaches the media, the catalog's events and the
players' telemetry alone, and writes nothing. Until it runs out, the
telemetry sent with it is taken as any other: counted, and logged with the
account's id. Where the database does not answer the check, a stream token
is minted and a bug report taken all the same. To refuse them chino-api keeps
the account's id for an hour, longer than a sign-in's token lives (migration
007, `deleted_accounts`), and nothing else of the account; after the hour a
sign-in of the same id is a new account. A deletion that is rolled back keeps
no id, and the waiting write is written.

An admin's deletion is committed before portal-api deletes the account
itself. Its answer names it, `{"deleted": {…}, "deletion": "…"}`: the
deletion's own value, random and new for each deletion. Where the account's
deletion then fails, the person still has their account, and portal-api is
to ask for that deletion to be forgotten, with the same bearer and token and
the value as a query parameter: `DELETE
/api/v1/admin/accounts/{sub}/deleted?deletion=…` answers `204`, and the
person writes again at once; their data stays deleted, and the account's
code, which an admin's deletion keeps, is still the account's, also where
this is asked too late or not at all
([the account lock](#the-account-lock)). Only that deletion is
forgotten: where the id kept is another deletion's (the person's own, made
since), is past its hour, or none is kept, it answers `409`
`{"error": "deletion_not_kept", "detail": "…"}` and the id stays. Without
`deletion`, or with it twice, it is `400`; behind an open deletion of the same
account it waits as a write does, and past 3 seconds answers `503` `account
busy`. Until portal-api asks for it, a failed admin deletion keeps the
person, who still has their account, from writing for up to the hour.

A client offers it as **Delete Account**, asks first and says what goes
(their history, lists and progress, and their account), sends the request with
its bearer, and signs out on `200`; on `409` it says why, by the code, and
`message` where the answer has one; on `501` that accounts are deleted by
whoever runs the server. A client that is still
signed in to a deleted account elsewhere signs it out on `401`
`account_deleted`.

### The account's settings

`GET /api/v1/me/settings` answers the settings the account keeps, the same on
every device it signs in on: `{"language": null, "watchlist_by_kind": false, "home_rows_hidden": [],
"audio_language": null, "subtitle_language": null, "auto_skip_intro": null, "auto_play_next": null,
"countdown_seconds": null}`:
the language chosen for the apps (change 16.C24), `null` while nothing is
chosen; whether every list shows its movies and its shows apart, `false` while nothing
is set, and the rows of home the person switched off (change 16.C28), by id:
`continue-watching`, `next-up`, `recently-added-movies`, `recently-added-shows`,
`top-rated`; empty, which it is while nothing is set, shows every row. The last
five are the playback settings (change 16.C33), each `null` while nothing is
chosen, so that a choice is told from an app's first value:

| Field | Values |
|---|---|
| `audio_language` | `original`, or a language tag |
| `subtitle_language` | `off`, or a language tag |
| `auto_skip_intro` | `true`, `false` |
| `auto_play_next` | `true`, `false` |
| `countdown_seconds` | a whole number from 1 to 15, without a fraction or an exponent (`3`, not `3.0`) |

A `PATCH` sets the fields its body names and no others, and `null` clears one.
A language tag is kept as sent, at most 35 characters; `orig` is refused in
both languages, `off` as an audio language and `original` as a subtitle
language, in any capitals, and the words themselves are written as above.
`PATCH /api/v1/me/settings` with `{"language": "de-CH"}` keeps any BCP 47 tag of
at most 35 characters, also one no app has yet, and `null` clears it. With
`{"watchlist_by_kind": true}` it sets that and
answers the settings as kept; `null` puts it back to `false`. `{"home_rows_hidden":
{"add": ["next-up"], "remove": ["top-rated"]}}` sends the rows a device changed
and no others: the server applies them to the list it holds, so a change made on
another device from an older copy is kept; the list stays each row once, in the
order of home. Either key may be left out, a row already off stays off on `add`
and a row already on stays on on `remove`, and one id in both lists is refused.
They are kept by
the account's subject (migrations 006 and 020, `account_settings`) and deleted with
its data. A request that is refused changes nothing, the fields beside the
refused one neither, and answers `400` with a code, the values it needs, and a
line for the log; a code that needs no values sends no `values`:

| Answer | When |
|---|---|
| `{"error": "setting_unknown", "values": {"name": "…"}, "detail": "…"}` | a field the store does not keep (the first such, by name) |
| `{"error": "language_invalid", "detail": "…"}` | a value of `language` that is neither `null` nor a language tag of at most 35 characters |
| `{"error": "watchlist_by_kind_invalid", "detail": "…"}` | a value of `watchlist_by_kind` that is neither `true`, `false` nor `null` |
| `{"error": "home_rows_hidden_invalid", "detail": "…"}` | a value of `home_rows_hidden` that is not an object of `add` and `remove`, each a list of the ids above (a plain list and `null` are not), or an id in both |
| `{"error": "audio_language_invalid", "detail": "…"}`, and the same of `subtitle_language` | a value the language field does not take |
| `{"error": "auto_skip_intro_invalid", "detail": "…"}`, and the same of `auto_play_next` | a value that is neither `true`, `false` nor `null` |
| `{"error": "countdown_seconds_invalid", "detail": "…"}` | a value that is neither `null` nor a whole number from 1 to 15; nothing is clamped |
| `bad json`, as plain text | a body that is no JSON object: one that names a field twice, has more than white space after the object, or is longer than 4096 bytes, too |

Without a database nothing is kept: the settings answer their first values, a
`PATCH` the store takes answers `404` `list not found`, as creating, renaming
or deleting a list answers without one, and `GET /api/config` says
`features.watchlist_kinds`, `features.home_rows`, `features.language` and
`features.playback_settings` as `false`, so the apps leave the settings out or keep them on the device. With
sign-in off (`OIDC_ENABLED=false`) a request has no account: the routes
answer `401`, and those four features are `false`
as well. The apps offer the home group of settings where `features.home_rows` is true.

### The account lock

A person may guard their account with a code of 4 to 8 digits. Where several
accounts are signed in on one device, an app asks for the code of the account
being chosen and has chino-api check it, with that account's bearer; it opens
the account only after `204`. The code is the account's: one code, on every
device. chino-api keeps it as a salted hash (bcrypt, cost 10) by the account's
subject, with when it was set (migration 009, `account_locks`), deletes it
with the account, and never answers it, or the hash: the code comes in
a request's body alone, and no answer, error or log line carries it. The
person's own deletion takes it with their data. An admin's deletion keeps it:
portal-api deletes the data first and the account after, and where that fails
the person still has their account, its code with it, whether the deletion is
forgotten (below) in time, late or not at all. chino-api can't tell that an
account is gone: the code is cleared by
`DELETE /api/v1/admin/accounts/{sub}/lock`, with an admin's bearer, once the
account is gone, and until then the salted hash stays. For the hour the
deletion's id is kept, a check or a change of the code is refused as every
write of the account is (`401` `account_deleted`), and an admin's clearing
clears it; after the hour the code is checked and changed as before.

| Route | For | What it does |
|---|---|---|
| `PUT /api/v1/me/lock` | the person, with their own bearer | sets, changes or removes the code: `{"code": "482913", "current": "1234", "device": "…"}`; `code` null removes it. `204` |
| `POST /api/v1/me/lock/check` | an app, with the bearer of the account being chosen | checks `{"code": "1234", "device": "…"}`: `204` when it is right, `409` `no_code` when the account has none |
| `GET /api/v1/admin/accounts/{sub}/lock` | an admin | `{"set": true, "setAt": "2026-11-03T18:42:00Z"}`, or `{"set": false}` |
| `DELETE /api/v1/admin/accounts/{sub}/lock` | an admin | clears the code: `204`, also when there was none |

`device` is the app's installation id, 16 random bytes in hex. The refusals
are a code, the values it needs and a line for the log, as the settings'
are:

| Answer | When |
|---|---|
| `400 {"error": "code_form", "detail": "…"}` | `code` or `current` is not a string of 4 to 8 digits, or a change does not name `code`; this is no try |
| `403 {"error": "wrong_code", "values": {"triesLeft": 3}, "detail": "…"}` | a wrong `code` to the check, or a wrong `current`: the tries left before none is taken, 4 down to 1 |
| `429 {"error": "locked", "values": {"retryAfterSeconds": 900}, "detail": "…"}`, with `Retry-After` | the fifth wrong code of a device, or the tenth of all the account's devices, and every try for 15 minutes after it: no try is taken |
| `409 {"error": "no_code", "detail": "…"}` | the check, for an account without a code: it is chosen without one |
| `403 {"error": "current_needed", "detail": "…"}` | a change while a code is set, with neither `current` nor a fresh sign-in; this is no try |
| `bad json`, or a line about `device`, as plain text, `400` | a body that is no JSON object, names a field twice or is longer than 1024 bytes; a `device` that is not 32 hex digits |
| a line of plain text, `401` | no bearer, or one in the URL: these four routes take the bearer in the `Authorization` header alone and refuse the deprecated `?token=`, also where a header came with it |
| `account lock busy`, as plain text, `503` with `Retry-After: 1` | every slot for a hash was taken for 2 seconds: no try was taken and nothing changed |

- **Wrong tries** are counted by account and device (migration 009,
  `account_lock_tries`). The first four answer `403` with the tries left; the
  fifth answers `429` itself, and from then every check from that device, and
  every change with a `current`, answers `429` for 15 minutes on the
  database's clock, whatever is sent: a right code is not compared either.
- **By account as well.** The wrong tries of all an account's devices are
  added up: the tenth answers `429`, and no try is taken from any device of
  the account for 15 minutes. So a caller that makes up a device for every
  try has ten tries, not five for each; an account leaves at most ten rows
  and has at most ten wrong codes compared before it waits.
  `retryAfterSeconds` is the time to the later end where both a device and
  the account wait, and `triesLeft` the fewer of the device's and the
  account's.
- **A count ends** with a right code from its device; with every count of the
  account when the code is set, changed or removed, or an admin clears it;
  and by itself, 15 minutes after its last wrong try, when the next try of
  any account deletes its row. So a count left from before never leaves a
  new code with fewer than its five tries.
- **Tries at once.** A try is counted before the code is compared, in a
  transaction that holds the account's row: tries sent at the same moment,
  from one device or many, are the counts' next ones, none is compared past
  the last, and a caller who goes before the answer has used the try.
- **A change** needs `current` while a code is set, unless the bearer's
  sign-in is fresh: its `auth_time` claim is at most 5 minutes before the
  server's clock; one up to a minute after it, an issuer's clock that runs
  ahead, counts as now, and one further ahead is not fresh. That is the
  sign-in's time, not the token's: a token an app renewed is no fresher than
  the sign-in it goes back to, and one without the claim is of no fresh
  sign-in. A fresh sign-in takes no try, so it passes while none is taken:
  someone who forgot the code signs in again and chooses a new one. A
  `current` that is sent is checked with a fresh sign-in too. An account
  without a code takes a first one as it comes.
- **An admin** sees whether a code is set, never the code, and clears it,
  which ends every count of the account. The account is named by its
  subject as it is, also where the caller escaped an `@`, a colon, `=` or
  `+` of it in the path.
- **Hashes at once.** A hash at cost 10 keeps a processor busy for some tens
  of milliseconds, and the same process proxies the streams. So the hashes
  made and compared take a slot each, as many as the process has processors
  (`GOMAXPROCS`), in the whole process. A request waits for one for 2
  seconds, and no longer than its caller does; then it answers `503`
  `account lock busy` with `Retry-After: 1`, before any try is taken. A
  change for an account whose deletion has begun is refused before it
  hashes anything.
- **Once the account's deletion has begun** the lock's writes answer `401`
  `account_deleted`, as every write of the person's.
- **Without a database** the four routes answer `503`.

### Lists by kind

`GET /api/v1/me/watchlists/{listId}?kind=movie` is a list's movies, and
`?kind=series` everything else it holds (its series, its episodes, any other
kind, an id the catalog has no title of), each in the list's order, newest
first; another `kind`, or `kind` given twice, is `400`.
`GET /api/v1/me/watchlists` gives each list its `itemCount`, the number of
titles the list shows: not one the catalog has no title of (its row stays,
and it counts again when the title returns), and for a capped viewer none its
cap does not allow. With `include=counts` it gives each list its `counts`
too, `{"movie": 4, "series": 3}`, which add up to its `itemCount`; `include`
given twice is `400`. For a viewer without a cap the numbers come from the
kinds below, so they follow a title that leaves within the hour its kind is
kept, and one that returns within a minute; a title katalog-api cannot say
this of is counted. On both, a query that does not parse (a pair with a
`;`, a bad `%` escape) is `400` `bad query`, as plain text, not read without
the pairs it cannot. The kind is katalog-api's `type` of each title, asked
with the viewer's bearer and cap by `GET /api/v1/items/{id}`, at most 8 at a
time for every viewer together, once while it is being asked whoever else
wants it, and kept an hour from its answer (that katalog-api has no title of
an id, a minute). A request that waits for another's asking of a title asks
it once itself, with its own bearer, where that asking ended in an error (the
other's wait ran out, its bearer was refused, or it had stopped asking) and
its own wait has time left. One request asks about 500 titles at most, waits
5 seconds at most for katalog-api, and gives each of its requests 2; a
request whose viewer has gone before it asks asks nothing. A title whose kind
katalog-api did not say for the request (it failed for it, did not answer in
time, or was past the 500) goes with the shows, under `series`, in that
answer, and is asked again a later time. A request stops asking once
katalog-api has failed it 8 times, its own asking again included; a title it
failed for is asked after the others for a day after it last failed, or after
a request last came across it, asked or not, the one it failed for longest
ago first, so that the titles behind the ones it keeps failing for are asked,
and said, by a later request, and on a later visit within that day by its
first. When katalog-api said none of the
kinds, `?kind=` and `include=counts` answer `502` and nothing of the list. A
capped viewer's lists by kind leave out what the cap does not allow, as its
lists do. `GET /api/config` says `features.watchlist_kinds` where the account
keeps the setting.

### A list refused

Creating a list (`POST /api/v1/me/watchlists`) or renaming one (`PATCH
/api/v1/me/watchlists/{listId}`) answers `409` with a code, the value its
sentence needs and a line for the log (change 16.C24):
`{"error": "list_name_taken", "values": {"name": "…"}, "detail": "name exists"}`
where another of the person's lists has the name, and, creating one,
`{"error": "list_limit", "values": {"limit": 50}, "detail": "too many lists"}`.
The other refusals of the lists stay a line of plain text.

### Notices

An addon can tell one person something — "your title is ready". portal-api
keeps the notices and shows each person their own; the apps read and change
them here, and chino-api forwards the viewer's bearer to portal-api's
`/api/portal/me/notices` and keeps nothing of them. It is best effort, as the
slots are: `GET /api/v1/notices` always answers `200` —
`{"notices": [...], "unread": n, "available": true}`, or with no portal-api, or
one that does not answer, an empty list and `"available": false` — so a home
screen that shows notices never fails for them.

| Route | Answers |
|---|---|
| `GET /api/v1/notices` | the person's notices, newest first (they keep their newest 100), `unread`, `available` |
| `POST /api/v1/notices/{noticeId}/read` | `200 {"unread": n}`; reading it again keeps when it was first read |
| `POST /api/v1/notices/read-all` | `200 {"read": n, "unread": 0}` |
| `DELETE /api/v1/notices/{noticeId}` | `204` |

A notice the person does not have is `404 {"error":"not_found"}` — someone
else's is as one there is not; a change portal-api did not make is `502` (it
did not answer) or `503` (none configured), `{"error":"notices_unavailable"}`,
and the notice stays as it was. A notice carries `id`, `addon`, `addonTitle`
and `addonIcon` (whom it is from), `title` (at most 80 characters), `body` (at
most 280, line breaks allowed), `link` and `itemId` (`""` for none), `open`
(`null` for none), `createdAt`, and `readAt` (`null` while unread); the spec
has the schema.

A client shows the title, the body and whom it is from as plain text, never as
markup; follows `link` only to its own server — a path, or an http(s) URL on
the server's origin; opens `itemId` with the item routes, which hold a capped
viewer to their cap; and shows the unread count where the person looks first.
`open`, in place of a link, is a page of the addon's own the notice opens
(chapter 19, section 19.5.6): `{"key": …, "with": {…}}`, the key of the addon's
page for one thing and the values it takes, as text, which portal-api checked
against the addon's declaration as the notice was posted. A client opens it
with portal-api's `GET /api/portal/contributions/chino/{addon}/{key}`, the
values in the query, where the server's list of contributions still names
that page for the person, and else only marks the notice read; a title, where
the notice has one, comes first. chino-api passes `open` on as portal-api
serves it.

### Playback

The play routes proxy chino-stream, query and all: the stream token, `caps`
(what the client decodes, e.g. `avc:2160,hvc:2160,aac,eac3`) and `q` ride on
to every playlist and segment, and so does `v=<versionId>`, which chino-stream
writes onto a package's URIs to pin the session to that version. For a
packaged title chino-stream serves each client one codec family (HEVC when it
decodes it, else H.264) at the heights its decoder takes, the audio groups it
decodes and the subtitle group the package has; `q=<name>` from `/play/info`'s
`qualities` serves one rung, `auto` (the default) the ladder. The rules and the
`/play/info` shape are in chino-stream's README and in the spec (`PlayInfo`,
`PlayQuality`). A quality menu shows `qualities` when it has two or more
entries, by `label`, and reloads the master with `q=<name>`. `pictureArea`
(`PictureArea`) says where the picture is in a frame that keeps black bars
in it - `left`, `top`, `width` and `height`, fractions of the frame served -
for a player that fits the picture to the screen; it is left out where
there is none to say.

Each free part of a media route's path has a form, and a part that is empty
or without it is `404`, with nothing asked of the catalog, chino-stream or
katalog-manager (a cast session's play routes: an empty part is `404`, another
title than the session's `403`):
`{id}` is letters, digits, `-` and `_` (64 at most), `{extraId}` a UUID,
`{rendId}` `vN`, `aN` or `sN`, and segment, track and sheet numbers are
digits. `{quality}` of a title is `high`, `medium`, `low`, or what a stream
copy's master names (`copy`, `video`, `audiocopyN`, `surroundN`); of an extra
it is `high`, `medium` or `low`.

A web player on another origin, a Cast receiver among them, plays from the
routes that take a stream token (playlists, segments, subtitles, artwork,
portraits): their answers, errors too, carry `Access-Control-Allow-Origin: *`,
and they answer a preflight (GET, the `Range` header) without a credential.
Their credential is in the URL, never a cookie, so this lets no other site use
a viewer's session. The routes that take a bearer in a header send no CORS
headers, and chino-api passes no upstream's `Access-Control-*` headers on.

### Styled subtitles

`GET /api/v1/items/{id}/subtitles` lists the subtitles of the file an item
plays, each at its `url` in the `format` it serves, which every client plays.
A styled subtitle (an ASS or an SSA script) is packaged as WebVTT like every
other, and its package keeps the script as it was beside it, with the fonts
the original carried. A player that draws styles (a libass renderer such as
JASSUB on the web) opts into them; every other client reads the list as
before.

- An entry whose package keeps its styled original offers it in `styled`:
  `{"url": "/api/v1/play/subs/<id>.ass", "format": "ass"}`.
- `fonts` are the fonts of the package, in their order, each its `id`, its
  `format` (`ttf`, `otf`, `ttc`, `woff`, `woff2`; omitted for none of them),
  the `names` the script asks for it by, and its `url`,
  `/api/v1/play/fonts/<id>.<format>` (`.bin` for a font of no format). A
  JASSUB player hands them on as `availableFonts`, each name lower-cased.
- Both fields are omitted where there is nothing to offer — `fonts` also
  when no subtitle of the list offers `styled`, the fonts being for those
  alone — so a title without them is listed byte for byte as before. The
  item (`GET /api/v1/items/{id}`) says a subtitle's `styled_format` as
  katalog-api does, and has no fonts.
- The script and the fonts are proxied to chino-stream in the stream-token
  group, as a subtitle's `.vtt` is, and a capped viewer is held to the title
  each belongs to. chino-stream serves each from its title's package alone,
  cached by the browser alone (`private`) — a script for good, a font for a
  day, then revalidated by its ETag — and never sniffed (`nosniff`).

```json
{"subtitles": [
  {"id": "3c1f…", "lang": "en", "label": "English", "format": "webvtt", "default": true,
   "url": "/api/v1/play/subs/3c1f….vtt",
   "styled": {"url": "/api/v1/play/subs/3c1f….ass", "format": "ass"}}],
 "fonts": [
  {"id": "9b0e…", "format": "ttf", "names": ["Example Sans", "Example Sans Regular", "ExampleSans-Regular"],
   "url": "/api/v1/play/fonts/9b0e….ttf"}]}
```

### VobSub subtitles

A VobSub subtitle is two files: the index, with the times, and the pictures.
A player that draws them loads both. `GET /api/v1/items/{id}/subtitles` names
the index at the entry's `url`, as before, and the pictures in `pictures_url`,
which no other subtitle has:

```json
{"id": "6f1c…", "lang": "fr", "format": "vobsub",
 "url": "/api/v1/play/subs/6f1c….vtt",
 "pictures_url": "/api/v1/play/subs/6f1c….sub"}
```

The pictures are bytes (`application/octet-stream`), served whole or by range,
with a bearer or a stream token as the `.vtt` is, and a limited viewer is held
to the title the subtitle belongs to. Only a VobSub subtitle's pictures are
promised at this address: any other subtitle is one file, at its `url`.

### Subtitle languages

`GET /api/v1/subtitles/languages` answers the instance's subtitle languages,
the languages every title is to have a subtitle in as katalog-manager's
settings name them: `{"languages": ["en", "de", "zh-Hans"]}`, BCP 47 tags as
katalog-manager gives them, in the setting's order, and `[]` when none is set.
Nothing else is in the answer.

- They are the instance's, not the viewer's: chino-api asks katalog-manager's
  `GET /api/library/subtitles/languages` with the viewer's bearer and keeps
  the answer for every viewer for 5 minutes, so an admin's change of the
  setting reaches the clients within them.
- After the 5 minutes each request asks again. When katalog-manager does not
  answer then (an error, no answer within 5 seconds, a status other than
  2xx, a body that is not its answer), the last answer is served while it is
  less than an hour old. A failure is never kept, and does not make the last
  answer younger.
- With no answer of the last hour the answer is `502`, a line of text and no
  list. `[]` says none is set; a `502` says nothing of the setting.

### Playback telemetry

`POST /api/v1/play/events` takes the players' events in batches,
`{"sessionId": "…", "events": [{"ts": <ms>, "kind": "…", "itemId": "…", "payload": {…}}]}`,
and keeps none of them: each is a JSON line in the log (`client_ts`, `kind`,
`itemId`, `user` (the caller's subject), `sessionId`, each payload field as
`p_<field>`, credentials `REDACTED`) and is
counted on `GET /metrics`, the cluster-internal scrape. Every event counts in
`chino_player_events_total{kind}`, one of a kind the server does not know as
`unknown`. A payload value is a JSON number or its string, as the TV and
mobile apps send every value.

Five kinds measure how playback goes, the baseline the live rungs of
[ADR-0013](https://github.com/zaentrum/zaentrum/blob/main/docs/adr/0013-live-rungs-safety-net.md)
are judged against:

| Kind | What the server reads | Metric |
|---|---|---|
| `first_frame` | `startup_ms` (the player opening, or Try again, to its first frame), `mode`, `resume`; with `hidden` or `click_to_play` true it is logged, not observed | `chino_player_startup_seconds{mode,resume}`, buckets 0.25, 0.5, 1, 2, 3, 5, 8, 12, 20, 30 s |
| `startup_timeout` | `mode`, `phase`: what the player still waited for when it gave up | `chino_player_startup_timeouts_total{mode,phase}` |
| `rebuffer` | `mode`, `duration_ms`: a stall that began mid-play | `chino_player_rebuffers_total{mode}`, each one; `chino_player_rebuffer_seconds{mode}`, buckets 0.1, 0.25, 0.5, 1, 2, 4, 8, 15, 30, 60 s |
| `bandwidth` | `bps`, the player's estimate while it plays, which leaves out the wait for a segment's first byte; `frag_ttfb_ms`, that wait for the last video segment (the round trip and the origin's time to answer) | `chino_player_bandwidth_mbps{device}`, buckets 1, 2, 4, 8, 15, 25, 40, 80 Mbit/s; `chino_player_segment_ttfb_seconds{device}`, buckets 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2, 4, 8 s |
| `level_switch` | nothing: the rendition on screen changed | `chino_player_events_total` only |

- Labels come from fixed sets, never a user, an item or an address. `mode` is
  `packaged`, `passthrough`, `remux` or `transcode`; `resume` `true` or
  `false`; `phase` `request` (the stream not asked for yet), `playlist`,
  `init`, `first_segment` or `decode` (the segments in, no frame); anything
  else, or nothing, is `unknown`. `device` is `tv`, `mobile` or `desktop`: by
  the `client` the event names (the TV and mobile apps send one), else by the
  request's `User-Agent`; what is not recognised as a TV, a phone or a tablet
  is `desktop`.
- Values are checked: a negative one, or one that is no number, is not
  observed (the rebuffer is still counted); one beyond reason is observed at
  a cap: 600 s for a start or a first byte, 3600 s for a stall, 10 Gbit/s.
- The words of an event are the client's, so a label takes only these
  ([labels.go](internal/metrics/labels.go)), and counts anything else as
  `unknown`; the log line keeps the event as sent. `kind`: the kinds the apps
  send, `resume_accept` and `resume_decline`; a new kind is added to the list.
  `code` (the event's `name`): the browser's `MediaError`, hls.js's error
  details, Media3's error code names, Shaka Player's error numbers, and an
  AVFoundation error number from `-11800` to `-11899`. `from` and `to`:
  `auto`, `high`, `medium`, `low`, `v0` to `v9`, a height from `240p` to
  `4320p`, or a `mode`.
- Besides: `chino_player_media_errors_total{code}` (`media_error`),
  `chino_player_quality_switches_total{from,to}` (`quality_switch`),
  `chino_player_resume_outcomes_total{outcome}` (`resume_accept`,
  `resume_decline`), `chino_player_stall_recoveries_total` (`stall_recover`),
  `chino_player_progress_saves_total`, and `chino_api_http_requests_total` and
  `chino_api_http_request_duration_seconds` by route and status: an answer
  cut off with the status it went out with, a handler's panic before any
  as `500`; and `chino_api_cast_answers_refused_total{route,reason}` and
  `chino_api_cast_pass_cleaned_total{route,where}`, a cast session's
  answers from upstream not passed on as they came
  ([below](#casting-to-the-tv-app)).

What chino-web sends, and how often, is in its README.

### Extras

A movie's or a series' extras - its trailers, teasers, featurettes and other
bonus material, each a file of its own that the catalog has packaged for
streaming - come with its detail, `GET /api/v1/items/{id}`, beside
`trailers`, in the order a viewer sees them:

```json
{
  "id": "9c4e7a12-3b5d-4f60-8a91-0e2d4c6b8f13", "type": "movie", "title": "A Film",
  "trailers": [{"site": "YouTube", "external_id": "x1", "url": "https://www.youtube.com/watch?v=x1", "title": "Official Trailer"}],
  "extras": [
    {"id": "1b5c2a8e-6f0d-4c3e-9a51-2d7f0c4b8e01", "kind": "trailer", "title": "Trailer", "language": "en",
     "duration_ms": 33000, "local": true,
     "play_path": "/api/v1/items/9c4e7a12-3b5d-4f60-8a91-0e2d4c6b8f13/extras/1b5c2a8e-6f0d-4c3e-9a51-2d7f0c4b8e01/play/master.m3u8"}
  ]
}
```

- `trailers` stays what it was: the title's links to online videos, `url` and
  all. Installed clients read every entry as such a link (mobile and TV need
  `url`, every client opens it outside the app), so a trailer this server
  plays is never in it: it is an extra.
- An extra is `id`, `kind` (trailer, teaser, featurette, behind-the-scenes,
  making-of, deleted-scene, interview, gag-reel, short, other; a client skips
  kinds it does not know), `title` and, when known, `language` and
  `duration_ms`; a series' extra of one season has `season_number` (0 the
  specials). `local` is always `true`. `extras` is omitted when none plays, and
  while the catalog has no extras yet.
- `play_path` is the extra's HLS master. A client asks for it as for a title's
  master, with `?stream=<token>&caps=<caps>` (`q=<rung id>` for one rung), and
  the master's URIs carry the query on. chino-stream serves it from the
  extra's package, HEVC only as a title's is, and only under its own title; a
  client that decodes none of its rungs gets the on-the-fly master, transcoded
  from the package, its rung (`high`, `medium` or `low`) and audio tracks
  under the extra's own routes. Its routes are in the spec.
- The routes of a title's extras hold a capped viewer to the title's rating:
  the 404 of the title there too.
- Its `/play/info` (`/api/v1/items/{id}/extras/{extraId}/play/info`, the
  same query) is chino-stream's of the extra, as a title's is: how it plays
  for the client's `caps` and `q`, packaged or on the fly, and its own
  `pictureArea`.
- An extra has no progress, watched, segments, trickplay or `/play/prewarm`:
  a player of extras sends none of them, and Continue Watching is not
  touched.
- When an extra is packaged, `GET /api/v1/events` sends its title a note,
  phase `extra.packaged`, and the detail lists it on the next fetch. The
  extras' topic (`<prefix>catalog.extra.packaged`) is tailed by a consumer
  group of its own once it exists on the cluster, asked every minute until
  then, so a cluster not provisioned for extras yet loses none of the other
  notes.

### One file, several episodes

A file can hold several episodes - a double-length finale listed as two -
and is never split: it is packaged once, and the catalog names it on the
episodes it holds. The first of them, the holder, keeps the file; each other
is covered, keeps its own title, overview and artwork, and plays the
holder's package. An episode's detail, the item, a series' episodes and every
list carry it under the catalog's names:

```json
{"id": "e15", "type": "episode", "title": "Finale (1)", "season_number": 5, "episode_number": 15,
 "covers": ["e16"], "episodeEnd": 16}
{"id": "e16", "type": "episode", "title": "Finale (2)", "season_number": 5, "episode_number": 16,
 "coveredBy": "e15"}
```

- `covers` (the others, in episode order) and `episodeEnd` (the last episode
  number the file holds) are on the holder, `coveredBy` (the holder's id) on
  each covered episode. Each is omitted on every other item, and while the
  catalog sends none of them.
- Progress and watched are the file's. A write for any episode of the file -
  `POST /api/v1/items/{id}/progress`, `POST` and `DELETE
  /api/v1/me/items/{id}/watched` - is written for each of them, the same
  position, the same watched or unwatched. Reads stay per episode, and each
  has the file's state. Which episodes a file holds chino-api asks the
  catalog, and keeps a minute; when it cannot say, the write is the
  episode's alone, as before (a watched mark only for a title with a saved
  position: any other could be a show, and is refused, see below).
- The next episode after a file is the one after its last episode: `GET
  /api/v1/series/{id}/next-episode`, and the up-next cards of Continue
  Watching, never offer an episode of the file just watched. Continue
  Watching has one card for a file: the holder's while it is unfinished.
- Playback needs nothing new: a covered episode's play routes, with its own
  id, serve the holder's package, and a capped viewer is held to the covered
  episode's rating.
- A client can show the holder as `S05E15–16` (`episode_number` to
  `episodeEnd`), and a covered episode as part of it.
- In a series' episode list (`GET /api/v1/series/{id}/episodes`) the holder
  carries `file_duration_ms`: how long its file is, as chino-stream measured
  it from the package. A client shows the file as one entry of that length
  around the episodes it holds; `duration_ms` stays each episode's own.

### Finished titles

A title whose saved position is in its last 5 %, or its last 2 minutes
where that is longer, is finished - never by more than its second half, so
a short is not finished at its first second, and never where its length is
not known. One rule (`store.Finished`) decides it wherever a resume point or
the watched state is served:

- `POST /api/v1/items/{id}/progress` of a finished position marks the title
  watched, as the players' own `POST /api/v1/me/items/{id}/watched` does,
  whichever client played it - but with `"dismiss": true`: a client taking
  a title off Continue Watching saves it at its end, unwatched.
- `GET /api/v1/items/{id}/progress` has no resume point for it:
  `position_sec` is 0, with `"finished": true`, and the clients show Play
  from the start and the watched mark - no Resume, no Start over.
- `GET /api/v1/me/continue-watching` drops a finished film, and puts the
  next episode in a finished one's place: with that one's own resume point
  where it has one, a card like any other in progress; else at 0, `up_next`.

Continue Watching also counts a title finished by its watched mark, where
the mark is no older than the saved position. The players mark a title
where its credits begin, or at 95 %, and go on saving the position after
it; a save of that play (a position no lower than the one before, which
was in the title's second half) moves the mark along to the save's time, so
a title left in its credits is finished. A mark sent after a position of
its play, as the phone sends what it kept offline, takes that position's
time. A lower position starts the title again: it comes back as one being
watched, the mark staying behind. So a mark's `watched_at`, which orders
`GET /api/v1/me/watched`, is the time of the play's last position in its
credits, not of the moment it was marked.

### The audio and subtitles picked

A save of the position can name what the viewer picked, and `GET
/api/v1/items/{id}/progress` gives it back beside a resume point, on every
device of the account (the cast routes as well):

```json
"tracks": {
  "audio":    {"language": "de", "commentary": false, "described": false},
  "subtitle": {"language": "en", "sdh": true, "forced": false, "commentary": false}
}
```

Subtitles off is `{"language": "off"}`. A track is named by its language (a
tag of at most 35 characters, `und` where unknown) and kind, not by its place
in the list. A member left out keeps what is saved, so a client that knows
none never takes a pick away. The pick goes with the resume point: a position
of at most 30 seconds, a finished one and a dismiss clear it. A position sent
with its age brings its pick only where it is written.

### Downloads

A phone keeps downloads (packaged titles fetched from the playback routes) and
plays them without a connection; `GET /api/config`'s `features.downloads`
says whether it may offer them. Two routes serve it.

- `POST /api/v1/me/available` with `{"ids": [...]}` (at most 500) answers
  `{"ids": [...]}`: the ids asked about that the caller may watch now, in
  their order, each once. A capped viewer is held to its cap as on every
  route of one title - a title above it, an unrated one the catalog's
  setting hides and an id of no title are left out; for a viewer without a
  cap the catalog decides, a title it holds. The phone asks it as the app
  starts and comes to the front, and before a download plays, and deletes
  the downloads the answer leaves out: the library decides, for every
  account, and a parent lowering a child's cap takes what is above it off
  the child's phone. An answer that leaves out every id asked also says how
  many titles of the library the caller may watch, `{"ids": [], "titles":
  n}`: above 0 the empty answer is the library's word, even for an account
  whose only download it is; 0 is a catalog that shows the caller nothing
  (imported anew, reset), and the phone does not take a title off on that
  alone. When the catalog cannot say, the answer is 502 and no ids, and the
  phone deletes nothing.
- `POST /api/v1/items/{id}/progress` takes `played_ms_ago`, the age of the
  position when it is sent, in milliseconds: a position the phone kept while
  it had no connection. It is the position at `now()` minus the age (the
  phone's clock does not matter), written only where the saved one is older,
  and a finished one marks the title watched only where it was written. A
  film finished on the TV stays finished when the phone's earlier second
  comes in later. Without the field a position is now's, written over any,
  as every other client's is.
- `POST /api/v1/me/items/{id}/watched` takes the same `played_ms_ago`, as an
  optional JSON body: a watched mark the phone kept while it had no
  connection. The title is watched at `now()` minus the age, or later where
  it was watched again since. Without a body the mark is now's, as before.
  A mark older than a position of the same play (the phone sends its
  positions first) takes the position's time, as below.
  It also takes `watched_on` (16.C30), the day a mark set by hand was
  watched, `YYYY-MM-DD` in the viewer's time zone, which the request names
  in the query as `tz` (an IANA name, as `GET /api/v1/me/viewings` has it;
  required with `watched_on`). The viewing is at noon of that day in the
  zone, or now where the day is today and noon is still to come. It always
  adds a viewing (a title marked again is a rewatch) and the mark's time is
  the latest viewing's, so a day before it does not move the mark back. A day
  after today in the zone is refused, 400 `watched_on_in_future`; a value
  that is no day, or `watched_on` sent with `played_ms_ago`, 400
  `watched_on_invalid`; a missing or unknown `tz`, 400 in plain text.
- A show's id on `POST` and `DELETE /api/v1/me/items/{id}/watched` (6.C28)
  is for the show and every episode `katalog-api` lists for the caller,
  specials included, all in one transaction. The show has a mark and never a
  viewing. A `POST` for a show without its mark gives each episode that has
  none a mark and a viewing, and leaves a marked episode as it is; one for a
  show that has its mark is **mark again**: every episode gets a viewing, also
  one marked by the play that is its latest. `watched_on` and `played_ms_ago`
  apply to each viewing written. `DELETE` takes the mark off the show and its
  episodes; the viewings stay. Where `katalog-api` does not say what a title
  is, the mark or its taking off is written only for a title that has a saved
  position (no show has one), alone; for any other, and for a show whose
  episodes it does not list, the answer is 502 and nothing is written. What a
  title is chino-api keeps for an hour from any answer that showed it (its
  page, a list, a search), so one shown is marked while the catalog is down.
  The same `POST` for a show within 10 seconds writes nothing more: a retry
  after a lost answer. An episode already marked that has a later resume
  position has its mark moved to that position's time, without a viewing, and
  leaves Continue Watching. A show marked before this, its mark alone, counts
  as marked: a `POST` is mark again; its episodes are not filled in otherwise.
- `GET /api/v1/me/viewings` (16.C29) gives each row of the watch history as
  a title with `watched_at`, and `viewing_id`, the id of that viewing (the
  row's `id` is the title's). `PATCH /api/v1/me/viewings/{viewingId}?tz=ZONE` with
  `{"watched_on":"YYYY-MM-DD"}` (16.C31) moves that viewing to another day
  under the rules of `watched_on` above (noon of the day in the zone, or now
  where that noon is still to come; the same 400 codes `watched_on_in_future`
  and `watched_on_invalid`; `tz` required), whether playback or a mark by
  hand recorded it, and answers 204. `DELETE /api/v1/me/viewings/{viewingId}`
  deletes it, 204. Both answer 404 for an id the account does not have. In
  the same transaction the title's mark follows its newest viewing: where
  that viewing's time changed (moved, or the newest deleted) the mark's time
  becomes the new newest viewing's, and with none left it is taken off; a
  change of a viewing that is not the newest leaves the mark as it is (the Watched
  pill goes, the title leaves `GET /api/v1/me/watched` and the history). A
  title taken off by `DELETE /api/v1/me/items/{id}/watched` that has
  viewings does not get a mark back from a change. Only that title's viewing
  changes, not the other titles of a file that plays several.

### Watch counts

`GET /api/v1/me/items/{id}/viewings?tz=ZONE` (6.C27) answers this account's
viewings of one title, worked out here so that no app counts. `tz` is the
viewer's IANA time zone and is required. A movie or an episode:

```json
{"count":2,"days":["2026-12-01","2026-11-04"]}
```

`days` (`YYYY-MM-DD` in the zone) has one entry for each viewing, newest
first, and `count` is its length. For a series `count` and `days` are its
full run-throughs, and `episodes` holds the same pair for each episode that
has a viewing, by the episode's id (specials among them, an episode never
watched left out), so one request serves a show's page:

```json
{"count":1,"days":["2026-11-05"],
 "episodes":{"e1":{"count":2,"days":["2026-12-01","2026-11-04"]},
             "e2":{"count":1,"days":["2026-11-05"]}}}
```

Run k is complete when every episode outside the specials (season 0) has at
least k viewings; its day is that of the latest of the episodes' k-th
viewings, counted from each one's oldest.

An episode added to the catalog after a run was completed, or released after
it, does not undo it: run k asks such an episode only if it had k viewings by
then. Both of these make an episode later than a run:

- added after: its `added_at`, which katalog-api sends with a series'
  episodes, is a later instant than the run's last viewing. No time zone
  enters. It is the date the catalog holds now, so an episode whose date was
  written anew counts as added then.
- released after: katalog-api says no release date of an episode, only its
  year, so this is a year later than that of the run's day in `tz`.

An episode without `added_at` (an older katalog-api sends none) is held to the
year alone, and one without a year to the date alone.

The date of adding excuses an episode only where every episode counted in the
run had itself been added by the run's end. A viewing can be older than the
date the catalog gives its title (a day chosen or moved, a title taken in
again, a date written anew); then the dates do not tell what was there, and the
year alone decides that run. Without this, one old viewing in a show imported
since would count as a run-through. A run counts at least one episode.

The episodes are those katalog-api lists for the
viewer. A mark set on a series itself adds nothing. A title the viewer is not
served is 404.

The same answer says how often all accounts watched the title (6.C29), this
account's viewings among them, so a title's page needs no further request. A
movie or an episode:

```json
{"count":1,"days":["2026-11-05"],"all_accounts":5}
```

A series:

```json
{"count":0,"days":[],"episodes":{},
 "all_accounts":1.5,"episodes_all_accounts":{"e1":2,"e2":1}}
```

`all_accounts` of a movie or an episode is its number of viewings. Of a series
it is the number `sort=watched_here` ranks it by ([most watched](#most-watched)):
the episodes' viewings divided by their number, specials left out of both, over
the episodes the viewer may see, to one decimal, a half rounded up. It is `0`
where there are viewings and they round to nothing, and absent where none
counts. An app writes a series' with one decimal always (`1.0`, `0.0`).
`episodes_all_accounts` has each episode's number by its id, specials and
episodes this account never watched among them; it is absent where no episode
has a viewing. It is apart from `episodes`, which stays this account's alone,
so an app from before 6.C29 shows nothing more. No name, no date and no number
of accounts of another account is said.

### The wrong movie

A person says that a movie, a series or an episode is another one than the
catalog has it as (`PUT /api/v1/items/{id}/wrong`), or takes it back
(`DELETE`), at most 20 times in 10 minutes; a child and an account with an age
limit too, for a title they may see. An addon's and a service's bearer is
answered `403 person_only`. `wrong` on `GET /api/v1/items/{id}` and on each
episode of `GET /api/v1/series/{id}/episodes` says what became of it:
`reported`; `corrected`, the title has another match since (an episode: its
series) or was described by hand; `checked`, an admin answered that it is
right; `null`, the person said nothing.

chino-api keeps the account, the title, which match the title had (an episode's is
its series', and another one under another series) and when that was last answered,
when it was said, and once either is another when it ended; 30 days after that it
is deleted, and with the account or the title at once. For the limit it keeps the
times of an account's last presses, without a title, for 10 minutes. Both times
hold without a key too; only that a match is another one is not learned of then. katalog-manager is told how many people say it and nothing of
them, and no log line says who said it of what: the request log has neither the
title nor the client's address on the two routes.

The number goes to katalog-manager's `PUT /api/library/items/{id}/wrong` right
after each change, once a minute while it was not taken, and every number once
an hour, in small groups from a minute of each instance's own on, which is also
how a new match or an answer is learned of. Each has an order of its own
(`seq`), so that an earlier one never replaces a later one, whichever instance
sends it. The catalog counts one for a day after it was last told: what it has of
before one of the two databases was put back to an earlier state ends so. The request is signed with a key derived from `STREAM_SIGNING_KEY`
(`internal/auth/wrongsign.go`): chino-api has no account at the catalog. So
`features.wrongTitle` is true only with a database, sign-in on and
`STREAM_SIGNING_KEY`, where katalog-manager has the same key and takes numbers
and katalog-api says a title's match. An installation without the key sets the
same one, base64 of at least 16 random bytes, on chino-api, katalog-manager and
chino-stream. While it is false nothing is sent, `PUT` answers
`503 wrong_title_off`, and a word can still be taken back.

### Stream tokens

A stream token is `base64url(subject|expiry).base64url(HMAC-SHA256)`, valid 6
hours, so a play URL stays the same while the sign-in renews itself. It is
bound to the person, not to a title, and a capped viewer's `max_rating` rides
in it, signed with the rest. It opens the media and artwork routes, portraits,
`/api/v1/events` and `/api/v1/play/events` — the rows marked "or stream token"
above — and nothing under `/api/v1/me`. It goes in the `?stream=` query of
every segment request, so it is bounded: it names at most 64 libraries,
each once, and is minted for a subject of at most 255 bytes, so no token, a
player's pass among them, is longer than 3,372 bytes, and a download's pass,
which names its title, than 3,428. A person whose right `libraries` names more than 64
gets no token: `POST /api/v1/me/stream-token` answers `403` with a sentence
that says the account has more libraries than a stream pass can hold and that
an admin can narrow them, as plain text. Never a token with some of them left
out, which would hide titles without a word. chino-api mints and checks it;
chino-stream and katalog-manager check it with the same key,
`STREAM_SIGNING_KEY` (base64, at least 16 bytes; on the platform the Secret
`zaentrum-stream-signing`). A service started without it makes a key of its
own and logs a warning: its tokens then fail on every other pod and after each
restart.

### Play sessions

A play session is one player on one device, or one phone taking titles along
([a play session](https://github.com/zaentrum/zaentrum/blob/main/spec/portal/people.md#a-play-session)).
A player opens one before it asks for a stream, and plays with the session's
pass; whether the session is alive is asked on every play request.

| Route | Answers |
|---|---|
| `POST /api/v1/play/sessions` | `201` with `id`, `stream` (the pass), `expiresAt`, `beatSeconds` (30) and `maxHeight`; `404` `title_not_found`; `403` `downloads_off`; `409` `too_many_streams` ([below](#streams-at-once)), `too_many_downloads` or `episode_covered`; `410` `session_ended`, a late opening |
| `POST /api/v1/play/sessions/{sessionId}/beat` | `204`; `410` `session_ended` |
| `DELETE /api/v1/play/sessions/{sessionId}` | `204`, however often it is sent |

The three take the bearer in the `Authorization` header alone, and hold a
session to its own person: another person's is as one there is not. The body
of the opening is `kind` (`play`, `zap` or `download`), `itemId`, `extraId`,
`device` (`id`, `name`, `kind`) and `client`; a beat's is `state`, `itemId`,
`extraId`, `positionSec` and `height`, what the player plays now, and what the
person's [other devices](#a-persons-own-devices) are told besides:
`durationSec`, `rate`, `audio`, `subtitle`, `volume`, `muted`, `part`, and the
state `loading`. With another title, what was said of the one before is gone.

- **Alive.** A session is alive for 90 seconds after its opening and after
  each beat, and a `download` without beats; none for longer than 6 hours.
  The times are the database's, by its clock, so every replica says the same.
- **One a device.** An opening ends the session the person had on the same
  device, by themselves: a player's that of a player, a download's that of a
  download, so that a phone plays while it takes titles along. Of two
  players' openings of one device the one that reached the server last stays,
  whichever is written last: the catalog is asked in between, for longer at
  times. A late one is `410` `session_ended` `by: self`, and nothing is kept
  of it. "Last" is told by the database's clock alone. Two downloads' openings
  are taken in the order they are written.
- **An end is for good.** The first end stays, with by whom (`self`, `admin`
  with `name`, `timeout`), and a beat that comes after it changes nothing: it
  is `410` `{"error": "session_ended", "by": "self", "detail": "…"}`.
- **The pass** is a stream token whose user part names the session straight
  after the subject, `<subject>;sid=<id>`, before the marks of the person's
  rights. The play routes take it in `?stream=` while the session is alive,
  and answer `410` `session_ended` after it, before anything goes upstream;
  where the database does not answer they play nothing (`500`). Pictures,
  subtitles and their fonts, the two lists zap is dealt from, `/api/v1/events`
  and `/api/v1/play/events` take it as any stream token. chino-stream and
  katalog-manager check its signature and expiry and read the session as a
  part of the subject: neither knows whether it is alive.
- **A download's pass is for one title,** the one its session was opened for:
  the title is in it straight after the session, `;item=<id>`, the mark of
  [a cast session's pass](#casting-to-the-tv-app). It opens the title's play
  routes, its extras, subtitles and fonts. Any other title, one there is not
  among them, and zap's two lists are `403`
  `{"error": "download_other_title", "detail": "…"}`, and nothing goes
  upstream; chino-stream holds the mark against the title again. Pictures it
  opens of every title: an episode's download keeps its series' poster. A
  beat leaves the session's title as it is. A player's pass is for every
  title the person may play: a player asks for the next episode or card
  before the beat that names it.
- **A file of several episodes** is downloaded with its holder's id
  ([above](#one-file-several-episodes)): its subtitles and fonts are the
  holder's. A download of an episode the holder covers is refused, `409`
  `{"error": "episode_covered", "values": {"coveredBy": "…"}, "detail": "…"}`:
  the app opens it with that id. A download of an extra is not refused so.
- **Several titles** a phone takes one after the other, a session for each as
  its turn comes; the opening ends the one before on that phone, whose
  subtitles and fonts still come with its own pass. A title that takes longer
  than 6 hours goes on with a new session.
- **Five downloads an account.** An account has at most 5 downloads alive on
  devices other than the one that asks (`store.MaxDownloadSessions`), the
  same for everyone. One more is `409` `too_many_downloads` with
  `maxDownloads` and `sessions`, as [streams at once](#streams-at-once) lists
  them, and nothing is opened or ended. A download that ended or ran out
  frees its place: an app closes the session (`DELETE`) once it has the title.
- **Without a session** a play request is served as before, with a bearer or
  a stream token, and asks the database nothing.

A session is kept for a day after its end, so that its player is told why it
ended, and deleted then (at the start and every hour) or with the account.
The database keeps what the opening and the beats said, and never the pass
(migration 016, `play_sessions`); a server without a database answers the
three routes `503`. A chino-api from before the sessions refuses their passes
with `401`, so an app plays with one only where every replica knows them.

### A person's own devices

A device on which an app is open is told what the same account's other devices
play, and asks one of them for something ([a person's own
devices](https://github.com/zaentrum/zaentrum/blob/main/spec/portal/people.md#a-persons-own-devices)).
`GET /api/config` says so in `features.devices`.

`POST /api/v1/me/devices/connect` takes `device` (`id`, `name`, `kind`),
`client`, `shown` and `can`, and stays open:

| Event | Data |
|---|---|
| `hello`, the first | `arrived`, when this connection's request did, in milliseconds by the server's clock, `ref`, this device's own, and `devices`, the others |
| `device` | one that came or changed, whole: `ref`, `name`, `kind`, `connected`, `can` and `playing`, `null` or what it plays |
| `gone` | the `ref` of one that left |
| `ask` | what another device asks of this one: `id`, `from`, the other's name, `until`, when it no longer holds, `do` and its values |
| `catalog` | what `GET /api/v1/events` sends |

- **Who is told of whom.** The account's devices alone, but those that are left
  out (`shown` `false`) and what they play. `ref` is an HMAC over the account
  and the installation id with a key derived from `STREAM_SIGNING_KEY`; the
  installation id is never sent. Without that key it is made anew at each
  start: a single instance works, and its devices have other refs after a
  restart; two instances would each have their own.
- **There or not.** A device leaves 10 seconds after its connection closed. One
  that plays stays, `connected` `false`, until its session ends. A device has
  one connection, the last; an account has 32 (`429` `too_many_devices`).
- **What is told** is always what the database holds: a change says only whose
  it is, and each instance with a connection of that account's reads its
  devices again. A title is named by the catalog's answer to the connection's
  own bearer, which is taken for a minute. Until the catalog has said yes, and
  where it says no, `title` is `null`, and so is all else that says something
  of the title: its ids, the position, the length, the tracks and the part.
- **Several instances** tell each other through PostgreSQL's `LISTEN` and
  `NOTIFY`, in the transaction of the change; no Kafka and no setting are
  needed. Each has one connection beside the pool that listens, to
  `PG_LISTEN_URL` where `PG_URL` is a pooler's that hands connections out by
  transaction. At its start a server sends itself a message through the pool:
  until it arrives `features.devices` is `false` and the routes are `404`
  `devices_off`. It sends one every 20
  seconds; when it no longer hears, it closes the apps' connections, answers
  `503` `devices_not_now`, and listens again after 1, 2, 4 and at most 30
  seconds.
- **A slow app** holds up nobody: 64 events wait for it, a write takes 10
  seconds at most, and then its connection is closed.
- **An app that vanished** without closing its connection, as a TV that lost
  its power or a phone its network, is given up within about 60 seconds: a
  comment goes out every 20, and what is not acknowledged for 40 ends the
  connection. The device leaves 10 seconds later. That holds on Linux and where
  chino-api has the app's connection itself. Behind a proxy it is the proxy
  that acknowledges, and the proxy's own time counts, for an end that
  acknowledges nothing or takes nothing; at the latest the connection ends with
  the bearer it was opened with. An app that is only held still by its system
  is there until then too: the system goes on acknowledging. An ask to such a
  device ends in its time, with `device_no_answer`.
- **What is kept** is a row of `devices` for each device that is there. Its
  instance refreshes all of its own in one statement every 20 seconds, and a
  row nobody has refreshed for 45 is deleted. The metric
  `chino_api_devices_connected` counts an instance's open connections, and
  `chino_api_device_asks_total` the asks by `outcome`. The log names no
  device and no ask: the request log has `REDACTED` in place of the `ref` and
  the ask's id.

**An ask.** `POST /api/v1/me/devices/{ref}/ask` with `{"do": "seek",
"positionSec": 1200}` asks the device `ref`, which answers
`POST /api/v1/me/devices/asks/{askId}` with `{"done": true, "state":
"playing", "positionSec": 1200}` or `{"done": false, "reason": "not_now"}`:

| `do` | With |
|---|---|
| `play`, `pause`, `back`, `forward`, `next`, `previous`, `stop` | nothing |
| `seek` | `positionSec` |
| `skip` | `part`: `intro`, `recap` or `credits` |
| `audio`, `subtitles` | `track`; `null` for no subtitles |
| `volume` | `level`, 0 to 100, or `muted` |
| `start` | `itemId`, and as wanted `extraId`, `positionSec`, `audio`, `subtitle`, `paused` and `session`, a session to take over, whichever of the account's devices plays it, which the device asked [takes over](#moving-a-stream) |

- **Who asks** says so with `by`, its own `ref`: the asked device is told its
  name (`from`), and it has 10 asks a second for itself (`429`
  `too_many_asks`, counted by each instance). Without `by`, or with one that
  is no device of the account's that is there, the asks of the account are
  counted together, and `from` is `null`, as it is for a device that is left
  out. `by` is not checked against a connection: a device that names another of
  the same account's has that one's limit and is shown under its name.
- **Answers.** `200` with `state` and `positionSec`; `400` `ask_unknown` for
  anything not in the table; `409` `device_refused` with `reason`, also where
  the device's `can` lacks the ask; `504` `device_no_answer` after 3 seconds,
  for `start` after 20. Another account's device, one left out, one whose
  connection has closed and a guessed `ref` are the same `404` `device_gone`.
- **Never late.** The ask goes in the message between the instances, with ids
  alone, and is in no table. It holds for 3 seconds from the arrival of its
  request, counted by the database's clock: the server drops it after that, and
  so does the app, which may read it later than it was sent, as after its
  system held it still. The app compares with `until`, in milliseconds by the
  server's clock. As it sends the request of its connection, it notes its own
  clock, one that goes on while the device sleeps: `arrived` in `hello` less
  that note is how far the server's clock is ahead of its own. That is too much
  by the time the request was on its way, so an ask counts as older than it is,
  never as younger, however late the app reads. An ask past its `until` is
  neither carried out nor answered. Where the app's clock was set meanwhile, it
  connects anew.
- **In order, one after the other.** A device has its asks in the order the
  server sent them. Asks sent at the same moment have none: of ten seeks at
  once the last was most often not the last to arrive. An app sends the next
  ask when it has the answer to the one before, and of a slider only the last
  value.
- **A cast** is asked by its own `ref`; the phone that casts has the event,
  with `cast` `true`.

### Moving a stream

A second device of a person takes over the stream that plays on another one
([moving](https://github.com/zaentrum/zaentrum/blob/main/spec/portal/people.md#a-persons-own-devices)),
without counting as one more. `GET /api/config` says so in
`features.device_moves`, true where `features.devices` is.

1. **The new device opens its session** with `from`, the id of the old one. The
   answer's `from` is it where that is a `play` session of the same person,
   alive, on another `device.id`, of the same `itemId` and `extraId`, and
   not itself waiting; the new session then waits for it, and `from` is `null`
   for anything else. An opening without `from` has none in its answer. `from`
   with `zap` or `download` is `400`.
2. **It loads the title** and calls
   `POST /api/v1/play/sessions/{id of the old one}/take` with
   `{"session": "…"}`, its own.
3. **The old device hands over**, where it is connected and its `can` names
   `handover`: it has the event `ask` with `do` `handover`, `itemId`,
   `extraId` and `from`, the new device's name, and answers
   `{"done": true, "state": "…", "positionSec": …}`. The server waits for it
   2 seconds from the arrival of the take at most.
4. **The server ends the old session** and answers `200` with `positionSec` and
   `state`, `playing` or `paused`.

| The old device | `positionSec` |
|---|---|
| handed over a position | what it said |
| connected, and handed no position over: says `done` `false`, `done` without one, nothing, or can't be asked | the place it saved since the take; else its last beat's, counted on at its rate to now while it plays or loads, at most the title's length; else, where it never said one, the place saved since its session began |
| not connected, or its session had ended | the later of its last beat's position and the place saved since that beat, not counted on |
| has gone on to another title, and has handed over or its session has ended | the position it handed over, else the place saved for the take's title since its session began; never what it says of the other title |

`positionSec` is `null` where none of these says one, and an extra has no
saved place. `state` is the one it handed over; else the one it had before it
was asked, and `playing` where nothing says one.

- **One stream.** The two count as one while the old one is alive: nobody's
  opening counts the waiting one, and it is in no refusal's list. The old
  device opening anew is counted as if the new one were not there, but for that
  one stream.
- **20 seconds.** A waiting session that has not taken over at the end of 20
  seconds has run out (`410` `by` `timeout`), unless the old one had ended
  before that moment; it is then one like any other. Whether it did is read from
  the times in the database, so every look says the same. A take makes the time
  long enough for itself.
- **One waits.** A later opening with the same `from` ends the one waiting, by
  `self`. A session that waits, one of `zap` and a `download` cannot be taken
  over.
- **Stopped.** An admin who stops the old session stops the waiting one with it;
  a person who closes it, from any device, leaves the waiting one.
- **The old device afterwards** is answered `410` `session_ended`, `by` `self`,
  with `moved` `true`, at its beat, at a play request with its pass, and where
  it saves a place with `session`
  (`POST /api/v1/items/{id}/progress`), which then writes nothing. A place
  saved without `session` is written as ever. A player so answered closes
  without a word, and does not open anew. An old device that went on to another
  title and whose session ended before the take, without handing over, is not
  marked moved: its late place of that title is written.
- **The take's answers.** `409` `not_waiting`, the caller's session does not
  wait for that one (it keeps its session); `409` `other_title`, the old device
  plays another title, its session is alive and it did not hand over (it goes
  on, the caller's session has ended);
  `410`, the caller's session has ended; `404` `devices_off` and `503`
  `devices_not_now` as for the devices. The same take sent again is answered the
  same and asks nothing anew, also where the first caller went away in the
  middle. Where the old device had handed over and the new session had ended by
  then, the answer is `410` and the old one holds no place for 90 seconds.
- **For an app.** A `take` answered with `5xx`, or with `410` `timeout`, may
  be tried anew once, with a new opening that names the same `from`: the old
  session holds its place for up to 90 seconds otherwise.
- **Several instances.** The take, the old device's connection and its answer
  may be at three instances. No transaction or lock is held while the old device
  is asked: an instance that ends in between leaves both sessions as they were,
  and the same take then goes on.
- **While an update runs**, an instance from before the moves knows no waiting:
  a waiting session counts there as a stream of its own and does not run out at
  20 seconds, it asks no `handover` and drops it from `can`, it refuses a
  `start` with `session` and ignores `session` at a saved place. `take` there
  is a plain `404` without a code, and an opening with `from` counts the old
  stream, so at a limit of 1 it is `409`: an app takes both as "not now".
- **The update's first start** adds the columns (migration 022) and needs the
  table of the sessions to itself for that. Where something holds it for longer
  than 5 seconds, as a dump of the database does, the start gives up and ends
  with `store migrate failed`, and the next start tries again. Beats and play
  requests wait those 5 seconds at most each time.
- `chino_api_play_takes_total` counts the takes by `outcome`: `handed_over`,
  `counted_on`, `ended_before`, `other_title`, `refused`. Nothing else is
  counted of a take; the request log has the session's id in the path, as for
  every route.

### Streams at once

A person whose access token says `max_streams`
([streams at once](https://github.com/zaentrum/zaentrum/blob/main/spec/portal/people.md#streams-at-once))
opens no session of the kind `play` or `zap` while that many of theirs are
alive on other devices. The opening is answered `409`, and nothing is opened
or ended by it:

```json
{"error": "too_many_streams", "maxStreams": 2, "detail": "…", "sessions": [
  {"id": "…", "device": {"name": "Living Room TV", "kind": "tv"},
   "title": "Sintel (2010)", "state": "paused", "startedAt": "2026-11-15T18:42:00Z"}]}
```

A session that waits to take another over is not counted while that one is
alive ([moving a stream](#moving-a-stream)).

The list is the person's own sessions, newest first. A player ends one with
`DELETE /api/v1/play/sessions/{sessionId}`, whose player then reads `410`
`by: self`, and opens again. A paused session counts. One that was ended, or
that had no beat for 90 seconds, does not. A `download` is neither counted nor
refused by it. The limit is asked at the opening alone, never while a title plays,
and two openings at once are counted one after the other. `title` is asked of
the catalog with the person's bearer, is `zap` for a visit to zap, and is left
out where the catalog does not give it to them.

The limit holds for players that open a session. These are served as before
and counted nowhere:

- a play request with a stream token or a bearer, which is every app that
  opens no session: the stream token of a limited person is not marked;
- a `download` session's pass, which opens the play routes of its one title
  for up to 6 hours, on at most 5 devices an account;
- [casting to the TV app](#casting-to-the-tv-app), which has sessions of its
  own.

### The streams playing now

For an admin
([the page watching now](https://github.com/zaentrum/zaentrum/blob/main/spec/portal/people.md#the-page-watching-now)),
with the bearer in the `Authorization` header:

| Route | Answers |
|---|---|
| `GET /api/v1/admin/play/sessions` | `{"sessions": […], "required": false}`: every session that is alive, of every account and kind, newest first |
| `DELETE /api/v1/admin/play/sessions/{sessionId}` | `204`, the session ended; `410` `session_ended` with `by` where it had ended or there is none |

A session is `id`, `sub`, `name`, `kind`, `title` (`name`, `year`, `kind`, and
`show` and `code` for an episode, `extra` for an extra), `device` (`name`,
`kind`), `client`, `state`, `height`, `quality` (the height's name, such as
"High (1080p)") and `startedAt`. What is not known is left out, and a visit to
zap has no title. A stopped player reads `410` `by: admin` with the admin's
name at its next beat or play request. `required` says whether a stream needs a
session: it does not yet, so a player that opens none plays and is not listed.

### Casting to the TV app

The phone casts a title to the Android TV app, and the TV plays it as the
person on the phone, with nobody signed in on the TV (spec change 14.C5,
section 14.6 of the casting chapter). Two values do it, neither of them a
sign-in:

- a **cast pass**, which the signed-in phone asks for, for one title, and
  hands the TV with the request to start: good once, within 60 seconds;
- a **cast session**, which the TV gets for the pass: the sender's, for that
  title alone, until the TV or the phone says casting stopped, 6 hours at
  most.

Each is `cpass_` or `csess_` and 43 characters of base64url (32 random
bytes). The server keeps only their SHA-256. Neither goes in an address: the
pass goes in a body, the session in the header `Authorization: Cast
<session>`. A client keeps both out of its logs.

The numbers:

- an account gets 10 passes a minute;
- an account has 4 sessions at most that have not ended: a pass traded
  beyond them ends the oldest;
- a pass and a session are kept a day after they were made, then deleted
  (at the server's start and hourly); what a pass carries of its title goes
  when it is used or late, what a session carries when it ends or runs out.

**What a session opens** is the routes under `/api/v1/cast/`, and nothing
else:

- no route outside them takes it, as a header, a `?stream=` or a `?token=`;
- no bearer and no stream token opens them;
- each route of a title is held to the session's title (`403
  cast_other_title` for another) and to the sender's age-rating cap, as the
  sender's own requests are (`404` once the title is rated above it).

| Route | What |
|---|---|
| `GET /api/v1/cast/session` | the session's title and end |
| `DELETE /api/v1/cast/session` | casting stopped: the session ends |
| `GET /api/v1/cast/items/{id}` | the title's detail, as the sender was answered it when the pass was made, without its extras |
| `GET /api/v1/cast/items/{id}/subtitles` | its subtitles, styled originals and fonts, at their addresses under `/api/v1/cast/play/`; a VobSub subtitle names two, `url` for its index and `pictures_url` for its pictures |
| `GET /api/v1/cast/items/{id}/segments` | its intro, recap and credits |
| `GET` · `POST /api/v1/cast/items/{id}/progress` | the sender's resume point; the sender's position written back, with the body and rules of `/api/v1/items/{id}/progress` |
| `POST /api/v1/cast/play/events` | the playback events, as `/api/v1/play/events` |
| `GET /api/v1/cast/items/{id}/poster` · `/backdrop` | its artwork |
| `GET /api/v1/cast/items/{id}/play/…` | its streams: `info`, `master.m3u8`, and every rendition, segment, trickplay and embedded subtitle the master names, as under `/api/v1/items/{id}/play/` |
| `GET /api/v1/cast/play/subs/{id}.vtt` · `.ass`, `GET /api/v1/cast/play/fonts/{id}.{ext}` | the title's subtitles and fonts |
| `GET /api/v1/cast/play/subs/{id}.sub` | the pictures of a VobSub subtitle of the title, whose `.vtt` address is its index; `404` for any other subtitle of the title |

The session sends `Authorization: Cast <session>` on every one of these
requests, the player's segment requests among them. The addresses in the
playlists are relative, so they stay under `/api/v1/cast/`. They carry no
credential: the server takes the TV's `?stream=` and `?token=` off a request
before it goes on.

**A file that holds several episodes.** The position the session writes is
written for every episode of the title's file, as the sender's own write is.
The session reads and plays only its title. The next episode is another
title: the phone casts it with a new pass.

**Example: the phone asks for a pass.** Signed in, for the title it casts:

```http
POST /api/v1/me/items/2b0c…/cast-pass
Authorization: Bearer <the phone's access token>
```

```http
HTTP/1.1 201 Created
Cache-Control: no-store
Content-Type: application/json

{"cast_pass":"cpass_q3V…","item_id":"2b0c…","expires_at":"2026-12-13T20:01:00Z"}
```

The title is asked for by the catalog's id, a lower-case UUID, spelt as
chino-stream compares it with its paths: any other id (upper case,
percent-encoded, with a `;` or a `|`, too long or too short) is `400
cast_item_invalid`, before the catalog is asked anything and before anything
is signed. The title is then checked as on every route of one title: `404`
(plain text "not found") for a title there is not and for one above the
sender's cap, one answer for both. The other answers:

- `429 cast_pass_limit` with `Retry-After: 60` past 10 passes a minute;
- `403 cast_pass_account` for an account whose rights a pass can't carry;
- `401 account_deleted`;
- `502 catalog_unavailable` where the catalog answers for an id spelt
  otherwise;
- `503 cast_unavailable` on a server without a database.

**Example: the TV brings the pass**, with no sign-in:

```http
POST /api/v1/cast/session
Content-Type: application/json

{"cast_pass":"cpass_q3V…"}
```

```http
HTTP/1.1 201 Created
Cache-Control: no-store
Content-Type: application/json

{"cast_session":"csess_Hk2…","item_id":"2b0c…","expires_at":"2026-12-14T02:00:00Z"}
```

Of two TVs that bring one pass at once, one gets the session. A refused pass
is answered with a code and a detail the TV hands the phone, to show under
**details** (section 14.5):

| Status | `error` | When |
|---|---|---|
| `400` | `cast_pass_missing` | the body is no JSON object with a `cast_pass` |
| `401` | `cast_pass_unknown` | no such pass was made, or it was deleted, a day after it was made |
| `409` | `cast_pass_used` | the pass was used before, or the phone stopped casting before it was brought |
| `410` | `cast_pass_expired` | the pass is older than 60 seconds |
| `403` | `title_not_allowed` | the title is rated above the sender's cap since the pass was made; the pass is not used by it |
| `401` | `account_deleted` | the sender's account is being deleted |
| `502` | `catalog_unavailable` | the catalog could not say what the cap allows; the pass is not used by it |

For example `{"error":"cast_pass_used","detail":"the cast pass was used
before"}`.

**Example: the TV plays.** Every request of the session carries its
header:

```http
GET /api/v1/cast/items/2b0c…/play/master.m3u8?caps=hevc,eac3&q=high
Authorization: Cast csess_Hk2…
```

The answer is the master the sender would get for those `caps`. For a
session that ended, ran out or was never made, every route answers `401
cast_session_invalid`, and `401 cast_session_missing` for a request without
the header. The TV then forgets the session.

**Example: the TV writes the position back.**

```http
POST /api/v1/cast/items/2b0c…/progress
Authorization: Cast csess_Hk2…
Content-Type: application/json

{"position_sec":1312,"duration_sec":6120}
```

`204`. It is the sender's position, written as theirs: a finished end marks
the title watched.

**Example: casting stops.**

```http
DELETE /api/v1/cast/session
Authorization: Cast csess_Hk2…
```

`204`. The session opens nothing after it.

**Example: the phone stops the cast.** Signed in, for every session of the
person's, or with `?item=` for those of one title:

```http
DELETE /api/v1/me/cast-sessions?item=2b0c…
Authorization: Bearer <the phone's access token>
```

`204`. Each of those sessions ends, and a pass for the same not brought yet
is used up: the TV's next request is `401 cast_session_invalid`. Another
account's sessions go on.

**Upstream.** chino-stream and katalog-manager know no cast session. A
session's media request goes to them with an upstream pass of chino-api's,
signed with `STREAM_SIGNING_KEY` like a stream token:

- its user part is `<sender>;cast=<session number>;item=<title id><the
  sender's marks>`: the item mark right after the session, the sender's
  rights after it, the cap last, as chino-stream's README spells it under
  "Stream passes". chino-stream answers the pass for that title alone, its
  subtitles and fonts among it, and `403` for any other;
- it goes to chino-stream in the header `Authorization: Stream <pass>`, and
  nothing in `?stream=`; to katalog-manager, for the title's `poster` and
  `backdrop`, in `?stream=`, the one place it takes a pass;
- nothing of the TV's own goes with it: not its `Authorization`, not a
  `stream` or `token` in its query (by their names as the query decodes
  them, `%73tream` among them); the rest of the query goes on as it is;
- it is minted for a window of 5 minutes and runs out at the end of the
  window after it (5 to 10 minutes), or with the session where that is
  sooner: every request of a session within one window has the same pass,
  and a session that ended gets none, so the last one runs out within 10
  minutes;
- chino-api takes no such pass on its own routes.

With the pass in the header, chino-stream writes it into no answer: not the
addresses of a playlist, not `/info`, not a header. What chino-api still does
to an answer is decided by its route, never by the type upstream gives it:

| Routes under `/api/v1/cast/items/{id}/` and `/api/v1/cast/play/` | Kind | What reaches the TV |
|---|---|---|
| `play/info`, `play/master.m3u8`, every `index.m3u8`, `playlist.m3u8` and `iframes.m3u8`, `sN/seg-N.vtt`, `trickplay/thumbnails.vtt`, `subtitles/{n}.vtt`, `subs/{id}.ass`, and `subs/{id}.vtt` of a text subtitle | text | always held (8 MiB at most) and cleaned of the pass, whatever its type; asked for whole |
| the segments (`….m4s`), the init segments (`init.mp4`), `trickplay/sprite-N.jpg` | media bytes | a video's, an audio track's (not a playlist's) or a picture's bytes as they come, unread, of any size, the TV's `Range` passed on; any other type held and cleaned as text |
| `subs/{id}.vtt` of a bitmap subtitle (PGS, VobSub, DVB), `fonts/{id}.{ext}` | file bytes | the file as it comes, unread, of any size, when it is of its own types (`application/pgs`, `application/x-vobsub`, `application/dvb-subtitles`; a font type or `application/octet-stream`); any other type held and cleaned as text; asked for whole |
| `subs/{id}.sub`, a VobSub subtitle's pictures | file bytes | the file as it comes, unread, of any size, when it is `application/octet-stream`, as chino-stream serves it; any other type held and cleaned as text; asked for whole |
| `poster`, `backdrop` (katalog-manager's) | picture | a picture's bytes as they come, watched for the pass, which went there in `?stream=`; any other type held and cleaned as text; asked for whole |

- Which of a title's subtitles is a bitmap's is what the catalog recorded
  for its format (`pgs`, `vobsub`, `dvb`) when the pass was made, and the
  session keeps it; what upstream says of an answer does not change it.
- Media and file bytes are not read: they go to the TV as chino-stream sends
  them, with no copy and nothing held back.
- A picture is watched: its last few bytes are held back until the next are
  seen, and one found to hold any piece of the pass is `502`, or cut off
  where bytes of it went out, before that piece.
- An answer that would go as it comes but comes with a `Content-Encoding`
  (other than `identity`) is `502`: it can't be read, and nothing of it goes
  to the TV.
- A held answer that is a part (`206`, a `Content-Range`,
  `multipart/byteranges`), compressed, longer than 8 MiB, or holding the pass
  in a form the cleaning can't take out (percent-encoded, character by
  character among them) is answered `502`, and nothing of it goes to the TV.
- No response header holds the upstream pass: a header that holds a piece
  of it, as it is or percent-encoded, is dropped.
- Upstream's `401`, a refusal of chino-api's own pass, is `502 playback
  unavailable` to the TV: the TV's session is not what was refused, and it
  goes on.
- Each answer refused or cut off, and each one the pass was taken out of, is
  logged on one line with its route and the session's number, never the
  pass, and counted: `chino_api_cast_answers_refused_total` by route and
  `reason` (`pass`, `pass_cut`, `part`, `encoded`, `too_long`,
  `upstream_refused`), and `chino_api_cast_pass_cleaned_total` by route and
  where (`body`, `header`). With chino-stream as it is, each is a fault
  upstream.
- The TV's `Range` goes upstream only on the routes of media bytes;
  `If-Range` goes upstream on none. Every other route answers with the whole
  file, without `Accept-Ranges`.
- The path parameters that go upstream take only the shapes chino-stream
  serves: a rung is `high`, `medium`, `low`, `copy`, `video`, `audiocopyN` or
  `surroundN`, a stream index digits; anything else is `404`, and nothing
  goes upstream.
- The session is checked once a request: an answer under way when casting
  stops goes on to its end.
- The upstream pass's 5 to 10 minutes are counted by chino-api's clock and
  checked by chino-stream's: a clock of chino-stream's ahead by more than a
  few minutes makes its requests fail late in each window, as `401`s
  upstream (`502` to the TV).
- A chino-stream older than the header pass refuses every request of a cast
  session, `401` upstream and `502` to the TV, until one that takes it
  serves: the two are released together, chino-stream rolled first, then
  chino-api.
- katalog-manager does not read the item mark: the pass it gets opens any
  title's pictures there, for its 5 to 10 minutes.

Every answer under `/api/v1/cast/` is `Cache-Control: private` (`no-store`
where it carries a credential), upstream's `public` replaced, and
`X-Content-Type-Options: nosniff`: the addresses carry no credential, so no
shared cache may keep them.

The TV never holds a credential that opens more than its title.

### When something fails

What failed is logged on the server, once, on one line: the request's
method and route (its path, quoted, where it has none), and the error's text
with its credentials blanked out (a URL's userinfo and every query value,
a search's words among them, and a fragment's; `Basic` and `Bearer`
credentials; credential headers quoted in text, as `Name: value`,
`name=value` or `name = value`: `Authorization` and `Proxy-Authorization`
as HTTP writes them to the value's end, and in any other case where what
follows the name has a value's shape, so that prose naming one stays, and
every pair of a cookie line, one with a space in it too; the JSON fields
`token`, `access_token`, `accessToken`, `refresh_token`, `refreshToken`,
`id_token`, `idToken`, `stream_token`, `jwt`, `session`, `password`,
`secret`, `client_secret`, `clientSecret`, `api_key`, `apikey`, and those
named for the headers, `authorization`, `proxy-authorization`, `cookie`,
`set-cookie`, `x-account-deletion-token` and `x-api-key`), its control
characters escaped and cut to 256 bytes. The lines of a notice's change,
the subtitle languages and a bug report's screenshot and fingerprint are at
`WARN`, those of account deletion at `ERROR` (`WARN` where portal-api is
asked once more); a viewer gone before the answer is no failure, at `INFO`.
The caller gets a fixed line that says what it cannot have, never the
error's text.

- katalog-api failing a route answers `502` `catalog unavailable`, as plain
  text; the lists (`GET /api/v1/items`) and search answer it as their code,
  `{"product": "chino", "error": "catalog unavailable", "detail": "the
  catalog could not be read"}`.
- An upstream the media routes forward to that does not answer: `502`
  `playback unavailable` (chino-stream) or `artwork unavailable`
  (katalog-manager's artwork, portraits too). Its error answer keeps its
  status and is answered a line of chino-api's own, as plain text: the same
  line for `500` or more, the status's words (`Not Found`) below; of its
  headers only `Retry-After` (seconds or an HTTP date) and `Content-Range`
  (`bytes …/…`) go on, and the first bytes of an answer of `500` or more
  are logged, but for a `503` with a `Retry-After` (busy: a player asks
  again). An answer below `400` goes on with its body and, of its headers,
  `Content-Type`, `Content-Length`, `Content-Encoding`, `Content-Range`,
  `Accept-Ranges`, `Cache-Control`, `Expires`, `ETag`, `Last-Modified`,
  `Vary` and `Retry-After`, with `X-Content-Type-Options: nosniff`. Its
  `Content-Type` goes on only as a type the media routes serve: video,
  audio, fonts, images but SVG, the playlists
  (`application/vnd.apple.mpegurl`, `application/x-mpegurl`), `text/vtt`,
  the subtitle formats (`text/x-ssa`, `application/pgs`,
  `application/x-vobsub`, `application/dvb-subtitles`), `text/plain`,
  `application/json`, `application/octet-stream` and `multipart/byteranges`,
  never one of `+xml`; of its parameters only a `charset` of `utf-8` and the
  `boundary` of `multipart/byteranges`. Any other type, or none, goes on as
  `application/octet-stream`. An answer the upstream breaks off is logged;
  where nothing of it has gone out yet it is `502` with the upstream's line,
  and where bytes of it have the caller's is cut off too, never ended as if
  whole. No upstream's redirect is followed: here a `3xx` goes on as its
  status, without its `Location`; on the other routes it is a failure, as
  any status the call does not take, but for an admin's packaging, whose
  answer goes on as katalog-manager gives it, but for a redirect's
  `Location`. A capped viewer's Zap feed or
  packaged ids that are not their list, that chino-stream breaks off, or
  that are longer than the 8 MiB held of them to be filtered, are `502`
  `playback unavailable`. An admin's packaging that
  katalog-manager does not answer: `502` `packaging unavailable`.
- A bug report the tracker (OpenProject or GitLab) does not take: `502` `bug reports unavailable`.
- portal-api failing account deletion or a notice's change is answered as
  [Deleting an account](#deleting-an-account) and [Notices](#notices) say;
  its refusal of a deletion (`409`) is a code where portal-api names the case,
  and else carries its `message` for the person.
- A bearer that does not verify (expired, not signed by `OIDC_ISSUER`'s
  keys, malformed) is `401` `invalid token`, and one made for another
  audience than `OIDC_AUDIENCE` `401`
  `{"error": "token_audience", "detail": "invalid token: wrong audience"}`
  (change 16.C24). The first is plain text. Where `OIDC_ISSUER` does not answer its sign-in discovery
  (within 10 seconds) a bearer is `503` `oidc provider unavailable`. A
  discovery that failed is not kept: a bearer a second after it has it
  asked again, one in between is answered the failure at once, and the
  failure is logged at most once a minute. A fetch of the issuer's keys
  ends after 10 seconds too, and the next bearer has them asked for again.
  A write for an account whose deletion has begun is `401`
  `{"error": "account_deleted", "detail": "…"}`, and one that waited for
  that deletion to end more than 3 seconds `503` `account busy`, as plain
  text, with `Retry-After: 5` ([Deleting an account](#deleting-an-account)).
- A route that answers its read or write of the database failing answers
  `500` `database error`, as plain text, whatever the error. Account
  deletion answers its own: `DELETE /api/v1/me` `500`
  `{"error": "data_not_deleted", "message": …}`, and
  `DELETE /api/v1/admin/accounts/{sub}/data` `500` `the data could not be
  deleted`. Where a read of it only adds to an answer, a failure leaves that
  out and the route answers as without it: the viewer's `watched_at` on the
  titles a route lists; the episode last watched that
  `GET /api/v1/series/{id}/next-episode` goes on from without `after` (it
  answers the first episode then); on Continue Watching, which episodes
  after a finished one are watched, and the next one's resume point. A bug
  report whose fingerprint cannot be kept is filed all the same.
- A request whose viewer goes before the database or an upstream has
  answered is answered as one that failed, its status and its line, and is
  logged once as the viewer having gone before the answer.

## Local development

```bash
go run ./cmd/server
# in another shell
curl -sS http://localhost:8080/api/healthz
```

Disable OIDC for local poking:

```bash
OIDC_ENABLED=false go run ./cmd/server
curl -sS http://localhost:8080/api/v1/items
```

Where a client cannot set an `Authorization` header (an `<img>` or `<video>`
URL, `sendBeacon`, an `EventSource`), it authenticates with `?stream=<token>`,
a stream token from `POST /api/v1/me/stream-token`. The bearer in the URL
(`?token=`) is deprecated: it is still accepted in this release and goes in
the next. The request log shows credential values as `REDACTED`.


When `PG_URL` is empty, progress and telemetry endpoints answer gracefully but
do not persist — keeps local dev simple — and `features.watchlist_kinds` is
`false`, as the account keeps no settings then ([how a failing database
is answered](#when-something-fails)). When `OPENPROJECT_TOKEN` is empty the
feedback endpoint answers 503 `{"error": "feedback_off", "detail": "…"}` and
clients keep the feature off: `GET /api/config`
says so in `features.feedback` (`true` only with a token), so a client can hide
its bug-report entry points before anyone tries. With `FEEDBACK_KIND` `gitlab`
a report is an issue in the GitLab project `FEEDBACK_PROJECT` (its path or id)
at `OPENPROJECT_URL`, filed with `OPENPROJECT_TOKEN`, a project access token:
the work package's subject and text, and the labels `report`, the app (`web`,
`mobile`, `tv`) and the way it came (`manual`, `error`, `crash`, `player`);
the screenshot is then uploaded to the project and shown in the issue's first
note. What the app sends is written so that GitLab acts on none of it: the
person's words are a quote, an automatic report's text a fenced quote, values
one line, `@` broken by a zero-width space, and `\`, `!`, `[`, `]`, `<` and
`&` escaped, so that no quick action runs, nobody is mentioned (`&#64;` is an
`@` too) and no outside image shows. The title, which GitLab does not read as
markdown, is one line with a zero-width space after `@` and `&`. The answer has the issue's number and an empty `url`. A
recurrence joins its ticket only in the tracker it was filed in (the row's
`tracker`: `openproject`, as for every row of before, or a hash of the
GitLab's address and project), so after a switch the same failure opens a new
ticket. In GitLab it joins its issue only in the project it was filed in: the
row keeps the project's numeric id, as GitLab answered the new issue
(migration 010), and a recurrence asks GitLab for the id of the project at the
path first. A project deleted and made again at the same path has another id,
and starts its issue numbers again, so there the same failure opens a new
issue instead of a note on another report's; so does a row of before, which
keeps no id. The screenshot and every note go to the project by its id. A
GitLab that refuses the token or the project (401, 403 or 404 on a new issue
or on the project's id, 401 or 403 on a note) is logged at ERROR, once a
minute at most. A `FEEDBACK_KIND` that
is neither `openproject` nor `gitlab`, or `gitlab` without its address,
project or token, or with an address that is not https (http only on
localhost), names a user, a query or a fragment, or ends in `/api/v4`, or a
project that begins or ends with `/`, takes no reports, and chino-api logs why
once when it starts, naming the keys and never their values.

`features.downloads` says whether a client may offer downloads, a packaged
title kept on a phone to play without a connection: `true` unless
`DOWNLOADS_ENABLED` is `false` (or `0`, `no`, `off`). A download is fetched from
the playback routes, as a stream is, so the switch changes nothing else on the
server; a client offers no download while it is `false`.

`features.extensions` says whether the platform serves the apps what its addons
add to them: portal-api's `GET /api/portal/contributions/chino` and the routes
under it, which a portal-api of the same release serves. `true` unless
`EXTENSIONS_ENABLED` is `false` (or `0`, `no`, `off`); a client asks nothing of
those routes while it is `false`.

`oidcRedirectUris.mobile` names the redirect URIs registered for the phone app's
client (`oidcClientId.mobile`): those of `OIDC_REDIRECT_URIS_MOBILE`, and no field
where it names none. An identity provider takes the exact string only, so a phone
app signs in through its own, its app id and `:/oauth/callback`, where it is named
here, and else through `cloud.nalet.chino:/oauth/callback`. Register a URI with the
provider first, and name it here after.

## Configuration

Configured entirely through environment variables (see `internal/config`).
An upstream's base address (`KATALOG_BASE_URL`, `STREAM_BASE_URL`,
`ARTWORK_BASE_URL`, `KATALOG_MANAGER_URL`, `PORTAL_BASE_URL`,
`OPENPROJECT_URL`) is read without the slashes it ends in.

| Var | Purpose |
|---|---|
| `ADDR` | listen address (default `:8080`) |
| `OIDC_ISSUER` / `OIDC_AUDIENCE` / `OIDC_ENABLED` | OIDC JWT validation |
| `OIDC_REDIRECT_URIS_MOBILE` | the redirect URIs registered for the phone app's client, separated by commas (`/api/config`'s `oidcRedirectUris.mobile`; empty by default, and the field is left out) |
| `KATALOG_BASE_URL` | catalog metadata service |
| `STREAM_BASE_URL` | chino-stream (HLS / trickplay / play info) |
| `ARTWORK_BASE_URL` | katalog-manager, for artwork |
| `KATALOG_MANAGER_URL` | katalog-manager, where the admin packaging routes go with the admin's bearer and the subtitle languages are asked for with the viewer's, and which is told how many people say a title is the wrong one (default `http://katalog-manager-api`; `ANALYZER_BASE_URL`, its former name, is read when it is unset) |
| `PG_URL` | Postgres URL for user-state (optional) |
| `PG_LISTEN_URL` | a direct address of the same database, where `PG_URL` is a pooler's that hands connections out by transaction ([a person's own devices](#a-persons-own-devices); default `PG_URL`) |
| `ADMIN_ROLE` | the realm role (`realm_access.roles` of the access token) that opens `/api/v1/admin/*` (default `zaentrum-admin`, as katalog-manager and the portal) |
| `ADDON_ROLE` | the realm role an addon's account carries, which is no person's ([the wrong movie](#the-wrong-movie); default `zaentrum-addon`, as katalog-manager and the portal) |
| `ADMIN_SUBJECTS` | deprecated: comma-separated OIDC `sub` values let through `/api/v1/admin/*` besides the role; empty by default, and it goes in a coming release |
| `OPENPROJECT_URL` / `OPENPROJECT_TOKEN` / `OPENPROJECT_PROJECT_ID` / `OPENPROJECT_BUG_TYPE_ID` | feedback pipeline (optional); the URL and the token are the GitLab's too, with `FEEDBACK_KIND` `gitlab` |
| `FEEDBACK_KIND` / `FEEDBACK_PROJECT` | the tracker reports go into: `openproject` (or empty) or `gitlab`, and the GitLab project's path or id (optional) |
| `DOWNLOADS_ENABLED` | whether `/api/config` lets the apps offer downloads (`features.downloads`; default `true`) |
| `EXTENSIONS_ENABLED` | whether `/api/config` says the platform serves what its addons add to the apps (`features.extensions`; default `true`, as a portal-api of the same release serves it) |
| `STREAM_SIGNING_KEY` | shared HMAC secret for signed `?stream=` URLs, base64, at least 16 bytes (optional: unset, a key of this process's own — [stream tokens](#stream-tokens) — and [the wrong movie](#the-wrong-movie) is off) |
| `ACCOUNT_DELETION_TOKEN` | the token chino-api and portal-api delete an account with (Secret `zaentrum-people`, key `deletion-token`, on the platform); empty: `DELETE /api/v1/me` answers 501 |
| `PORTAL_BASE_URL` | portal-api, for addon slots, notices and account deletion (default `http://portal-api`) |

## Layout

```
cmd/server/main.go                  process entry
internal/config/                    env wiring
internal/http/router.go             chi router + middleware
internal/http/openapi.{go,yaml}     embedded OpenAPI spec
internal/http/                      browse / watchlists / progress / feedback / ... handlers
internal/auth/                      Bearer JWT verifier + stream-token middleware
internal/katalog/                   catalog + people read clients
internal/store/                     Postgres store + SQL migrations
internal/openproject/               minimal OpenProject client (feedback)
internal/gitlab/                    minimal GitLab client (feedback into a project's issues)
internal/wrongcounts/               how many people say a title is the wrong one, told to katalog-manager
internal/metrics/                   Prometheus surface
k8s/                                sample Deployment / Service / Route / ServiceMonitor / Dashboard
Dockerfile                          distroless multi-stage build
```

## Build the container

```bash
docker build -t zaentrum/chino-api .
```

The `k8s/` manifests are samples. Build and push the image to your own registry,
adjust the env values and hostnames for your environment, and deploy.

## License

[MPL-2.0](LICENSE).
