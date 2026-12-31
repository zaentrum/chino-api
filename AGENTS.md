# chino-api

chino-api is the backend of the chino apps: the web, mobile and TV clients
call it, at `/api` of the platform's address, for browsing, search, a title's
detail and playback, Continue Watching, watchlists, progress, notices and bug
reports. It reads the catalog from katalog-api, proxies playback, subtitles
and fonts to chino-stream, and asks katalog-manager for artwork, the subtitle
languages and an admin's packaging, and portal-api for notices, account
deletion and whether a deleted account is gone. It keeps what is the viewer's own (progress, watch history,
watchlists, likes) and the play sessions of the players in PostgreSQL, mints
the stream tokens chino-stream and katalog-manager check, and counts the players' telemetry for Prometheus.
How a change is proposed and what a pull request has to pass is in the
[guide to contributing](https://github.com/zaentrum/.github/blob/main/CONTRIBUTING.md);
what may be built is in [building from the specification](https://github.com/zaentrum/zaentrum/blob/main/AGENTS.md).

## Build

```sh
go build ./...
docker build -t chino-api .
```

It needs Go 1.24 (`go.mod`). The image builds a static Linux amd64 binary in
`golang:1.24-alpine` and runs it on `gcr.io/distroless/static-debian12:nonroot`
as a non-root user, on port 8080. `--build-arg BASE=<registry>/library/` pulls
the build image from a mirror; the runtime image is the same whatever `BASE`
says.

## Test

```sh
go vet ./...
CHINO_API_TEST_DATABASE_URL='postgres://postgres@127.0.0.1:5432/postgres?sslmode=disable' go test -race ./...
```

The workflow `.github/workflows/build.yml` runs `go build ./...`,
`go vet ./...` and `go test -race ./...` on every pull request and on main, with a
throwaway PostgreSQL 16 for the tests that need one. The tests
of what chino-api keeps (progress, watched, finished titles, Continue
Watching, the audio and subtitles picked, a show's watched mark, account deletion, its later end and the writes refused after it, a capped viewer's
lists, those of a viewer limited to some libraries, the account's settings, a
database error's answer, lists by kind, a
report joining its GitLab issue, a report's tracker, the account lock, cast
passes and sessions, play sessions, streams at once, an admin's streams, the
count of accounts that are gone and the deletion of one's data, the
connections' time zone, watch counts, the most watched sorts, the most watched
history, the watched marks of a collection's titles, a cast at the
collections, a list's number without the titles that are gone, a renamed
list's number, a person's own devices, moving a stream, the words that a title
is the wrong one: 416 of the 735)
need a PostgreSQL in which they may
create and drop schemas, named by
`CHINO_API_TEST_DATABASE_URL`; each works in a schema of its own and drops it.
The two of the time zone make a database of their own, in Europe/Zurich, and
drop it, so the URL's role has to be allowed to create databases.
Without it they are skipped, and where `CI` is set (GitHub's runners set it)
they fail, so that the workflow cannot pass without them. Every other
service is a fake the tests start with `httptest`: katalog-api,
chino-stream, katalog-manager, portal-api, OpenProject, GitLab and the OIDC
issuer.

## Run it

```sh
OIDC_ENABLED=false KATALOG_BASE_URL=http://localhost:8081 \
  STREAM_BASE_URL=http://localhost:8082 ARTWORK_BASE_URL=http://localhost:8083 \
  KATALOG_MANAGER_URL=http://localhost:8083 PORTAL_BASE_URL=http://localhost:8084 \
  go run ./cmd/server
curl -fsS http://localhost:8080/api/config
```

It listens on `ADDR` (`:8080`). The upstreams' default URLs name one
installation's services, so a local run sets each; here katalog-api,
chino-stream and katalog-manager run on this machine (their `AGENTS.md` say
how) and portal-api does not. `OIDC_ENABLED=false` lets a request through
without a bearer: `/api/config`, the play routes and the subtitle languages
(from a katalog-manager with `AUTH_DISABLED=true`) then answer, the catalog
routes answer 502 (katalog-api asks for a bearer of its issuer on its catalog
routes and on `/api/v1/holdings`), and `/api/v1/me` 401. With it on, a bearer of `OIDC_ISSUER` for
`OIDC_AUDIENCE` (`chino-web`) is checked and passed on upstream. `PG_URL` names the database for what chino-api keeps (it applies its
migrations at start); empty, progress and telemetry answer and keep nothing.
`STREAM_SIGNING_KEY` (base64, at least 16 bytes) is the key chino-stream and
katalog-manager check its stream tokens with, and the one that how many people
say a title is the wrong one is signed with for `KATALOG_MANAGER_URL`; without it
`features.wrongTitle` stays false. `KAFKA_BROKERS` feeds
`/api/v1/events`, which sends heartbeats only without it; `OPENPROJECT_TOKEN`
turns bug reports on, into OpenProject, or with `FEEDBACK_KIND=gitlab`,
`OPENPROJECT_URL` and `FEEDBACK_PROJECT` into a GitLab project's issues. There is no mock server and no recorded answers. The
reference demo runs chino-api at `/api` of its address with its upstreams
inside its cluster ([how it is deployed](https://github.com/zaentrum/zaentrum/blob/main/docs/reference-demo.md)).

## What the tests leave unchecked

- The Kafka tail behind `/api/v1/events`: no test publishes through the
  broker or reads a topic. Tested are the topics' names, the wait for a topic,
  a message made into a note, and that the handler opens with `: connected`.
- Bug reports: four tests post one to `POST /api/v1/feedback`, against a
  fake OpenProject that fails it, one that redirects it, and two that file
  it and fail its screenshot; the OpenProject client (`internal/openproject`)
  has no test of its own, and no test makes OpenProject's work package join
  a recurrence. Against a fake GitLab, the `16C26` tests file a report with
  its screenshot and without it, fail it, redirect it, refuse its token or
  project, limit it, write what the app sends so that GitLab acts on none of
  it, join a recurrence to its issue, and open a new issue for a failure filed
  in OpenProject or another GitLab project before, or in a project made again
  at the same path (`TestARecurrenceJoinsItsIssueOnlyInTheProjectItWasFiledIn`); the GitLab client
  (`internal/gitlab`) is tested only through them, and never against a real
  GitLab's answers. Whether a real GitLab runs no quick action and mentions
  nobody in what they send is not checked: the tests hold only the text. No test fails the database where a report's
  fingerprint is kept: that line's level (`WARN`) is unchecked.
- A person's own deletion that is ended later (`Test64…`): portal-api is a
  fake that answers `GET /api/portal/accounts/{sub}`, never a real one with an
  identity provider behind it; the commit fails by a trigger in the database;
  no test waits the minute between two looks, the 10 minutes or the hour: the
  tests move the times the database keeps.
- The count of accounts that are gone (`GET /api/v1/admin/accounts/gone`):
  the same fake portal-api; it was never run on a restored database or against
  a real identity provider. No test waits its 100 seconds, and two replicas
  are two requests to one router on one database. The same holds for deleting
  the data of one of them (`DELETE /api/v1/admin/accounts/{sub}/gone`).
- The capability descriptor (`internal/http/capability.json`): the tests hold
  its calls to the router and what it shows to the answers; no test runs `zae`
  or portal-api on it.
- Named watchlists: one test runs the routes that create and rename one
  (`POST /api/v1/me/watchlists`, `PATCH /api/v1/me/watchlists/{listId}`) for
  their refusals, and `Test101…` renames the default list and reads the
  answer's name and number; that a rename keeps the rest, and deleting one
  (`DELETE` of the same route), have no test.
- A real identity provider: the tests' issuer is a fake. That its tokens
  carry `auth_time`, and a renewed one the time of the sign-in it goes back
  to, which the account lock's fresh sign-in rests on, is unchecked here;
  so is that they carry `name` and the five rights with the types the tests
  give them.
- The account lock's 15 minutes: no test waits them; the tests move the time
  the database keeps.
- `internal/http/openapi.yaml`, served at `/api/openapi.yaml`: no test
  compares it with the routes; one checks that it lists the settings
  store's codes and the lists' `kind` and `include`, one that its
  `AppConfig` has the fields `/api/config` answers, `features` among them,
  and no other, one that it names the collection routes and a title's
  `collections`, and one the statuses of the picture routes of collections
  and people.
- Casting (`/api/v1/cast/`): the upstream is a fake that takes the session's
  pass in `Authorization: Stream` as chino-stream does since e36d558b,
  writing it into no answer and refusing another title `403`, with a copy of
  chino-stream's verifier (`cast_stream_test.go`), and katalog-manager's
  pictures in `?stream=`; the pass a session's request goes upstream with is
  also recorded (`recordedCastPass`), and was checked against chino-stream's
  own verifier out of this tree. That a real chino-stream and
  katalog-manager answer every request of a session so, and that the Android
  TV app's player sends the `Cast` header on its segment requests, are
  unchecked. What is still read: a text answer and every header, cleaned of
  the pass as it is and refused where it holds it percent-encoded (a copy
  encoded otherwise, base64 among them, would not be found), and a picture,
  watched for the pass whole in one answer. Media and file bytes are not
  read: a pass in them would reach the TV.
- Play sessions (`/api/v1/play/sessions`): no test waits the 90 seconds, the
  6 hours or the day; the tests move the times the database keeps, and a
  clock set back is played the same way. Two replicas are two routers on one
  database, in one process. That a session's pass plays from a real
  chino-stream was checked with its own verifier out of this tree; here it is
  a copy of it. No player that opens a session is tested here, and none that
  lists the streams of a refusal and ends one.
- A person's own devices (`Test14C11…`, `Test14C12…`): the instances are
  servers of one process on one database, and the test of the 10 seconds after
  a connection waits them; every other time is moved in the database. A pooler
  is played by a connection that listens elsewhere: no test runs a real one. No
  proxy stands between an app and the server. Of an app that vanishes without
  closing its connection a test reads the time the system was given for it, on
  Linux alone (`server_linux_test.go`); none pulls a plug. No app of the tests
  keeps the server's clock and drops an ask by its `until`: they check the
  times that are sent. That a machine's clock is not the database's is played
  by telling the hub so (`internal/devices/asks_test.go`). No test waits the 20
  seconds of a start or of a comment, or asks a real player.
- Moving a stream (`Test14C13…`): the two instances are servers of one process
  on one database, and no player hands over: the tests' devices answer what a
  player would. The 20 seconds are moved in the database; the 2 seconds of a
  silent device are waited. An instance that ends in the middle of a take is
  played by its first step alone, and an earlier chino-api by the statements it
  writes. The storm runs 5 seconds; `CHINO_API_STORM=60s` runs it longer. A
  look that comes while a take's first step writes meets a transaction that
  plays it, and the dump behind which the migration gives up is a lock on the
  table. No app and no real player moves a stream.
- The most watched sorts (`Test5C23…`): katalog-api is a fake that takes the
  POST or answers it 405; no test runs a real one behind chino-api, and none
  times a ranking.
- The most watched history (`Test16C32…`): katalog-api is a fake that ranks
  as its 5.C23 does, saying the last viewings or, as an older one, not; never a
  real one. No test times it over a long history.
- Collections (`TestLC15…`): katalog-api and katalog-manager are fakes, so
  who is given a collection and its pictures is theirs and not tested here; no
  test runs a real one behind chino-api, and none times a title's detail with
  its collections.
- "This is the wrong movie" (`Test6C32…`): katalog-api and katalog-manager are
  one fake that does with a title's match, its answers and the numbers what
  theirs do. The model of 300 rounds
  (`Test6C32TheCatalogsNumberIsHowManySayIt`) takes another catalog where a file
  beside the tests sets `newRealCatalog`; it was run so on the two real servers
  out of this tree. Two instances are two routers and senders of one process. A
  database put back to an earlier state is its tables written anew from a copy, no
  restore of a real backup; that a match and its revision come again after one
  cannot be told from the match before. No
  test waits the minute, the hour, the 10 minutes, the catalog's day or the 30
  days: they move the times the database keeps, or give the sender and the sweep
  shorter ones. The access log of a proxy in front of chino-api is
  the installation's own, and is not looked at.
- The process's start (`cmd/server`) has no test, the hourly sweeps it starts
  among it, of the cast passes and sessions (`store.SweepCast` itself has
  one) and of the play sessions (`store.SweepPlaySessions` has one).
