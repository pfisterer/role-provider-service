# Role Provider Service

## Why

Every service that makes an access decision needs the same answer: *which groups
does this person belong to?* And every service tends to answer it for itself — one
reads an LDAP directly, another keeps a hardcoded list of admins, a third parses a
CSV somebody exported last semester. The result is not just duplicated work but
duplicated *truth*: the same person is in a group according to one service and not
according to another, and nobody can say which is right.

Group membership is also more than a flat list. "All students of DHBW Mannheim" is
a rule, not an enumeration; "the department admins" is a group that contains other
groups. Services that model membership as a list of addresses either grow their own
half-implementation of that or ask people to maintain the same list twice.

So this service answers that one question for everybody, from sources that can be
kept current, and returns the answer in a form callers can use without
interpretation.

## What it does

A **Zanzibar-style tuple store** with a small HTTP API:

- **Groups** carry a token (`group:dept_cs_faculty`), a display name and a
  description — the last two matter because humans pick groups from search results.
- **Kinds** say what a group is — `kurs`, `studiengang`, `fakultaet`, `studiendekanat`, `standort`, `hochschule` — so a consumer reads it from the group, not from its name. The vocabulary is configured (`GROUP_KINDS`, that list by default) and checked: an import or API call naming any other kind is refused, a misspelt `studiengnag` is not silently "none". A sync source says the kind of its groups (CSV column `kind`, `kind` in the Keycloak mapping) on every run, so a run without one clears it; admins set it on local groups (`/v1/manage`, also in the self-service UI). Empty means none. The kind is a search term and comes with every group in `GET /v1/groups`.
- **Members** are users (`user:alice@example.edu`), other **groups** (so groups
  nest, and membership resolves transitively), or **patterns**
  (`*@student.example.edu`), which is how "all students" stays a rule instead of
  50 000 rows.
- **Relations** say what a member is in a group, beyond being in it: a course `wwi23seb` can have a `dozent` and `studierende`. The relations are configured (`GROUP_RELATIONS`), every one implies membership, and a user holding one gets `group:wwi23seb#dozent` in addition to `group:wwi23seb` — so a rule on the plain group token keeps meaning "everyone in the course". A group as member of `wwi23seb#studierende` gives the relation to all of that group's members. A group entered with a relation, `group:wwi23seb-kurs#studierende`, gives it only to the people holding that relation there, through its sub-groups too — so lecturers of a course do not become students of the study programme the course is nested in. A plain `group:wwi23seb-kurs` keeps meaning everyone in it, whatever their relation.
- **Token resolution** is the primary query: given an address, return every token
  that person holds — direct, inherited through nesting, and matched by pattern.
  That single list is what a consuming service checks its rules against.
- **Group search** over name, display name, description, kind and source, so a UI can offer
  "who should manage this?" without exposing the whole directory.
- **User search** by email address only (case-insensitive substring). The store holds no names, so nobody can be looked up by name, and people who are members only through a pattern have no row and are not found.
- **Sync sources** come from the deployment (`SYNC_SOURCES`, see below) and import groups and memberships from **CSV** or **LDIF** files uploaded through the API (`POST /v1/sync/sources/{id}/upload`, with the source's upload token) and keep a per-source log with the last status. A sync replaces every membership that source owns, so a source is always exactly its latest file. The service reads no files from its own disk: a source that still has a `file_path` stored from before syncs only by upload, and the service logs such sources at startup. The database column stays, unused, so an older image still starts on the same database. For the same reason a CSV or LDIF source has no cron `schedule` — a scheduled run would have no content and fail every time — and only the Keycloak source runs on a schedule. A schedule stored on such a source by an older version stays in the database, like the file path, but is not registered: the service names the source in a warning at startup, and the configuration clears it at the next start.
- **A Keycloak source** derives groups from the attributes the identity provider holds about everyone who has signed in, e.g. the bwIDM affiliation — nothing to import by hand (see below).
- **One spelling for every id.** Addresses, group ids and patterns are stored and looked up in lowercase, so `A.B@x` and `a.b@x` are one person; rows written before that are rewritten at startup.

**Group search** reads the query the way search boxes usually do: words are alternatives (`mannheim karlsruhe`), a quoted phrase is required (`"fak technik"`), `UND`, `AND`, `&` or a leading `+` make terms required (`mannheim UND studierende`), and `*` is a wildcard matched against a whole field or word (`stud*`, `*-ma`). Terms compare case-insensitively with umlauts spelled out, so `beschäftigte` finds `beschaeftigte`, and a `group:` prefix is ignored. Besides the groups themselves, every relation someone holds in a group is offered as an entry of its own (`group:standort-ma#beschaeftigte`, described as the group plus `· Rolle: beschaeftigte`), with the relation's name as a search term. An exact ID comes first, then entries matching more terms.

**A group belongs to one source**, and its name is shown with it: `wwi23seb (ZWR)`, `standort-ma (keycloak)`. The source's name is searchable like the group's own fields, so `zwr` lists the groups maintained here. A sync that would write members into a group owned by another source fails, naming the owner, and the API refuses to change a group a sync source maintains. Two sources filling the same name would silently merge two meanings; combining sources on purpose works by referring to the other source's group as a member.

**Sources reserve their names.** A source lists globs of the group ids only it may create (`reserved_names`, e.g. `ad-ma-*`); the Keycloak source reserves the groups its mapping names. No other source and not the API may create a group matching one, so a group made by hand today cannot block a location that signs in tomorrow. A reservation that matches somebody else's existing group is refused.

## Groups maintained here

Most groups are not delivered ready-made by any directory: courses, study programmes, offices are kept by hand. They belong to the **local source**, which exists exactly once, is named by `LOCAL_SOURCE_NAME` (e.g. `ZWR`), is never synced, and owns every group created through the API. A local group nests other groups (of any source), people and patterns like every other group, with relations.

Three kinds of edge hang off a group, and only the first one is membership:

- **Membership** — an entry (`user:`, `group:`, `group:x#relation`, `pattern:`), optionally with a **relation** and an expiry. It is what token resolution follows: the people it reaches hold `group:<id>`, and with a relation also `group:<id>#<relation>` (every relation implies membership).
- **Managers** maintain a group: a person (`user:<email>`), a group (`group:<id>`) or a relation of one (`group:standort-ma#lehrende`). They change members, managers, viewers, display name and description; the kind is for admins, since consumers take a person's course or study programme from it. Managing a group is not being in it: a manager gains none of the group's rights. Creating and deleting groups is for admins (`ADMIN_TOKENS`, e.g. `group:root-admin`), who maintain every local group.
- **Viewers** ("Mitglieder einsehen") may look at a group's members, in the same token forms as managers: its direct entries and everyone it counts in the end, through `/v1/manage`. Nothing else — no change, no history, no search of the directory, and like managers no membership and no token. Unlike managers, viewers can be set on a group of any source, e.g. a course group Dualis or Keycloak brings: on a local group whoever may change the managers changes them, on a sync source's group (which has no managers) only admins do. That is the one thing the API changes on a sync source's group; its members, managers, name and description stay with the sync.

- **Expiry**: an entry may carry `expires_at`. Until then it counts; afterwards it grants nothing anywhere membership is resolved, but stays listed as expired until somebody removes it. Adding it again sets a new date.
- **No cycles**: a group cannot end up containing itself, directly or further down.
- **History**: every change records who made it, for whom an admin acted, and what changed. Changes made by sync sources are in their sync log instead.
- **Taking over a source**: `ADOPT_SOURCES` names CSV/LDIF sources whose groups and memberships pass to the local source at startup, after which the source is deleted — how a CSV maintained by hand becomes groups maintained in the UI, without a moment in which a group is empty. Groups of no source (created through the API before the local source existed, or left by a deleted source) pass to it as well. Both are no-ops once done.

Managers and viewers are kept apart from the tuples (tables `group_managers`, `group_viewers`) precisely because every tuple implies membership. Manager entries count only on local groups, viewer entries on every group, and **reading is passed down**: a manager of a local group, and a viewer of any group, may also read every group nested in it, directly or further down, through any live entry — `group:wwi24` and `group:wwi24#studierende` alike — and of any source, so a course group a sync brings (Dualis, Keycloak) can be read below the local group it was put into. Not up and not sideways, not through an expired entry, and only reading: managing a group lets nobody change the groups nested in it. The walk visits each group once, so a cycle a sync brings ends it. A sync never writes viewer rows: they survive every run, and a group its source no longer names is kept, empty, while a viewer row is set on it or names it — as for managers — so nobody's right vanishes silently; once the last such row is removed, the next run drops the group.

People maintain their groups in the self-service UI, which reaches this service through its own proxy under `/v1/manage`. That part accepts only an ID token of the UI's identity provider (`OIDC_*`) — locally the development sign-in instead (`DEV_AUTH_USER`, see Running it locally) —, never an API token, and the rest of `/v1` accepts no ID token: a person can maintain the groups they manage, look at the members of the groups they may read, and nothing else — resolving anybody's tokens or reading the members of any other group stays with the services. A viewer reaches the groups they may read there too, read-only: the group list (`GET /v1/manage/groups`) holds them next to the groups the caller maintains, each with `editable`, and `GET /v1/manage/me` says `views_any`. A group's detail (`GET /v1/manage/groups/{group}`) lists its direct entries, its managers and its viewers, all as empty lists rather than `null` when there are none, as for every group of a sync source, and says `view_only` when the caller may only look; viewers are added with `POST` and removed with `DELETE …/{group}/viewers` like the managers under `…/managers`. An admin may act on behalf of another person with `X-Act-As`, as in the other services, and then sees and does what that person would; the history records both. Writes a page from another origin makes the browser send are refused. The search for whom to enter (`GET /v1/manage/principals`) finds groups and addresses only for a query of at least 3 characters (after trimming) and returns at most 10 entries per kind, whatever `limit` asks for, so the directory cannot be read out piece by piece through the search box; the service routes `/v1/users` and `/v1/groups` are for API tokens only and keep `MAX_RESPONSE_LIMIT`.

Admins see the sync sources there as well, under `/v1/manage/sources`: list them with type, reserved names, schedule, last sync and whether the deployment configures them (`GET`, field `configured`), look at one (`GET …/{id}`), run a sync of the keycloak source now (`POST …/{id}/sync`) and read a source's sync log (`GET …/{id}/log`, newest first, `limit` up to 100). A CSV or LDIF source syncs only by upload, so a sync on demand is a `422`, as for the local source. Nothing here creates, changes or deletes a source (since 0.15.0; 0.14.0 had `POST`, `PUT` and `DELETE` for CSV and LDIF sources): every source comes from the deployment, see the next section.

Group search is answered from an in-memory snapshot of the group catalog, reloaded on startup, after every sync and after every group edit, with `GROUP_CACHE_REFRESH_SECONDS` only as a backstop — so a type-ahead never costs a database round-trip. Token resolution queries the store directly (a recursive query on Postgres), so a membership change counts on the next request.

### Sources come from the deployment

The local source (`LOCAL_SOURCE_NAME`), the keycloak source (`KEYCLOAK_*`) and the CSV and LDIF sources (`SYNC_SOURCES`) are all defined by the configuration and set up at every start; the self-service UI only shows them. `SYNC_SOURCES` is a JSON list, in the chart `roleProviderService.syncSources`:

```json
[
  {"id": "7a86a42b-1f1b-4660-a4c4-d7fe41d1fb86", "name": "dualis", "type": "csv", "reserved_names": ["dualis-*"]},
  {"name": "ad-ma", "type": "ldif", "dn_email_regexp": "mail=([^,]+)", "group_relation_regexp": "^(?P<group>.+)-(?P<relation>dozent)$", "reserved_names": ["ad-ma-*"]}
]
```

- `name` (required) is shown next to the source's groups and is the key of its upload token in `SOURCE_UPLOAD_TOKENS`: 1 to 64 letters, digits, `.`, `_` or `-`, unique regardless of case. `type` (required) is `csv` or `ldif`. `dn_email_regexp` (LDIF only, required there; its first capture group is the address) and `group_relation_regexp` (LDIF only, optional; named captures `group` and `relation`) are as described under Import formats. `reserved_names` are the globs of group ids only this source may create.
- `id` (optional) pins the source's identity. Its sync server uploads to `/v1/sync/sources/{id}/upload`, and every group and membership of the source points at it, so an existing source should be configured with its id: the start then fails instead of creating a second source if the name and the id ever disagree. Without an id a source is found by its name; a new one gets a random id (shown in the UI) or the configured one.
- At every start a configured source that is missing is created; one that exists keeps its id, groups, memberships, sync status and log, and only settings that differ are written (the log says what changed): a different name with a configured id renames it, and a schedule stored by an older version is cleared, since such a source syncs by upload only. Unknown keys, malformed settings, two sources of one name or id, a source in both `SYNC_SOURCES` and `ADOPT_SOURCES`, a type that differs from the stored one, a configured id whose name belongs to another source, and reserved names matching groups of another source refuse the start, so a mistake shows as a failed rollout and the running pod stays.
- A CSV or LDIF source in the database that `SYNC_SOURCES` does not name is **kept, with a warning** at every start, and the UI marks it as not configured; its upload keeps working. Deleting it automatically would take every membership it brought and with it whatever those memberships authorize, from one line missing in a values file. To remove a source on purpose, list it under `ADOPT_SOURCES`: its groups pass to the local source, where they can be maintained or deleted, and the source is deleted.

Upload tokens stay deployment secrets (`SOURCE_UPLOAD_TOKENS`), issued for the source's name: renaming a source that has one means changing its token entry in the same rollout.

## Import formats

A **CSV** source has one membership per row: `group,member[,description]`. If the first row's first column is `group` or `group_id`, it is a header: it names the columns (`group`, `member`, `description`, `relation`, `kind`, `display_name`, and `name`/`note` for text the import ignores; any other name is an error) and is skipped. A byte-order mark in front of it, as Excel writes one, is ignored. A `relation` column gives each row's relation; rows without one, and files without the column, are plain memberships. A relation that is not configured fails the whole sync, with the reason in the sync log; lines starting with `#` are comments, rows with fewer than two columns are ignored, and a `group:` prefix in the first column is dropped. The member is `user:<email>`, `group:<name>`, `group:<name>#<relation>` or `pattern:<glob>` (`*` matches any run of characters, case-insensitive); a bare value counts as a user if it contains `@` and as a group otherwise. A group member with a relation stands for the people holding that relation in the group, not for everyone in it; the relation must be configured like the one in the `relation` column, and `#member` is the plain group. The optional description belongs to the group, so the last non-empty one wins; the same holds for `display_name` (the name shown for the group; without one a new group shows its id, an existing one keeps its name) and for `kind`, except that two different kinds for one group refuse the file. Description and display name of groups that exist already follow the file too. The kind is the file's to say: a group the file names without a kind loses the one it had, so a file written before the column existed clears the kinds of its groups. Files without the new columns import unchanged otherwise.

```csv
group,member,description,relation
dept_cs_faculty,alice@example.edu,CS faculty members,
dept_cs_admin,group:dept_cs_faculty,,
students,pattern:*@student.example.edu,All students,
wwi23seb,bob@example.edu,Course WWI23SEB,dozent
wwi23seb,group:wwi23seb-kurs,,studierende
wi-programme,group:wwi23seb#studierende,,studierende
wi-programme,group:wwi23seb#dozent,,dozent
```

With kinds and display names, as the Dualis sync writes them:

```csv
group,member,description,relation,kind,display_name
dualis-ma-wwi23seb,anna@example.edu,Kurs MA-WWI23SEB,studierende,kurs,MA-WWI23SEB
dualis-orga-ma-w-wi,group:dualis-ma-wwi23seb#studierende,,studierende,studiengang,Wirtschaftsinformatik (MA-W-WI)
```

An **LDIF** source reads entries whose `objectClass` is `groupOfNames`, `groupOfUniqueNames`, `posixGroup` or `group`. The group name is the first `cn` of the entry's DN, its `description` attribute becomes the group description, and each `member`/`uniqueMember` DN is turned into an address by the source's `dn_email_regexp` (required, first capture group, e.g. `mail=([^,]+)`). DNs the expression does not match are skipped. An optional `group_relation_regexp` turns LDAP groups into relations of another group: it is matched against the CN, and its named captures `group` and `relation` give the target — `^(?P<group>.+)-(?P<relation>dozent)$` makes `cn=wwi23seb-dozent` the `dozent` relation of `wwi23seb`. A CN it does not match stays a plain group, and a relation group's description is not applied to the target group. LDIF carries no kind, so the groups of an LDIF source have none.

### Keycloak

With `KEYCLOAK_REALM_URL` set, the service keeps one source of type `keycloak`, created at startup and read on `KEYCLOAK_SYNC_SCHEDULE` and once right after the start. It reads every enabled user whose e-mail address Keycloak marks as verified (an unverified address may be anybody's, so it gets no groups; the full read counts such users in the sync log's notes) through the admin API with a service account that needs `realm-management/view-users` and nothing else, and turns the values of one attribute, each of the form `<value>@<scope>`, into memberships by the rules in `KEYCLOAK_MAPPING`:

```json
{
  "attribute": "edu_person_affiliation",
  "all_group": {"group": "dhbw", "description": "All locations", "kind": "hochschule"},
  "locations": {"dhbw-mannheim.de": {"group": "standort-ma", "description": "DHBW Mannheim", "kind": "standort"}},
  "roles": {"student": "studierende", "staff": "beschaeftigte", "employee": "beschaeftigte", "faculty": "lehrende"},
  "ignored_scopes": ["kit.edu"],
  "ignored_values": ["member", "affiliate"]
}
```

The scope picks the location's group, the value the relation held there; a user with a known scope but no mapped value is a plain member. `all_group` receives the same relations across all locations. The two tables are independent, so a combination nobody had yet needs no entry. Nothing is guessed: a scope no location names and a value neither mapped nor ignored grant nothing beyond the location, and are listed in the run's `notes` in the sync log with the number of users carrying them. Every relation under `roles` must be in `GROUP_RELATIONS`, and every `kind` (optional, per group) in `GROUP_KINDS`, or the service refuses to start; the kinds are set on every run like the descriptions.

Keycloak creates a user at their first sign-in, and that sign-in asks for their tokens. So a token request for an address the last run did not know reads that one user (at most once per ten minutes per address, with a three-second timeout) and adds their memberships under the Keycloak source, which the next run then owns.

## API

Everything is served under `/v1`, and the service publishes its own OpenAPI description at **`GET /swagger.json`** — that spec is the reference, so it cannot drift from the implementation the way a hand-written endpoint list does.

Three groups of operations exist: reading for the services (a person's tokens — the query consumers actually run —, searching people and groups, a group's members, the relations), the upload of a sync server (`POST /v1/sync/sources/{id}/upload`), and `/v1/manage` for people maintaining groups and admins looking at sources (see above). Groups and memberships change only under `/v1/manage`, sources only in the deployment; the former write routes under `/v1/groups` and `/v1/sync/sources`, the source routes for API tokens and `/v1/admin/health` and `/v1/admin/stats` are gone (`404`) — nothing called them, and `/healthz` and `/readyz` are the health checks. `GET /v1/groups/{token}` is gone too since 0.15.0 (`404`): no service called it; a group's details are in `GET /v1/groups?id=<id>`, its members in `GET /v1/groups/{token}/members`. `GET /v1/groups` with `id` (repeated, `?id=a&id=b`, at most 100) returns exactly those groups with kind, display name, description and source, sorted by id and leaving out ids that do not exist: a consumer passes the `group:` tokens from `/tokens` as they are (`group:` and a `#relation` suffix are accepted) and learns in one call which of them is the person's course, study programme or location. `id` cannot be combined with `q` or `source` (`400`). Every stable GitHub release carries its `swagger.json` as an asset. The self-service UI uses the TypeScript client `@dhbw-cloud/role-provider-client`, built with `make npm-package` and published with `make npm-publish` (a `-test.N` version goes to the `next` dist-tag).

### Go client

Go consumers do not generate a client of their own: this repository publishes it as the module **`github.com/pfisterer/role-provider-service/client`** (package `roleclient`, generated by oapi-codegen v2.6.0 with types and client), a module of its own so that a consumer pulls in the client's few dependencies and none of the server's. Its consumers are openstack-management-api, aiaas-management-api (llm-management-api) and notifications. Before it, openstack-management-api and aiaas-management-api each generated their own copy from a released `swagger.json`, and the copies drifted apart.

```go
import roleclient "github.com/pfisterer/role-provider-service/client"

c, err := roleclient.NewClientWithResponses(baseURL, roleclient.WithHTTPClient(httpClient), roleclient.WithRequestEditorFn(addBearerToken))
```

Its versions are tags of the form `client/vX.Y.Z`, independent of the service's `vX.Y.Z`: `go get github.com/pfisterer/role-provider-service/client@v0.1.0` resolves the tag `client/v0.1.0`. When the API changes, `make client` regenerates `client/` from the spec this commit produces (swag → swagger2openapi → oapi-codegen); commit it together with the change, tag `client/vX.Y.Z` (a new field or operation is a minor version, anything a consumer has to adapt to is a major one) and push the tag, then bump the consumers. The CI job `go-client` fails when `client/` does not match the spec, and builds, tests and scans the module on its own. The TypeScript client is `make ts-client`.

Authentication is by bearer token on everything under `/v1` (only `/`, `/swagger.json`, `/healthz` and `/readyz` are open; `/v1/manage` takes no API token but the ID token of a person signed in at the self-service UI, and API tokens get `401` there), and no API token writes the graph: whoever writes it writes authorization for every consumer, so groups change only under `/v1/manage`, by people signed in, sources only in the deployment, and the one write left for an API token is a sync server's upload into its own source. Write tokens (`API_WRITE_TOKENS`) are gone since 0.14.0; a deployment that still sets the variable starts, with a warning that it can go. A token from `API_TOKENS` reads every route outside `/v1/manage`; consumers should get a resolve token instead (`API_RESOLVE_TOKENS`), which reaches exactly the routes the consuming services call and answers `403` with that list everywhere else:

| Route | Called by |
|---|---|
| `GET /v1/users/{email}/tokens` | dynamic-zones-api, openstack-management-api, llm-management-api (aiaas-management-api), Signavio Auth Helper |
| `GET /v1/groups` (search; lookup by `id`) | openstack-management-api; Signavio Auth Helper (kinds of a person's groups) |
| `GET /v1/users` (search) | openstack-management-api |
| `GET /v1/groups/{token}/members` | openstack-management-api (Keystone group reconciler), notifications (recipients given as groups) |
| `GET /v1/relations` | openstack-management-api |

A resolve token that is also a read token refuses the start, since it would silently be the wider one. A sync server outside the cluster gets an upload token instead (`SOURCE_UPLOAD_TOKENS`, `<source>=<token>`): it may upload to that one source and nothing else, not even read, so losing it neither reveals the graph nor reaches beyond the groups that source owns.

## Running it locally

**Prerequisites:** Go 1.26+ (`go.mod` names the toolchain go1.27.4, which the `go` command fetches), optionally [air](https://github.com/air-verse/air) for live reload. `make generate-docs` installs [swag](https://github.com/swaggo/swag) if it is missing.

```bash
make all     # docs + binary — run once after cloning, the embedded docs are generated
make dev     # live-reload server on :8085, in-memory store
make run     # build + run once
make test
```

The service refuses to start without `API_TOKENS`. Configuration comes from the environment and from a `.env` file in the working directory (git-ignored), whose values override variables already set — so a local `.env` with `API_TOKENS` is enough to start it.

With `DB_TYPE=memory` and `DB_ADD_MOCK_DATA=true` the service starts with a small set of example groups and identities — the same ones the openstack-management-api mock data uses — enough to develop a consumer against without a database or a directory export. For the group pages of the self-service UI the mock data also has local groups that `root.admin@uni.example` maintains (`cloud_lab` with nested `cloud_lab_tutors`, a pattern, a running and an expired membership; `cloud_lab_leads`, `thesis_2026`), one that `faculty@cs.example` maintains through `dept_cs_faculty` (`cs_seminar`), viewers (`cloud_lab_leads` on `cloud_lab`, so `faculty@cs.example` reads it and the synced `staff-cs` in it; `viewer@uni.example`, who maintains nothing, on `thesis_2026` and so the synced `wwi24sea` below it), and two read-only sync sources with nested groups (`Dualis`, CSV: `wwi` → `wwi24sea`, `wwi24seb`; `LDAP`, LDIF: `staff` → `staff-cs`, `staff-bio`).

Locally there is no identity provider, so `/v1/manage` has a development sign-in like dynamic-zones-api and openstack-management-api: with `API_MODE=development` and `DEV_AUTH_USER` set, every `/v1/manage` request without an `Authorization` header is that person, resolved like a verified sign-in (`ADMIN_TOKENS`, `X-Act-As`); a request with a bearer is refused, the rest of `/v1` still wants an API token. The service refuses to start with `DEV_AUTH_USER` outside development mode or together with `OIDC_ISSUER_URL`, and logs a warning at startup while the dev sign-in is on. For the UI's group pages, as the local development environment of all services starts it on :8085 (`API_TOKENS` comes from `.env` there; without one, add e.g. `API_TOKENS=dev-read`):

```sh
API_MODE=development API_BIND=":8085" DB_TYPE=memory DB_ADD_MOCK_DATA=true \
DEV_AUTH_USER=root.admin@uni.example ADMIN_TOKENS=group:root_uni GROUP_RELATIONS=dozent,studierende go run ./cmd
```

`GROUP_RELATIONS` names the relations the mock data's courses carry (`dozent`, `studierende`), so the API accepts them too. The self-service UI reaches `/v1/manage` through its dev server's proxy, same-origin as in production: `GROUPS_BASE_URL=http://localhost:8084/api/groups GROUPS_DEV_UPSTREAM=http://localhost:8085 npm run dev` there forwards `/api/groups/…` to this service.

## Configuration

| Variable | Default | Purpose |
|---|---|---|
| `API_MODE` | `production` | `development` enables debug logging (including response bodies), disables HTTP caching and additionally allows loopback CORS origins |
| `API_BIND` | `:8085` | Listen address |
| `API_TOKENS` | — (required) | Comma-separated bearer tokens allowed to read every route outside `/v1/manage`; for operators (services get resolve tokens) |
| `API_RESOLVE_TOKENS` | — | Comma-separated bearer tokens allowed only the routes consumers call (tokens, group and user search, a group's members, relations); see API |
| `SOURCE_UPLOAD_TOKENS` | — | Comma-separated `<source>=<token>` pairs; each token may only upload to the source of that name |
| `CORS_ALLOWED_ORIGINS` | — | Exact origins allowed for browser access; empty allows none |
| `TRUSTED_PROXIES` | *(empty)* | Reverse proxies (addresses or CIDRs) whose `X-Forwarded-For` is believed for the client IP in the logs (every access log line ends with `from <client>`, rejected tokens log `remote_addr`); empty trusts none, so behind an ingress controller the logs show its pod address. In k3s the pod network, e.g. `10.42.0.0/16` (and `fd00:42::/56` with IPv6) |
| `DB_TYPE` | `memory` | `memory` \| `postgres` |
| `DB_CONNECTION_STRING` | local Postgres DSN | Used when `DB_TYPE=postgres` |
| `DB_ADD_MOCK_DATA` | `false` | Seed example groups and identities, with two sync sources (`Dualis`, CSV, and `LDAP`, LDIF) whose groups carry kinds; without `SYNC_SOURCES` exactly these two are the configured sources, so they are not reported as left over |
| `GROUP_CACHE_REFRESH_SECONDS` | `600` | Backstop interval for reloading the group search snapshot; `<= 0` disables it |
| `GROUP_KINDS` | `hochschule,standort,fakultaet,studiendekanat,studiengang,kurs` | Kinds a group can have, comma-separated; names as for relations. Any other kind is refused by imports, the Keycloak mapping (at startup) and the API; `GET /v1/manage/me` lists them |
| `GROUP_RELATIONS` | *(empty)* | Relations a group can carry besides `member`, comma-separated (e.g. `dozent,studierende`); names are lowercase letters, digits, `-`, `_`. `GET /v1/relations` lists them |
| `KEYCLOAK_REALM_URL` | *(empty)* | Realm issuer URL (`https://…/realms/<name>`); empty disables the Keycloak source |
| `KEYCLOAK_CLIENT_ID` / `KEYCLOAK_CLIENT_SECRET` | — | Service account with `realm-management/view-users` |
| `KEYCLOAK_MAPPING` | — | JSON rules turning attribute values into groups (see Import formats) |
| `KEYCLOAK_SYNC_SCHEDULE` | `*/15 * * * *` | Cron schedule of the full read |
| `LOCAL_SOURCE_NAME` | `local` | Name of the local source, shown next to its groups (e.g. `ZWR`) |
| `SYNC_SOURCES` | *(empty)* | The CSV and LDIF sources, a JSON list (see Sources come from the deployment); created or brought to these settings at startup |
| `ADOPT_SOURCES` | *(empty)* | CSV/LDIF sources whose groups pass to the local source at startup; each is deleted afterwards |
| `ADMIN_TOKENS` | *(empty)* | Tokens that maintain every local group, create and delete groups, and may act on behalf of another person (e.g. `group:root-admin`) |
| `OIDC_ISSUER_URL` / `OIDC_CLIENT_ID` | *(empty)* | Identity provider and audience of the ID tokens `/v1/manage` accepts; empty leaves `/v1/manage` out |
| `OIDC_JWKS_URL` | *(empty)* | The provider's key set; set, nothing is fetched at startup |
| `DEV_AUTH_USER` | *(empty)* | Development sign-in for `/v1/manage`: a request without a bearer is this person. Only with `API_MODE=development` and without `OIDC_ISSUER_URL`, otherwise the service refuses to start |
| `MAX_RESPONSE_LIMIT` | `50` | Cap on results per group or user search |
| `SERVICE_TIMEOUT_SECONDS` | `30` | Per-request timeout |

`memory` loses everything on restart and is for development only; production runs `postgres`.

## Consumers

Who calls what, and with which token, in the DHBW Cloud deployment (dhbw-deployment); every service holds a token of its own:

| Consumer | Reaches it | Token | Calls |
|---|---|---|---|
| [openstack-management-api](https://github.com/pfisterer/openstack-management-api) | in the cluster (Service) | resolve, `ROLE_PROVIDER_API_TOKEN` with `ROLE_PROVIDER=http` | a caller's tokens; group and address search when someone picks who may manage something; a group's resolved members for the Keystone reconciler; relations |
| [dynamic-zones](https://github.com/pfisterer/dynamic-zones) | in the cluster | resolve, `ROLE_PROVIDER_API_TOKEN` | a person's tokens, for group entries in DNS rule and delegation filters |
| notifications | in the cluster | resolve | a group's members, for recipients given as groups |
| [self-service-ui](https://github.com/pfisterer/self-service-ui) | in the cluster, its proxy forwards `/api/groups/*` | the person's ID token (oauth2-proxy) | only `/v1/manage`, the group pages |
| llm-management-api (aiaas-management-api, GPU cluster) | from outside, through the ingress | resolve, `ROLE_PROVIDER_TOKEN` | a person's tokens |
| Signavio Auth Helper (another cluster) | from outside, through the ingress | resolve | a person's tokens; the kinds of their groups (`GET /v1/groups?id=…`) |
| Dualis sync server | from outside, through the ingress | upload token of the source `dualis` | `POST /v1/sync/sources/{id}/upload` |

The read token (`API_TOKENS`, required) is held by no service any more; it is for operators. A sync source's log and status are in the self-service UI (`/v1/manage/sources`, admins).

Keep the service **internal to the cluster** where possible, because it answers questions about people. The chart creates an Ingress by default, for path `/` and therefore every route; `ingress.enabled: false` turns it off. Where callers outside the cluster need it, the DHBW Cloud does not use that Ingress but a Traefik IngressRoute of its own (dhbw-deployment, `templates/ingress/`) behind an IP allowlist that opens exactly `GET /v1/users/{email}/tokens`, `GET /v1/groups` and `POST /v1/sync/sources/{id}/upload`; everything else on that host is a `404` from Traefik, a request from an address outside the allowlist a `403`, an unknown token a `401` from this service. Behind such a proxy, set `TRUSTED_PROXIES` (chart: `roleProviderService.trustedProxies`) to the network it runs in — in k3s the pod network — so the logs name the caller from its `X-Forwarded-For` rather than the proxy's pod; a Traefik allowlist judges the address Traefik itself sees and does not depend on it.

## Deployment

**Normally deployed as part of [cloud-self-service](https://github.com/pfisterer/cloud-self-service)**, the umbrella chart that composes this service with the other three and pins it by version — and a pinned chart version pins its `appVersion`, which pins the image tag. Installing this chart on its own works, but then nothing keeps it in step with the services it talks to.

A Helm chart lives in [`helm-chart/`](helm-chart) (deployment, service, optional ingress and secret, with a `values.schema.json` that fails a bad values file at install time instead of at runtime). Instead of letting the chart create the secret, `roleProviderService.existingSecret` can name one that provides the keys `db-connection-string`, `api-tokens`, optionally `api-resolve-tokens` (values `api.resolveTokens`) and `source-upload-tokens` and, with the Keycloak source enabled, `keycloak-client-secret`. Images go to `ghcr.io/pfisterer/role-provider-service`; `X.Y.Z-test.N` is the staging channel, plain semver production.

The chart is published as an OCI artifact on every push to `main` whose version is not published yet — neither a chart nor an image version is ever overwritten. Stable versions additionally get a Git tag and a GitHub release.

**From push to staging.** Every commit on `main` whose checks are green is published, not only the ones that raise the version: CI builds the image once (tagged `sha-<commit>`), runs the checks in parallel, and after both gives the image a version by retagging, without a second build. If `VERSION` names a version that is not published yet, that is the version (a deliberate release). Otherwise the commit gets an automatic prerelease that sorts right after it: `X.Y.Z-test.N.<run>` after `X.Y.Z-test.N`, or `X.Y.(Z+1)-0.ci.<run>` after a stable `X.Y.Z`; the repository keeps `VERSION` and `Chart.yaml` as they are, the chart is packaged with that version. The umbrella chart `cloud-self-service` picks the newest chart up within five minutes, and staging, which follows `>=0.0.0-0`, runs it about a minute after that, so roughly ten minutes from push to staging without any release commit. Production is unaffected: it pins exact umbrella versions, and a stable umbrella takes stable subcharts only. A commit that only changes the version numbers (`release x.y.z`) reuses the previous commit's image instead of building again. Retention keeps the newest three automatic versions and the newest ten commit images. On `main` the checks (`checks.yml`) run as the first job of the CI workflow, on pull requests by themselves.

**Releasing from this machine.** Waiting for CI is optional: `make bump V=x.y.z`, commit as `release x.y.z`, then `make publish`. It runs the tests (`make test`), builds the image for linux/amd64 (the build stage runs on the building machine and cross-compiles, so an arm64 Mac builds at native speed), pushes the image and the chart to GHCR and only then pushes the commits — well under a minute. CI then publishes the same commit once more under an automatic prerelease (harmless, the same code); Git tags and GitHub releases of stable versions are still made by CI. `make publish` refuses uncommitted changes and a version that is already published, so a registry version is always exactly one commit. It needs `docker login ghcr.io` and `helm registry login ghcr.io` with a token that may write packages.

```sh
helm pull oci://ghcr.io/pfisterer/charts/role-provider-service --version 0.11.7   # the current version is in VERSION
```

Values for this chart go under its chart name in the umbrella:

```yaml
role-provider-service:
  roleProviderService:
    ...
```

## Related projects

- [cloud-self-service](https://github.com/pfisterer/cloud-self-service) — the umbrella chart that composes all four
- [openstack-management-api](https://github.com/pfisterer/openstack-management-api) — first consumer; see Consumers for the others
- [cloud-self-service-golib](https://github.com/pfisterer/cloud-self-service-golib) — shared Go library (configuration, logging, CORS)
- [self-service-ui](https://github.com/pfisterer/self-service-ui) — where group search surfaces
- [dynamic-zones](https://github.com/pfisterer/dynamic-zones) — DNS self-service

## License

See [LICENSE](./LICENSE).
