<!--
SPDX-FileCopyrightText: 2026 holzcloud.ch
SPDX-License-Identifier: AGPL-3.0-only
-->
# holzkube-manager API contract

**This document is binding.** Server, web client and holzkubectl are written
against it, and every change extends it rather than reinterprets it. Where this document and an implementation disagree, the
disagreement is a bug in one of them — not a matter of taste.

All API routes live under `/api/v1/`. Requests and responses are JSON. Errors
are always RFC 9457 `application/problem+json`.

## Clients

This API has two clients, and both are in this repository:

- **the web UI** (`web/src/`), which signs in with a session cookie and is
  bound by the CSRF contract below. `web/src/api.ts` is the only place in it
  that calls `fetch`, which is what keeps the contract from being forgotten at
  one call site out of thirty;
- **`holzkubectl`** (`cmd/holzkubectl/`), which authenticates with a
  service-account bearer token and is therefore exempt from the CSRF contract
  and from the sudo window — see *Service accounts*.

Both are clients in the strict sense and neither reimplements a rule. Every
verdict either of them shows was reached here. A second implementation of a
rule is a second thing to keep in step, and the two disagreeing is worse than
one of them not existing.

That is a property to hold rather than a hope: a client decoding a key this API
does not send does not fail, it prints a zero. `cmd/holzkubectl/wire_test.go`
holds every name that tool decodes against the server type that produces it,
because two of its columns were wrong that way on the first attempt and both
looked like answers.

## Error Taxonomy

The taxonomy is **closed and stable**. Every `type` is an absolute URI under
`urn:holzkube-manager:problem:`; `about:blank` is never used. Every response
carries a `code`, a machine token that is finer-grained than `type` and that
clients may branch on. **Codes never change.** They are the contract.

| type suffix | HTTP | code prefix | when |
|---|---|---|---|
| `validation` | 400 | `validation.*` | body or query violates the schema; `errors[]` carries the field path and reason |
| `unauthenticated` | 401 | `auth.*` | no, expired or rejected session; **identical response for an unknown username and a wrong password** |
| `csrf` | 403 | `csrf.*` | the CSRF preconditions are not met |
| `forbidden` | 403 | `forbidden.*` | session is valid, the action is not permitted |
| `not-found` | 404 | `notfound.*` | the resource does not exist |
| `method-not-allowed` | 405 | `method.*` | the path exists, the method does not |
| `conflict` | 409 | `store.conflict`, `setup.already-completed` | `rev` CAS clash, or setup is already complete |
| `unsupported-media-type` | 415 | `media.*` | mutating route without a JSON body |
| `sudo-required` | 428 | `sudo.required` | destructive route or credential download, sudo window expired or never opened |
| `rate-limited` | 429 | `ratelimit.*` | login delay is in effect; `Retry-After` is set |
| `internal` | 500 | `internal.*` | unexpected failure; **only `instance`, never a detail** |
| `upstream` | 502 | `upstream.*` | a dependency outside this process did not answer, or answered with a refusal |
| `setup-required` | 503 | `setup.required` | no operator account exists yet |

`upstream.node-*` names a Talos node: `upstream.node-unreachable` for a refused,
dropped or unresolvable connection, `upstream.node-timeout` for a node that
accepted the connection and then did not answer in time.
`upstream.factory-*` names the Image Factory at `factory.talos.dev`:
`upstream.factory-unavailable` when it did not answer or answered 5xx, and
`upstream.factory-rejected` when it answered and the answer was a refusal —
the first is retryable, the second is not.

`upstream` exists because `internal` carries no detail by contract. Without it,
an unreachable node and an unreachable Factory are both anonymous 500s in an
archive that is never deleted, and the operator is shown a request id for a
failure that was never holzkube-manager's.

### What a `type` is, and what it is not

A `type` is an **identifier**. Clients match on it; nothing fetches it. It is
deliberately **not dereferenceable** — there is no page at that address, and
none is promised. That is a property a URN makes obvious and an https URL
actively misrepresented, which is why the taxonomy is rooted at a URN and not at
a vendor domain.

It is also **deployment-independent**. Every installation of holzkube-manager emits the
same thirteen types, and the base is not configurable: not by flag, not by
environment variable, not by build tag. A per-deployment base was considered and
rejected, because two installations emitting different `type` values for the
same error would force a per-install special case into every third-party client
— solving a problem nobody has, since nothing fetches the URI, at the cost of the
one property the field has.

The namespace identifier is not registered with IANA; RFC 9457 asks for a URI,
not a registered URN namespace, and the value is an opaque identifier either way.

### Response shape

```json
{
  "type": "urn:holzkube-manager:problem:conflict",
  "title": "Request conflicts with the current state",
  "status": 409,
  "detail": "An operator account already exists. Setup can only run once.",
  "instance": "/requests/59776aad9c9ec84772e0fa3e8dff2be6",
  "code": "setup.already-completed"
}
```

- `instance` is always `/requests/<request-id>`, and the same id is on the
  response as `X-Request-Id` and in the server log. It is unique per request:
  two concurrent failures of the same kind never share one.
- `errors[]` appears only on `validation`, as `[{"field": "...", "reason": "..."}]`.

### Two rules with teeth

1. **`internal` leaks nothing.** No Go error string, no filesystem path, no
   stack trace, no store-internal message ever reaches the client — the client
   gets `instance` and nothing else, and the real error goes to the log under
   the same id. This binary holds cluster PKI; a passed-through internal string
   is free reconnaissance. Enforced by `TestProblemInternalLeaksNothing`.
2. **401 is indistinguishable.** An unknown username and a wrong password
   produce byte-identical responses. `Unauthenticated()` takes no arguments
   precisely so no caller can vary it.

### Currently unreachable entries

`unsupported-media-type` is minted but not emitted: non-JSON mutating requests
are rejected by the CSRF preconditions at 403 before any handler inspects the
body. It exists because the taxonomy is a closed contract that clients code
against; adding an entry later would be a contract change.

## Routes

`Destructive` is the declarative marking of a route that needs the
re-authentication window. `RequiresSession` declares
that a live session is required. Both are read by middleware — nothing pattern
matches on the URL.

| Method | Path | Destructive | RequiresSession | Request | Response |
|---|---|---|---|---|---|
| `GET` | `/api/v1/system/status` | false | false | — | `200` system status |
| `POST` | `/api/v1/setup` | false | false | `{"username","password"}` | `201 {"id","username"}`, sets session cookie |
| `POST` | `/api/v1/auth/login` | false | false | `{"username","password"}` | `204`, rotates the session |
| `POST` | `/api/v1/auth/logout` | false | true | `{}` | `204` |
| `POST` | `/api/v1/auth/oidc/logout` | false | true | `{}` | `200 {"redirect"}`: the local session is gone; the client navigates to `redirect`, the provider's RP-initiated logout or `/` when it has none. Only with a provider configured. It was a `GET` that redirected, and any page could sign the operator out with a link; it is a POST under the CSRF preconditions now |
| `GET` | `/api/v1/auth/me` | false | true | — | `200 {"id","username","dry_run"}` |
| `GET` | `/api/v1/audit` | false | true | query, see below | `200` audit page |

The re-authentication routes:

| Method | Path | Destructive | RequiresSession | Request | Response |
|---|---|---|---|---|---|
| `POST` | `/api/v1/auth/sudo` | false | true | `{"password"}` | `204`, opens the sudo window |
| `GET` | `/api/v1/auth/sudo` | false | true | — | `204` while the window is open (or for a token), `428 sudo.required` otherwise. A page asks before it starts a download |
| `POST` | `/api/v1/account/password` | **`Destructive: true`** | true | `{"current_password","new_password"}` | `204` |

`POST /api/v1/account/password` is `Destructive: true` because it changes the
credential guarding cluster PKI. It therefore requires an open sudo window and
answers `428` `sudo.required` otherwise.

Five reads need the same window although they destroy nothing, because what they
answer with works without this instance:
`GET /api/v1/clusters/{id}/talosconfig`, `.../kubeconfig`, `.../etcd/snapshot`,
`.../backups/{name}` and `.../support-bundle`. A download does not extend the
window. A service-account token satisfies it, as on a destructive route.

### Status codes on the mutating path

A mutating request is checked in this order, and the first failure wins:

```
CSRF preconditions   -> 403 csrf.precondition-unmet
session required     -> 401 auth.unauthenticated
audit intent durable -> 500 internal.unexpected   (request is refused, not performed)
sudo window          -> 428 sudo.required
handler validation   -> 400 validation.failed
handler conflict     -> 409 store.conflict
```

The audit step is fail-closed on purpose: a mutation that cannot be recorded is
not performed. An unlogged mutation is the outcome the audit log exists to
prevent.

The audit step sits **after** the session check and **before** the sudo check,
and both halves of that placement are deliberate.

It is after the session check because the archive is append-only and kept
forever. Recording denials that an anonymous caller can provoke would
let one grow the archive on any mutating route with no session, no CSRF header
and no rate limit in front of it. So `403 csrf.precondition-unmet` and
`401 auth.unauthenticated` are **not** recorded.

It is before the sudo check so that `428 sudo.required` **is** recorded, as an
`attempt` followed by an `error` outcome carrying the `sudo.required` code. That
refusal means somebody holding a session cookie tried a destructive action and
could not produce the password, which is the single highest-signal event in the
threat model; it is only reachable by an authenticated caller, so
recording it costs nothing an attacker can spend.

### The sudo window, as a client sees it

- **Logging in does not open the window.** A fresh session reaching a
  destructive route gets `428` `sudo.required`, exactly as an old one does. The
  window is opened only by `POST /api/v1/auth/sudo`, and it belongs to that one
  session — a second browser logged in as the same operator is unaffected.
- The window is **5 minutes** by default (`--sudo-window`).
- **Every successful destructive action restarts it**, so a series of them asks
  for the password once rather than once per action.
- A failed destructive action does not restart it.

The client flow is therefore: call the action; on `428`, prompt for the
password; `POST /api/v1/auth/sudo`; on `204`, retry the original call. A wrong
password there is `401`, not `428` — the session is fine, the credential was
not.

### Login and re-authentication are rate limited

`POST /api/v1/auth/login` and `POST /api/v1/auth/sudo` share one delay counter
per source IP.

- The first failure is not delayed. Each further one doubles the wait, from
  250 ms, stopping at 30 seconds.
- A short wait is served by holding the request; anything longer answers `429`
  `ratelimit.delayed` with `Retry-After` in seconds.
- A successful attempt clears the counter.
- An attempt is counted before the password is checked and refunded when it is
  right, so requests sent in parallel do not each get a check: one proceeds, the
  others wait or meet `429`.
- `POST /api/v1/auth/sudo` also counts per account, and has the per-peer request
  bucket of the anonymous routes in front of it (30 in a burst, then one every
  two seconds; the same `429` `ratelimit.delayed`). After 10 wrong passwords in a row for one
  account, the `401` also ends the session that sent it; signing in again
  clears the account's counter.
- **There is no lock and therefore no unlock.** Waiting is always sufficient;
  no endpoint, flag or recovery path exists to clear the delay, and none may be
  added. Clients should show the `Retry-After` value and let the operator wait.

## CSRF Contract

Every mutating request (anything other than `GET`, `HEAD`, `OPTIONS`, `TRACE`)
must satisfy **all three** conditions simultaneously. Failing any one gives
`403` with code `csrf.precondition-unmet`.

1. `Content-Type: application/json`, optionally with parameters
   (`; charset=utf-8` is accepted). The two snapshot uploads
   (`/machines/{id}/etcd/restore` and `/clusters/{id}/etcd/restore-snapshot`)
   send a file and also accept `application/octet-stream`, which is not an
   encoding an HTML form can send either.
2. `X-Holzkube-Manager-CSRF: 1` — the value is checked, not just the header's presence.
   Any other value is a refusal, so a client cannot drift to `true` and only
   discover it later.
3. An `Origin` / `Sec-Fetch-Site` consistent with our own origin:
   - if `Sec-Fetch-Site` is present it must be `same-origin` or `none`
     (`same-site` is refused: a sibling subdomain is not us);
   - if `Origin` is present, its host must equal the request `Host` **and** its
     scheme must match the request's. An `http://` origin on an `https://`
     request is a refusal.
   - Absence of both is permitted: non-browser clients send neither, and a
     browser cannot reach conditions 1 and 2 cross-origin anyway.

A cross-origin HTML form can satisfy neither (1) nor (2) — both are outside the
CORS "simple request" envelope, so the browser preflights and the request never
arrives. `SameSite=Lax` on the cookie is necessary but not sufficient by itself.
No token plumbing is required; a double-submit token can be layered on later.

### Host allowlist

Condition (3) compares the `Origin` against the request `Host`, and both come
from the caller, so on its own it is self-referential. Under DNS rebinding — the
standard attack against a loopback-bound admin tool — a victim's browser
resolving `evil.example` to `127.0.0.1` sends `Host: evil.example`,
`Origin: https://evil.example` and `Sec-Fetch-Site: same-origin`, because from
the browser's point of view it *is* same-origin. All three conditions pass.

Every request therefore also has its `Host` checked against the addresses this
instance answers to — the bind address plus `localhost`, `127.0.0.1`, `::1` and
the machine's hostname, which is the same set that goes into the generated
certificate's SANs. A `Host` outside it gives `403` with code `forbidden.host`.

The check covers reads as well as mutations: a rebound `GET /api/v1/audit` is a
leak of the archive, and only the mutating path goes through the three
conditions above.

**Client obligation:** set all three on every mutating call. In the web UI
`web/src/api.ts` is the only place that calls `fetch`, which is what keeps this
from being forgotten at one call site out of thirty.

## Audit Query Contract

```
GET /api/v1/audit?from=<RFC3339>&to=<RFC3339>&action=<token>&limit=<n>&cursor=<seq>
```

All parameters are optional. Sorting is **newest first**, always. The filters
are implemented and applied.

| Parameter | Form | Meaning |
|---|---|---|
| `from` | RFC 3339 | records at or after this instant |
| `to` | RFC 3339 | records at or before this instant |
| `action` | dotted token, `[a-z0-9._-]`, ≤ 64 | **exact** match on the action; a prefix does not match |
| `limit` | positive integer | page size; default `100`, silently capped at `1000` |
| `cursor` | positive integer | the `next_cursor` of the previous page; `0` is rejected |

A malformed parameter is `400` `validation.failed` with the offending field in
`errors[]` — never a silently different answer to a question nobody asked. A
`limit` above the ceiling is served at the ceiling rather than refused; a query
against an archive that is never shortened must not be able to pull a
year of records into memory.

The cursor is the `seq` of the last record on the previous page, and the next
page continues strictly below it. A sequence number rather than an offset, so
pagination neither overlaps nor skips while records are being appended.

```json
{
  "items": [ { "seq": 4, "ts": "...", "actor": "holz", "action": "auth.login", "outcome": "success", "...": "..." } ],
  "next_cursor": null
}
```

### The exhaustion rule — both obligations, stated literally

This is pinned here because the producer (the audit reader) and the consumer
(the web client) would otherwise each invent it and agree only by luck.

- **Server obligation.** `next_cursor` is **always present** in the JSON. It
  carries either a number or the value `null`. `null` means exactly "there is
  no further page". The value `0` is **never** a valid cursor and is never
  sent. The field is **never omitted**.
- **Client obligation.** The client checks `next_cursor !== null` to decide
  whether another page exists. It must **not** test the value for truthiness.
  A falsy check would treat `0` as exhaustion and would be correct only by the
  accident of which sentinel was chosen.

### Record shape

The field set is closed and is part of the hash chain: `seq`, `ts`,
`actor`, `session`, `src_ip`, `cluster_id`, `machine_id`, `action`, `params`,
`job_id`, `outcome`, `prev_hash`, `hash`. `outcome` is one of `attempt`,
`success`, `error`.

Every mutating request writes two records: the intent before the action and the
outcome after. The outcome repeats the intent's identifying fields; its `params`
carries only `{"error": "..."}` on failure, and is empty on success, because the
input parameters were already recorded by the intent. The `error` value is the
**stable taxonomy `code`**, never a Go error string or a path — this file is
kept forever, and an internal message in it is free reconnaissance.

`params` on the intent is the request body **after allowlist redaction**.
A field that is not explicitly permitted for that action appears as the literal
`"<redacted>"`; the key survives so the record shows what was sent, the value
does not. An unknown nested object is replaced whole rather than walked. A
permitted field is written only when its value has the JSON type the field is
declared to hold; anything else is the same `"<redacted>"`, also when the request
is refused for it. `null` stays `null`. An object in
`params` holds at most 32 names of at most 64 bytes each: a longer name is cut,
the rest are left out and counted in `_dropped_keys`, and the names the route
permits are kept first. Records written before this check are
read and verified as they stand. The
allowlist lives in `internal/audit/redact.go`; adding a parameter to a later
action requires adding it there on purpose. There is no list of forbidden
fields, because such a list forgets the next secret.

`cluster_id` and `machine_id` are the cluster and the node the request path
names, on the intent and the outcome alike. Other path values -- a namespace, a
pod, a job, an etcd member -- are in `params` as `path_namespace`, `path_pod`,
`path_job`, `path_member` and so on. All are written by the server from the path,
after redaction, so a body cannot decide them. Records written before this have
the two columns empty.

On `auth.login` the `username` is written only when it names an account; any
other string is `"<redacted>"`, since that box also receives passwords by
mistake. The peer address says where an unknown name came from.

`params` also carries `request_id`, the same id as `X-Request-Id` and as the
`instance` of any problem response — the record's field set is closed, so
server-side context belongs in `params` rather than in a new column.

The account routes that act on one account named in the path — `user.role`,
`user.password-reset`, `user.delete`, `user.identity-unlink` and
`service-account.rotate` — carry it the same way: `account` is the id from the
path and `account_username` its name, read before the handler runs so that a
deletion is still named. Both are written by the server after redaction, so a
body sending either key does not decide what the record says.

`session` is a **truncated** token, not the live one: a log kept forever must
not be a store of every session that ever existed.

### Actor vocabulary

`actor` is normally the signed-in operator's username, or the literal
`anonymous` for a request that carried no session. Those are the only two shapes
a record has so far, because the audit middleware fills the field from the
request context and every writer so far is an HTTP request.

Two further tokens are **reserved now and written by nothing yet**:

| Token | Meaning |
|---|---|
| `system` | a mutation the process itself initiated, with no request and no signed-in operator behind it |
| `job:<id>` | a mutation the jobs engine performed, where `<id>` is the job's identifier |

They are fixed here rather than when the first non-HTTP writer arrives, and the
reason is the hash chain. `actor` is one of the canonical fields, so its value
is hashed into every record that follows it. Changing the vocabulary once a
second writer already disagrees with the first forces either a break in the
chain at the seam or a rewrite of the whole archive — and the archive has
unlimited retention and no deletion path. Deciding while exactly one
writer exists costs nothing; deciding later costs the archive.

`job:<id>` carries the identifier deliberately. "A job did this" is not enough
for a post-mortem; "which job did this" is, and the prefix is what keeps the
value distinguishable from a username without changing the field's type.

**`system` is refused as an operator username.** It is the one token whose flat
shape could collide with a real account, and a record whose `actor` is ambiguous
between "the process" and "a person" is a repudiation risk in a log that is kept
forever. `job:<id>` needs no such rule: `:` is not a legal username character.

An intent with **no** matching outcome means the process did not survive the
action. It is a finding and is left standing as one; nothing completes the pair
after the fact, and the record remains findable through this query API.

Files rotate daily to `audit/audit-<YYYY-MM-DD>.jsonl`. From the second day on
a rotated file is gzipped in place to `audit-<YYYY-MM-DD>.jsonl.gz`; both forms
read identically through the query API. No file is ever removed, and there is
no option that would remove one. The chain runs **across** the file
boundary: the first record of a new day carries the last hash of the previous
day. The first record of a fresh data directory carries a defined genesis
anchor, not an empty string.

**Adding, removing or renaming a field is not a compatible change.** Rotated
files are kept indefinitely, so every record ever written must stay
verifiable. The chain is
`hash_n = sha256(hash_{n-1} || canonical_json(record_n without its hash field))`,
where canonical means keys sorted lexicographically, no whitespace, UTF-8, and
nested `params` normalized explicitly rather than left to Go map ordering.
Verification therefore does not depend on any JSON encoder's output behaviour,
which is what lets the archive survive a Go upgrade or a reordered struct field.

## System Status Contract

```
GET /api/v1/system/status
```

```json
{
  "setup_required": true,
  "audit_chain": { "ok": true, "broken_at_line": 0, "file": "audit-2026-08-28.jsonl" }
}
```

- `setup_required` — no account for a person exists yet; service accounts, the
  break-glass one included, do not count. While it is true, every UI route
  redirects to `/setup`.
- `audit_chain.ok` — `false` means the hash chain does not verify.
  `broken_at_line` is the **1-based** line number of the first record that does
  not verify, and is `0` when `ok` is true. `file` names the file checked.
  It is a **file name, never a path**: this endpoint answers before
  authentication, and the audit directory sits under the XDG-resolved absolute
  data directory, so a path would disclose the OS user and their home directory
  layout to an anonymous caller.
- A break found at startup stays reported for the life of the process.
  While startup was clean the endpoint re-verifies live **for authenticated
  callers**, so damage occurring during the run is not hidden until the next
  restart. An anonymous caller receives the startup snapshot: re-verification
  re-reads and re-hashes the window under the audit writer's mutex, and the
  audit middleware is fail-closed, so serving it unauthenticated would let an
  anonymous caller stall or fail other people's mutations. The live re-verify
  is additionally memoised for 30s, so polling clients do not each pay for a
  full re-read. Startup verification covers the current day's file **and the
  one rotated before it**, so `file` is not necessarily today's.
- There is **no** endpoint and no parameter that acknowledges, clears or
  recomputes the verdict. A break disappears only by dealing with the file by
  hand and restarting. A chain that repairs itself is worse than no chain: it
  destroys the evidence that it was broken.
- The UI renders a break as a persistent banner. It is not dismissible: a hash
  chain nobody looks at is theatre.

## Dry-run

```
GET /api/v1/auth/me
```

```json
{ "id": "...", "username": "holz", "dry_run": false }
```

`dry_run` reports whether this process was started with `--dry-run` (or
`HOLZKUBE_MANAGER_DRY_RUN=true`). It is a statement about the transport, not about the
UI: while it is `true`, every RPC the deadline class table classifies as a
mutation is refused by a gRPC client interceptor on the one connect path both
Talos client types are built on, before the call reaches the wire. Nothing is
hidden and nothing is merely disabled in the interface — no mutation reaches a
node, and a test enumerates the whole mutation class and asserts a zero
server-side call counter for every method in it.

Reads and streams are unaffected: the mode disables mutations, not the product.
Maintenance mode is not an exemption — `ApplyConfiguration` on an unconfigured
node is refused like everything else, because it is the most consequential
mutation the product performs.

The scope is deliberately the Talos wire, with one addition: alerts. A dry run
sends nothing to the webhook and writes no alert state, because a rehearsal must
not bother a third party (see "Alerting"). Everything else is as it was: a
schematic created while dry-run is on still writes a record to the store and to
the audit archive, and still contacts the Image Factory.

A mutation refused by dry-run answers **403 `forbidden.dry-run`**. It is its own
code rather than a generic refusal because the remedy is not on the operator's
side at all: nothing they can type will make it go through, and the instance has
to be restarted without the flag. A client that showed it as an ordinary
permission error would send somebody looking for a role to grant.

The field is on this endpoint and **not** on `GET /api/v1/system/status`, which
answers before authentication. Whether an instance can currently change anything
is not something an anonymous caller is owed, and the operator this field exists
for is signed in by definition. The UI renders it as a banner with no dismiss
control, for the same reason the audit-chain banner has none.

## Route Registration Rule

A new route is added **without touching `router.go`**:

1. Add the handler and its `httpapi.Route` entry to **your own file** under
   `internal/httpapi/handlers/`, returned from that file's `…Routes(deps)`
   function.
2. If the file is new, add its `…Routes(deps)` call to the `slices.Concat` in
   `cmd/holzkube-managerd/main.go` — one line.
3. If the handler needs a dependency the composition root already builds, add
   **one field** to `Deps` in `router.go`, with a doc comment in the style every
   other field there has. That field is the third and last permitted `router.go`
   edit. A `Route` entry still belongs in the handler file and never in
   `router.go`.

Set the new dependency **inside** the `httpapi.Deps{…}` literal in
`cmd/holzkube-managerd/main.go`, never afterwards. `Deps` is copied by value into every
`…Routes(deps)` call, so a field assigned after the literal is the zero value
inside each handler closure — a nil dependency with no compile error and no
failure until the first request.

`router.go` owns the `Route` type, the mounting and the middleware wiring. It is
edited only to add a `Deps` field: nothing adds a `Route` literal, a mounting
change or a middleware change there. Two changes adding routes never touch the
same lines.

**Every mutating route must set `Destructive` deliberately, and `Action`
always.**

- A mutating route that can destroy something and is not marked
  `Destructive: true` bypasses the sudo gate. The flag existing in one readable
  place is what makes that omission visible in review instead of invisible in
  production. It is binding for node reboot, shutdown and reset, and for
  etcd member removal.
- A mutating route with an empty `Action` is skipped by the audit middleware and
  executes with **no record at all**. Treat a missing `Action` as a defect of
  the same class as a missing `Destructive`.

## Schematics

Contract-first: every route below was documented here before it was
implemented, and the implementation answers to this section.

A *schematic* is an Image Factory customisation — system extensions, kernel
arguments, META values — identified by the SHA-256 the Factory assigns to its
own canonical rendering of the document. holzkube-manager persists the Factory's
canonical document verbatim, not the input, because the id is the hash of
exactly those bytes.

### The schematic resource

```json
{
  "id": "376567988ad370138ad8b2698212367b8edcb69b5fd68c80be1f2ec7d603b4ba",
  "cluster": "",
  "name": "workers with intel microcode",
  "talos_version": "v1.13.9",
  "arch": "amd64",
  "canonical": "customization: {}\n",
  "extensions": ["siderolabs/intel-ucode"],
  "kernel_args": ["console=ttyS0"],
  "meta": [{"key": 10, "value": "…"}],
  "usable": false,
  "probed_at": "0001-01-01T00:00:00Z",
  "probe_reason": "",
  "created_at": "2026-08-29T11:00:00Z",
  "rev": 1
}
```

- **`usable` is false until the model-build probe agrees.** A successful
  creation never sets it. The Factory accepts a schematic naming an extension
  that does not exist, assigns it an ordinary id, and refuses only when an image
  is requested, so creation and validation are two events and this
  field records the second. A client that renders "created" as success is
  lying to the operator.
- **`probed_at` zero means never probed**, which is not the same as "probed and
  refused". Those are different states and the UI must not merge them.
- **`probe_reason` is what the Factory said when it refused**, and is empty
  otherwise — including when the probe could not reach the Factory at all, which
  says nothing about the schematic. It carries the version, the architecture and
  the status the Factory answered with, because "not usable" with no stated
  cause is a verdict an operator cannot act on: a schematic naming an extension
  that does not exist and one asked for at a version that never had it are the
  same red badge and two different repairs.
- **`arch` is the architecture the schematic was authored and probed against.**
  It is what `usable` and `probe_reason` are statements about — the probe asks
  the Factory for one architecture's image, so a stored verdict that does not
  name one cannot be read back. An **empty value means a record written before
  the field existed**; its verdict cannot be qualified after the fact, because
  the architecture a past probe used is not recoverable from anything else the
  record holds. It is **not a default for the assets query**: see below.
- `rev` is the CAS revision, as on every stored record. A `PUT`-shaped update
  carrying a stale `rev` answers `409` `store.conflict`.

`POST /api/v1/patches` answers it too, on the write that supersedes a parent.
The window is narrow — the handler reads the parent, marks it superseded and
writes it back — and two operators editing one patch at the same time land in
it. It used to answer `500 internal.unexpected`, which tells an operator
something is broken and to stop; what actually happened is that the chain moved
under them and the request can be made again against its head.

### Routes

| Method | Path | Destructive | RequiresSession | Action | Request | Response |
|---|---|---|---|---|---|---|
| `GET` | `/api/v1/factory/versions` | false | true | — | — | `200` version buckets |
| `GET` | `/api/v1/factory/extensions` | false | true | — | `?version=` | `200` extension catalog |
| `POST` | `/api/v1/schematics` | false | true | `schematic.create` | schematic input | `201` schematic + `warnings` |
| `GET` | `/api/v1/schematics` | false | true | — | — | `200 []` schematic |
| `GET` | `/api/v1/schematics/{id}` | false | true | — | — | `200` schematic |
| `GET` | `/api/v1/schematics/{id}/assets` | false | true | — | `?version=&arch=&platform=&secureboot=` | `200` asset references |
| `DELETE` | `/api/v1/schematics/{id}` | **`Destructive: true`** | true | `schematic.delete` | — | `204` |

`DELETE` is `Destructive: true` and therefore behind the sudo window. The
Factory provides **no way to list schematics** — they may carry secrets in
kernel arguments, so it deliberately will not enumerate them — which means a
schematic id that is neither stored here nor readable from a running node is
gone. Deleting a record is deleting the only copy of a reference an upgrade
needs.

### `GET /api/v1/factory/versions`

```json
{
  "stable": ["v1.12.0", "…", "v1.13.9"],
  "prerelease": ["v1.14.0-rc.1", "v1.14.0-rc.2"],
  "newest_stable": "v1.13.9",
  "broken": {"vX.Y.Z": "why this version is listed"}
}
```

- The split is **structural**: a version is a prerelease because semver says a
  hyphen introduces one, not because it appears on a list. The upstream list is
  served ascending and *ends* in the current alpha, beta and rc tags, so
  `newest_stable` is a comparison and never the last element.
- `prerelease` is served rather than hidden, so a UI can offer opting in
  explicitly instead of pretending the versions do not exist.
- `broken` maps a version to **the reason it is listed**. A version greyed out
  with no stated cause is a control an operator cannot judge. The map is
  frequently empty; empty means nothing is currently known broken, not that the
  server did not check.
- All three collections encode as `[]` / `{}` when empty, never `null`.

### `GET /api/v1/factory/extensions?version=v1.13.9`

The catalog is **version-scoped and there is no fallback**. An extension valid
at one Talos version may not exist at another, so a list fetched for the wrong
version produces a schematic that is un-buildable at the moment it is used. A
failure to fetch it is a failure to validate and is reported as `upstream`
`upstream.factory-unavailable`; it is never answered with a cached or unscoped
list, and never with an empty one.

### `POST /api/v1/schematics`

Extension names are validated against the version-scoped catalog **before** any
request reaches the Factory. An unknown name is `400` `validation.failed` with
every unknown name in `errors[]` — all of them at once, not the first.

**Creating the same schematic twice answers `409` `store.conflict`.** The id is
the SHA-256 of the canonical document, so two authoring attempts that share a
customisation are the same schematic however they are named — a second name, a
second cluster and a second Talos version all collide, and so does a browser
reload that re-submits the form. The operator's own text is not replaced: the
record is the only copy of a reference the Factory will not list back, which is
why `DELETE` is `Destructive` and behind the sudo window, and a `POST` marked
`Destructive: false` does not get to overwrite the label, the cluster and the
version of a record that already exists. Read it back with `GET
/api/v1/schematics/{id}`, or delete it and author it again.

**The probe verdict is the exception, and it is a documented side effect of this
`409`.** A re-POST runs the whole authoring sequence, including a fresh probe
that often answers because the first attempt warmed the Factory. That verdict
used to be discarded. It is now written back onto the existing record —
`usable`, `probed_at` and `probe_reason`, and no other field — under a
compare-and-swap on the record's revision. The status code is still `409` and
the body shape is unchanged; what changed is that a failed create can now change
stored state, so a client should refetch the saved list after one.

The refresh happens only when **all three** conditions hold, and the `409` `detail`
says which of the three outcomes the caller got:

| Condition | Meaning |
|---|---|
| the fresh probe answered | `probed_at` is stamped for a success and for a Factory refusal and for nothing else. A probe that could not reach the Factory says nothing about the schematic, and writing its silence over a stored verdict would replace an answer with an absence. |
| the stored `arch` equals the architecture this submission asked about | the verdict is architecture-scoped, and this record's identity cannot vary by architecture. A record written before `arch` existed carries an empty one and is therefore never refreshed. |
| the stored `talos_version` is the one this submission asked about | the verdict is version-scoped for the same reasons the architecture one is: the probe asks exactly one version's ISO URL, the extension catalog is version-scoped, and `probe_reason` names the version and the architecture in a single sentence. And this record's identity cannot vary by version either, because the canonical document contains no version — so a verdict measured at one version, written onto a record that names another, would be unrecognisable afterwards and would erase the refusal reason that was the only place the disagreement was visible. Unlike `arch` there is no old-record exemption: `talos_version` has been required since the first record. |

| `detail` says | Outcome |
|---|---|
| the probe ran again and this schematic builds | refreshed, `usable` now `true` |
| the probe ran again and the Factory refused it, with the reason | refreshed, `usable` still `false`, `probe_reason` written |
| the verdict was not refreshed, and why | left exactly as it was — the probe did not answer either, or the record holds another architecture's verdict, or the record holds another Talos version's verdict |

A refresh that loses the compare-and-swap, or whose record was deleted between
the read and the write, abandons the refresh and answers the plain conflict. It
never retries and never recreates the record.

This is a recovery and not a re-probe route: it is reached by re-submitting a
form and is answered as an error, and a probe that times out again leaves the
record unchanged. There is no endpoint that asks for a verdict.

**A second architecture collides too, and that is the case worth stating
separately.** The canonical document does not contain the architecture —
upstream leaves it out, because a schematic describes what goes into an image
and the architecture is a path segment on the asset URL. So the same
customisation at `arm64` hashes to the id it already has at `amd64` and answers
`409`. The `arch` field on the stored record names which architecture the
`usable`, `probed_at` and `probe_reason` verdict is about; it does not make room
for a second verdict. **One stored customisation holds exactly one
architecture's verdict, and obtaining the other means deleting the record and
authoring it again.** This is also the case the verdict refresh above declines:
a second-architecture `POST` changes nothing at all, and its `detail` names both
architectures so the caller can tell that decline from the other one. **A second
Talos version has the same structure and is declined for the same reason** — the
canonical document contains no version either, so `v1.12.0` and `v1.13.9` of one
customisation are one record, and that record holds exactly one version's
verdict; the `detail` names both versions there, so an operator can tell the
version decline from the architecture one. This is a
recorded constraint rather than a defect: one record per canonical
customisation is deliberate, because the canonical document names no version.

The `201` body is the schematic resource plus:

```json
{"warnings": [{"code": "schematic.installer-ignores-kernel-args", "detail": "…"}]}
```

`warnings` is always present and is `[]` when there is nothing to say. A `null`
reads to a client as "the server did not check", which is a different and much
weaker statement.

| Warning code | Raised when |
|---|---|
| `schematic.installer-ignores-kernel-args` | the schematic carries extra kernel arguments |
| `schematic.installer-ignores-meta` | the schematic carries META values |
| `installer.repo-fallback-unverified` | the installer repository name was reached past a candidate that never answered, so the preferred name was unheard rather than ruled out. Raised on `GET .../assets`, not on this route. |
| `installer.secureboot-repo-fallback-unverified` | the same, for a SecureBoot request, where up to Talos v1.13 the fallback name may be a *different image* rather than another name for the same one. Raised on `GET .../assets`, not on this route. |

The table has four members and the taxonomy is closed: a client may match on
these codes, and no code is added without a row here.

The two `installer.` codes are separate deliberately. `installer-secureboot` is
not promised to be another name for `metal-installer-secureboot` — the two have
been observed to differ and, later, to agree at one version — so neither "alias"
nor "different image" is true of the pair in general, and the answer is labelled
per resolution instead of settled
once. From Talos v1.14 the public Factory serves one signed installer under all
names, and the warning's detail says so instead. Both candidates behind the
SecureBoot code are still SecureBoot names: this is a statement about *which*
SecureBoot image, never a fallback to the ordinary one.

The first two exist because of a restriction stated verbatim upstream: *"`installer` and
`initramfs` images only support system extensions (kernel args and META are
ignored)"*. The ISO therefore has them and the installed system does not, and
the machine boots correctly from the USB stick and then installs a subtly
different system with nothing reporting it. The detail text names both affected
images and the remedy — `.machine.install.extraKernelArgs` in the machine
config. **A client must render these; they are the entire mechanism protecting
against that divergence.**

### `GET /api/v1/schematics/{id}/assets`

```json
{
  "iso": "https://factory.talos.dev/image/<id>/v1.13.9/metal-amd64.iso",
  "pxe": "https://factory.talos.dev/pxe/<id>/v1.13.9/metal-amd64",
  "disk_image": "https://factory.talos.dev/image/<id>/v1.13.9/metal-amd64.raw.zst",
  "cmdline": "https://factory.talos.dev/image/<id>/v1.13.9/cmdline-metal-amd64",
  "installer": "factory.talos.dev/metal-installer/<id>:v1.13.9",
  "warnings": []
}
```

- `arch` is a **required** parameter with no default. holzkube-manager is developed on
  `arm64` and targets `amd64`; a defaulted architecture is a bug that only ever
  appears on someone else's machine. The record carrying an `arch` of
  its own does not change this: the record describes what was *probed*, the
  parameter asks what to *build*, and using the description as the default is
  the same defaulted-architecture bug wearing a record's clothes.
- `secureboot=true` suffixes the platform-architecture segment of every URL
  **and selects the installer repository**. Up to Talos v1.13 the SecureBoot
  installer is a different image — same schematic, same version, different
  digest — chosen by repository name alone, and Talos requires it for a
  SecureBoot install: it carries the signed UKI and systemd-boot, and there is no
  machine-config flag that substitutes for it. From v1.14 the public Factory
  serves one signed image under the ordinary and the SecureBoot names (Image
  Factory v1.6.0, "Unified Installer Signing"); a self-hosted Factory may not.
  A SecureBoot request therefore answers with
  `metal-installer-secureboot` (or the legacy `installer-secureboot`), and the
  five references in one response are all SecureBoot or all not:

  ```json
  {
    "iso": "https://factory.talos.dev/image/<id>/v1.13.9/metal-amd64-secureboot.iso",
    "pxe": "https://factory.talos.dev/pxe/<id>/v1.13.9/metal-amd64-secureboot",
    "disk_image": "https://factory.talos.dev/image/<id>/v1.13.9/metal-amd64-secureboot.raw.zst",
    "cmdline": "https://factory.talos.dev/image/<id>/v1.13.9/cmdline-metal-amd64-secureboot",
    "installer": "factory.talos.dev/metal-installer-secureboot/<id>:v1.13.9",
    "warnings": []
  }
  ```

  If neither SecureBoot name resolves the route answers `200` with `"installer":
  null` and an `installer_error`, exactly as it does when neither ordinary name
  resolves — the four other references are still returned. It does **not** fall
  back to the ordinary installer: a SecureBoot ISO paired with an installer that
  does not produce a SecureBoot node (the ordinary one up to Talos v1.13) is the drift the resolution exists to
  prevent, and because `secureboot` is a query parameter that never reaches the
  stored record, a substitution here would be undetectable from that point on by
  anything — no log, no audit entry, no later re-derivation.
- **The route is not atomic, and that is deliberate.** Once the request itself is
  valid, the `iso`, `pxe`, `disk_image` and `cmdline` references are **always**
  returned. They are pure string assembly over the request — schematic id,
  version, architecture, platform, SecureBoot flag — and nothing that builds them
  touches the registry, so nothing an upstream does can make them wrong or
  unavailable. `installer` is the one field the registry can withhold, and
  withholding it withholds only itself.

  A request that fails *before* that point is a different thing and answers the
  way it always has, with a problem and no body: an unknown schematic is `404`,
  and a missing or unserved `arch` or platform is `400` `validation.failed`.
  There are no references to return, because there is no valid request to derive
  them from.
- `installer_error` is present **when and only when `installer` is null**, and is
  absent otherwise. It carries the `code` and `detail` of the problem the route
  would previously have answered with:

  ```json
  {
    "installer": null,
    "installer_error": {
      "code": "upstream.factory-unavailable",
      "detail": "The Image Factory did not answer usably: resolving the installer image reference for v1.13.9."
    }
  }
  ```

  Branch on `code`, not on the presence of the member alone: the two reasons have
  opposite remedies. `upstream.factory-unavailable` means the registry did not
  answer — asking again may succeed, and this is the common case, because
  `factory.talos.dev` throttles without producing an HTTP response at all.
  `upstream.factory-rejected` means it did answer and no candidate carries a
  manifest — this version has no installer under the requested name, and no
  number of retries changes that. The same two tokens carry the same two meanings
  here as they do in the Upstream failures table below.
- `warnings` is always present and is `[]` when there is nothing to say, in the
  same shape and under the same name as the `201` body's — a client has one
  warning shape to learn rather than two. Unlike the `201` body's warnings, these
  are about *this resolution* rather than about the schematic: nothing persists
  them, and they cannot be recomputed from the record later.

  What `warnings` means depends on whether there is a reference for it to be
  about, and a client must not read the empty array as proof on its own:

  | `installer` | `installer_error` | `warnings` | Means |
  |---|---|---|---|
  | a reference | absent | `[]` | **Proven** — the preferred repository name answered. |
  | a reference | absent | one entry | **Provisional** — usable, but the preferred name was never ruled out. The detail says which name did not answer. |
  | `null` | present, `upstream.factory-rejected` | `[]` | **Refused** — every candidate answered and none carries a manifest. Nothing to be provisional about. |
  | `null` | present, `upstream.factory-unavailable` | `[]` | **Unresolved** — the registry did not answer. Retryable. |

  So `warnings: []` means "proven" only when `installer` is non-null. When
  `installer` is null it means "there is nothing to warn about", which is why the
  null and not an empty string is what carries the news.
- **`installer` is resolved against the registry, never assembled.** The
  repository name is version-dependent: for part of the supported range only the
  legacy `installer` name answers, for the rest the platform-prefixed
  `metal-installer` does. The reference is consumed by the upgrade RPC, and a
  wrong one produces an upgrade that reports success while silently dropping
  every system extension the node was built with.

  There are four outcomes, not three:

  1. **Proven** — the preferred candidate answered. The reference is returned
     with `warnings: []` and no `installer_error`.
  2. **Provisional** — a candidate did not answer usably and a later one
     answered, so the preferred name was never actually ruled out. "Did not
     answer usably" is wider than a transport failure: it is any error before a
     response *and* any non-2xx that is not a refusal — a `429`, a `503`, an
     authentication challenge. The answer stays provisional for as long as it is
     cached: every response that serves it, including ones served from the
     cache, carries the warning, and the preferred name is asked again once the
     entry is older than the re-question interval (`installerRepoRetryInterval`).
     A proven answer replaces it and is never downgraded. The reference
     is returned *and* carries `installer.repo-fallback-unverified` — or, for a
     SecureBoot request, `installer.secureboot-repo-fallback-unverified`, which
     adds up to Talos v1.13 that the name that answered may select a *different
     image* rather than the same one (from v1.14 it says the public Factory serves
     one signed installer under both names and a self-hosted one may differ) — naming the repository that did not answer, the version and
     the transport error. It is
     usable; asking again once the registry is reachable may produce a different
     reference. The fallback is deliberate — `factory.talos.dev` is known to
     throttle without producing an HTTP response at all, and refusing here would
     leave an operator unable to read their own asset URLs because a third party
     was busy.
  3. **Refused** — every candidate answered and none carries a manifest. `200`
     with `"installer": null` and `installer_error.code`
     `upstream.factory-rejected`. There is no guessed fallback, because a guess
     here is the failure the whole resolution exists to prevent.
  4. **Unresolved** — the registry did not answer at all, or answered something
     that says nothing about this schematic (a 5xx, a rate limit, an
     authentication challenge, a dropped connection). `200` with `"installer":
     null` and `installer_error.code` `upstream.factory-unavailable`. Retryable,
     and reached far more often than 3.

  Outcomes 3 and 4 answered `502` with no body at all until 2026-08-30. That was
  never the intent recorded here — this section described them as returning "no
  installer reference", which is what they now do — and the four references the
  old behaviour discarded had never depended on the registry in the first place.
  A client that treated a `502` from this route as "no assets" should treat a
  `200` with a null `installer` the same way for the installer *alone*.
- **How long the route may take, and who enforces it.** The installer resolution
  is the one part of this route that leaves the process. Every candidate
  repository name is asked at the same time rather than one after the other, and
  the whole resolution runs under a **35-second server-side deadline**. A request
  that does not get an answer inside it is cut by holzkube-manager, not by the
  client and not by the socket: the response is a `200` carrying the four
  locally assembled references, `"installer": null` and an `installer_error` with
  `upstream.factory-unavailable` — outcome 4 above, on the table just above this
  list.

  Read that number as a **budget, not a prediction**. It is what the server will
  spend before it gives up; it is not a claim about how long `factory.talos.dev`
  takes, which is somebody else's build farm and is known to throttle. A typical
  cold resolution is well inside it and a warm one is served from an in-process
  cache without touching the registry at all. What the number guarantees is the
  other end: this route will answer, with a body, rather than holding a
  connection open until something else times out.

### Upstream failures

Every route in this section reaches `factory.talos.dev`. A failure there is
reported with the `upstream` problem type at `502`, using the tokens reserved in
the taxonomy above:

| Code | Meaning |
|---|---|
| `upstream.factory-unavailable` | the Factory did not answer, answered 5xx, or answered something holzkube-manager will not decode. **Retryable.** |
| `upstream.factory-rejected` | the Factory answered and the answer was a refusal. **Not retryable**; the request or the schematic is wrong. |

A schematic the Factory refuses to build is `upstream.factory-rejected`; a
Factory that did not answer while probing is `upstream.factory-unavailable`.
Merging them would send an operator to fix a schematic that is not broken.

**Which status is which is fixed, and it is the same rule everywhere holzkube-manager
reads a Factory or registry answer** — the ISO probe and the installer manifest
resolution included:

| Status | Code | Why |
|---|---|---|
| `400`, `404` | `upstream.factory-rejected` | The Factory answered *about this schematic*. `404` is "no manifest under that name"; `400` is what it returns when an extension the schematic names is not available at the requested version. Both are reproducible and neither changes on a retry. |
| `401`, `403`, `429`, every `5xx`, no answer at all | `upstream.factory-unavailable` | The Factory declined to answer *us*, or failed to. An authentication challenge, a policy refusal, a rate limit and an outage say nothing about the schematic. |

**A rate limit is deliberately on the retryable side.** `factory.talos.dev`
throttles, and has been observed doing so without an HTTP response at all. The
probe verdict is written once, when the schematic is created, and there is no
re-probe path — so a `429` recorded as a refusal becomes a permanent,
unclearable accusation against a schematic nothing ever found fault with. The
cost of the other side of that trade is that more records finish creation with
`probed_at` unset, which is `never probed` and is what the contract already
requires a client not to merge with `probed and refused`.

**A Factory that assigns an id holzkube-manager did not compute is also
`upstream.factory-rejected`, and `POST /api/v1/schematics` still stores the
record before answering it.** The two halves are one rule. The Factory answered
and a retry reproduces the identical mismatch — the canonical serialisations
have drifted, and nothing about asking again changes that — so calling it
retryable would have the operator orphan a second schematic on every attempt.
And the schematic does exist upstream, under an id the Factory chose; since the
Factory will not enumerate schematics, the stored record is the only place that
id can ever be read back from. So the record is written, `usable` is `false` and
`probed_at` is zero because no probe ran, and the response is the `502` rather
than a `201` — drift in the mechanism that lets holzkube-manager know a schematic's id
without a round trip is not something to report as success.

**A value holzkube-manager's own serialiser will not render is a `400`, not a `502`.**
This is the exception the paragraph opening this section swallows. Before any
request is made, `POST /api/v1/schematics` computes the schematic id locally, and
that computation refuses a scalar it cannot render the way the Factory would.
No request reaches `factory.talos.dev`, nothing is known about the Factory, and
no retry can succeed, so the answer is the `validation` problem type at `400`
with code `validation.failed`. The fields that can produce it are `name`,
`cluster`, `kernel_args`, `meta` and `extensions` — every operator-supplied
string the request carries, checked against one predicate rather than five
transcriptions of it. A document path this handler does not recognise still
answers `400`, with no field named, rather than falling back to a `502`.

**`name` and `cluster` were added to that list later, and a client
written before that may see a `400` where it previously saw a `201`.** Both were
accepted unchecked: a `POST` carrying a NUL and a right-to-left override in
`name` answered `201`, stored both verbatim, and rendered the override in the
saved table. `cluster` was not read at all. The two are stored and rendered, so
they are held to the same rule as the fields that reach the document — a value
that cannot survive serialisation cannot survive being shown either. Nothing
about the accepted set changed: the refusal is the table below, and text in any
language, including the bidirectional controls `U+200B` and `U+202E`, is
accepted exactly as it was.

**Every bad field is reported in one answer.** A body with a refused `name`, a
refused `cluster` and a refused `kernel_args` entry produces three field errors,
not the first one — fixing a form should cost one round trip, not three.

**What is refused, stated as rules rather than as a list of characters:**

| Rule | Refused | Why |
|---|---|---|
| not valid UTF-8 | any byte sequence that is not | the document is UTF-8; an unpaired surrogate has no encoding |
| control characters | `U+0000`–`U+001F`, `U+007F`–`U+009F` | the Factory does not write them literally. It escapes most of them, which moves the id; `U+0085` it also *folds*, replacing it with a space inside a quoted scalar and eating it at the end of a plain one |
| line separators | `U+2028`, `U+2029` | both are printable to YAML and both are read as line breaks by the Factory. A plain scalar carrying one becomes a document the Factory answers `400` to; a quoted one comes back with the break folded and spaces inserted |
| byte order mark | `U+FEFF` | inside YAML's printable range and excluded from it by name; the Factory escapes it and every character after it |
| above the printable ceiling | anything above `U+FFFD` | the Factory writes nothing above `U+FFFD` literally. `U+FFFE` and `U+FFFF` make the document unparseable; everything above the BMP, emoji included, comes back escaped as `\U0001F600` |

`U+FFFD` itself is accepted, and so are `U+FDD0`–`U+FDEF` — non-characters below
the ceiling round-trip, so the rule is the ceiling and not "non-characters".

**Field names in a JSON body are exact, and each appears once.** A name in
another case (`Role` for `role`) or a name given twice in one object is a `400`,
like any unknown field. The audit log records the keys as they were sent, so
what it shows has to be what was carried out.

**An unpaired surrogate in the request body is a `400`, and is never repaired.**
This one is checked on the raw bytes, before the JSON decoder runs, and it is the
only check on this route that is. `encoding/json` rewrites an escaped unpaired
surrogate — `"\ud800"` with no low half after it, or a low half standing alone —
to `U+FFFD` while decoding, and does the same to any raw byte sequence that is
not valid UTF-8. A validator handed the decoded string therefore sees a clean
value and has nothing to object to, which is how such a body used to answer
`201` with a schematic id computed over a character the caller never sent.

The answer is deterministic: `400`, `validation.failed`, one field error naming
the member of the body that carried it when the body is an object whose members
can be identified, and naming no field when it is not. The reason names the
class — `contains the unpaired surrogate U+D800, half of a character whose other
half never arrived`, or `contains a byte sequence that is not valid UTF-8` — and
never the value.

**No value is ever silently repaired.** Not this one, not a control character,
not anything else on this route: a refusal reports and refuses. A stored value
the operator did not write, filed under a name they will not recognise, is worse
than the `400` that would have told them. A well-formed surrogate pair is not
affected — it is an ordinary astral character and is judged by the table above,
so a `😀` is refused for being above `U+FFFD` and never for its encoding.

**The refusal set is a floor, not a ceiling, and it is derived from a
measurement rather than from a reading of the upstream emitter.** The
measurement is an opt-in test in the repository —
`HOLZKUBE_MANAGER_FACTORY_LIVE=1 go test ./internal/imagefactory/ -run TestLiveCanonical` —
which builds each candidate scalar into a schematic, POSTs it, and compares
holzkube-manager's canonical document and id against the ones `factory.talos.dev`
returns. The rules above are the classes it observed diverging; every one of
them cites the rows that proved it.

What it reached: `U+0000`, `U+0009`, `U+000A`, `U+000D`, `U+001F`, `U+007F`,
all of `U+0080`–`U+009F`, `U+2028`, `U+2029`, `U+FEFF`, all of
`U+FDD0`–`U+FDEF`, `U+FFFE`, `U+FFFF`, the boundaries `U+D7FF`, `U+E000`,
`U+FFFD` and `U+10FFFF`, the accepted controls `U+00A0`, `U+00E4`, `U+200B`,
`U+202E`, `U+4E2D`, and above the BMP `U+10000`, `U+1D11E`, `U+1F600`,
`U+20000`, `U+E0001`, `U+F0000` and `U+10FFFD`. What is sent goes through both
`kernel_args` and `meta`. Codepoints this service refuses
are never sent by it, so `TestLiveCanonicalRefused` in the same file posts them
by hand: every one of `U+0080`–`U+009F` but `U+0085` came back escaped
(`"console=\x82ttyS0"`), a plain scalar carrying `U+0085` was answered `400`,
and every sample above the BMP came back escaped (`"console=\U00010000ttyS0"`).

What it did not reach: the other codepoints above `U+FFFF`, which are refused on
the strength of the samples. A client should read this section as *these classes
were measured to diverge and are refused*,
not as *every divergent codepoint is refused*. No finite sweep can promise the
second, and a value outside the refused set that nonetheless diverges upstream
surfaces as `upstream.factory-rejected` with an id mismatch, which is the
paragraph above this one.

**The reason names the entry and the character class and never the value.**
`name`, `cluster`, `kernel_args` and `meta` can carry secrets — which is why the Factory offers no
way to enumerate schematics at all — and a problem body is rendered in a browser,
may be logged by a proxy, and outlives the form that produced it. A reason reads
`entry 2 contains the control character U+0007`, one-based, matching the row an
operator counts in the form.

### Wall links

    GET    /api/v1/wall-links
    POST   /api/v1/wall-links      {"label":"The screen in the IT office","cluster":"<cluster id>"}
    DELETE /api/v1/wall-links/{id}

A wall link is what a screen in a corridor is left open on. A session expires,
and a television showing a sign-in page at three in the morning is worse than no
wall at all: it stopped answering the one question it was put up for, and nobody
notices until somebody needs it.

**It opens ONE route, for ONE cluster.** `cluster` is required when a link is
made, each listed link carries it as `cluster_id`, and the wall of any other
cluster refuses the token. A link stored without a cluster, made before this,
is refused everywhere: nothing records which cluster it was meant for. It stays
listed with an empty `cluster_id`, to be revoked and replaced.

Not a role, not a session, not a service account. A
reader may read the audit archive, every Secret's key names and every cluster's
configuration; this URL lives on a television and gets bookmarked, photographed
and forwarded. The wall route carries `WallLink: true` and nothing else in the
table does, which makes "what can that credential reach" a question somebody
answers by reading the route table rather than by reasoning about a ladder.

**It is not a fourth role**, because `UserRole`'s own definition says three and
not more: every role beyond them is a policy that has to be kept in step with a
surface that grows with every release. A credential that opens one named route needs no
place in that ladder.

**It satisfies that route's session and role gates and nothing else.** It never
becomes a session and never becomes a user, so it cannot be escalated into
either — and a caller who already has a session cannot present one to skip a role
check on some other route.

**A separate prefix, `hkw_`.** A secret scanner keys on a fixed prefix, and a
token of the wrong kind is refused by shape before anything is hashed or
compared.

    Authorization: Bearer hkw_<43 characters>

**The token is shown once.** Only its hash is stored, and no route returns it
again — a lost link is revoked and replaced. The screen says so before the button
is pressed as well as after, because a warning that arrives once the link is on
screen came too late to act on.

**A label is required.** The whole question a revocation asks is *which screen
was this*, and a list of unnamed credentials is one nobody can act on safely.

**`last_used_at` is what the list exists for**: is this still on a wall? It is
written at most once a minute — a screen polls every ten seconds, and a store
write per poll would be a write amplifier rather than an answer.

**At most eight.** Every request carrying a token is compared against all of
them, and a list nobody prunes is a list of credentials nobody has looked at.

**Both writes are `Destructive` and administrator-only.** Creating one hands out
a credential that will live on a screen for months; revoking one turns a screen
off from across the building, and that is only noticed by whoever walks past it.

**The archive keeps the label in clear and never a token.** "Which screen was
this" is the question a revocation asks afterwards, and an archive that recorded
only that a link was created could not answer it. The token is in no request
body: it is minted on the server and returned once.

### Audit

The two mutating routes carry the action tokens `schematic.create` and
`schematic.delete`. As every mutating route, a missing `Action` means no record
at all, so both are stated here rather than left to the handler.

**The audit allowlist for `schematic.create` permits `name` and
`talos_version`, and nothing else.** `kernel_args`, `meta`, `extensions` and
`canonical` are redacted. The Image Factory itself refuses to enumerate
schematics precisely because kernel arguments may carry secrets, and holzkube-manager's
archive is append-only and kept forever with no deletion path — so one
kernel argument written in clear is written in clear permanently. The allowlist
default is redact-everything, which means this entry can only be got wrong by
adding to it.

## Inventory

The inventory is two flat resources — `clusters` and `machines` — and the
machines are deliberately **not nested under the clusters**. A machine that
belongs to no cluster is an ordinary state, not an error: it is every machine in
maintenance mode, and every machine whose cluster was removed. Nesting would
make the ordinary case a special one in the URL as well as in the store.

### `Field<T>`: every fact carries its provenance

Every fact a node reported is served as the same object, and nothing about it is
optional reading:

```json
{
  "value": "v1.13.9",
  "level": "node",
  "available": true,
  "stale_since": null,
  "unavailable_reason": ""
}
```

- `level` is `"none" | "node" | "etcd" | "k8s"` — **a string, always**. The Go
  type is an `iota`; the order of those constants is an implementation detail and
  serialising the number would publish it as a contract.
- `value` is **omitted when it is the type's zero**. A client must treat an
  absent `value` as the zero value, not as an error.
- The three states are distinguishable and **all three are meant to be
  rendered**:

  | `available` | `stale_since` | meaning | how it is shown |
  |---|---|---|---|
  | `true` | `null` | confirmed right now | the value |
  | `false` | set | known, but old | the value, muted, plus its age |
  | `false` | `null` | never read | an em dash plus `unavailable_reason` |

`available` means "this value is confirmed right now", not "this value exists".
**A stale field keeps its `value`.** Dropping it is indistinguishable from `null`
to a client, and that is exactly how an empty dashboard — the thing this read
model exists to prevent — comes about — on the screen that exists for the outage, during the outage.

The **age is computed by the client** from `stale_since`. The server holds no
staleness threshold of its own, deliberately: a server-side threshold would be a
second truth beside the timestamp, and the two would drift.

### `/metrics`: the one route outside the versioned API

`GET /metrics` answers the Prometheus text exposition format
(`text/plain; version=0.0.4`). Three things about it differ from every other
route, each on purpose:

- **It requires no session.** A scraper sends a bare `GET` on a timer and cannot
  log in. A metrics endpoint behind the session cookie is one nobody can scrape,
  and the usual consequence is a second listener with no authentication at all
  — strictly worse. What guards it is what guards everything: the host allowlist
  and a loopback bind address.
- **It is not under `/api/v1`.** `/metrics` is where every scraper looks by
  default. It also means the export is not versioned with the API, which is
  right: a metric name is its own contract, and renaming one breaks dashboards
  whatever the URL says.
- **It carries no audit action.** It changes nothing and is requested every
  fifteen seconds for ever; recording it would fill an archive kept for
  ever with the fact that a scraper was scraping.

The export is bounded by two rules. **No machine is ever a label value** — a
per-node label multiplies every series by the fleet, which is the axis that
grows — so cardinality is a function of the number of clusters and not of the
number of nodes. And **a series that drops to zero is still written**, because
Prometheus cannot tell a series that stopped being reported from a target that
went away, and a "nodes down" graph that ends at zero shows its last non-zero
value for as long as anybody looks at it.

The four configuration drift series are the one exception, and it is stated:
`holzkube_node_config_drift` and `holzkube_node_config_read_age_seconds` carry the
host name as `node`, as `holzkube_node_certificate_seconds` does, and so grow with
the fleet. See "Configuration drift".

The four `holzkube_alerting_*` series carry one label at most, `kind`, from a
fixed list: no node, no cluster and nothing about where alerts go. See
"Alerting".

`holzkube_cluster_client_certificate_seconds` may be **negative**. An expired
certificate is a named state, not a missing metric: the failure it describes
takes every node in the cluster down in the same second, so a series that
vanished at expiry would go blank exactly when somebody needed it.

An instance started without an inventory answers `503` with a plain-text
comment rather than a problem document — a scraper does not read RFC 9457, and
what it does with a non-200 is mark the target down, which is the correct
reading.

### `watch`: how quickly a change will be noticed

Every machine carries one more object, and it is **not** a `Field<T>` and **not**
part of `stage`:

```json
{
  "live": true,
  "since": "2026-09-12T16:04:11Z",
  "reason": "",
  "restarts": 0
}
```

- `live` is true only once the node's resource subscription has delivered the
  node's current contents. A stream that has been opened has not yet said
  anything, and reporting it as live would claim a freshness nobody established.
- `reason` is why it is not live, and is empty when it is.
- `restarts` counts rebuilds since the server started. A watch that is `live`
  with a large `restarts` is the failure this field exists for: it looks healthy
  at every instant somebody looks and delivers nothing between them.

`live: false` is **not** a node problem and must not be rendered as one. The
heartbeat reads every node on its own timer whether or not a watch is running,
so a node without a live watch is at most one heartbeat behind — which is what
this product did before watches existed. Its `stage` and its fields say what is
true; `watch` says only how soon the next change will show up.

### Routes

| Method | Path | Destructive | Action | Notes |
|---|---|---|---|---|
| `GET` | `/metrics` | no | — | Prometheus text exposition; **no session**, see below |
| `GET` | `/api/v1/clusters` | no | — | `{ "clusters": [...] }`, never `null` |
| `GET` | `/api/v1/clusters/{id}` | no | — | |
| `POST` | `/api/v1/clusters/fingerprint` | no | `cluster.fingerprint` | step one of adoption |
| `POST` | `/api/v1/clusters` | no | `cluster.import` | step two; `201` |
| `POST` | `/api/v1/clusters/{id}/lock` | **yes** | `cluster.lock` | `{ "locked": bool }` |
| `DELETE` | `/api/v1/clusters/{id}` | **yes** | `cluster.forget` | `204`; machines survive, unassigned |
| `GET` | `/api/v1/machines` | no | — | `{ "machines": [...] }` |
| `GET` | `/api/v1/machines/{id}` | no | — | |
| `POST` | `/api/v1/machines` | no | `machine.add` | cluster-scoped; `201` |
| `POST` | `/api/v1/machines/{id}/refresh` | no | `machine.refresh` | one observation pass |
| `GET` | `/api/v1/machines/{id}/hardware` | no | — | live CPU, memory, disks, links, temperatures, fans; see below |
| `GET` | `/api/v1/machines/{id}/hardware/history` | no | — | `?range=1h\|6h\|24h`; the last day of the same gauges; see below |
| `DELETE` | `/api/v1/machines/{id}` | **yes** | `machine.forget` | `204`; the machine is not touched |

Importing is mutating and is **not** destructive: it creates and destroys
nothing. Unlocking is destructive because it is what makes every other
destructive route reachable on that cluster. Forgetting a record is destructive
because there is no way to get it back.

### `GET /api/v1/machines/{id}/hardware`: a gauge, not a record

Every request reads the node **now**, over its Talos API: CPU counters, memory,
load, disk and network counters, mounts, and the kernel's hwmon sensors. This
route never answers from anything stored; the route is not audited, because an
open panel asks every few seconds. Readers may call it. (The metrics history
below reads the same view every fifteen seconds and keeps what it saw; this
route does not serve from it.)

```json
{
  "machine": "<uuid>",
  "hostname": "cp-1",
  "observed_at": "2026-09-26T10:15:02.114Z",
  "uptime_seconds": 12345,
  "rates_over_seconds": 3.0,
  "cpu": {"model": "Intel(R) Core(TM) i5-9600K", "cores": 6, "threads": 6,
          "usage_percent": 18.2, "iowait_percent": 0.4, "per_core": [3.1, 2.0],
          "load1": 0.5, "load5": 0.4, "load15": 0.3},
  "memory": {"total_bytes": 0, "used_bytes": 0, "cache_bytes": 0, "available_bytes": 0,
             "swap_total_bytes": 0, "swap_used_bytes": 0},
  "filesystems": [{"mount": "/var", "device": "/dev/sda6", "size_bytes": 0, "used_bytes": 0}],
  "disks": [{"name": "nvme0n1", "model": "Samsung SSD 980", "size_bytes": 0,
             "read_bytes_per_sec": 0, "write_bytes_per_sec": 0, "temperature_c": 41.9,
             "temperature_warn_c": 82.8, "temperature_danger_c": 84.8}],
  "network": [{"name": "eth0", "up": true, "speed_mbit": 1000,
               "rx_bytes_per_sec": 0, "tx_bytes_per_sec": 0}],
  "temperatures": [{"chip": "coretemp", "kind": "cpu", "label": "Package id 0",
                    "celsius": 57.0, "high_c": 80.0, "critical_c": 100.0,
                    "warn_c": 80.0, "danger_c": 100.0}],
  "fans": [{"chip": "nct6798", "label": "fan2", "rpm": 1080}],
  "sensors_notice": ""
}
```

- **Every array is present and never `null`**; empty is `[]`.
- **`temperature_c`, `high_c` and `critical_c` are `null` when unknown** — a
  drive with no sensor the kernel exposes, a chip that sets no limit.
  `temperature_warn_c` and `temperature_danger_c` are `null` exactly when
  `temperature_c` is. Nothing else is ever `null`.
- **Every temperature carries its two lines**, `warn_c` (amber) and `danger_c`
  (red), and a drive carries the same pair of the sensor its figure is taken
  from as `temperature_warn_c`/`temperature_danger_c`. The server draws them,
  once, for every page that shows a temperature; a client prints them and never
  works out its own. `danger_c` is the chip's `critical_c`, or the kind's
  default; `warn_c` is the chip's `high_c` when that lies below `danger_c`, or
  the kind's default, and never above `danger_c`. The defaults (warn / danger,
  °C) are `cpu` 80 / 95, `disk` 60 / 70, `board` 70 / 85, `gpu` 80 / 95 and
  `other` 75 / 90.
- **Rates are computed between two counter readings**, and `rates_over_seconds`
  is the window. A request whose predecessor for the same machine is between
  0.5 s and 5 min old (and from the same boot) is measured against it, so an
  open panel's refresh interval is the window. Otherwise the server reads the
  counters twice, one second apart — a first request therefore takes about a
  second longer. `usage_percent` excludes I/O wait, which is reported beside it.
- `memory.used_bytes` is total minus `MemAvailable`; `cache_bytes` is buffers +
  page cache + reclaimable slab.
- `filesystems` are the `/dev/*` mounts other than the squashfs root, **once per
  device** (a Talos node mounts EPHEMERAL again at every bind mount), at the
  device's first mount. `used_bytes` is size minus space available to
  unprivileged writers.
- `disks` are the node's whole drives — no partitions, loop, RAM, device-mapper,
  md or optical devices. A drive temperature is its hwmon sensor matched by the
  controller's serial number, or by model when exactly one drive has it; two
  identical drives that cannot be told apart get `null` rather than a guess.
- `network` is physical links, bonds and VLANs. Veths, bridges, tunnels and
  loopback are left out.
- `temperatures[].kind` is one of `cpu`, `board`, `disk`, `gpu`, `other`, from
  the chip's driver name. A disk sensor's `label` is prefixed with its drive.
  Fans at `0` rpm are listed: a stopped fan is a reading.
- `sensors_notice` is one sentence when the node reports no temperatures and/or
  no fans, naming the kernel's drivers as the cause. It is `""` otherwise.

Failures: an unknown machine is `404 notfound.record`. A node that does not
answer is `502` with `upstream.node-unreachable` or `upstream.node-timeout`, as
for every other live node read — the route never answers with the last reading
it saw. The route's ceiling is ten seconds.

### `GET /api/v1/machines/{id}/hardware/history`: the last day of the gauges

A sampler in the daemon reads every machine that belongs to a cluster every
fifteen seconds — the same read as the route above, with the same budgets — and
keeps what it saw: fifteen-second samples for the last hour, one-minute averages
of them for the last twenty-four. It is kept in one file in the data directory
(`history/metrics.bin`), written at most once every thirty minutes and on shutdown, so it
survives restarts and updates. Nothing older than a day is kept. Reader; not
audited; the route reads memory and reaches no node.

```json
{"range": "1h", "step_seconds": 15,
 "from": "2026-09-26T09:15:00Z", "to": "2026-09-26T10:15:00Z",
 "series": {"cpu": [[1790000000000, 18.2], [1790000015000, 20.1]],
            "memory": [[1790000000000, 41.5]],
            "core:0": [[1790000000000, 12.0]],
            "temp:coretemp/Package id 0": [[1790000000000, 57.0]]}}
```

- `range` is `1h` (the default), `6h` or `24h`; anything else is a `400`
  validation problem naming `range`. `1h` is the fifteen-second tier
  (`step_seconds` 15); `6h` and `24h` are the one-minute tier (`step_seconds`
  60), `6h` being its last 360 minutes. A minute's value is the mean of the
  fifteen-second samples in it that exist.
- A point is `[unix milliseconds, value]`, ascending, at the start of its step.
- The series keys are `cpu` (usage %), `memory` (used/total %), `rx` and `tx`
  (bytes/s summed over the links the hardware view lists), `read` and `write`
  (bytes/s summed over its disks), `core:<i>` (%), `temp:<chip>/<label>` (°C) and
  `fan:<chip>/<label>` (rpm) — the chip and label exactly as the hardware view
  writes them.
- **`series` is always an object and never `null`**; a machine with nothing in
  the range answers `"series": {}`. A series with no point in the range is left
  out rather than sent empty.
- **A node that did not answer leaves a gap, never a zero**: there is simply no
  point for those steps.
- An unknown machine is `404 notfound.record`. Forgetting a machine deletes its
  history within one sampling pass. An instance started without a history
  answers `502 upstream.history-unavailable`.

### Adoption is two calls, and the split is the contract

`POST /api/v1/clusters/fingerprint` opens one TLS connection to the named
address, reads the certificate, and throws the connection away. It trusts
nothing and stores nothing.

`POST /api/v1/clusters` then carries the `talosconfig`, the address and that
fingerprint together. **The server re-reads the certificate and refuses outright
if it no longer matches**, so the confirmation is a gate rather than a ceremony.

The `talosconfig` travels in the request body — uploaded or pasted. There is no
field for a path on the server, and there will not be one: that would be an
arbitrary file read under the server's uid.

What the server then does, in order, is the whole of the adoption:

1. connect with the supplied credentials,
2. read that node's own machine configuration,
3. derive the cluster's secrets bundle from it,
4. mint itself a client certificate from that bundle,
5. reconnect under it and call `Version`.

**Nothing is written before step 5 succeeds.** A half-adopted cluster is a state
this product refuses to have. An imported cluster comes back `locked: true`.

### The per-cluster read-only lock

A cluster-scoped mutating route is refused with `403` and
`forbidden.cluster-locked` while the cluster is locked. The check is
**server-side and declarative**: a route declares how to find the cluster it acts
on, and middleware asks. Nothing pattern-matches on the URL, and a lock the UI
merely honours is not a lock.

The check sits **inside** the audit link — an attempt to change a cluster
somebody adopted read-only belongs in the archive — and **outside** the sudo
gate, because asking for a password and then refusing anyway teaches an operator
that the prompt means nothing.

A route that acts on one machine asks the lock of **that machine's** cluster,
read from the inventory, never a cluster named in the body: reboot, shutdown,
reset, `config/apply` and `POST /api/v1/machines/{id}/etcd/restore`. Forgetting
records is not under the lock: `DELETE /api/v1/machines/{id}` and
`DELETE /api/v1/clusters/{id}` remove this installation's records and send
nothing to any node, and "read-only" is a promise about the cluster, not about
what this installation remembers of it.

### Codes minted here

| code | HTTP | when |
|---|---|---|
| `validation.node-not-controlplane` | 400 | the adoption named a node whose configuration carries no control-plane material |
| `validation.talosconfig-invalid` | 400 | the uploaded file is not a usable talosconfig |
| `validation.fingerprint-mismatch` | 400 | the node presented a certificate other than the confirmed one |
| `forbidden.cluster-locked` | 403 | the cluster was adopted read-only and this request would have changed something |
| `conflict.cluster-already-adopted` | 409 | the adoption named a node that already belongs to a stored cluster. Adopting it again would move the node to the new record and leave the old one observing nothing; the detail names the cluster to forget first. |
| `conflict.no-machines-to-rotate` | 409 | a certificate-authority rotation was asked for on a cluster with no machines recorded. The rotation writes every node's configuration, so an empty inventory has nothing to rotate. |

Each is minted deliberately, in the commit that first emits it. The alternative
is not a missing code: it is every one of these failures arriving as
`internal.unexpected` — which by contract carries no detail — and staying that
way forever in an archive with no deletion path.

## The machine holzkube-manager runs on

The one screen about the box beside the cluster rather than the cluster: on the
reference installation a Raspberry Pi. `GET /api/v1/host` reads this process's
own namespace when the request arrives -- a few files under `/sys` and `/etc`,
and `uname(2)`, `clock_gettime(2)`, `sysinfo(2)` and `statfs(2)` -- and stores
nothing. What is kept is the history: the daemon's one sampler reads the same
machine every fifteen seconds and keeps the last day of it, as it does for every
node.

| Method | Path | Destructive | Action | Notes |
|---|---|---|---|---|
| `GET` | `/api/v1/host` | no | — | this machine, its service, live readings and its state; readers; not audited |
| `GET` | `/api/v1/host/history` | no | — | `?range=1h\|6h\|24h`; the host's last day, sampled every 15 s; readers; not audited; see below |
| `POST` | `/api/v1/host/confirm` | no | `action.confirm` | `{action, typed}`; a token for one host action, only for the typed hostname; operators; see "Host actions" |
| `POST` | `/api/v1/host/actions/reboot` | yes | `host.reboot` | `{confirmation}`; places the order `reboot <id>` for the root helper; operators; `202 {order}` |
| `POST` | `/api/v1/host/actions/poweroff` | yes | `host.poweroff` | as above, `poweroff <id>` |
| `POST` | `/api/v1/host/actions/restart-service` | yes | `host.restart-service` | as above, `restart-service <id>` |
| `POST` | `/api/v1/host/actions/update` | yes | `host.update` | as above, `update <id>` |
| `POST` | `/api/v1/host/actions/check-update` | yes | `host.check-update` | as above, `check-update <id>`; looks for a newer release and installs nothing |

None of these routes is open to a wall link. The wall carries the host's name and
state in its own answer instead; see "One screen for the IT office".

Every value is a **reading**: `{"readable": true, "value": …}` or
`{"readable": false, "reason": {"code": …, "message": …}}` -- never both, and
never a `0` standing in for a value that could not be read. The reason codes are
`hardening.proc-subset`, `read-failed`, `rate.no-baseline`,
`update.not-recorded`, `unsupported` and `host-action.no-result`. One `observed_at` covers the whole
answer. A daemon started without a host reader answers
`502 upstream.host-unavailable`.

### GET /api/v1/host: read on every call, kept nowhere

A full answer, from a Raspberry Pi under a systemd unit with
`ProcSubset=pid`, shortened where a list repeats itself:

```json
{
  "observed_at": "2026-09-28T10:00:03Z",
  "container": false,
  "device": {
    "hostname": { "readable": true, "value": "example-host" },
    "model": { "readable": true, "value": "Raspberry Pi 5 Model B Rev 1.0" },
    "arch": { "readable": true, "value": { "goarch": "arm64", "machine": "aarch64" } },
    "cores": { "readable": true, "value": 4 },
    "os": { "readable": true, "value": "Debian GNU/Linux 13 (trixie)" },
    "kernel": { "readable": true, "value": "6.12.47+rpt-rpi-2712" },
    "uptime_seconds": { "readable": true, "value": 26090 }
  },
  "service": {
    "version": "v0.1.0",
    "started_at": "2026-09-28T08:00:00Z",
    "uptime_seconds": 7203,
    "data_dir": {
      "path": "/var/lib/holzkube-manager",
      "size": { "readable": true, "value": { "bytes": 432013312, "measured_at": "2026-09-28T09:59:40Z" } }
    },
    "update": {
      "readable": false,
      "reason": {
        "code": "update.not-recorded",
        "message": "The update script installed on this machine does not record its checks. Versions from this release on do; the next update brings it."
      }
    }
  },
  "live": {
    "rates_over_seconds": 3.0,
    "cpu": {
      "usage": {
        "readable": false,
        "reason": {
          "code": "hardening.proc-subset",
          "message": "Hidden by the unit's ProcSubset=pid: /proc/stat is not visible to holzkube-manager. Set ProcSubset=all in the unit's [Service] section to show it."
        }
      },
      "per_core": { "readable": false, "reason": { "code": "hardening.proc-subset", "message": "…" } },
      "load": { "readable": true, "value": { "load1": 0.52, "load5": 0.41, "load15": 0.33, "source": "sysinfo" } }
    },
    "memory": { "readable": false, "reason": { "code": "hardening.proc-subset", "message": "…" } },
    "filesystems": [
      {
        "mount": "/",
        "device": "/dev/mmcblk0p2",
        "fstype": "ext4",
        "roles": ["root", "data directory"],
        "usage": { "readable": true, "value": { "size_bytes": 125260451840, "used_bytes": 28882735104, "available_bytes": 91212472320 } }
      }
    ],
    "sensors": {
      "readable": true,
      "value": {
        "temperatures": [
          { "chip": "cpu_thermal", "kind": "cpu", "label": "temp1", "celsius": 64.4,
            "high_c": null, "critical_c": 110.0, "warn_c": 80.0, "danger_c": 110.0 }
        ],
        "fans": []
      }
    },
    "network": {
      "readable": true,
      "value": {
        "physical": [
          { "name": "eth0", "up": true, "speed_mbit": 1000, "rx_bytes_per_sec": 187900, "tx_bytes_per_sec": 42100 },
          { "name": "wlan0", "up": false, "speed_mbit": null, "rx_bytes_per_sec": null, "tx_bytes_per_sec": null }
        ],
        "virtual": [
          { "name": "lo", "up": true, "speed_mbit": null, "rx_bytes_per_sec": 1210, "tx_bytes_per_sec": 1210 }
        ]
      }
    }
  },
  "health": {
    "state": "ok",
    "summary": "Temperatures and filesystems are below their thresholds.",
    "warnings": [],
    "unreadable": []
  }
}
```

**The reading rule.** A reading with `"readable": true` has a `value` and no
`reason`. A reading with `"readable": false` has a `reason` with a `code` and a
`message` and **no `value` key at all**. A readable `0` is sent as `0` -- no
swap, an idle link, 0 % CPU -- so a client that sees a number may draw it, and a
client that sees `readable: false` must not draw a number in its place. The
`message` is the server's sentence for the operator; the `code` is what to
branch on:

| Code | When |
|---|---|
| `hardening.proc-subset` | `/proc/stat`, `/proc/meminfo` or `/proc/loadavg` does not exist **and** the topmost `/proc` mount carries `subset=pid` in its super options (the last field of that line in `/proc/self/mountinfo`, not the per-mount options before the separator) -- what systemd's `ProcSubset=pid` does. Absence without that proof is `read-failed`. Applies to `live.cpu.usage`, `live.cpu.per_core` and `live.memory`; load does not end up here, see below. |
| `read-failed` | the source exists in principle and reading it failed: a file missing without the proof above, a permission error, an unparsable file, a status file that is not what the update script writes, a `statfs(2)` that failed for one filesystem row, a `/sys/class/hwmon` or `/sys/class/net` that exists and could not be listed, a data-directory walk that took longer than 5 s. The message names the path and the error. |
| `rate.no-baseline` | CPU usage and per-core usage need two readings of `/proc/stat` taken between 0.5 s and 5 minutes apart, and there is no such pair: the first call after the daemon started, a call less than 0.5 s after the previous one, or one more than 5 minutes after it. Per-core usage alone says so when a core came online or went offline between the two readings. |
| `update.not-recorded` | `service.update` only: the status file does not exist, because the installed update script predates it or has not run yet -- or the daemon runs in a container, where the host's update timer does not run. A state, not a fault. |
| `unsupported` | this platform has no such source at all: a darwin build, where none of the Linux interfaces exist. |
| `host-action.no-result` | `actions.result` only: the host helper has recorded no order on this machine yet, or this instance was started without host actions. A state, not a fault. |

**Load survives the hardening.** `live.cpu.load` comes from `/proc/loadavg` when
it is readable (`"source": "loadavg"`) and otherwise from `sysinfo(2)`
(`"source": "sysinfo"`), rendered to the same two decimals `/proc/loadavg`
prints. The numbers are the same either way; the source is there so a page can
say why load is shown when CPU usage is not.

**Keys that may be `null`**, and nothing else is:

| Key | Null when |
|---|---|
| `live.rates_over_seconds` | there is no usable previous reading to compute a rate against. Otherwise the window every rate in this answer was taken over, to a tenth of a second. |
| `up` (a link's) | neither `operstate` nor `flags` of the link could be read. Otherwise `true` when `operstate` is `up`; when it is `unknown` -- the loopback always, WireGuard/tun and some USB NICs -- when `flags` has `IFF_UP` set, as `ip link` shows it; `false` for every other state. Never `false` for "not read". |
| `speed_mbit` | the link reports no speed: it is down (the kernel answers the read with `EINVAL`), or it is a kind of link that has none. |
| `rx_bytes_per_sec`, `tx_bytes_per_sec` | this call has no rate for the link: the first read, a link that appeared since the previous call, or a counter that went backwards (the interface was recreated; both are then null). Never `0` for "unknown" -- `0` is an idle link. |
| `high_c`, `critical_c` | neither the chip nor its thermal zone sets such a limit. An hwmon chip that reports none takes its twin thermal zone's trip points: the lowest `passive` or `hot` trip is `high_c`, the lowest `critical` trip is `critical_c`. `active` trips are fan stages and never a limit -- a Raspberry Pi 5 has four of them, from 50 °C up, and a line there would be amber for good. A trip at or below 0 °C is a disabled one. At most 16 trips are read per zone. |
| `installed`, `latest` (in `service.update.value`) | the update run ended as `failed` before it learned that version. For every other outcome both are set. |

**Lists are never `null`**: `filesystems`, `roles`, `per_core`,
`temperatures`, `fans`, `physical`, `virtual`, `health.warnings` and
`health.unreadable` are `[]` when empty. A machine
without `/sys/class/hwmon` or `/sys/class/net` answers readable empty lists;
only a directory that exists and cannot be listed is `read-failed`.

**Sections.**

- `container` is true when `/.dockerenv` or `/run/.containerenv` exists or PID
  1's environment carries `container=`. Kernel, CPU, memory and temperatures
  are then the host's, and hostname, network and filesystems the container's.
- `device` comes from sources that survive `ProcSubset=pid`: `uname(2)` for
  hostname, kernel and `arch.machine`; the device tree's `model` or DMI for
  `model`; `PRETTY_NAME` from os-release for `os`; the online CPU list under
  `/sys/devices/system/cpu` for `cores`; `CLOCK_BOOTTIME` for `uptime_seconds`.
  `arch.goarch` is what this binary was built for.
- `service.version`, `started_at` and `uptime_seconds` are this process's own
  and always there. `data_dir.size` is measured the way `du -s -B1` measures --
  allocated blocks, each inode once, symlinks not followed -- at most once a
  minute; `measured_at` says how old the number is.
- `live.filesystems` are exactly two paths' filesystems, `/` and the data
  directory's, and **one row when they are one filesystem**. The data
  directory's filesystem is the mount its real path is on, symlinks followed:
  a data directory linked to another disk is on that disk. Whether it is the
  root's is decided by device number (the mount table's `major:minor`, which
  is `stat(2)`'s `st_dev`), never by mount point: under
  `ProtectSystem=strict` systemd bind-mounts the data directory over itself, so
  the mount table has two lines for one partition. The merged row carries both
  roles and the root entry's name. `used_bytes` is `blocks - bfree` and
  `available_bytes` is `bavail`, as `df` computes them; the root reserve is in
  neither.
- `live.sensors` are hwmon's temperatures and fans; where no hwmon chip is a
  CPU, the thermal zones are added. `kind` is `cpu`, `board`, `disk`, `gpu` or
  `other` -- the node page's classification, by driver name.
- `live.network.physical` are the interfaces with a `device` link under
  `/sys/class/net/<name>/`; everything else -- loopback, bridges, veths -- is
  `virtual`. Both sorted by name. The listing stops at 512 interfaces.
- `live.sensors.value.temperatures[]` carry `warn_c` and `danger_c`, never
  `null`, by the rule under the node hardware view above: the chip's (or its
  zone's) own limits, else the kind's default. On a Raspberry Pi 5 that is
  `cpu_thermal` at warn 80 °C (the `cpu` default, because the zone has no
  passive trip) and danger 110 °C (the zone's critical trip).

**`health`: the host's state, decided here.** The page's header, the mark
beside Host in the navigation and the wall's host tile all show this one
decision; none of them works one out.

| Key | Meaning |
|---|---|
| `state` | `ok`, `warn` or `unknown` -- the wall's own state words, so its tile takes the wall's colours |
| `summary` | one sentence for the operator: "1 threshold crossed.", "{n} thresholds crossed.", the unreadable sentences joined, or one of two sentences for `ok` |
| `warnings` | one sentence per crossed line, **name first**, such as `"cpu_thermal 82.1 °C ≥ 80 °C"`, `"cpu_thermal 111.0 °C ≥ 110 °C, critical"` or `"/ 83% used ≥ 80%"`; **worst first**: every critical before every warning, then by how far past its line the value is, relative to the line; ties keep reading order. The wall's host tile carries the same finding in the other order, figure first (`"82.1 °C ≥ 80 °C · cpu_thermal"`), and with a filesystem named by its role; see "One screen for the IT office" |
| `unreadable` | one sentence per rated value that could not be read, with the reason's own message, in reading order |

- **What is rated, and where it crosses.** A temperature warns at its `warn_c`
  and is critical at its `danger_c` (`>=` both). Every filesystem row -- `/`,
  and the data directory's when it is a filesystem of its own -- warns at 80 %
  of `used_bytes + available_bytes`, df's denominator, compared in integers,
  never on a rounded percent; the sentence prints df's `Use%`. That is exactly
  where the page's meter turns amber.
- **What is not rated.** CPU usage, per-core usage and memory hang no line, and
  under `ProcSubset=pid` they cannot be read at all; a host rated on them would
  stay `unknown` for good. Their `hardening.proc-subset` never makes the state
  `unknown`.
- **The order of the states.** A warning outranks "not readable", which
  outranks "ok": any crossed line is `warn`, and the unreadable values are
  still listed beside it. With none crossed, any rated value that could not be
  read -- the temperatures, or a filesystem's usage -- is `unknown`: nobody can
  say the host is fine. Only a host whose every rated value was read and none
  crossed is `ok`.
- **A host with no temperature sensor** (a virtual machine) rates nothing
  there. It is judged by its filesystems alone and its `ok` summary says so.
- **A sensor that is there and could not be read** is not a host without
  one. An input that fails or does not parse, a chip whose directory cannot be
  listed, or a fallback thermal zone whose `temp` fails is named in
  `unreadable` ("Temperature cpu_thermal temp1 could not be read."), so a host
  whose every input failed is `unknown`, never the sensor-less `ok`.
- **A filesystem that reports no capacity** (used + available is 0, as some
  FUSE and pseudo filesystems do) gives no usage figure, and is listed in
  `unreadable` ("Usage of / reports no capacity.") rather than rated below 80%.
- `health` is taken from the same reading as `live`, so the two never
  disagree within one answer. The thresholds are not configurable.

**Polling, auditing, upstream.** The route reads this process's own namespace on
every call; nothing is stored and nothing is cached except the data-directory
size. (The history below is the sampler's, and this route neither writes nor
reads it.) The page polls it every 3 s (`HARDWARE_POLL_INTERVAL_MS`), and CPU and
network rates are the difference to the previous call's counters, which the
daemon keeps in memory. It needs a session with the reader role, **is not
audited** -- reading is not an action -- and **reaches no upstream**: no node,
no Kubernetes API, no network at all. A daemon started without a host reader
answers `502 upstream.host-unavailable`.

**The update status file.** `service.update` is what
`deploy/holzkube-manager-update.sh` recorded after its last run that reached a
decision. The script runs as root and writes
`/var/lib/holzkube-manager-update/status.json` -- directory owned by root, mode
`0755`, file mode `0644`, written atomically through a temporary file in the
same directory and `mv`. It is deliberately **not** in the daemon's data
directory: root does not write into a directory an unprivileged user owns.

```json
{"checked_at": "2026-09-28T09:00:12Z", "installed": "v0.1.0", "latest": "v0.1.1", "outcome": "available"}
```

| Field | Meaning |
|---|---|
| `checked_at` | when the run ended, RFC 3339 in UTC |
| `installed` | the version installed when the run ended; `null` only for `failed` |
| `latest` | the newest release the run saw; `null` only for `failed` |
| `outcome` | `current` (installed is the newest), `available` (`--check` found a newer one and changed nothing), `updated` (the newest was installed and came back healthy), `rolled-back` (it did not, and the previous binary was put back), `failed` (the run ended with an error before any of those) |

The daemon only reads it, strictly: at most 4096 bytes, one JSON object, those
four fields, an RFC 3339 time, one of the five outcomes, versions matching
`^v?[0-9A-Za-z.+-]{1,64}$`. A file that is not that is `read-failed` with the
field and the rule named -- never a partially filled status, never an invented
time or version. The path is set with `--update-status-file`
(`HOLZKUBE_MANAGER_UPDATE_STATUS_FILE`), default
`/var/lib/holzkube-manager-update/status.json`.

### Host actions: an order for a root helper

Five actions on the host page: restart the host (`reboot`), shut it down
(`poweroff`), restart holzkube-manager (`restart-service`), run the update
the hourly timer runs (`update`: it looks for a newer release and installs it if
there is one), and check for an update (`check-update`: it only looks, and
installs nothing). **The daemon carries out none of them.** It runs unprivileged
under its hardened unit, and an action route places a one-line order in the
data directory; a root-owned helper started by a systemd path unit --
`deploy/holzkube-manager-host.sh` -- consumes the order, runs one fixed
`systemctl` command for it, and records what came of it in its own directory.

**Confirming.** `POST /api/v1/host/confirm` takes
`{"action": "host.update", "typed": "example-host"}`. `action` is one of
`host.reboot`, `host.poweroff`, `host.restart-service`, `host.update` and
`host.check-update`; anything else is `422` naming `action` ("not a confirmable host action").
**Every host action requires typing the hostname** -- unlike a node's reboot
and shutdown, because there is exactly one host and it is the machine this page
runs on. The check, which takes nothing away, requires it too: no host action
is one click. `typed`, trimmed of surrounding blanks, is compared with the hostname
`uname(2)` reports at that moment; a mismatch is `422` naming `typed` ("does
not match the hostname"), and a hostname that cannot be read is `422` with no
token. Success is `200`:

```json
{"token": "1790586600.K7QX….Zm9v…", "expires": "2026-09-28T10:10:03Z", "action": "host.update"}
```

The token is bound to the action, to the host and to the session that typed:
it is issued for the intent `{action: host.<action>, machine: "@host"}` with a
digest of the session's id, and the action route rebuilds that intent from its
own path and the session the request comes with. `@host` can be no machine's
id, so a node's confirmation never opens a host action and a host confirmation
never opens a node's. **It opens one order.** Every host action asks for the
hostname every time, so a host token is spent by the action route that accepts
it: presented again -- a replayed request, a second tab -- or from another
session, it is `403 forbidden.confirmation-invalid`, and the hostname has to be
typed again. A request the sudo gate answers with `428` does not reach the
check, so the replay after the password finds the token unspent. (A node's
confirmation is unchanged: good for any number of requests until it expires.) The route requires a session and the operator role, is audited as
`action.confirm` with the action (never with `typed`), and is not destructive:
it changes nothing.

**Placing.** `POST /api/v1/host/actions/{reboot|poweroff|restart-service|update|check-update}`
takes `{"confirmation": "<token>"}`. Each route requires a session, the
operator role and an open sudo window (`428 sudo.required` otherwise), and is
audited under its own action, `host.reboot` … `host.check-update`, with no parameter
recorded: the body is only the token. A token for a different action or for a
node is `403 forbidden.confirmation-invalid`, an old one
`403 forbidden.confirmation-expired`. A session without the operator role is
`403 forbidden.role` on the confirm route and on all five action routes.
Success is `202` -- the order is placed and nothing has happened yet:

```json
{"order": {"id": "3f9c2a7b1d4e8f60", "action": "update", "placed_at": "2026-09-28T10:00:05Z", "state": "pending"}}
```

For `restart-service` and `update` the helper ends the very process that
answered; the `202` is written before the helper can act.

**What `check-update` runs.** The helper starts
`holzkube-manager-update-check.service` and waits for it (no `--no-block`), so
the order's result follows the check: `started` is recorded as it begins,
`done` when the unit ended well -- the check looked, and what it found is in
`service.update` -- and `failed` when the check could not look (the unit failed or was ended); the reason is in the check unit's journal (`journalctl -u holzkube-manager-update-check`), and the page points there, since the helper's own journal says only that the order failed. That unit, a oneshot installed with the helper, runs
`/usr/local/sbin/holzkube-manager-update --check`: the update script's look,
which compares the installed version with the newest release and records
`current`, `available` or `failed` in the status file the host answer already
carries as `service.update` (above). Nothing is downloaded or installed, and
the service keeps running. Before it looks, it takes the update script's lock
(`/var/lib/holzkube-manager-update/.lock`, root-only), waiting at most 60 s for
a running hourly update; if that is not enough it ends with exit code 1 and
records nothing, and the order is `failed`.

| Status | Code | When |
|---|---|---|
| `409` | `conflict.host-in-container` | the daemon runs in a container. There are host actions only with the systemd installation; the confirm route refuses too, and nothing is placed. Asked first. Detail: "Host actions are only available with the systemd installation." |
| `409` | `conflict.host-helper-missing` | the root helper is not installed completely (see `actions.missing` below). The confirm route refuses too, and the action route refuses before it looks at the token: nothing is placed. Detail: "The holzkube-manager-host helper is not installed, so no order was placed. The Host page says what to install." |
| `409` | `conflict.host-update-script-missing` | `update` and `check-update` only: the update script both end in, `/usr/local/sbin/holzkube-manager-update`, is not a regular executable file owned by root and writable by nobody else (see `actions.update_script` below). The helper's install commands do not install it. The confirm route refuses `host.update` and `host.check-update` before the hostname is compared, and the action route refuses before it looks at the token: no token, nothing placed. `reboot`, `poweroff` and `restart-service` still go through. Asked after the two above, and before the older helper: it is the reason both update actions share, so the page shows one line for the pair and the routes refuse both with it; the older-helper note stays on the page meanwhile. Detail: "The update script /usr/local/sbin/holzkube-manager-update is not installed, so no order was placed. The Host page says how to install it." |
| `409` | `conflict.host-update-unit-missing` | `update` only: the unit it starts, `holzkube-manager-update.service`, is not a regular file in `/etc/systemd/system` -- absent, a directory, masked (a symlink to `/dev/null`) or a symlink to nothing; a symlink to a unit elsewhere (`systemctl link`) counts as installed. Neither the helper's install commands nor the update script's install it; the hourly update's do (`deploy/HOST-HELPER.md`, "The hourly update"). The confirm route refuses `host.update` before the hostname is compared, and the action route refuses before it looks at the token: no token, nothing placed. `check-update`, which starts the check unit, and `reboot`, `poweroff` and `restart-service` still go through. Asked after the update script, which is the reason both update actions share, and before the older helper and busy: waiting will not cure it. `actions.update_unit` in `GET /api/v1/host` (below) is the same question, so the page turns that one button off before anybody presses it. Detail: "The unit holzkube-manager-update.service is not installed, so no order was placed. The Host page says how to install it." |
| `409` | `conflict.host-helper-outdated` | `check-update` only: the helper is installed but older than this daemon (see `actions.outdated` below) -- its script does not carry out the check, or the check unit is not installed. The confirm route refuses `host.check-update` before the hostname is compared, and the action route refuses before it looks at the token: no token, nothing placed. The four other actions still go through. Asked after the four above. Detail: "The installed holzkube-manager-host helper does not carry out an update check yet, so no order was placed. The Host page says what to reinstall." |
| `409` | `conflict.host-helper-busy` | every action: the helper is still carrying out an update check. It waits for the check unit and picks up nothing else meanwhile, so an order placed then would only be withdrawn after 10 s. Busy means the helper's own last record (`actions.result`) is a `check-update` it `started` and has not yet recorded `done` or `failed` for, less than 3 min ago (its service's limit, after which systemd has ended it) and not before the machine's last boot -- or that the last order this daemon placed is a `check-update` the helper has taken (its file is gone) and recorded nothing for yet, less than a minute after its placement. The update status (`service.update`) has no say: the hourly run writes it as well. The update script lets one run at a time look and record -- a check waits up to 60 s for a running hourly update, the hourly update up to 600 s for a running check, and a run that waited that long ends with exit code 1 and records nothing -- but an update script installed before that lock records beside a check. `actions.busy` (below) is the same answer, which the page turns its buttons off by. The confirm route refuses before the hostname is compared, the action route before it looks at the token: no token, and a refused client keeps the token it had. Asked after the five above, last: the full order is container, missing, update script, update unit, outdated, busy. The placement asks it once more under the slot's lock; a check taken in the moment between the two is refused there with the same `409`, the token then spent and nothing placed. Detail: "An update check is running; wait for it to finish. No order was placed." |
| `409` | `conflict.host-order-pending` | an order still waits for the helper. There is one slot and no queue: the second order is refused and the first stays exactly as it was. Detail: "Another host action is still waiting for the helper. Wait for it to be answered, then try again." |
| `428` | `sudo.required` | the action routes only: the session's sudo window is not open. The client asks for the password again and replays the request with the same token. |
| `403` | `forbidden.role` | the session is a reader's. |
| `403` | `forbidden.confirmation-invalid`, `forbidden.confirmation-expired` | the action routes only: the token is not for this action on this host, was issued to another session, has been used already, or is too old. |
| `502` | `upstream.host-unavailable` | the daemon was started without a host reader, host actions or confirmations. |

The two refusals about the machine, container and helper, come before the body
is read, on both routes: a client that has not been told yet learns it before
the operator has typed anything that would be thrown away. The update actions'
own refusal, a missing update script, comes after them, then the check's own,
an older helper: on the action route before the body, on the confirm route as
soon as the body names the action. A running check comes last, in the same
place, for every action. Every refusal before it is a standing condition that
waiting will not cure; a running check passes.

**The order file.** `<data directory>/host-order`, mode `0600`, holding exactly
one line and nothing else -- no user, no time, no parameter; who asked is in the
audit log:

```
update 3f9c2a7b1d4e8f60
```

The action is one of the five words, the id 16 lowercase hex characters from a
cryptographic random source, then one newline. It is placed exclusively: written
to a temporary name in the same directory, flushed, then linked to `host-order`,
which fails when the name is taken -- that failure is the `409`. The helper
accepts nothing but `^(reboot|poweroff|restart-service|update|check-update) [0-9a-f]{16}$`
on exactly one line of at most 64 bytes, takes the order **before** it reads
it -- a rename to a name of its own in the same directory, the same kind of
claim the daemon's withdrawal makes, so exactly one of the two owns an order --
removes it before it acts, and records its outcome in `/var/lib/holzkube-manager-host/last`, a directory
root owns -- never in the daemon's:

```
3f9c2a7b1d4e8f60 update started 2026-09-28T10:00:06Z
```

Four fields: the id, the action, `started`, `done`, `rejected` or `failed`,
and an RFC 3339 time in UTC. `done` is the check's alone: the helper waits for
the check unit, so for `check-update` it records the end too -- `done` when the
unit ended well, `failed` when it did not -- and `started` is never a check's
last word unless the helper itself was ended while it waited (its service's
3-min limit, a reboot, a kill). The other four stay `started`: their `systemctl`
only queued a job or restarted a service. An order the helper could not trust
has `-` for both id and action (`- - rejected …`, or `- - failed …` when it
could not remove the order); a `started` or `done` one always has both, and a
`done` one is always a `check-update`. The file is `0644` in the helper's own
state directory (`StateDirectory=holzkube-manager-host`, `0755`), so the
unprivileged daemon can read it and not write it.

**No order is left lying.** An order nobody picks up is not harmless: the
helper may be installed but stopped, and whoever started it later would carry
out a reboot nobody asked for any more. So:

- **The 10-s withdrawal.** An order the helper has not taken within **10 s**
  of being placed is withdrawn by the daemon: it claims the file by renaming
  it -- one syscall, and the helper takes an order by a rename as well, so
  whoever acts first, the helper or the daemon, owns the order and the other
  finds it gone -- and removes it. Nothing was done. The
  order's `state` is then `withdrawn` and stays so, and the daemon logs a
  warning naming `systemctl status holzkube-manager-host.path`. The path unit
  starts the helper within a second of the order appearing; ten seconds
  without a pickup means nothing is watching -- unless the helper was waiting
  for an update check, which the routes refuse orders during (`busy`) but a
  wall clock that stepped meanwhile can hide. When the helper's own record says
  so -- another order's `check-update` without an end, or one that ended after
  this order was placed -- the warning names the check unit's journal instead,
  and the page says the helper was busy with a check.
- **The shutdown withdrawal.** A daemon that stops while its last order still
  waits withdraws it the same way as it stops, and logs that nothing was done:
  at boot the helper can run before the daemon starts, so the startup
  withdrawal below would come too late for it.
- **The startup withdrawal.** A daemon that finds an order in the slot when it
  starts withdraws it the same way before it serves: it has placed none yet,
  so that one is a previous process's, and it must not wait for a helper
  started later. The log records that it happened and the file's size, never
  its content. The helper has its own net for the same case: it rejects an
  order older than its age window, which covers a helper that runs at boot
  before the daemon does.

**In `GET /api/v1/host`: `actions`.**

```json
"actions": {
  "order": {"id": "3f9c2a7b1d4e8f60", "action": "update", "placed_at": "2026-09-28T10:00:05Z", "state": "picked-up"},
  "result": {"readable": true, "value": {"id": "3f9c2a7b1d4e8f60", "action": "update", "outcome": "started", "at": "2026-09-28T10:00:06Z"}},
  "available": true,
  "missing": [],
  "outdated": [],
  "update_script": [],
  "busy": false,
  "install_commands": [
    "sudo install -o root -g root -m 0755 deploy/holzkube-manager-host.sh /usr/local/sbin/holzkube-manager-host",
    "sudo install -o root -g root -m 0644 deploy/holzkube-manager-host.path deploy/holzkube-manager-host.service deploy/holzkube-manager-update-check.service /etc/systemd/system/",
    "sudo systemctl daemon-reload",
    "sudo systemctl enable --now holzkube-manager-host.path"
  ],
  "update_script_install_commands": [
    "sudo install -o root -g root -m 0755 deploy/holzkube-manager-update.sh /usr/local/sbin/holzkube-manager-update"
  ],
  "update_unit": [],
  "update_timer": [],
  "update_unit_install_commands": [
    "sudo install -d -o root -g root -m 0755 /usr/local/lib/holzkube-manager",
    "sudo install -o root -g root -m 0644 deploy/holzkube-manager-update.service deploy/holzkube-manager-update.timer /etc/systemd/system/",
    "sudo systemctl daemon-reload",
    "sudo systemctl enable --now holzkube-manager-update.timer"
  ]
}
```

- `order` is the last order this process placed since it started, or `null`:
  `{id, action, placed_at, state}`. `state` is `pending` while the order file
  is still there, `picked-up` once it is gone -- the helper removes an order
  before it acts, so what came of it is `result` -- and `withdrawn` when the
  daemon took it back after 10 s without a pickup (above). `withdrawn` is
  final: nothing was done, and no later answer calls that order picked up.
- `result` is a reading of the helper's `last` file: `host-action.no-result`
  when there is none, `read-failed` when it is not exactly the line above (the
  message names the rule, never the file's bytes; at most 128 bytes are read).
  An `id` and `action` of `-` are sent as empty strings. A client matches
  `result.value.id` against the order it placed.
- `available` is whether a host action can be placed at all: `false` when the
  daemon runs in a container (`container` is `true`), when anything in
  `missing` is listed, or when the daemon was started without host actions.
  The action routes refuse with `409` exactly when it is `false`, so a client
  that offers the actions only when it is `true` is never refused for this.
- `missing` lists what of the root helper is not installed, never `null`, in
  this order, each item `{"item": …, "path": …}`:
  - `script`, path `/usr/local/sbin/holzkube-manager-host`: absent, or not a
    regular executable file owned by root and writable by nobody else;
  - `path-unit`, path `/etc/systemd/system/holzkube-manager-host.path` or
    `/etc/systemd/system/holzkube-manager-host.service`, whichever of the two
    unit files is absent or not a regular file (one item for the pair);
  - `not-enabled`, path
    `/etc/systemd/system/paths.target.wants/holzkube-manager-host.path`: both
    unit files are there but the path unit is not enabled. It is listed only
    then: while either unit file is missing the item is `path-unit` alone,
    because a unit that is not installed cannot be enabled, and the install
    commands enable it in the same run.

  The list is empty exactly when all of the helper is installed.

  The daemon reads these files and asks systemd nothing -- its unit gives it no
  way to reach systemd, and that hardening stays. A path unit that is enabled
  but stopped therefore reads as installed; an order then is withdrawn after
  10 s, and the daemon's log names `systemctl status holzkube-manager-host.path`.
- `outdated` lists what `check-update` needs that an installed helper does not
  have, never `null`, in this order, each item `{"item": …, "path": …}`:
  - `script-outdated`, path `/usr/local/sbin/holzkube-manager-host`: the
    installed script does not name `check-update` on its marker line, so it
    would refuse the order;
  - `check-unit`, path
    `/etc/systemd/system/holzkube-manager-update-check.service`: the unit the
    helper starts for the check is absent or not a regular file.

  It is empty while anything is in `missing` -- the install commands install
  everything, the newer script and the check unit with it -- and when the
  daemon was started without host actions. The four other actions need
  neither, so `available` does not change: with `outdated` not empty only the
  check is refused.

  The marker line is the one line of the script that begins
  `# holzkube-manager-host orders: ` and names, separated by spaces, the orders
  the script carries out. The daemon reads it from the installed script, at
  most 64 KiB and only once the script is one `missing` calls installed; a
  script without that line, with two, or larger than that counts as the helper
  that knows `reboot`, `poweroff`, `restart-service` and `update`. The line only
  decides what is offered: the helper itself refuses every word it does not
  know.
- `update_script` lists the update script when it is missing, never `null`:
  one item, `{"item": "update-script", "path": "/usr/local/sbin/holzkube-manager-update"}`,
  when that file is absent, or not a regular executable file owned by root and
  writable by nobody else -- the test `script` gets in `missing`, read from the
  file alone. Both update actions end in it (`update` starts
  `holzkube-manager-update.service`, which runs it; the check unit runs it with
  `--check`), and while it is listed both are refused with
  `409 conflict.host-update-script-missing`. The three other actions do not
  need it, so `available` does not change. It is asked whatever `missing`
  says, because the helper's install commands do not install it; it is empty
  when the daemon was started without host actions. In a container it says
  what the container's own filesystem has, and the container refusal comes
  first.
- `update_unit` lists the hourly update's unit when it is missing, never
  `null`: one item,
  `{"item": "update-unit", "path": "/etc/systemd/system/holzkube-manager-update.service"}`,
  when that path is not a regular file once symlinks are followed -- absent, a
  directory, masked (a symlink to `/dev/null`) or a symlink to nothing; a
  symlink to a unit elsewhere (`systemctl link`) counts as installed. Only
  `update` starts that unit, so while it is listed only `update` is refused,
  with `409 conflict.host-update-unit-missing`; `check-update` starts the
  check unit, and the other three need neither, so `available` does not
  change. It is asked whatever `missing` says, because neither the helper's
  install commands nor the update script's install it; it is empty when the
  daemon was started without host actions. Where `update_script` is listed
  too, the routes refuse `update` for the script first.
- `update_timer` says whether anything runs the update every hour, never
  `null`, read from files as `missing` is: one item,
  `{"item": "update-timer", "path": "/etc/systemd/system/holzkube-manager-update.timer"}`,
  when that path is not a regular file once symlinks are followed (absent, a
  directory, masked); else
  `{"item": "update-timer-not-enabled", "path": "/etc/systemd/system/timers.target.wants/holzkube-manager-update.timer"}`
  when the link `systemctl enable` makes is not there (never enabled, or
  disabled); else empty. Nothing is refused for it: `update` starts the
  service, not the timer, and works without it. It is asked whatever
  `missing` and `update_unit` say; it is empty when the daemon was started
  without host actions. Not seen: a timer stopped with `systemctl stop` until
  the next boot, and a timer of another name that starts the service.
- `busy` is whether the helper is busy with an update check right now, exactly
  the question behind `409 conflict.host-helper-busy` (above): its last record
  is a `check-update` it `started` and has not recorded `done` or `failed` for,
  less than 3 min ago and not before the last boot, or this daemon's last order
  is a check the helper has taken and not recorded yet, less than a minute ago.
  While it is `true` the helper picks up nothing else and every action route
  refuses; a client offers the five actions only while it is `false`. Always
  sent; `false` without host actions. A helper older than this daemon never
  has a check under way: one from before `check-update` refuses the order
  (and `outdated` keeps it from being placed).
- `install_commands` are the commands that install the helper, run from an
  unpacked release archive: the same four lines as `deploy/HOST-HELPER.md`,
  always sent.
- `update_script_install_commands` is the command that installs the update
  script, run from an unpacked release archive: the same line as
  `deploy/HOST-HELPER.md` § The update script, always sent.
- `update_unit_install_commands` are the commands that install the hourly
  update's unit and its timer, run from an unpacked release archive: the same
  four lines as `deploy/HOST-HELPER.md` § The hourly update and
  `docs/guide.md`, always sent.

On a machine where the helper is not installed -- every installation until its
operator installs it -- the same object reads:

```json
"actions": {
  "order": null,
  "result": {"readable": false, "reason": {"code": "host-action.no-result", "message": "The holzkube-manager-host helper has not recorded an order on this machine."}},
  "available": false,
  "missing": [
    {"item": "script", "path": "/usr/local/sbin/holzkube-manager-host"},
    {"item": "path-unit", "path": "/etc/systemd/system/holzkube-manager-host.path"}
  ],
  "outdated": [],
  "update_script": [],
  "busy": false,
  "install_commands": ["…the four lines above…"],
  "update_script_install_commands": ["…the line above…"],
  "update_unit": [],
  "update_timer": [
    {"item": "update-timer", "path": "/etc/systemd/system/holzkube-manager-update.timer"}
  ],
  "update_unit_install_commands": ["…the four update-unit lines above…"]
}
```

With a helper installed before the check existed, the four older actions are
offered and the check is not:

```json
"actions": {
  "available": true,
  "missing": [],
  "outdated": [
    {"item": "script-outdated", "path": "/usr/local/sbin/holzkube-manager-host"}
  ]
}
```

The Host page then keeps the four other buttons on, turns the check's off with
its own reason, and shows a note in the helper notice's place naming each entry
of `outdated` with `install_commands`; it never shows both notes.

With the helper installed and no update script, the three actions that do not
need it are offered and the two update actions are not:

```json
"actions": {
  "available": true,
  "missing": [],
  "outdated": [],
  "update_script": [
    {"item": "update-script", "path": "/usr/local/sbin/holzkube-manager-update"}
  ],
  "update_unit": []
}
```

The Host page then turns off **Check for updates** and **Check for updates and
install** with one reason line for the pair, keeps the other three on, and
shows a note under the header naming the file with
`update_script_install_commands`. That note appears beside the helper notice
or the older-helper note, since neither set of commands installs the script.

With the helper and the update script installed and no hourly update unit,
four actions are offered and **Check for updates and install** is not:

```json
"actions": {
  "available": true,
  "missing": [],
  "outdated": [],
  "update_script": [],
  "update_unit": [
    {"item": "update-unit", "path": "/etc/systemd/system/holzkube-manager-update.service"}
  ]
}
```

The Host page then turns that one button off with its own reason, keeps the
other four on, and shows a note under the header, after the update script's,
naming the file with `update_unit_install_commands`. When **Check for updates**
is off at the same time for another reason -- an older helper -- the one reason
line under the buttons carries both sentences, the check's first. With the
update script missing as well, the script's reason covers both update buttons,
as the routes refuse in that order.

With the hourly update's unit installed and its timer missing or not enabled,
all five actions are offered as before, and nothing runs the update every
hour:

```json
"actions": {
  "available": true,
  "update_unit": [],
  "update_timer": [
    {"item": "update-timer-not-enabled", "path": "/etc/systemd/system/timers.target.wants/holzkube-manager-update.timer"}
  ]
}
```

The Host page then shows a note under the header, after the update unit's
place, that says nothing runs the update every hour, names each entry of
`update_timer` and shows `update_unit_install_commands`. While `update_unit`
is listed, that note is not shown: the update unit's note carries the same
commands.

A daemon started without host actions sends `available: false`, `missing: []`,
`outdated: []`, `update_script: []`, `update_unit: []`, `update_timer: []` and the result reason "This instance was started without host
actions."

### GET /api/v1/host/history: the host's last day

The daemon's one sampler -- the one that reads every node -- reads this machine
first in every pass, every fifteen seconds, and keeps what it saw under the
host's own subject beside the nodes', in the same file (`history/metrics.bin`
in the data directory). The answer is a node's history answer, key for key:

```json
{"range": "1h", "step_seconds": 15,
 "from": "2026-09-28T09:00:00Z", "to": "2026-09-28T10:00:00Z",
 "series": {"rx": [[1790586000000, 187900], [1790586015000, 190200]],
            "tx": [[1790586000000, 42100], [1790586015000, 41800]],
            "temp:cpu_thermal/temp1": [[1790586000000, 64.4], [1790586015000, 64.9]],
            "temp:rp1_adc/temp1": [[1790586000000, 51.2]]}}
```

- `range` is `1h` (the default), `6h` or `24h`, with the tiers and steps of
  the node history: fifteen-second samples for the last hour, one-minute means
  for the last day. Anything else is `400` Validation naming `range`.
- **The keys are a node's keys**: `cpu` (usage %), `core:<n>` (%), `memory`
  (used/total %), `rx` and `tx` (bytes/s), `temp:<chip>/<label>` (°C) and
  `fan:<chip>/<label>` (rpm), chip and label exactly as `GET /api/v1/host`
  writes them. There is no `read` or `write`: the host has no disk-throughput
  reading.
- **A value not readable at a sample is absent** -- no point for that step, a
  gap, never a `0`. Under a unit with `ProcSubset=pid` there is therefore no
  `cpu`, `core:<n>` or `memory` series at all; with `ProcSubset=all` they fill
  from the next sample on. `series` is always an object, `{}` when nothing is
  in the range, and a series with no point in it is left out.
- **`rx` and `tx` are summed over the physical interfaces only** -- the ones
  `GET /api/v1/host` lists under `physical`. Loopback, bridges and veths carry
  the same traffic again and are never added. A step where any physical
  interface has no rate is left out rather than summed without it; a machine
  with no physical interface records neither.
- **A host read that hangs is a gap, not a stall.** The sampler waits for
  the host at most five seconds; a statfs on a share that stopped answering
  then costs the host its point in that pass and nothing else -- the nodes'
  history and the shutdown write go on. While that read is still stuck, the
  next passes do not start another beside it, and the wall's host tile turns
  grey as its snapshot ages.
- **The rates have their own window.** The sampler measures CPU and network
  against its own previous reading, fifteen seconds before; an open page,
  polling every three seconds, does not shorten it, and the sampler does not
  shorten the page's.
- **Kept for 24 hours and through a restart.** The file is written at most
  every thirty minutes and on shutdown, so a stop and start keeps every point
  before the stop, and the time the daemon was not running is a gap. The host
  is never dropped by the retention that forgets machines no longer in the
  inventory; its points age out after a day like every other.
- Readers; **not audited**; reads memory and reaches nothing. A wall link does
  not open it. Before the sampler's first pass the answer is `200` with
  `"series": {}`. An instance started without a history answers
  `502 upstream.history-unavailable`.

## Cluster templates

Two routes, and **neither of them applies anything**. That is the scope and it
is stated rather than implied: applying a template is provisioning, and
provisioning is the one part of this product that has never run against real
hardware. A route that drove it from a YAML file would move that gap somewhere
harder to see.

`POST /api/v1/cluster-templates/plan` takes a template **as the request body, in
YAML** — not wrapped in a JSON envelope. The document is one an operator wrote
in an editor and keeps in a repository, and escaping every newline to post it
produces a file nobody can read in a request log. Clients send it as
`Content-Type: application/yaml`; this is the one route in the API whose request
body is not JSON, and a client that assumes JSON everywhere labels this document
as something it is not.

It answers with what the document would mean for the machines this installation
knows about right now: which machines each side resolves to, what does not add
up, and a sentence saying so. A class is resolved at the moment the template is
read, which is the whole reason a template is worth more than a list of UUIDs.

The document is parsed **strictly**: an unknown field is a refusal. That is the
opposite of what this API's own Image Factory client does with upstream
responses, and the difference is who wrote the document — an unknown field from
a third party is their addition, and an unknown field here is this operator's
typo.

Two refusals are worth naming because they are what the format makes easy:

- a node set that gives both a `machineClass` and a list of `machines`, because
  one of them would be ignored and nothing says which;
- a `count` with no class, because a count picks from a class and a list of
  machines is already the count.

And one problem is found at plan time rather than parse time, because it needs
the fleet: a machine named in both `controlPlane` and `workers`. Two lists of
UUIDs is exactly where that mistake lives.

An **even control plane is a note and not a refusal**. Four voting members
tolerate no more failures than three do, which is worth saying — but somebody
may be mid-change, and refusing there is a product telling an operator they
cannot do what they are doing.

`GET /api/v1/clusters/{id}/template` writes an existing cluster down as one.
**The export lists machines by UUID and never by class**, and that is a
limitation stated rather than hidden: nothing here can know which of an
operator's labels they meant as the *reason* a machine is in this cluster, and
guessing would produce a document that quietly selects a different set later.
Turning the list into a class is the operator's edit, and it is one line. The
machines are sorted, so two exports of one cluster are the same file and a diff
between them means something.

## Provisioning: the installer reference, SecureBoot and disk encryption

### The installer reference is resolved, never assembled

`.machine.install.image` is resolved against the Image Factory when the plan is
made and carried on the request from there, so the reference an operator
confirmed is the reference the job writes.

It used to be assembled by hand as
`factory.talos.dev/installer/<id>:<version>`, and that string was wrong in three
ways at once, each silent:

- **SecureBoot was not in it.** Up to Talos v1.13 a machine booted from a
  SecureBoot ISO installed a system that is not SecureBoot. Those versions
  require the SecureBoot installer for that install — it carries the signed UKI and systemd-boot, and no
  machine-config flag substitutes for it. `internal/imagefactory` names this
  pairing as "the ISO/installer drift this file's own comments warn about,
  arriving from the one direction nothing checked"; provisioning was that
  direction.
- **The repository name was assumed.** `internal/imagefactory` keeps an ordered
  candidate list (`metal-installer`, then the legacy `installer`, each with the
  SecureBoot suffix when asked for) because which one answers varies by version,
  and warns when it had to fall back. The hand-built string took the legacy name
  unconditionally. Measured against the public Factory on 2026-09-14 at v1.13.9,
  the two ordinary names resolve to the same digest, so this was a latent risk
  rather than an observed wrong image at that version — the SecureBoot one below
  was not.
- **The Factory host was hard-coded**, so an installation pointed at a private
  Factory with `--image-factory` provisioned nodes that pulled their installer
  from the public one.

A schematic named on a plan therefore now requires a configured Factory, and a
failure to resolve is a **refusal with no reference** rather than a fallback —
the same decision `internal/imagefactory` already made for the asset panel.
Up to Talos v1.13, substituting the ordinary installer produces a node that
installs, joins, and is not SecureBoot, with nothing afterwards saying so; a
self-hosted Factory may do the same at later versions. A machine with no schematic
gets Talos's own published installer; there is nothing to resolve for it.

**`secureboot` is stated by the operator.** A schematic id does not carry it —
the same id resolves under `metal-installer` and `metal-installer-secureboot`,
which up to Talos v1.13 are two different images — so the only party who knows
which image was written to the USB stick is whoever wrote it.

The architecture comes from the **stored schematic record**, never from a
constant.

The **upgrade path resolves it the same way**, and it had the same defect with
worse consequences: up to Talos v1.13 a fresh provision that dropped SecureBoot
produced a node that never had it, while an upgrade took it away from a node
that did.

An upgrade plan now reads each node's `SecurityStates.talos.dev` resource and
puts `secureboot` on the plan beside the installer it resolved — the fact is
shown next to the decision it made, so a surprising installer name can be
explained. It is read **from the node** and never remembered from provisioning:
a machine may have been installed by something else, or reinstalled since, and a
stored flag would be this product's memory of a decision rather than the
machine's account of what it is running.

A node that will not say how it booted is **blocked**, not upgraded on an
assumption — either assumption is wrong for half the fleet. So is a node whose
installer cannot be resolved.

`/plan`, `/confirm` and `/apply` require `fingerprint`, the SHA-256 of the
machine's certificate as `/inspect` reports it; without it the answer is
`400 validation.failed`, and the configuration is sent to no other certificate.

### Disk encryption

`POST /api/v1/provision/plan` and `/apply` accept an `encryption` object:
`{"state": bool, "ephemeral": bool, "kind": "nodeID"|"tpm"}`. It emits Talos
`VolumeConfig` documents for the named system volumes alongside the machine
configuration.

**It applies at install and nowhere else.** Talos encrypts a system volume when
the volume is empty — "before mounting the partition, format and encrypt it;
this occurs only if the partition is empty and has no filesystem". Handing the
same configuration to an installed node does not encrypt what is on it, does not
fail, and does not warn. That is why there is no route that turns encryption on
for a running machine: it would report success and change nothing, which is the
worst failure a security control can have.

Two of Talos's four key kinds are offered and two are refused by name, with
reasons rather than as unrecognised values:

| kind | |
|---|---|
| `nodeID` | offered. Protects a drive that leaves the machine and nothing else; the response sentence says so. |
| `tpm` | offered **only with `secureboot`**. The seal is a statement about which kernel booted, and without SecureBoot that measurement can be produced by a kernel somebody else chose. The combination is refused rather than quietly downgraded — and this product can make that check because it knows which image the node is about to boot. |
| `static` | refused. Talos stores the STATE volume's encryption configuration in META in cleartext, so a passphrase written there is a passphrase on the disk it protects — and it would also be in this installation's store and in every backup of it. |
| `kms` | refused. It is the strongest of the four, and offering it would mean holzkube-manager runs that key server: a node whose key server is down does not boot. This product runs outside the cluster so that it is there in the failure where the cluster is not; a fleet that cannot boot without it would be the opposite arrangement. |

EPHEMERAL is written with `lockToState`, which Talos recommends: wiping or
replacing STATE then leaves EPHEMERAL unreadable rather than leaving workload
data recoverable by whoever supplies a new STATE. STATE is not, because a volume
cannot be locked to itself — and that rule is left to Talos's own validator
rather than restated, since two places saying it is two places to disagree.

The documents are built from machinery's own types and validated by Talos's
parser, not written as YAML text. A hand-written document Talos ignores is the
same outcome as no encryption at all, and it looks like success.

## `seen_at`: answered, versus read

A machine view carries `seen_at` alongside its readings, and the two answer
different questions. The readings say when something was last *read* from the
node; `seen_at` says when the node last **answered anything at all**.

They come apart in one case, and it is the useful one: an observation that
opens a connection and then fails its facts read moves `seen_at` and leaves the
snapshot untouched. So a `seen_at` newer than the readings is a machine that is
present and cannot be read — a different repair from one that is absent, and
one an operator cannot reach from the stage alone.

The snapshot is deliberately **not** re-stamped in that case. Nothing was read,
so there is nothing to write, and giving an old reading a new timestamp would
turn a stale fact into one that looks current — which is what the `Field[T]`
read model exists against.

For a long time a half-failed observation persisted nothing at all, so
`seen_at` only moved when a complete reading worked and the two failures were
one record. The field's own documentation described the behaviour it now has.

## Renewing this installation's client certificate

`POST /api/v1/clusters/{id}/client-certificate` issues holzkube-manager a fresh
admin certificate for one cluster.

The cluster card has long warned about this certificate, on a
ladder ending in *"every node in this cluster becomes unreachable at once"*, and
there was nothing to click. A countdown to a door that does not exist is worse
than no countdown: it teaches an operator that the warnings on that screen are
not actionable.

**It touches no node.** The certificate is minted from the cluster's own Talos
certificate authority, which this installation holds, and a node trusts that
authority rather than any particular certificate issued from it — so a fresh one
is accepted the moment it is presented, with nothing rolled and nothing
restarted. This is a different operation from rotating the authority itself,
which changes what every node trusts; that one is below.

**The new certificate is proven before it is kept, and that ordering is the
operation.** Minting is two lines; the way this goes wrong is replacing a
working credential with one that is not, and finding out when the old one
expires — precisely when nobody can get in to fix it. So a connection is opened
with the new certificate and a node has to answer through it before anything is
written. The check is a real connection and not a local signature verification:
verifying against the stored authority would only prove this installation is
consistent with itself, and what has to be true is that the *nodes* still trust
that authority.

Every machine in the cluster is tried, because "this certificate does not work"
and "the node I picked is switched off" are different findings and only the
first is a reason to throw a certificate away.

It is **Destructive** (so it needs the re-authentication window) for the
reason the password change is: it replaces the credential guarding access to a
cluster's PKI.

It is deliberately **not** under the cluster lock. The lock means "nothing may
change this cluster", and this changes nothing on the cluster. Putting it behind
the lock would mean an imported cluster kept read-only on purpose becomes
permanently unreachable the day its certificate expires — the lock turning into
the thing it exists to protect against.

| code | HTTP | when |
|---|---|---|
| `conflict.no-certificate-authority` | 409 | the stored bundle carries an admin certificate and no authority key, so nothing new can be issued from it. The cluster was adopted from a talosconfig that did not carry the authority; the detail says how to get one. |
| `conflict.certificate-rejected` | 409 | the new certificate reached no node, **so the old one was kept and nothing changed**. Its own code because this is the safe outcome of a renewal rather than a failure of one: either every node is unreachable, or the authority in this store is no longer the one the cluster trusts. |

## What Kubernetes knows about a cluster

`GET /api/v1/clusters/{id}/kubernetes` answers the cluster's own view of itself:
the API server's version, its nodes, its pods and its namespaces. `?namespace=`
filters the pods, and the filter is applied by the API SERVER rather than in the
browser -- a cluster with ten thousand pods must not send all of them so that
three can be shown.

These routes are **reads only**. The client was proven against a cluster before
it was allowed to change anything in one. The routes that change things came
later, and each is destructive in the sense of the `Destructive` marking: it
needs the re-authentication window.

| route | what it does |
|---|---|
| `POST /api/v1/clusters/{id}/kubernetes/nodes/{node}/cordon` | takes `{"unschedulable": true|false}`: stops or resumes scheduling onto one node |
| `POST /api/v1/clusters/{id}/kubernetes/nodes/{node}/drain` | answers `202` with a job: cordons, then evicts what would move |
| `POST /api/v1/clusters/{id}/kubernetes/pods/{namespace}/{pod}/restart` | deletes one pod so its controller replaces it |
| `POST /api/v1/clusters/{id}/kubernetes/deployments/{namespace}/{deployment}/scale` | takes `{"replicas": n}` through the scale subresource |
| `POST /api/v1/clusters/{id}/kubernetes/deployments/{namespace}/{deployment}/restart` | rolls the pods out under the deployment's own strategy |
| `POST /api/v1/clusters/{id}/kubernetes/manifest/plan` | says what applying a manifest would do, and writes nothing |
| `POST /api/v1/clusters/{id}/kubernetes/manifest/apply` | applies it with server-side apply |
| `POST /api/v1/clusters/{id}/kubernetes/services/{namespace}/{service}/proxy` | takes `{"port": "...", "path": "/healthz"}` and fetches that path from the service |
| `GET /api/v1/clusters/{id}/kubernetes/pods/{namespace}/{pod}/containers` | which containers the pod has, how each is doing, and a one-line explanation |
| `GET /api/v1/clusters/{id}/kubernetes/pods/{namespace}/{pod}/log` | `?container=&previous=&tail=` — one container's output |
| `GET /api/v1/clusters/{id}/kubernetes/events` | `?namespace=` — what the cluster has reported |
| `GET /api/v1/clusters/{id}/kubernetes/pods/{namespace}/{pod}/events` | the same, filtered by the server to one pod |
| `POST /api/v1/clusters/{id}/kubernetes/object` | takes `{"api_version","kind","namespace","name"}` and answers that object as YAML |
| `GET /api/v1/clusters/{id}/kubernetes/identity` | who this product acts as, and what the cluster says that identity may do. `?as=` previews a candidate without storing it |
| `POST /api/v1/clusters/{id}/kubernetes/identity` | takes `{"user": "...", "groups": [...]}`; an empty user goes back to this product's own certificate |
| `GET /api/v1/clusters/{id}/kubernetes/workloads` | everything that runs: Deployments, StatefulSets, DaemonSets, Jobs and CronJobs |
| `POST /api/v1/clusters/{id}/kubernetes/workloads/{kind}/{namespace}/{name}/scale` | takes `{"replicas": n}`, for the kinds that have one |
| `POST /api/v1/clusters/{id}/kubernetes/workloads/{kind}/{namespace}/{name}/restart` | rolls the pods, for the kinds that have a pod template |
| `GET /api/v1/clusters/{id}/kubernetes/resources` | ConfigMaps, Secrets, claims, Ingresses, autoscalers and disruption budgets |
| `POST /api/v1/clusters/{id}/kubernetes/delete` | takes `{"api_version","kind","namespace","name"}` and removes that one object |
| `GET /api/v1/clusters/{id}/kubernetes/nodes/{node}` | one node's conditions, taints, and how much room the scheduler has left |
| `GET /api/v1/clusters/{id}/kubernetes/usage` | what nodes and pods are USING, from metrics-server |
| `GET /api/v1/clusters/{id}/kubernetes/apps` | `?namespace=&node=` — every app (its top-level controller) with what it uses now, read from the kubelets |
| `GET /api/v1/clusters/{id}/kubernetes/apps/{namespace}/{kind}/{name}` | one app: its pods and containers, the Services that select it, and its events |
| `GET /api/v1/clusters/{id}/kubernetes/apps/{namespace}/{kind}/{name}/history` | `?range=1h\|6h\|24h` — the app's CPU and memory over the last day |
| `POST /api/v1/clusters/{id}/kubernetes/pods/{namespace}/{pod}/exec` | takes `{"container": "...", "command": ["prog","arg"]}` and runs it once |

**Running a command in a container is the most dangerous thing here, and four
decisions make it something this product can offer.**

*It is not a shell.* A command and its arguments go, it runs, the output comes
back. No terminal, no stdin, no session that stays open. `sh -c "..."` is refused
by name (`conflict.exec-refused`) — passing a shell a string is what makes an
archive useless, because it would record `sh -lc` and the interesting half would
sit in an argument nobody reads. `command` is therefore a LIST: a string would
have to be split by something, and whatever split it would be a shell.

*The archive does not hold the command.* The record names the container; the
`command` list is written as `<redacted>`.

*It runs as the operator.* A cluster with no `act_as` set refuses
(`conflict.exec-refused`) rather than quietly using `system:masters` — a fallback
here would be the worst one in the product. Your cluster's audit log therefore
names the person who ran it.

*It is bounded.* One command, a 30-second ceiling, an output cap at 256 KiB. The
output is never archived: it is whatever the workload printed.

A non-zero exit is not an error — `test -f /etc/passwd` returning 1 is
information — so it comes back with whatever was written and the exit reported
alongside.

**There is deliberately no port-forward.** The service proxy already reaches a
workload for reading. A forward means this daemon holding a listener whose
authentication story is nobody's — a second network path into the cluster, owned
by this process. Somebody who needs one has `kubectl` and their own credentials.

| code | HTTP | when |
|---|---|---|
| `conflict.exec-refused` | 409 | a shell with a string, an argument with a line break, or a cluster with no identity to run it as |

**Used and requested are different numbers and both are needed.** A node with no
room left and 5% usage is over-reserved; a node with room left and 95% usage is
about to fall over. Those are opposite repairs, so neither figure substitutes for
the other and this route never mixes them.

**A cluster with no metrics-server answers `200` with `collecting: false`**, not
an error. Talos does not ship one, so that is the ordinary case rather than a
failure — and a `502` would say the cluster is unreachable when it is answering
perfectly well. It is also not zero: "nobody is measuring" and "nothing is being
used" are different facts, the same distinction the node view makes about a
node that was not asked.

**A pod's usage is summed across its containers**, the way `kubectl top pod`
shows it. Reading only the first would report a sidecar-heavy pod as idle.

**This is where "why is my pod Pending" is answered from the node's side.** The
pod's own events say `0/2 nodes are available`, which names no node. A taint, a
kubelet condition, or a node with nothing left to reserve does.

**A pressure condition is bad when it is TRUE**, which is the inversion of
`Ready`. `bad` carries that per condition so a client does not have to know
which way each one reads — a screen that treated them alike would paint a
healthy node red and a full disk green. `Ready` itself is left out: it is on the
node list, and one fact in two places can disagree.

**`NoSchedule` and `NoExecute` are different days of work** — one keeps new pods
off, the other evicts the ones already there — so each taint carries that in
words. `explaining_taints` leaves out the ordinary ones: every Talos
control-plane node carries the control-plane taint, and presenting it as a
finding would tell somebody their cluster is misconfigured on their first visit.

**Requested is not used, and the answer says so.** `cpu_requested` is what the
pods on the node ASKED for, which is what the scheduler reserves; a node at 5%
CPU can still have no room. Pods that have finished hold no reservation and are
not counted — otherwise a CronJob that ran a hundred times would report a node as
full. The pod list behind it is filtered by the SERVER on `spec.nodeName`.

**Each of the six answers a question the workload list cannot**: where the
setting lives, whether a URL reaches the cluster, why a claim is Pending, why a
replica count goes back after somebody scales by hand, why a drain refuses.
`healthy: false` marks the ones that are the REASON something else is stuck, so a
client can put them first rather than burying the finding among forty ConfigMaps.

**Secrets are listed and never read.** Their names and key names are the answer
to "does this namespace have the pull secret"; their values appear nowhere, here
or in the object route, because base64 is not encryption.

**Deleting takes one object and nothing else.** There is no label selector and no
delete-all-in-namespace: the operations that remove many things at once are the
ones where a mistake is unbounded, which is the same reason `--prune` was refused
on the manifest path. Deleting a **Namespace** is refused outright
(`conflict.refused-kind`) — it removes everything inside it, asynchronously, and
nothing stops it once it starts. It is a POST rather than a DELETE because the
archive captures bodies, and *what* was removed is the event.

**A cluster is not only its Deployments.** The storage layer is a DaemonSet, the
database a StatefulSet, the backup a CronJob. Listing only Deployments showed a
workload list with the broken thing absent from it — worse than an empty list,
because an empty list does not imply the thing is not there.

**The numbers mean different things per kind, so they are not flattened.** A
DaemonSet's `desired` is how many nodes match — the cluster's shape, not
somebody's intention. A StatefulSet mid-update is normal, not broken. A Job's
numbers are succeeded and failed. A CronJob has no pods at all between runs, and
`0 of 0 ready` would report a schedule as an outage. Each row therefore carries a
`summary` written for its kind, and clients should show that rather than compute
one.

**A PodDisruptionBudget is judged on whether it is MET, not on whether anything
may be disrupted.** `disruptionsAllowed: 0` is the ordinary, correct state of
every single-replica workload: with one copy, taking it down *is* the outage, so
the budget allows nothing. Flagging that marks every single-replica database in a
cluster permanently, and a warning everybody sees is a warning nobody reads. It is
still said in `detail`, because somebody about to drain a node needs to know this
one cannot be moved without downtime — said, not flagged. `healthy` is false when
`currentHealthy < desiredHealthy`: a pod is already missing, the service is
degraded now, and a drain will be refused on top of that.

**`scalable` and `rollable` say what the kind supports**, so a screen offers only
what exists: a DaemonSet gets no replica field, a Job no roll button. Asking
anyway is refused here by name rather than by the API server's own message —
"the server rejected the request" does not tell somebody that the count they
wanted is the number of nodes.

**Acting as the operator is what makes a cluster's own audit log useful.** By
default every Kubernetes request arrives as `holzkube-manager` in
`system:masters`. A cluster that logs faithfully therefore records that *this
product* scaled a deployment — for every operator, for ever — and cannot answer
the one question an audit log exists for. `system:masters` also bypasses RBAC, so
a cluster cannot express "this person may restart pods in `web` and nothing
else".

When `act_as` is set, requests carry `Impersonate-User` (and optionally
`Impersonate-Group`), and the API server records **both** identities: the
impersonator and the impersonated.

**A refusal is never retried as the administrator.** That rule is what keeps this
from being decorative: with a fallback every request would succeed either way,
the cluster's RBAC would decide nothing, and its audit log would show an
administrator action whenever somebody lacked a role. A `403` comes back as a
`403` and names whose it was.

**Every client carries the identity, including the manifest path.** Impersonating
only the typed calls would attribute reads to the person and writes to the
product, which is the wrong half to get right.

**The preview asks the cluster, and it is the reason this is safe to switch on.**
`?as=` runs a `SelfSubjectAccessReview` for each permission the product actually
issues, as that identity, and answers the cluster's own verdicts and reasons.
Nothing is computed here: RBAC is the cluster's arrangement of roles and
bindings, and any answer derived in this process would be a guess about somebody
else's configuration.

**The value is the cluster's idea of the user** — for OIDC usually the email or
subject, carrying whatever `--oidc-username-prefix` prepends. This product cannot
derive it, so it is written down rather than guessed. Setting it is `Destructive`
and under the cluster lock: nothing in the cluster changes, but a wrong string is
a cluster whose every Kubernetes screen is refused.

**The object route is how the thirteenth question gets answered.** The lists show
chosen fields; a toleration, a node selector or somebody's controller annotation
is not among them, and a product that cannot show the object sends its operator
back to `kubectl` for it. The kind is resolved through the cluster's own
discovery, so a `CustomResourceDefinition` this build has never heard of works.

**A Secret is refused** (`conflict.refused-kind`), not redacted. Its `data` is
base64 rather than encryption, so rendering it puts the credential on the screen.
Redaction was the obvious alternative and is worse: it teaches that looking at
Secrets here is safe, and the first field it misses is a credential on a screen
that promised it was not.

**`managedFields` and the last-applied annotation are removed, and the answer
says so** in `notice`. Both are bookkeeping longer than the object itself, and an
object silently missing fields is how somebody concludes a field is not set when
it is. It is a POST for the same reason the proxy is: the archive captures bodies,
and here nothing else names the object.

**Logs answer the question the rest of this screen cannot.** Everything else says
WHAT is wrong; the log of the container that died says why. `previous=true` is
therefore the flag that matters: a pod in CrashLoopBackOff has printed nothing in
its current container, so a log view without it answers every crash loop with an
empty box. `has_previous` on the container says whether asking would answer.

**A log is cut at the START when it is too long** (1 MiB), because the last lines
are the ones that explain a failure, and the cut is reported as `truncated`.

**Nothing of a log's content is archived.** A log line is whatever the workload
printed — tokens, connection strings, personal data — and the audit archive is
kept forever, so a log in it is a secret in it with no path that removes
it. The archive records that somebody read the log of a named pod. That is also
why this route is a GET with the container in the query while the service proxy
had to be a POST: there the path being fetched *was* the event; here the event is
the pod, and the pod is in the route's own path.

**A pod with several containers is refused rather than guessed at.** Picking the
first would show a sidecar's log and let somebody conclude the application
printed nothing. The refusal names the containers.

**Events carry a notice, and it is part of the contract.** A cluster forgets its
events after about an hour, so an empty list means "nothing reported recently",
never "nothing happened". Both event routes filter on the SERVER — the per-pod
one on `involvedObject` — so a detail screen cannot show another object's
failures under this object's name.

**Container detail carries the previous run**, which is where a diagnosis lives:
exit code 137 is a memory limit, 1 is a throw, `ImagePullBackOff` never started.
`explanation` is computed on the server so that sentence is written once rather
than in the screen, the API and whatever reads the API next.

**A drain evicts rather than deletes**, so a PodDisruptionBudget can refuse it —
and when one does, the answer names the pod and the budget instead of retrying
past it. Pods a DaemonSet owns, mirror pods and pods with `emptyDir` data are
classified before anything is evicted: the first two come straight back, and the
third loses data, so the last needs `delete_local_data` said out loud.

**`restart` on a pod is refused when nothing owns it** (`conflict.nothing-would-recreate-it`).
Kubernetes has no restart verb: it has "delete the pod and let the controller make
another", and those are the same operation only while a controller exists. A
product that deleted a bare pod because somebody clicked restart would have
destroyed something on the strength of a word.

**Scaling and rolling are different operations and the routes say so.** Scaling
changes how many pods there are, through the scale subresource `kubectl scale`
uses. A rollout restart annotates the pod template with
`kubectl.kubernetes.io/restartedAt`, which changes the template hash, which makes
the deployment controller replace the pods under its own surge, `maxUnavailable`
and readiness probes — so the workload stays up. Deleting a deployment's pods one
at a time would take it down, and that is why both exist.

**Kubernetes's view and the inventory's are allowed to disagree, and where they
do, that is the information.** The inventory knows what the machine API says
about a machine. This knows whether the kubelet registered, what the scheduler
will do with the node, and whether somebody cordoned it.

**A pod carries both its phase and its readiness**, because `Running` with
`1/2 ready` is the most misread state in Kubernetes: the phase is the pod's own
claim about its lifecycle, the ready count is whether its containers pass their
probes, and a screen that showed only the first would call a broken workload
healthy. Restarts are summed across containers, the way `kubectl` shows them,
and a container's own waiting reason -- `CrashLoopBackOff`, `ImagePullBackOff` --
is preferred over the pod's usually-empty one.

**An API server that does not answer is not a cluster with no pods.** The route
answers `upstream.*` in that case rather than an empty list, for the reason
the node view gives one layer down: an empty screen is a claim.

| code | HTTP | when |
|---|---|---|
| `conflict.no-kubernetes-authority` | 409 | the cluster's stored bundle carries no Kubernetes authority, so no certificate can be minted for its API server. The cluster can still be managed over the Talos API; the repair is to adopt it again with a talosconfig that carries the authority. |
| `upstream.no-kubernetes-endpoint` | 502 | no control-plane node could say where the API server is. The endpoint is read from a node's own machine configuration -- in the `KubeClusterConfig` document since Talos 1.14 -- rather than assembled from the address the cluster was adopted through. |
| `upstream.kubernetes-unreachable` | 502 | the API server did not answer. |

## One screen for the IT office

    GET /api/v1/clusters/{id}/wall[?namespace=]

    {"generated_at":"2026-09-20T09:59:55Z",
     "nodes":[{"kind":"Node","name":"cp-2","state":"unknown","detail":"not reporting"}],
     "workloads":[{"kind":"Deployment","namespace":"default","name":"api",
                   "state":"down","detail":"0 of 2 ready"}],
     "namespaces":[{"name":"default","total":3,"state":"down",
                    "worst":"api · 0 of 2 ready","stopped":1}],
     "cpu":{…},"memory":{…},"pods":{…},
     "warnings":[{"object":"Pod/api-7c9","reason":"FailedScheduling",
                  "message":"0/3 nodes are available…","count":340,
                  "last_seen":"2026-09-20T09:58:00Z"}],
     "summary":{"ok":4,"warn":2,"down":1,"stopped":1,"unknown":1},
     "host":{"name":"manager-01.homelab.example","state":"warn",
             "reason":"82.1 °C ≥ 80 °C · cpu_thermal"}}

**One route for the whole screen**, and it is the most expensive read in this
product. A wall makes the same call every few seconds for weeks; five routes
would be five chances for one to fail while the other four painted a confident
picture, with nothing on the screen to say which quarter of it was stale. That is
the trade this row in the budget table records.

**The state is decided here, not on the screen.** A tile is a colour, and working
a colour out from four numbers is arithmetic that must not happen in two places —
least of all on a display nobody is standing in front of to notice them
disagreeing.

**Five states, because two would lie three ways.** `ok`, `warn`, `down`,
`stopped`, `unknown`.

- A **CronJob between runs** has no pods. Arithmetic over desired and ready calls
  nought of nought an outage; on a wall that is red every night at three, and by
  the second week nobody looks at the wall. It is `ok`.
- Something **deliberately stopped** is a decision, not a fault. Its own colour,
  so that seeing it is not the same as being alarmed by it.
- A **node nobody is hearing from** is `unknown` and never `ok`. That is the one
  case a wall must never paint green, because it is the case a wall exists for. A
  client must count it with `down` and not with `warn`.

**`generated_at` is what makes the screen honest.** A wall that cannot go stale
lies during exactly the incident it exists for: a daemon that died at two leaves a
confident green screen up all night. A client shows the age at all times — not
only when it is bad, because a number that appears only during trouble is one
nobody has learned to read by then — and stops looking confident past a few
refresh intervals.

**`namespaces` is the same workloads rolled up, and the roll-up is arithmetic,
so it happens here too.** One entry per namespace, carrying the WORST state
inside it and naming whatever decided that — "postgres · 2 of 3 ready" — because
a coloured block with no name sends somebody to go and look, which is the whole
thing a wall exists to save. `worst` is empty when nothing is wrong: an entry
that always carries a sentence is one whose sentence nobody reads.

`stopped` is counted separately and never colours the entry. Something switched
off on purpose is a decision, and a namespace that went amber because somebody
paused a job is a namespace that teaches an operator to ignore amber. But a
namespace where EVERYTHING is stopped is `stopped` and not `ok`, because `ok`
claims it is running and nothing in it is.

**The roll-up is an additional view, never a replacement.** The totals sum to the
length of `workloads`, and every workload that is not running is still in
`workloads` under its own name. A client is free to draw either or both; what it
must not do is show only the entries that are not green, which is how this screen
once came to report "showing 0 of 132" about a cluster running all 132.

**The namespace narrows the workloads and the warnings, and never the nodes.** A
wall that hid a dead node because somebody had left a namespace selected would be
the worst possible failure of this screen.

**Warnings only, newest first, at most six.** The events route answers newest
LAST, because there the sequence is the story; a wall has room for six lines and
they have to be the six most recent, so the order is turned round here rather than
in the thing every other screen shares. `count` is carried because a
FailedScheduling seen 340 times is a different situation from one seen once, and
from four metres that count is the whole message.

**`last_seen` is an instant, not an age**, and the client works the age out. This
field was called `age` and carried an instant anyway, so a wall put
"2026-09-20T09:58:00Z" on a television. The arithmetic belongs in the browser for
once: this screen keeps the last answer up when a refresh fails, and an age baked
in here would freeze at the moment the daemon stopped answering — the one moment
it must not.

**It carries names and states and nothing else.** No addresses, no versions, no
key names. This is the answer most likely to end up on a screen a visitor can
see, and `RoleReader` — whose own definition names "the dashboard left open on a
screen in the hallway" — is what it asks for.

**`host` is the machine holzkube-manager runs on, beside the cluster and not in
it.** `{name, state, reason}`, and nothing more:

- It is the sampler's last snapshot of the host, never a read of its own: a
  wall refreshing every few seconds on every screen costs the host nothing, and
  the tile may trail `GET /api/v1/host` by up to one sampling interval.
- `null` when the daemon has no host reader, or before the sampler's first
  pass. A client then draws no host tile.
- `state` is `health.state` of that snapshot: `ok`, `warn` or `unknown`. When
  the snapshot is **older than 45 s** -- three sampling intervals -- the state
  is `unknown` whatever it said: a sampler that stopped is not a host that is
  fine.
- `reason` is `healthy` for `ok`; for `warn` the first of the crossed lines,
  with ` and {n} more` when there are others, in its **public** wording:
  **the figure first, then ` · ` and the name** -- `82.1 °C ≥ 80 °C ·
  cpu_thermal`, `111.0 °C ≥ 110 °C, critical · cpu_thermal`, `91% used ≥
  80% · data directory` -- where the page's `health.warnings` put the name
  first (`cpu_thermal 82.1 °C ≥ 80 °C`). The wall's tile is one line that
  truncates, and cut at the end it still carries the figure; the name is the
  part a reader can do without. A filesystem is named by its role, `/` or
  `data directory`, never by its mount point (the page says `/mnt/ssd 91%
  used ≥ 80%`). For `unknown`, stale or not, the fixed words `not readable`.
  The unreadable sentences are never sent here: they name paths and carry
  the kernel's errors.
- `name` is the host's name as `uname(2)` gives it, or `holzkube-manager host`
  when that could not be read.
- **It is never in `nodes` and never counted in `summary`.** The host is not a
  Kubernetes node, and counting it would change a cluster's figures by where
  its manager happens to run.
- Name, state and reason only -- no address, no version, no error text --
  because a wall link opens this route and nothing else. The link still cannot
  open `GET /api/v1/host` or `GET /api/v1/host/history`.

## Namespaces, quotas and the cluster's own kinds

    GET /api/v1/clusters/{id}/kubernetes/inventory

    {"namespaces":[{"name":"old-staging","phase":"Terminating","pods_running":0,
                    "quotas":[],"has_limit_range":false,"healthy":false,
                    "notice":"It has been deleted and something in it will not go…"},
                   {"name":"ci","phase":"Active","pods_running":2,
                    "quotas":[{"quota":"build-quota","resource":"cpu",
                               "used":"4","hard":"4","percent":100}],
                    "has_limit_range":true,"healthy":false,
                    "notice":"Its quota is full on cpu…"}],
     "custom_kinds":[{"group":"longhorn.io","kind":"Volume","versions":["v1beta2"],
                      "stored":"v1beta2","scope":"Namespaced","established":true}],
     "notice":"A quota's used figure is what the namespace has reserved…"}

**No namespace parameter.** The answer *is* the namespaces, and narrowing it to one
would be a screen that cannot show the namespace somebody is looking for.

**A namespace stuck `Terminating` is the first finding.** Something in it has a
finalizer nothing will clear, so it hangs — for weeks, in practice — the name cannot
be reused, and every attempt to recreate it fails with "already exists" while every
attempt to use it fails too. `kubectl get ns` shows the word and nothing about what
is holding it. The API server's own condition message does, and `notice` carries
that; where no condition has been written yet, it says so rather than leaving a
blank, because the first seconds of a deletion are not the same as nothing holding
it.

**A full ResourceQuota is the second, and the refusal lands somewhere else.** It is
why the next pod is refused, and the pod's own event says "exceeded quota" in a
namespace whose quota nothing on any screen showed — the most confusing refusal in
Kubernetes after an unbound claim. Only the resources that are actually full are
named; a quota at 6Gi of 8Gi is ordinary and naming it would bury the one that
matters.

**A compute quota with no LimitRange is the combination nobody expects.** Every pod
that does not set requests is refused — not for being too big, but because the quota
cannot account for a pod that asked for nothing. The error says "must specify
limits", which reads as the pod being wrong; it is the namespace that is
half-configured. Only `cpu` and `memory` quotas do this: a quota on
`count/pods` or `persistentvolumeclaims` does not, and warning about it would warn
on most namespaces that have a quota at all.

**Quotas are read from `status`, not `spec`.** Status is where the API server
reports what is in force and what is used; a client reading spec would report a
quota as empty the moment somebody edited it.

**The quota lines come back sorted.** They are built from a map, whose order Go
randomises, and an unsorted answer makes the screen shuffle on every refresh so
nothing is findable twice.

**`pods_running` excludes finished pods**, so an empty namespace reads as empty
rather than as a name — and a namespace whose CronJob has run two hundred times
does not read as busy.

**The cluster's own kinds are listed because the object route can already read
them.** A CustomResourceDefinition this build has never heard of works through the
cluster's own discovery; what was missing was finding out which ones exist, and a
cluster's operators keep their state in them.

**`established: false` is a kind every manifest naming it is refused for**, and
nothing else in a cluster says so. A definition waits like this while its
conversion webhook is unreachable.

**A version the API server does not serve is left out.** Listing it would send
somebody to a version every request for which is refused.

**Objects are not counted per kind.** That would be one list call per definition on
a cluster that can have two hundred, and a screen's worth of numbers nobody asked
for is not worth a request storm.

**A cluster that does not let this identity read apiextensions answers no kinds
rather than failing.** That is not a failure of the namespace screen, and the
client says both readings of an empty list.

## Who may do what

    GET /api/v1/clusters/{id}/kubernetes/access[?namespace=]

    {"administrators":["ServiceAccount ci/deployer","User admin@example.com"],
     "bindings":[{"kind":"RoleBinding","namespace":"web","name":"web-readers",
                  "role_kind":"Role","role_name":"pod-readr","role_exists":false,
                  "subjects":[{"kind":"ServiceAccount","namespace":"web","name":"reader",
                               "checkable":true,"exists":true}],
                  "administrative":false,"healthy":false,
                  "summary":"It names Role pod-readr, which does not exist…"}],
     "roles":[{"kind":"ClusterRole","name":"platform-operator",
               "rules":["everything on every resource"],"administrative":true,
               "bound":1,"built_in":false}],
     "accounts":[{"namespace":"default","name":"default","used_by":["default/bare"],
                  "bindings":1,"administrative":true,"notice":"…can do anything to the cluster"}],
     "notice":"A binding that names a role or a service account which does not exist…"}

**A list of roles is not the answer.** Every question somebody has about RBAC is
about whether an arrangement *works*, and each is answered by two objects
disagreeing — which nothing in the cluster will report, because RBAC has **no
referential integrity, deliberately**, so that a binding may be written before its
role.

**`role_exists: false` is the finding.** A binding naming a role that is not there
grants nothing at all, and looks exactly like one that grants everything it was
written for. `summary` says why RBAC allows it, so the finding does not read as a
bug in the cluster.

**A subject is checked only when it can be.** `checkable` is true for a
ServiceAccount and false for a User or a Group: those live in the identity
provider and no cluster has a list of them. A client must not mark an unchecked
subject as missing — a column saying "does not exist" beside every OIDC user would
teach that the marking is noise, and the real finding would then be invisible.

**`administrators` is not a field anywhere in Kubernetes.** It is every subject
that reaches wildcard verbs on wildcard resources through some binding, and it is
the first thing anybody wants to know. An empty list is a real answer and needs its
caveat: the cluster's own certificate holders are outside RBAC entirely and are not
in it.

**Administrative is decided from the rules, never from the name.** Looking for
`cluster-admin` would miss every hand-written role with `verbs: ["*"]` on
`resources: ["*"]` — the same power under a name nobody recognises, and the usual
way somebody grants it by accident.

**One rule has to carry all three wildcards**, rather than a set of rules carrying
them between them. "`*` verbs on configmaps" and "get on `*`" are both ordinary, and
a check that ORed them would report half the cluster's built-in roles as
administrative — a warning everybody sees is a warning nobody reads. A rule granting
only `nonResourceURLs` is not counted: that is `/healthz` and `/metrics`, not
administration of anything in the cluster.

**`used_by` on a service account is every running pod that runs as it**, and the
`default` account of a namespace is what every pod naming none runs as. A
permission granted there reaches things nobody intended: anything able to run a pod
in the namespace then has it, which is why that combination gets its own sentence.

**`built_in` marks the roles Kubernetes ships.** About seventy, identical on every
cluster, and never what somebody is looking for — so a client can fold them away.
It should fold rather than filter: hiding them for good makes a screen that cannot
answer "does this cluster still have the standard roles".

**`bound: 0` on a role somebody wrote means it permits nothing**, because nothing
grants it. On a built-in role it is ordinary.

**The namespace narrows the namespaced objects only.** ClusterRoles and
ClusterRoleBindings are always in the answer: a cluster-wide grant is not something
a namespace filter should hide, and it is the grant that matters most.

**`RoleOperator`, not `RoleReader`.** This answer names who administers the
cluster, which is a different kind of fact from how many pods are running.

**Nothing here writes.** A wrong RBAC change locks the operator, and this daemon,
out of the cluster. The manifest path exists for anybody who means to change a
binding, with a plan shown first.

## The cluster's storage

    GET /api/v1/clusters/{id}/kubernetes/storage[?namespace=]

    {"volumes":[{"name":"pvc-8f3a…","capacity":"20Gi","phase":"Released","claim":"",
                 "reclaim_policy":"Retain","access_modes":["RWO"],
                 "driver":"driver.longhorn.io","notice":"Its claim is gone and…"}],
     "claims":[{"namespace":"db","name":"postgres-data","phase":"Bound",
                "used_by":["db/postgres-0"],"expandable":true,"notice":""}],
     "classes":[{"name":"longhorn","default":true,"binding_mode":"Immediate",
                 "allows_expansion":true}],
     "notice":"A capacity here is what was provisioned…"}

**The claim list on its own cannot answer the questions storage raises.** It is
one half of a two-sided arrangement, and every field added here is one no claim
carries:

- **Whether deleting it destroys the data.** That is the *volume's*
  `reclaim_policy`: `Delete` destroys, `Retain` keeps. A client should render what
  happens rather than the API's word — it is the most consequential field in the
  answer and the least readable.
- **Who is using it.** `used_by` is every running pod that mounts the claim.
  Nothing but the pods knows this. A `Succeeded` or `Failed` pod is excluded: it
  mounts nothing any more, and counting it is how somebody decides a claim is in
  use when it is not. An empty list on a `Bound` claim is a real and interesting
  answer — storage being paid for and not used.
- **Whether it can be grown.** `expandable` comes from the class's
  `allowVolumeExpansion`, so a screen does not offer an edit the provisioner
  refuses.
- **Why it is Pending.** The claim's own events say "unbound immediate
  PersistentVolumeClaim", which states the thing somebody already knows. `notice`
  names the actual cause, and two of the three are not faults: a class whose
  binding mode is `WaitForFirstConsumer` is *working as configured*, a claim with
  no class is waiting for the default one, and a claim naming a class that does
  not exist will never be provisioned at all.

**`Released` is the row this route exists for.** A volume whose claim is gone and
whose data is still on the disk, held because the reclaim policy said `Retain`. It
is invisible in every namespace view — a PersistentVolume is cluster-scoped — it
counts against nothing, and it is the commonest way a cluster quietly fills its
storage backend. It is also, occasionally, exactly the data somebody needs back,
so `notice` says both.

**The namespace narrows the claims only.** Volumes and classes are cluster-scoped;
hiding them in a namespace view is how a `Released` volume holding somebody's
database stays invisible.

**Two default storage classes, or none, are reported in the notice.** With two the
API server picks one arbitrarily, which is not a choice anybody made; with none a
claim naming no class stays Pending for ever rather than failing, and nothing else
in a cluster will say so.

**A capacity is what was provisioned, never how full the filesystem is.** Nothing
in the Kubernetes API reports the second — only something running inside the pod
can — and a column headed `20Gi` invites exactly that reading, so the notice
refuses it in words.

**Nothing here writes.** Deleting a `Retain` volume is how data goes for good. The
object-delete route already does it for anybody who means it, with the name typed
out; a "clean up volumes" button would be the one in this product whose mistake
cannot be undone at all.

## The cluster's networking

    GET /api/v1/clusters/{id}/kubernetes/network[?namespace=]

    {"services":[{"namespace":"default","name":"api","type":"ClusterIP",
                  "cluster_ip":"10.96.0.11","external":"","ports":["80/TCP → 8080"],
                  "selector":"app=api","endpoints":0,"ready_endpoints":0,
                  "healthy":false,"notice":"Nothing is behind it: no pod matches app=api…"}],
     "policies":[{"namespace":"default","name":"api-lockdown","applies":"app=api",
                  "types":["Ingress"],"selects":0,"healthy":false,"summary":"…protects nothing"}],
     "unprotected":["monitoring","open"],
     "ingress_classes":["nginx"],"default_ingress_class":"nginx",
     "notice":"Endpoints are counted from EndpointSlices…"}

**A Service with no endpoints is the commonest broken thing in Kubernetes, and it
looks completely healthy in every list.** Name, type, ClusterIP, ports — all
present, and every connection to it refused instantly while the workload that
calls it reports a connection error pointing at itself. Counting the endpoints is
the single fact that makes this route worth more than `kubectl get svc`, and
`notice` names the selector that matches nothing: "nothing matches" without saying
*what* does not match leaves somebody where they were.

**`ready_endpoints` is reported beside `endpoints` because an unready endpoint is
excluded from load balancing entirely.** A Service with three endpoints of which
none are ready serves nothing, and it looks better than one with none. `healthy`
is false for both.

**Endpoints come from EndpointSlices**, which is what the kube-proxy on each node
actually load-balances to, in one list for the whole set rather than one call per
Service — the latter turns a screen into a hundred round trips.

**No endpoints is correct for an `ExternalName` Service**, which is a DNS alias and
forwards nothing. A screen that flagged it would be wrong on every cluster that has
one.

**`external` is what reaches it from outside**, and empty for a plain ClusterIP —
which is the answer to "why can I not reach this from my laptop", and one a list of
ports cannot give. A `LoadBalancer` with no address answers "waiting for an
address": Talos ships no load-balancer controller, so that is the ordinary state on
this product's own target.

**The dangerous default in network policies is having none.** A namespace with no
NetworkPolicy accepts traffic from every pod in the cluster. That is Kubernetes's
default and plenty of clusters run that way on purpose, but it is invisible, and
"we have policies" is usually believed about a cluster where two namespaces have
them and eleven do not. `unprotected` lists the namespaces that have pods and no
policy — listed rather than counted, because "eleven namespaces are open" is not
actionable and a list is.

**A policy whose selector matches no pod is worse than no policy**, because
somebody believes it is in force. `selects` is how many pods it currently matches
and `healthy` is false at zero.

**An empty pod selector means every pod in the namespace**, which is the opposite
of how an empty filter reads everywhere else, so `applies` says it in words rather
than as a blank.

**`types` is derived when the policy does not name them** — Ingress, plus Egress
if there are egress rules — because a policy without the field is ordinary and an
empty column would read as a policy that does nothing. A policy with Ingress rules
only leaves outbound traffic entirely alone, which is not what "we have a policy
for that" usually means, and the summary says so.

**An Ingress naming no class in a cluster with no default is one no controller
will ever pick up**, and it looks exactly like a working Ingress. So the classes
and the default are in the answer.

**Nothing here writes.** A NetworkPolicy applied wrongly cuts a cluster off from
itself, including from whatever this daemon needs to reach it. The manifest path
exists for anybody who means to change one, with a plan shown first.

## How full a cluster is

    GET /api/v1/clusters/{id}/kubernetes/capacity

    {"cpu":{"allocatable":"12","requested":"4200m","percent":35},
     "memory":{"allocatable":"46Gi","requested":"18Gi","percent":39},
     "pods":{"allocatable":"330","requested":"74","percent":22},
     "nodes":[{"name":"cp-1","ready":true,"cordoned":false,
               "cpu":{"allocatable":"4","requested":"1400m","percent":35},
               "memory":{...},"pods":{...},"pods_running":24}],
     "notice":"Requested is what the pods asked for…"}

**This is not the usage route and neither substitutes for the other.** Usage needs
a metrics-server and Talos ships none, so on most clusters the usage answer is
correctly "nobody is collecting this" — an honest sentence that reads exactly like
nothing, which is what an operator reported: no resource information anywhere.

This is the figure every cluster has: **allocatable against what the pods
requested**. It is the scheduler's own arithmetic, so it is also what decides
whether the next pod starts, which is the question behind "how full is it" more
often than consumption is. A cluster at 90% requested and 5% used is
over-reserved and will refuse work it could do; one at 20% requested and 95% used
is about to fall over while looking empty. Those are opposite repairs, and a
single number would send somebody the wrong way half the time.

**`allocatable` is not the machine's size.** It is what the kubelet offers the
scheduler: the machine minus what Talos and the system reserve.

**`percent` is `-1`, never 0, when there is nothing to divide by.** A node that
has not reported its allocatable is not a node at 0% full, and a client must show
those differently.

**A cordoned or unready node is left out of the cluster totals, and its pods are
not.** Nothing new will be placed there, so counting its room would report space
that does not exist; the pods already on it are still using it. Both flags are on
every node row so a client can say which nodes were excluded and why.

**Reservations are reproduced here because nothing reports them.** A node does not
publish what has been reserved on it — that is the scheduler's arithmetic — so
this sums the pods. `Succeeded` and `Failed` pods hold no reservation and are
skipped, or a node would read as full because a CronJob ran a hundred times. An
unscheduled pod is attributed to no node, which is usually *because* there is no
room for it.

**A pod's own requests and limits are on the pod row** in the overview, for the
third level of the same question: which pod took the space. Init containers
contribute their **maximum** rather than their sum, because they run one at a
time — summing them overstates every pod that has more than one.

## What runs, and what it is using

    GET /api/v1/clusters/{id}/kubernetes/apps[?namespace=][&node=]

    {"collected_at":"2026-09-26T10:00:00Z","usage_available":true,"notice":"",
     "apps":[{"namespace":"media","kind":"Deployment","name":"jellyfin",
              "pods":2,"ready":2,"restarts":0,"nodes":["w-1","w-2"],
              "cpu_millis":123,"memory_bytes":104857600,
              "cpu_request_millis":100,"cpu_limit_millis":0,
              "memory_request_bytes":0,"memory_limit_bytes":0,
              "usage_known":true,"images":["jellyfin/jellyfin:10.9"]}]}

    GET /api/v1/clusters/{id}/kubernetes/apps/{namespace}/{kind}/{name}

    {"collected_at":"…","usage_available":true,"notice":"",
     "app":{…the same object as in the list…},
     "created_at":"…",
     "pods":[{"name":"jellyfin-7d9c-abcde","node":"w-1","phase":"Running",
              "ready":"1/1","restarts":0,"started_at":"…","ip":"10.244.1.7",
              "cpu_millis":60,"memory_bytes":52428800,"usage_known":true,
              "containers":[{"name":"jellyfin","image":"…","state":"running",
                             "restarts":0,"cpu_millis":60,"memory_bytes":52428800,
                             "usage_known":true,"cpu_request_millis":100,
                             "cpu_limit_millis":0,"memory_request_bytes":0,
                             "memory_limit_bytes":0}]}],
     "services":[{"name":"jellyfin","type":"ClusterIP","cluster_ip":"10.96.0.10",
                  "ports":["8096/TCP"]}],
     "events":[{"type":"Warning","reason":"BackOff","message":"…","object":"Pod/jellyfin-7d9c-abcde",
                "count":3,"first_seen":"…","last_seen":"…"}]}

**An app is the top-level controller**, with its pods folded in: a Deployment
through its ReplicaSets, a CronJob through its Jobs, a StatefulSet, a DaemonSet,
a Job nothing schedules, and a pod nothing owns — kind `Pod`, under its own name.
The Talos control plane is static pods whose controller reference is the Node;
they are listed as `Pod`s, as what they are. Ownership is followed through
`apps/v1` and `batch/v1` only: a pod whose controller is anything else — an
operator's own kind, a ReplicaSet no Deployment manages, a `StatefulSet` of
another group — is listed as a `Pod` too, so `kind` is always one of the six.

**The numbers are read live from each node's kubelet**, through the API server's
node proxy (`/api/v1/nodes/{node}/proxy/stats/summary`), because Talos ships no
metrics-server and every kubelet measures anyway. `cpu_millis` is rounded up the
way `kubectl top` rounds it; `memory_bytes` is the working set, which is what the
kubelet evicts on. Only the nodes the listed pods run on are asked, concurrently,
under one ten-second deadline shared by all of them.

**Unknown is not zero.** `usage_known` is false for an app none of whose pods has
a figure — its node did not answer, or its kubelet has not measured it yet — and
its `cpu_millis` then says nothing. A node whose kubelet did not answer is named
in `notice`, and the other nodes' numbers are still live. When **no** kubelet
answers, the figures come from metrics.k8s.io instead and `notice` says so (per
pod only: containers are then `usage_known:false`). When that is missing too,
`usage_available` is false and `notice` says nobody is measuring — a different
sentence from "these apps use nothing".

**Finished pods are history, not load.** `Succeeded` and `Failed` pods are left
out of every count and sum; a CronJob between runs is still listed, with
`pods:0` and the images its template would run. Requests and limits are summed
over the running containers, native sidecars included; `0` means unset.

**`node` narrows both membership and the numbers**: only apps with a pod on that
node, counted over those pods only — the node page's question is what runs
*here* and what it uses *here*. Sorted by `cpu_millis`, heaviest first, then by
namespace and name. Every list is an array, never null.

**The detail computes the app exactly as the list does**, so the page and the row
that was clicked cannot disagree. `services` are the Services in the namespace
whose selector matches one of the app's pods (an empty selector matches nothing);
`ports` are written the way the network screen writes them — `8096/TCP`, with the
port's name, target port and node port when there are any. `events` are the
newest thirty about the app, its ReplicaSets or Jobs, and its pods — finished
pods included, because a Job's failure is told in the events of the pod that
failed. An app that is not there, or a kind that is not one, is `404
notfound.kubernetes-workload`; the kind is matched without regard to case.

    GET /api/v1/clusters/{id}/kubernetes/apps/{namespace}/{kind}/{name}/history[?range=1h|6h|24h]

    {"range":"6h","step_seconds":60,"from":"…","to":"…",
     "series":{"cpu":[[1790000000000,123]],"memory":[[1790000000000,104857600]]}}

The same shape, ranges and tiers as the machine history, with two series: `cpu`
in millicores and `memory` in bytes, as the list reports them. The sampler reads
each cluster's app list every fifteen seconds; an app whose usage is not known
(`usage_known: false`) records nothing, so its chart has a gap rather than a
zero. The route reads memory and asks the cluster nothing, so whether the app
exists is answered from what the sampler saw: an app with history, or one the
last listing named, is `200` (`"series": {}` when nothing was measured); one the
last listing did not name is `404 notfound.kubernetes-workload`, as is a kind
that is not one. Before the cluster has been listed at all — it is down, or the
daemon has just started — an app with no history is `200` with `"series": {}`
rather than a `404` nobody could vouch for. An unknown cluster is `404
notfound.record`. Forgetting a cluster deletes its apps' history.

## Stopping and starting a workload

    POST /api/v1/clusters/{id}/kubernetes/workloads/{kind}/{ns}/{name}/stop
    POST /api/v1/clusters/{id}/kubernetes/workloads/{kind}/{ns}/{name}/start

    {"stopped":true,"would_start_with":3}

**"Stop this pod" is not a thing Kubernetes has.** Deleting a pod does not stop
it: its controller makes another within seconds — that is the whole point of a
controller and it is why the restart button works. Stopping means telling the
*controller* to want none, and what an operator means by "stop this service" is
always the controller. A pod that nothing owns therefore has no stop, and that is
said (`conflict.cannot-stop`) rather than the pod being deleted and the deletion
called a stop.

**Starting again needs a number nobody wrote down.** Scaling to zero throws the
replica count away, and "start it again" then has no answer but 1 — which
silently runs a three-replica service at a third at the moment somebody is
restoring it. So the count is written onto the workload as the annotation
`holzkube.holzcloud.ch/replicas-before-stop` **before** it goes to zero: an
annotation that outlives a stop that did not happen is harmless, a stop whose
count went missing is not.

It lives on the object rather than in this product's store, deliberately: the
cluster is the thing that knows, this installation can be reinstalled, and
somebody using `kubectl` can see why their deployment has a strange annotation.
Nothing written down means a start uses 1, and `would_start_with: 0` on the
workload row is how a client says so before anybody presses.

**A CronJob and a Job stop by being suspended**, which for them *is* stopping:
they have no replicas, and a suspended CronJob keeps its schedule and runs
nothing. One verb, the two ways Kubernetes expresses it.

**A DaemonSet stops by needing a node nobody is** (since 2026-09-26; it used to
have no stop). Its size is how many nodes match its selector, so there is no count
to set to zero — instead the key `holzkube.io/stopped: "true"`, which no node
carries, is *added* to its pod template's `nodeSelector`, and the selector it had
is written down as `holzkube.io/node-selector-before-stop`. Starting removes
exactly that one key, so a selector somebody changed while it was stopped is not
undone. `stoppable` on the workload row is now `true` for a DaemonSet and
`stopped` reads the key. The refusal this paragraph used to describe — "cordon or
drain the nodes instead" — answered a different question: a cordon leaves a
DaemonSet's own pod exactly where it is.

**Starting is `Destructive` too**, and that is not symmetry for its own sake:
starting something somebody stopped deliberately is as much a change to what the
cluster runs as stopping it was.

## Clearing out what is finished

    GET  /api/v1/clusters/{id}/kubernetes/sweep[?namespace=]
    POST /api/v1/clusters/{id}/kubernetes/sweep   {"items":[…]}

    {"items":[{"kind":"ReplicaSet","namespace":"default","name":"web-7c9",
               "reason":"an older rollout of web, running nothing","age":"6 days"}],
     "notice":"Only things that have finished…"}

**The plan comes first and the plan is the feature.** Nothing here is
recoverable, so the GET says what would be removed and removes nothing; the POST
is a separate request. "It removed more than I expected" is the failure being
prevented.

**The POST removes exactly the list it is given**, rather than recomputing one.
Between a plan and an apply somebody's CronJob can run, and a sweep that
recomputed would remove things nobody saw in the list they approved.

**Every row carries a reason**, because a list of names with no reasons is a list
nobody can check before pressing the button.

**What is deliberately not swept:** a pod that is `Pending`, `Running` or
`Unknown` — `Unknown` especially, since it means a node stopped reporting rather
than that the pod stopped; the **newest** ReplicaSet of a Deployment, which is
what a rollback returns to; a Job a CronJob still owns, because that is the
CronJob's own history and its `successfulJobsHistoryLimit` decides when it goes.
Anything younger than an hour is left alone: a Job that finished a minute ago is
one whose logs somebody may be reading right now, and those logs go with the pod.

**At most 200 objects in one sweep** (`conflict.refused-kind`). The route issues
one delete per item, so without a cap its cost is whatever a plan happened to
contain — and a cluster with four hundred leftover pods is exactly the cluster
somebody presses this on. The refusal means "do it in parts and look at each".

**Something already gone counts as removed.** That was the outcome being asked
for, and reporting it as a failure would make an ordinary race look like a fault.

**Images are not in the list, and that is a fact about Talos rather than a
decision.** The machine API can *list* the images on a node and has no delete.
Image removal is the kubelet's own garbage collection, which runs when the disk
crosses a threshold — so `notice` says who removes them. A button that claimed to
delete images would do nothing at all.

| code | HTTP | when |
|---|---|---|
| `conflict.cannot-stop` | 409 | the thing has no stop: a DaemonSet, whose size is how many nodes match, or a pod nothing owns, where removing it would be a deletion rather than a stop. The detail says what to do instead. |


## Certificates inside a cluster

Read-only, no route of its own: `GET /api/v1/clusters` and
`GET /api/v1/clusters/{id}` carry `node_certificates`, absent until the first
read of that cluster's control planes (a minute after start, then every six
hours).

```json
"node_certificates": {
  "checked_at": "2026-10-12T08:00:00Z",
  "read_nodes": 3, "control_planes": 3,
  "urgency": "none | badge | banner | critical",
  "warning": "the worst certificate, as a sentence",
  "items": [{ "node": "cp-1", "name": "etcd peer", "kind": "authority | issued",
              "subject": "…", "machine": "…", "not_after": "…",
              "days_left": 232, "urgency": "none" }]
}
```

`items` is soonest first, `days_left` is whole days and negative once expired,
and both are computed when the answer is built, so an old reading still counts
down. **An authority** uses the ladder 90 / 30 / 7 days (badge / banner /
critical); **an issued certificate** 14 days (banner) and 3 days (critical),
because Talos renews it by itself and a short time left means a stuck rotation.
A control plane that did not answer on the last pass keeps its previous items
and is counted out of `read_nodes`. No key, and nothing that could be used to
impersonate a node, is in the answer.

`GET /api/v1/clusters/{id}/wall` carries `certificates`: null, or
`{"state": "banner | critical", "name": "<role>", "days_left": n}` for the
soonest certificate at banner or worse. A wall link opens that route, so the
object names the role and the days and no node or subject.

`holzkube_node_certificate_seconds{cluster,node,name,kind}` in `/metrics` is
the same number in seconds, negative once expired.

## Rotating a cluster's certificate authority

Three routes, and the split is the operation's safety rather than REST taste:

| route | what it does |
|---|---|
| `GET /api/v1/clusters/{id}/authority` | the plan: the four passes, every node that will be written, whether a rotation is already in progress, whether the cluster is locked, and the warnings |
| `POST /api/v1/clusters/{id}/authority/confirm` | takes `{"typed": "<cluster name>"}` and answers a token bound to this cluster and this action |
| `POST /api/v1/clusters/{id}/authority` | takes `{"confirmation": "<token>"}` and answers `202` with the job |

**The four passes, in the only order that keeps a cluster reachable.** Every
node accepts the new authority as well as the one it uses now; every node starts
issuing from the new one; holzkube-manager mints itself a certificate from the
new authority and proves it against a node before keeping it; every node stops
accepting the old one. Between passes the cluster trusts two authorities, which
is a working Talos configuration — so an interrupted rotation is **continued**
rather than restarted. The authority being moved to is stored on the cluster's
secrets record for exactly that reason; without it a resumed run would generate
a second new authority and leave the cluster trusting three.

**The refusal is checked after pass 1 and before pass 2**, which is the last
moment at which stopping costs nothing. Every node in the cluster has to answer,
and the ones that did not are named. A node that misses pass 1 refuses the
certificate every other node accepts after pass 2, and nothing afterwards can
repair it: reaching it would need the credential it no longer accepts. This is
the opposite of what a rolling upgrade does with a locked node, and for the
opposite reason.

It is **Destructive** and it **is** under the cluster lock, unlike the renewal
above: this one rewrites the configuration of every node, which is precisely
what an adoption kept read-only says must not happen.

**The Kubernetes authority is not rotated.** Talos keeps the two apart, and
rotating that authority through machine configuration alone would leave every
kubelet holding a certificate the API server does not accept. (Since the Kubernetes
routes were added this product does speak to Kubernetes — see the routes above — but it does
so with a certificate it mints from the stored Kubernetes authority for one hour
and never writes down. Reading that authority is not the same as being able to
replace it safely.)

**What the plan's warnings say, and they are part of the contract:** no rotation
has ever been run against real hardware. Every pass is measured against the
simulator, which models what a node accepts and who issued its certificate. The
mechanism and the refusals are proven; your cluster surviving it is not.

The confirmation is checked by re-deriving the intent from the request rather
than reading it out of the token, so a confirmation issued for rebooting a node
— or for another cluster — does not authorise a rotation.

| code | HTTP | when |
|---|---|---|
| `conflict.no-machines-to-rotate` | 409 | the cluster has no machines recorded, so there is nothing to write |

## Applying a manifest

Two routes, and the split is the point:

| route | what it does |
|---|---|
| `POST /api/v1/clusters/{id}/kubernetes/manifest/plan` | takes `{"manifest": "<YAML>"}` and answers `{"objects": [...], "warnings": [...]}`. It writes nothing. |
| `POST /api/v1/clusters/{id}/kubernetes/manifest/apply` | **admin**, destructive. Takes the same body and answers `{"applied": [...], "failed": [...], "fully_applied": bool}` |

The plan is an operator's; the apply is an admin's, because a manifest can make
its author the cluster's administrator (see the roles section).

**The plan is not a courtesy.** An apply that runs without one is the same genus
as a reset without a confirmation: the operator finds out what it did afterwards.
So each object's `action` is `create` or `update`, and it is decided by **asking
the cluster** whether that object exists — not by reading the manifest, which
looks identical either way. The screen has to ask for the plan before it can ask
for the apply.

**A kind's resource and scope come from the cluster's own discovery.** A cluster
with a `CustomResourceDefinition` has kinds this build has never heard of;
refusing them would make this useless for the manifests people actually apply. A
kind the cluster does not have becomes a warning that names the kind rather than
a stack of discovery words.

**A namespaced object that names no namespace is warned about**, with the
namespace it would land in (`default`). Kubernetes would do that silently, and
finding out afterwards is how a manifest meant for one namespace lands in
another. A cluster-scoped object is sent to the cluster-scoped path — sending it
to a namespaced one answers 404.

**Server-side apply, under this product's own field manager**
(`holzkube-manager`). That is what makes `kubectl get -o yaml
--show-managed-fields` able to say who set a field. When another field manager
owns a field an apply sets, the API server answers `409` and **this product
reports it rather than forcing past it**: forcing takes a value away from
whatever is managing it — usually a controller that will set it back — which is a
fight a management product must not start on its own. `force` is never sent.

**The apply answers `200` with the per-object result even when objects failed,
and `fully_applied: false`.** An apply of ten objects where the sixth conflicts
has changed five things; one status code cannot say which five, and a problem
document would replace the list with a sentence. Only a manifest that could not
be parsed at all — nothing attempted — answers a problem.

**It does not delete.** `kubectl apply --prune` decides what to remove by
comparing against a previous apply, and getting that wrong deletes things nobody
asked about. Removing an object is a separate operation and is not offered.

The body is capped at 1 MiB rather than the 64 KiB every other route gets,
because one rendered chart passes 64 KiB easily.

| code | HTTP | when |
|---|---|---|
| `validation.manifest-invalid` | 400 | the document is empty, is not YAML, or every object in it was unusable |
| `notfound.kubernetes-workload` | 404 | — shared with the workload routes above |

## Reaching a workload

`POST /api/v1/clusters/{id}/kubernetes/services/{namespace}/{service}/proxy` takes
`{"port": "8080", "path": "/healthz"}` and answers
`{"status": 200, "body": "...", "truncated": false}`.

**It fetches; it does not host.** The body comes back as a JSON **string** and the
workload's own content type is not carried at all. That is the decision the route
exists to make: handing back `text/html` from a pod would serve that pod's markup
from this daemon's origin — the origin holding the operator's session cookie — so
any pod in the cluster could script the interface. The screen shows the body as
text in a `<pre>`, never in an iframe and never as HTML.

**A GET is the only method that is ever sent to the workload.** The identity this
product holds is powerful; a proxy that forwarded any method would let anybody
with an operator session drive any in-cluster API — an unauthenticated admin
endpoint on some pod included — with this product's credentials, and the archive
would record "proxy" rather than what was done.

**It goes through the API server's own proxy subresource**, not through a
port-forward tunnel opened by this daemon. So the cluster's authorisation decides
whether this identity may reach that service, and no new listener exists anywhere.
The scheme is `http`: `https` through the proxy would mean deciding what to do
about the workload's certificate, and deciding that quietly is worse than not
offering it.

**It is a POST for a read, and the reason is the archive.** The audit middleware
captures request bodies and not query strings, and on this route the port and the
path *are* the event: "somebody read `/healthz`" and "somebody read
`/admin/users`" must not be the same entry. Both are kept in clear in the archive.
A path in a query string would also sit in the browser's history and the daemon's
access log for no benefit. It is **not** `Destructive`: it cannot write to a
workload, so a confirmation window would be theatre.

**The service is read before it is proxied**, so "there is no such service" is a
different answer from "that path is not served". A non-2xx from the workload comes
back as `status` rather than as an error: a 503 from a health endpoint is the
answer somebody came here for.

**Bounded**: a response is cut at 1 MiB and the cut is reported as `truncated`,
because half a metrics page that looked whole would be read as a complete one. The
call has its own 20-second ceiling rather than the 60 seconds other Kubernetes
calls get — behind it is an arbitrary workload, and a pod that accepts a
connection and never answers is an ordinary broken workload rather than an
exceptional event.

A path containing `..` is refused with `validation.failed`. Measured, so the
reason is stated accurately: such a path does **not** escape into the API server's
own resources — `path.Clean` collapses it and client-go escapes each segment — it
is silently *rewritten*, and the operator would be shown the answer to a question
they did not ask.

## Cluster size

`GET /api/v1/clusters/{id}/scale` answers the question that comes before either
half of scaling: which of this cluster's nodes may be removed, what adding one
would mean, and which machines could join.

**It changes nothing.** Removing a node is that node's own route and adding one
is provisioning; both already existed. What did not exist was the answer, and it
was scattered across etcd's membership, the inventory, and arithmetic somebody
had to do in their head — the part that goes wrong, and in a direction that
feels like caution. Four voting members feel safer than three and tolerate
exactly the same single loss.

Every refusal on this route comes from `upgrade.RefuseIfCannotSpareAVoter`, the
same function `remove-from-cluster` calls, and is carried into the response
**unchanged**. A screen that reached its own verdict would disagree with the
route eventually and would do it quietly: it would look right until somebody
clicked. `reason` is therefore never this route's paraphrase of another route's
refusal.

`members_known` is separate from `voting` because a count of zero that means
"etcd has no voting members" and one that means "etcd was not asked" are
different answers that send an operator to different places. A membership that
cannot be read **does not fail the request**: it is carried into the plan as
`members_problem`, every control-plane node is refused with it as the reason,
and the inventory half of the answer — which machines are in the cluster, which
workers can still go — still comes back. A cluster whose etcd is unreachable is
exactly the cluster somebody is asking this about.

A worker's removal is never gated on the membership. It is not a member.

Machines that cannot join are **listed with a reason** rather than omitted:
"there is nothing to add" and "there are two machines and both are unreachable"
are different situations. Machines belonging to a *different* cluster are left
out entirely — they are not this cluster's business.

## Labels and machine classes

`PUT /api/v1/machines/{id}/labels` **replaces** a machine's labels. Replaces and
not merges: a merge cannot remove anything, so an interface built on one needs a
second operation to delete, and an operator who took a row out of a form would
find it still there afterwards.

A label is the operator's own word about a machine, and that is a contract and
not a description. Everything else on a machine record is something the node
said about itself and is overwritten by the next observation; **nothing observed
ever writes a label**. That is what makes a selector over labels stable — one
over observed facts would silently re-form its set when a node rebooted with a
different disk.

A label set is bounded (32 labels, 63 characters each side) and refused whole
when any entry cannot be read on a screen: a leading or trailing space, or an
unprintable character. Every reason is reported at once in the detail, so a
screen shows them together rather than teaching one per round trip.

`GET /api/v1/machine-classes` lists the named selectors, `PUT
/api/v1/machine-classes/{id}` writes one and `DELETE` removes it.

A selector is an **all-of** over three kinds of condition — `equals`, `present`
and `absent`. There is no "not equal to", deliberately: it reads as a statement
about the machine and quietly includes every machine the label was never written
on, which is how a selector meant to exclude two nodes selects a hundred.

**An empty selector matches nothing, and one is refused rather than stored.**
This is the single most consequential decision in this area. "No conditions"
reads naturally as "everything", which is what a query language usually means by
it — and the thing on the other end of a machine class is a cluster, so a
selector cleared by accident must not quietly become the whole fleet.

Each class is reported with the membership it names **now**, and with a
`sentence` describing its selector in words. The membership is computed on every
read rather than stored: a class is a question and not a group, so a machine
joins by being labelled and leaves by being unlabelled — one place to look when
the membership is not what somebody expected, instead of two that can disagree.

## Accounts and roles

Every route that needs a session also names the least privileged role that may
use it, and a session route that names none **cannot be registered**: the
process refuses to start. That is the same fail-closed shape as the retry
allowlist and the audit redaction allowlist, and it is there for the same
reason — a permission nobody chose is not a permission anybody reviewed.

There are three roles and no more:

| Role | May |
|---|---|
| `reader` | look. Read the fleet, the jobs, the plans and the streams; sign out; change their own password. |
| `operator` | run the fleet: configure, upgrade, provision, reboot, reset, remove a node. |
| `admin` | everything, plus the two things whose blast radius is the instance: manage accounts, and hand out the credentials that make this instance unnecessary. |

The admin-only reads are the ones that hand over a credential or the contents of
a cluster: `talosconfig`, `kubeconfig`, the etcd snapshot and its restore, the
support bundle, the audit archive, and the cluster lock — because unlocking is
what makes every other destructive route reachable.

`POST /api/v1/clusters/{id}/kubernetes/manifest/apply` is admin-only for the
same reason as the kubeconfig: a manifest can be any object of any kind,
including a binding to `cluster-admin`, so applying arbitrary manifests is
holding the cluster's credentials by another route. The plan, which writes
nothing, stays an operator's.

A request from an account without the role answers **403 `forbidden.role`**, and
the detail names the role it needed. It is a 403 and not a 404: everybody who
can receive it has already authenticated against this installation, and hiding
the route would turn "ask an admin" into "file a bug".

**An account with no stored role is an admin.** Every account created before
roles existed has an empty one, and that account was the only account — reading
it as the least privilege would demote an operator out of their own instance on
the upgrade that introduced this. The empty role is not writable: creating an
account with it is a 400.

### Managing accounts

`GET /api/v1/users` lists them. No password hash is ever reported, and there is
no route that returns one — `auth.Users` strips it before the handler sees it,
so the HTTP layer has nothing to leak. `linked_identity` says whether the
account signs in through the identity provider. `linked_provider` carries the
issuer's **host only** (and its port, when it has one), and is absent when the
account is not linked: "which provider" is what an admin deciding whether to
unlink needs, and the issuer's path adds nothing to that. The subject is never
reported, because it is somebody's identifier at a third party.

`POST /api/v1/users`, `POST /api/v1/users/{id}/role`,
`POST /api/v1/users/{id}/password`, `DELETE /api/v1/users/{id}` and
`DELETE /api/v1/users/{id}/identity` are all **Destructive** and behind the sudo
window. Each changes who can reach cluster PKI, which is the argument that made
the operator's own password change destructive.

`DELETE /api/v1/users/{id}/identity` unlinks an account's single sign-on: both
halves of the binding, issuer and subject, are removed, so the next first-use
sign-in through the provider can link a different identity. Admin only. It
answers `200` with the account view (the same shape as a role change), so a
client sees `linked_identity` false. The route is registered whether or not a
provider is configured — a binding left over from a provider that has since been
switched off is exactly the one that needs removing. It is audited as
`user.identity-unlink`, naming the account (`account`, `account_username`) and
nothing from the body: an issuer or subject a client sends there is redacted
rather than kept in an archive nothing removes from. **It ends every session that came in
through the removed link**, the caller's included when it is one of them: a
session signed in through the provider carries a fingerprint of the identity it
came through, and it is signed in only while its account is linked to that
identity — after an unlink, or a relink to another identity, its next request
answers `401`. A session from before the fingerprint existed is held to "the
account is still linked". Password sessions go on: the account — its ID, role
and password — is unchanged. When the caller's own session ended, the server
destroys it before answering, and the answer is still `200` with the account
view (`self` true); `GET /api/v1/auth/me` reports `sso` for the session, which is
how a client knows beforehand. Removing an account also ends its sessions.

| Code | Status | Means |
|---|---|---|
| `conflict.not-linked` | 409 | the account is not linked to single sign-on, so there is nothing to unlink. |

A service account's binding is unlinked like a person's. No provider identity
ever signs in as, or is bound to, a service account — `FindByIdentity` skips
them, `BindIdentity` refuses them, no session is ever started for one, and a
session record that names one is not treated as signed in. But a binding on one
is not hypothetical: before first-use linking counted only people, an instance
whose only account was a service account bound the provider's identity to it.
The list reports such a binding (`linked_identity`, `linked_provider`), and this
route removes it.

Two changes to the same account at the same moment — an unlink and a role
change, say — cannot both be half-applied: the store's revision check refuses the
later write, and every account route answers that with **409 `store.conflict`**
and changes nothing. Reload and try again.

Two refusals are the same rule seen from different sides, and they are separate
codes because the remedy differs:

| Code | Status | Means |
|---|---|---|
| `conflict.self-demotion` | 409 | an account tried to take away its own admin role. Another admin can do it. |
| `conflict.last-admin` | 409 | the change would leave this instance with no admin who is a person. Promote another person first. |

An account **may** delete itself, as long as it is not the last admin who is a
person. Service accounts and the break-glass account do not count, since none
of them can sign in. Somebody
leaving should not have to ask a colleague to remove them; a rule that refused
it is a rule people work around by sharing an account.

The password reset does not ask for the old password, and the account's own
change does. That is not an oversight in either direction: the account's own
change defends against a stolen session, and the reset exists precisely because
nobody has the old password any more.

**Single sign-on binds on first use and only when there is exactly one account
for a person.** With two, there is no answer to "which account is this
identity", and guessing one is how a new provider subject takes over somebody
else's account. Service accounts do not count: they can never sign in through
the provider, so they are never the answer and never make it ambiguous. With
more than one person account no identity is linked, and there is no operation
that links a chosen account — so an unlinked account stays unlinked until it is
the only person account again.

**A first-use link is audited.** The callback that links is a `GET`, which the
audit middleware does not record, so the handler writes the record itself:
action `user.identity-link`, actor `anonymous` (nobody is signed in yet), with
`account`, `account_username` and `provider` (the issuer's host) in `params` and
the caller's address in `src_ip` — never the subject. The outcome is `success`,
or `error` with the `sso_error` code the sign-in page was given. A link whose
intent record cannot be written is not made (`sso_error=link-unrecorded`). It
happens only on an address that accepts the password: on an SSO-only address the
callback links nothing (`sso_error=bind-host`).

**A sign-in and a re-authentication through the provider are audited**, as
`auth.oidc.login` and `auth.oidc.sudo`, written by the callback: actor the
account's username (`anonymous` when none is known), `provider` (the issuer's
host) in `params`, the caller's address in `src_ip`, never the subject. The
outcome is `success`, or `error` with the reason: the `sso_error` or
`sudo_error` code, or `auth.unauthenticated` for a re-authentication that came
back without a session. A callback with no flow behind it is not recorded, since
nothing was started. A sign-in or a sudo window whose intent record cannot be
written is refused.

**`GET /api/v1/auth/oidc/start` answers every caller the same way**, whatever
accounts this instance holds: it sends the browser to the provider, and the
callback decides. It used to refuse early on an address that accepts only single
sign-on — `setup-required` with no person account, `bind-host` with people and
none linked — and each of those told an anonymous caller, with no account at the
provider, something about this instance's accounts that finishing the flow would
not have: the callback on that address answers every identity that is not
linked with `bind-host` before it counts anything.

**Where a sign-in or a re-authentication ends when it fails.** These routes are
browser navigations, so a failure is a `302` with a stable code in the query
string rather than a problem document (which would render as raw JSON in the
address bar). A failed sign-in goes to `/login?sso_error=<code>`, a failed
provider re-authentication to `/?sudo_error=<code>`; the page owns the sentence.
`internal/httpapi/handlers/redirect_codes_test.go` holds every code `oidc.go`
can send to a sentence on the page and a row here.

| `sso_error` | Means |
|---|---|
| `denied` | the provider refused the sign-in (`error=` on the callback), typically an account not assigned to this application. |
| `provider-unreachable` | discovery failed; the local account still works where the password is accepted. |
| `no-flow` | the callback found no flow in this session: it took too long, or started in another browser. |
| `state-mismatch` | the callback's `state` is not the one this session started with. |
| `no-code` | the provider returned no authorisation code. |
| `exchange-failed` | the code could not be exchanged or the ID token not verified; the server log has the detail. |
| `bind-host` | the identity is not linked to any account, and linking is refused on this address (SSO-only). Linking happens from an address that accepts the password. |
| `setup-required` | there is no account at all; setup creates the first one, from an address that accepts the password. |
| `no-person` | accounts exist and none is a person — only service accounts, which never sign in through the provider. Setup refuses once any account exists, so the remedy is an admin creating an account for a person: under Settings → Accounts, or with an admin service account's token through `POST /api/v1/users`. |
| `bind-ambiguous` | more than one account for a person, so a first-use link cannot be inferred. |
| `other-identity` | the one person account is already linked to a different identity. |
| `account-changed` | the account kept changing while the link was being written (a revision conflict, retried once); nothing was linked. Sign in again. |
| `link-unrecorded` | the audit archive could not record the link, so it was not made. |

| `sudo_error` | Means |
|---|---|
| `oidc.not-linked` | the signed-in account is not linked to the provider (a password session of an unlinked account), so the provider cannot confirm for it. |
| `oidc.other-identity` | the re-authentication came back as a different identity than the one signed in. |
| `oidc.no-auth-time` | the provider sent no `auth_time` claim, so freshness cannot be proven. |
| `oidc.not-fresh` | the provider answered from an older session despite `prompt=login`. |

### Service accounts

A service account is an identity that is not a person. It has a role like any
other account and appears in the audit archive under its own name, and it
authenticates by presenting a token on every request rather than by holding a
session.

```
Authorization: Bearer hkm_<43 characters>
```

The asymmetry is enforced in both directions, because an identity reachable two
ways is an identity whose weakest way in is the one that matters. **A password
never signs in a service account** — the refusal is in the password check
itself, not at the sign-in form, and it spends the same work as a wrong password
so the two are not distinguishable by timing. **A token never signs in a
person** — a person has no token hash, and there is no route that would mint one
for them (409 `conflict.not-a-service-account`).

The mirror of that is the two routes that take a password — `POST
/api/v1/account/password` and `POST /api/v1/auth/sudo` — which answer 409
`conflict.not-a-person` to a service account: it authenticates with a token and
has no password to change and none to re-authenticate with — and does not need
one, since its token already satisfies the re-authentication window. Both routes
are genuinely reachable by a service account: each needs only `RoleReader`, and
a bearer token satisfies the CSRF check and the sudo window, so every gate in
front of them hands the request through. Both answered `500 internal.unexpected`
for a while, because `Verify` against an empty hash returns an error rather than
false. There was nothing unexpected about it.

The sudo refusal comes **before** the login throttle. The throttle exists to
slow a password guesser and this caller is not guessing — it has proven its
identity with a token — so spending an address's budget on it would let one
misconfigured automation delay a person signing in from the same address.

`internal/httpapi/handlers/password_test.go` holds this over the package's own
source: every function that calls `auth.Verify` must also ask whether the
account has a password. Two routes were separately, identically wrong, and the
third one to take a password is the one that would not have looked.

Unlike the sign-in refusal above, this one **names the reason**. The two are
different questions: there, an anonymous caller is guessing at usernames and
must learn nothing from the answer; here the caller has already proven which
account it is and is being told a fact about its own account.

`POST /api/v1/service-accounts` mints the account and its token together and
returns the token **once**. There is no route that returns it again, because
only its SHA-256 is stored. SHA-256 and not argon2id: stretching improves
nothing on 256 bits from `crypto/rand`, and the stretch would be paid on every
call a machine makes.

`POST /api/v1/service-accounts/{id}/token` rotates. That is the only revocation
there is — the old token stops working at the instant the new one is minted —
and it is why there is one token per account rather than a set: a set needs
names, expiries and a list, and every one of those is somewhere a forgotten
credential keeps working.

**A bearer token satisfies both the CSRF check and the sudo window**, and each
is a statement about the attack rather than a convenience.

CSRF is an attack on *ambient* credentials: a cookie the browser attaches to a
request the operator never made. A page on another origin can neither read a
bearer token nor cause one to be sent, so the header would protect nothing.

The sudo window exists against a *stolen cookie* — somebody who has the session
and not the password — and re-asking for the password is what separates them. A
token has no such gap: it is put on each request deliberately by whatever holds
it, and there is no second secret to ask for. Demanding one would mean either
giving every service account a password, which is a second and weaker way in, or
making every destructive route unreachable by automation, which is most of what
automation is for. What replaces the window is the token itself: per account,
rotatable, and every use of it recorded under that account's name.

An invalid token leaves the request **anonymous** rather than producing its own
refusal, so there is one sentence for "you are not signed in" rather than two
that differ by which credential was tried.

`GET /api/v1/users` lists service accounts alongside people, marked by `kind`,
with `token_issued_at` and `last_used_at`. `last_used_at` is written
best-effort and at most once a minute: writing it per request would put a store
write in front of every call a machine makes and lose a revision race with
whatever that call was about to do. An empty `last_used_at` means never used.

### Audit

`cluster.import` permits `name`, `endpoint` and `fingerprint` in clear.
**`talosconfig` is deliberately absent from the allowlist**: it carries a client
private key, and the fail-closed default writes `<redacted>` for it. That is the
whole reason `internal/audit/redact.go` is an allowlist and not a denylist.

### The two configurations a cluster hands out

`GET /api/v1/clusters/{id}/talosconfig` and `GET /api/v1/clusters/{id}/kubeconfig`
look alike and are not, and the difference decides what a failure means.

The **talosconfig** is rendered here, from the stored secrets bundle, and
reaches no node. It cannot fail for a cluster whose secrets are on disk. The
certificate in it is minted on demand and is deliberately *not* the one
holzkube-manager dials with: two consumers sharing one credential means revoking
either revokes both, and this instance's own access is the one that has to keep
working when everything else has stopped.

The **kubeconfig** is rendered by a control-plane node, from the machine
configuration it is running, and this route is a passthrough. So it can fail for
reasons the talosconfig cannot — the cluster is unreachable, or has no
Kubernetes yet. The route tries control-plane nodes in turn and stops at the
first that answers, because this is a question about the cluster and any member
can answer it. A cluster with no control-plane node on record is refused with a
sentence saying so rather than with a connection error: the two send an operator
to different places.

Both respond `application/yaml` with a `Content-Disposition` filename and
`Cache-Control: no-store`.

**Both are audited** -- `cluster.kubeconfig` and `cluster.talosconfig`, each with
an empty parameter allowlist: the cluster is in the path and there is no body.
What they hand over is `system:masters` on somebody's cluster and an operator
credential for the Talos API; neither is revocable from here (a CA rotation is
what withdraws them), and "who asked for this and when" is exactly what an
archive exists to answer. Until 2026-10-08 the code audited neither: audit ran
for mutating methods only, so the kubeconfig's documented record was never
written. The same now holds for the etcd snapshot, the support bundle and pod
logs, through the route's `AuditRead` flag.

## Streaming

### One connection per tab, not per panel

`GET /api/v1/stream?topic=…&topic=…` is the only streaming route, and it
carries every panel a browser tab has open.

A connection per panel would be simpler and wrong in a way that only shows up
in use: browsers cap concurrent connections per origin at six, and a node
detail page with kubelet, etcd, apid and dmesg open is already four of them.
The seventh panel would silently never connect.

At most **12 topics** per connection. Each is a follow stream against a node,
so this is a limit on what one browser tab can ask a cluster to do.

**An open stream is checked again.** With every keep-alive, every 20 seconds,
the server asks whether the session or token the stream was opened with is still
valid, and closes the stream when it is not: after a logout, an expiry, a
password reset, a deleted account or a replaced token. The reconnect is then
answered `401`.

### Topics

| shape | meaning |
|---|---|
| `dmesg:<machine-uuid>` | the node's kernel ring buffer |
| `logs:<machine-uuid>:<service>` | one Talos service's log output |

The spelling is a contract: a client sends these strings back on every
reconnect. An unrecognised topic is `400 validation.*` **before any bytes are
written** — an error inside a `200` the client has already begun parsing is
worse than no answer.

### Frames

```
event: message
id: dmesg:abc=41,logs:abc:kubelet=12
data: {"topic":"dmesg:abc","payload":{"line":"…","at":"2026-09-11T…"}}
```

`event` is `message` for output and `gap` for a dropped range. The payload of a
`gap` is `{"missed":N,"through":M}`.

**`id` is the whole cursor set, not this topic's position.** SSE gives a client
exactly one string to hand back, and this connection carries several topics at
different positions — so the browser's own automatic reconnect replays each
topic from where *that* topic stood. A per-topic id would resume one stream
correctly and silently truncate the rest.

A client may send `Last-Event-ID` itself in the same `topic=id,topic=id` form.
An entry that does not parse is skipped rather than refusing the connection: a
malformed cursor should cost a replay from the start of the buffer, not the
whole stream.

### What a gap means, and why it is not optional

The server holds a bounded ring buffer per topic and never blocks on a
subscriber — a browser tab that stopped reading must not be able to apply
backpressure to a Talos node. A subscriber that falls behind therefore loses
events, and **the newest event wins**: the oldest queued one is discarded, so a
slow panel keeps tailing instead of quietly becoming a replay it can never
catch up from.

Every lost event is counted and reported as a `gap`. A client that does not
render it is showing a log with an invisible hole in it, to somebody using that
log to diagnose an outage. That produces confident wrong conclusions, which is
worse than showing no log at all.

### Connection state is *in* the stream

"Nothing is arriving" has four causes that call for four different reactions:

| state | meaning |
|---|---|
| `live` | the upstream stream is open and delivering |
| `reconnecting` | it broke and is being reopened; the node may be fine |
| `rebooting` | the node ended the stream and is expected back — wait, do not investigate |
| `disconnected` | nothing is running and nothing is trying |

They arrive as ordinary events on the same stream (`payload.state`, with a
`payload.reason`), so they are ordered against the log lines around them. A
state carried out of band would arrive whenever it arrived, and
"reconnecting" would appear above lines that predate it.

### The two things that had to land first

The chain could not stream at all before this work, and it failed *silently* —
the wrappers buffered, the handler looked fine, and the panel never filled.

1. Every `ResponseWriter` wrapper in the middleware chain implements
   `Unwrap()`, so `http.ResponseController` reaches the real connection. Only
   `Unwrap` — not hand-written `Flush` and `Hijack` — so the capability is
   exactly the connection's and there is no reimplementation to get wrong.
2. The streaming route clears the process-wide write deadline for its own
   connection with `SetWriteDeadline(time.Time{})`. That timeout is sized for
   argon2id and the login rate limiter and has nothing to say about a stream;
   left in place it kills every stream at the same age.

A route declares `Streaming: true`, and `httpapi.New` **panics at composition
time** if a route is both `Streaming` and `Destructive`: the sudo gate holds a
response back until the window has been refreshed, and a held response is not a
stream.

## Jobs and node actions

### Every destructive endpoint answers 202

`POST /api/v1/machines/{id}/reboot`, `/shutdown` and `/reset` all answer
**`202 Accepted`** with a job id, a `Location` header and the stream topic to
watch — never a `200` with a result.

That is not a style choice. A reboot takes a minute and a reset several, and an
endpoint that waits is an endpoint whose progress nobody can watch and whose
failure arrives as a timeout with no record of how far it got.

The read-only lock these three routes answer to — and the one
`POST /api/v1/machines/{id}/config/apply` answers to — is the lock of **the
cluster the machine belongs to**, read from the inventory. A `cluster` in the
request body does not choose it: until 2026-11-11 it did, and a body that named
no cluster, or an unlocked one, got a node of a locked cluster rebooted.

### Confirmation is server-side, and it is bound to the parameters

Two calls, always:

1. `POST /api/v1/machines/{id}/confirm` with `{action, params, typed}` returns
   `{token, expires, action, params}`.
2. The action endpoint carries that token plus the same `params`.

**The server rebuilds the intent from what was submitted and compares.** A
confirmation for `wipe_mode=user-disks` cannot authorise `wipe_mode=all`,
because the two produce different tokens. A token that carried its own
description would authorise whatever it said while the request did something
else.

The signing key lives in memory and is generated at startup, so a confirmation
does not survive a restart. That is correct: it is a statement about a decision
somebody is making now, and one that outlived its process would be a decision
about a fleet that may have changed.

**The route issues tokens for a fixed set of actions, and `typed` is decided
per action rather than defaulted.**

| action | `typed` required | why |
|---|---|---|
| `node.reboot` | no | asking for a hostname before every reboot is how somebody learns to paste it without reading, and then the typing means nothing on the screen where it matters |
| `node.shutdown` | no | same |
| `node.reset` | **yes**, the hostname | it wipes disks on a real machine |
| `node.remove-from-cluster` | **yes**, the hostname | the node leaves etcd and its record here is forgotten; on a three-member control plane that is a third of the quorum |

Anything else is refused with `validation.*` rather than confirmed. That
refusal is the point: the rule used to be "required for reset, not otherwise",
so `node.remove-from-cluster` inherited "not otherwise" by not being mentioned —
the browser asked for the hostname and the server issued a token to anybody who
asked without one. A default is how a confirmation becomes decoration.

| code | HTTP | when |
|---|---|---|
| `forbidden.confirmation-invalid` | 403 | no token, a forged one, or one for a different action or parameters |
| `forbidden.confirmation-expired` | 403 | the token verified and is too old — read the dialog again |
| `store.cluster-busy` | 409 | another mutating job holds this cluster's lease |
| `store.job-finished` | 409 | a cancel arrived for a job that already ended |

#### Routes that act inside their request hold the lease too

`POST /api/v1/machines/{id}/config/apply` (every mode),
`POST /api/v1/machines/{id}/etcd/restore` and
`DELETE /api/v1/clusters/{id}/etcd/members/{member}` change a cluster inside the
request rather than as a job. They take the cluster's lease for as long as the
request runs, through a job of kind `cluster.exclusive` whose one step waits for
the request to end. So they answer `409 store.cluster-busy` while a job holds the
cluster, and a job submitted while one of them runs is refused the same way. The
hold job is in the job list with the action and machine in its parameters;
cancelling it does not end the hold early, and a hold left behind by a restart is
closed by `Resume` as already done, never parked. A machine in no cluster, and an
instance in `--dry-run`, take no hold.

A config apply in mode `reboot` or `auto` on a control-plane node also asks the
etcd health gate an upgrade asks before each node, after taking the lease:

| code | HTTP | when |
|---|---|---|
| `conflict.etcd-gate` | 409 | the gate says the cluster would not survive losing this node now, or could not be asked; the detail is the gate's sentence. `no-reboot`, `staged` and `try` do not ask. |

The etcd restore does not ask the gate: it is what is done when etcd is already
lost, and the gate would refuse exactly then.

### `GET /api/v1/machines/{id}/reset-preview`

What the machine has, what each scope would do, and what has to be typed. It is
a read, so it is neither destructive nor confirmed — and it is the screen the
confirmation is issued from.

The wipe scopes come back **least destructive first**: a list whose first option
wipes the machine is a list somebody will click through. The pre-selected flags
are `user-disks`, `graceful: true`, `reboot: true` — each the opposite of what
`talosctl reset` does unprompted, and `talos_default_warning` says so on the
screen rather than leaving an operator who knows that tool to assume.

#### A named disk is bound to its identity, not only its name

A name such as `sdb` can stand for another disk after a reboot. Each disk of the
preview therefore carries `identity`: its WWID and serial number as one string,
empty when the node reports neither. A `user-disks` reset sends
`user_disk_ids` in `params`, a JSON object of disk name to identity, with an
entry for every named disk that has one; the confirmation token is signed over
it. `confirm` answers `400 validation.*` when an entry is missing or is not what
the machine's disk list has for that name. At wipe time the node is asked again,
and a named disk whose identity is not the chosen one (including a disk that had
none and now reports one) fails the job with nothing wiped. A disk with no
identity is matched by its name only, and the dialog says so.

### Job states, and what "parked" means

| state | meaning |
|---|---|
| `pending` | created, waiting for the cluster's lease |
| `running` | executing a step |
| `parked` | **interrupted in a step that cannot be checked; a person has to decide** |
| `succeeded` / `failed` / `cancelled` | terminal |

Parked is not a failure mode of the engine. It is the engine's most important
output.

Each step carries a `verifiable` flag, recorded when the job was submitted. A
verifiable step has a paired read-only "did this already happen?" query, so an
interrupted run of it is resumed by asking. An unverifiable step has none —
nothing a node can be asked distinguishes "wiped five seconds ago and booting"
from "booting for another reason" — so an interrupted run parks the job and
`parked_reason` says what to check.

A verifiable step whose question cannot be answered parks too. Two answers are
deliberately "cannot tell" rather than "done": a shutdown whose node does not
answer (the daemon may have started before its network is up), and a reboot
judged against a step start that this host's clock puts in the future or more
than 12 hours back (a host without a battery-backed clock, such as a Raspberry
Pi, can start with its clock far off). A removal's settle wait measured against
such a clock is waited again instead.

If the write that records a step as running fails, the step is not started:
the job fails with that step `failed` and its detail saying nothing was done,
because a step that is not on record would be run again after a crash.

`POST /api/v1/jobs/{id}/cancel` stops at the **next step boundary**. It is
mutating and deliberately **not** destructive: an operator watching something go
wrong should not have to find their password before they can stop it.

### One mutating job per cluster

The lease is per cluster, not global — one slow node must not stop the fleet —
and it is held in memory rather than in the store. A lease that survived a crash
would block every job on that cluster until somebody cleared it by hand, and the
record a crashed job leaves behind already says what happened.

## Power: one model for a cluster, a node and an app

Seven verbs, the same seven for all three targets, decided by the operator on
2026-09-26:

| action | cluster | node | app |
|---|---|---|---|
| `stop` | workers first (each cordoned, drained, shut down), then the control plane one node at a time, the node this daemon reaches the cluster through last | cordon, drain (every PodDisruptionBudget honoured), graceful Talos shutdown; **refused on a control-plane node etcd cannot spare** | scale to zero remembering the count; CronJob and Job suspended; DaemonSet given a selector no node matches; a bare pod deleted |
| `force-stop` | every node shut down at once, no drain | Talos shutdown with `force`, no drain, no etcd check | the stop, then the app's pods deleted with a grace period of zero |
| `start` | Wake-on-LAN to the control plane, wait for the Kubernetes API, Wake-on-LAN to the workers, wait for them, uncordon every node the stop cordoned; disabled nodes skipped | Wake-on-LAN, wait for the Talos API, uncordon; a node that already answers is only uncordoned | the existing start: the remembered count, unsuspended, the selector key removed |
| `disable` | the cluster marked disabled, then `stop` | the node marked disabled, then `stop` | `holzkube.io/disabled: "true"` on the object, then `stop` |
| `enable` | the mark cleared, then `start` | the mark cleared, then `start` | the annotation removed, then `start` |
| `restart` | rolling, one node at a time — workers first — cordon, drain, reboot, wait until it answers and its kube node is Ready, uncordon; **stops at the first node that does not come back healthy** | cordon, drain, reboot, wait for Ready, uncordon | `rollout restart`; not offered for a CronJob, a Job or a bare pod |
| `force-restart` | every node rebooted at once in Talos's FORCE mode | Talos reboot in FORCE mode, no drain, wait, uncordon if it was schedulable before | the app's pods deleted with a grace period of zero; the controller makes new ones; not offered for a bare pod |

"Disabled" means *off, and stays off*: a start refuses while the mark is there, a
cluster start skips a disabled node, and a disabled node that comes up anyway —
somebody pressed its power button — is cordoned by the daemon within a minute and
the journal says so (`power: a disabled node is running; cordoned it ...`). It is
not switched off again behind the back of whoever just switched it on.

### Routes

    GET  /api/v1/clusters/{id}/power
    GET  /api/v1/machines/{id}/power
    GET  /api/v1/clusters/{id}/kubernetes/apps/{namespace}/{kind}/{name}/power

    POST /api/v1/clusters/{id}/power/{action}
    POST /api/v1/machines/{id}/power/{action}
    POST /api/v1/clusters/{id}/kubernetes/apps/{namespace}/{kind}/{name}/power/{action}

`{action}` is one of the seven, literally: each is its own route, so that the
route table can mark the two forced ones — and only those — `Destructive`, and so
that the audit archive records *which* verb was pressed (`cluster.stop`,
`node.force-restart`, `cluster.kubernetes-app-disable`, …). An action that is not
one of the seven has no route and is answered `404` `notfound.route`.

`{kind}` is `Deployment`, `StatefulSet`, `DaemonSet`, `Job`, `CronJob` or `Pod`,
in any case. `Pod` is a bare pod — one nothing owns; a pod with a controller is
refused by name, because stopping it means stopping its owner.

**The POST carries no parameters.** Like every mutating route it still needs
`Content-Type: application/json` and a JSON object body (`{}`) to pass the CSRF
contract; the body is ignored.

The reads need `reader`. The actions need `operator` and the cluster's mutation
lock open (`forbidden.cluster-locked` otherwise). `force-stop` and
`force-restart` additionally need the sudo window (`428` `sudo.required`); the
five careful verbs do not, because they refuse the damaging cases themselves.

### The report

    {"state": "running",
     "disabled": false,
     "actions": [
       {"action": "stop",          "available": true,  "reason": "", "sudo": false},
       {"action": "force-stop",    "available": true,  "reason": "", "sudo": true},
       {"action": "start",         "available": false, "reason": "It is running.", "sudo": false},
       {"action": "disable",       "available": true,  "reason": "", "sudo": false},
       {"action": "enable",        "available": false, "reason": "It is not disabled.", "sudo": false},
       {"action": "restart",       "available": true,  "reason": "", "sudo": false},
       {"action": "force-restart", "available": true,  "reason": "", "sudo": true}]}

`state` is `running`, `stopped`, `partial` (some nodes answer and some do not;
an app wants more than it has ready), `disabled` (the mark wins over whatever the
thing is doing) or `unknown` (nothing could be asked). **All seven actions, always,
in this order.** `reason` is one plain sentence when `available` is false and `""`
when it is true — never omitted. `sudo` is read from the same table the route
table's `Destructive` flag is.

A node's report probes the node live, and for a control-plane node that is up asks
the etcd health gate — the rolling upgrade's — whether the cluster survives losing
it; a cluster's report probes every node in parallel. A node that answers but is
still cordoned from a power action offers `start`, which is its uncordon.

### What an action answers

A cluster or node action is a job: **`202 Accepted`** with `{"job": …, "topic":
"job:<id>"}` and a `Location` header, exactly like the node actions above. The
kinds are `cluster.<action>` and `node.<action>`, and each step is named after the
node it touches (`drain w-1`, `wait for cp-2 to come back`), so the Jobs screen
reads as the walk. Every step can be resumed after a restart of the daemon except
"force-reboot every node at once" when a node does not answer afterwards, which
parks.

An app action is synchronous — a scale, a patch or a few deletes — and answers
**`200`** `{"message": "Scaled web to zero; a start brings back the 3 it ran."}`.

| code | HTTP | when |
|---|---|---|
| `conflict.power-unavailable` | 409 | the action is not available right now; `detail` is the report's sentence for it |
| `sudo.required` | 428 | a forced action without an open sudo window |
| `forbidden.cluster-locked` | 403 | the cluster was adopted read-only |
| `store.cluster-busy` | 409 | another job holds the cluster's lease |
| `notfound.record` | 404 | no such machine or cluster |
| `notfound.kubernetes-workload` | 404 | no such app, or a `{kind}` that is not one of the six |
| `notfound.route` | 404 | an `{action}` that is not one of the seven |
| `upstream.power-unavailable` | 502 | this instance was started without the power model |

### Wake-on-LAN

A start of a node that is off sends a magic packet (six bytes of `0xFF`, then the
MAC sixteen times) for every physical network card the node's last snapshot
recorded, over UDP to port 9, to `255.255.255.255` and to the directed broadcast
of every IPv4 network the daemon's host is on. The MAC addresses come from the
snapshot because a machine that is off cannot be asked; a node that was never read
has none, and its start says so rather than waiting for nothing. **Whether the
card woke is never known from the packet** — it has no answer — so a start is a
wake followed by a wait for the node's API, and the wait's failure names the node
and the two usual reasons (Wake-on-LAN off in its firmware, or a network the
broadcast does not reach). An instance started with `--dry-run` sends no packet.

## Machine configuration

### Nothing leaves this package unredacted

A machine configuration contains the cluster's certificate-authority private
key. "Look at a node's config" is therefore the same feature as "hand the
cluster over" unless every path out goes through one redaction function — and
"every path" is five: the rendered view, the raw tab, the diff, the API
response and the audit log.

The redaction is **in front of the view rather than applied by whoever
remembers**: `machineconfig` hands back redacted views and the handlers have
nothing else to serialise. There is no `?raw=true`, no "show secrets" toggle and
no endpoint behind one.

It is two passes, because they fail in different directions. Machinery's own
`RedactSecrets` knows the schema and removes the fields it names; a sweep for
PEM private-key blocks knows nothing about the schema and catches a key in a
field this build has never heard of. Neither alone is enough — the first misses
what upstream adds after this build, the second misses anything that is a secret
without looking like one. A configuration that does not *parse* still gets the
second pass and is returned with an error alongside, because refusing to show it
would hide the problem and showing it unredacted would hand over the key.

### Routes

| Method | Path | Destructive | Notes |
|---|---|---|---|
| `GET` | `/api/v1/machines/{id}/config` | no | `raw` and `rendered`, both redacted |
| `POST` | `/api/v1/machines/{id}/config/plan` | no | reads, merges locally, changes nothing; the answer carries `base_digest` |
| `POST` | `/api/v1/machines/{id}/config/apply` | **yes** | cluster-scoped; `mode` and `base_digest` required |
| `GET` / `POST` | `/api/v1/patches` | no | list, create-or-edit |
| `GET` | `/api/v1/patches/{id}` | no | including superseded versions |

`plan` is a `POST` because it carries the patches, not because it mutates.

### The diff is structural

A text diff of two YAML documents reports reordering and reindentation as
changes, and reports a list that grew from three entries to four as "one line
added" — which is exactly the change that matters, because it is the shape a
strategic merge patch applied twice produces.

So two findings are named rather than left in the noise:

- `list-changed` carries `len_before` and `len_after`;
- `duplicates` carries the values that appear twice **after** the merge.

`idempotent: false` on a plan is the same finding one step earlier: applying the
set twice differs from applying it once, which is nearly always an append.

### The apply mode is computed, not chosen

`verdict.mode` comes from the changed paths against a curated whitelist, and
anything not on the whitelist is reported as needing a reboot — the conservative
direction, because the alternative is a change that claims to take effect and
does not. The whitelist and the answer depend on the node's Talos version.
`verdict.reboot_mode_available` is `false` from Talos 1.14, which has no `reboot`
apply mode: a change that needs a boot is then answered with `staged`, and
applying `reboot` is refused with `400 validation` on `mode`.

Three cases are called out by name:

- **`.machine.install`** applies, reports success, and changes nothing until the
  next install or upgrade. It is deliberately *not* on the no-reboot list, because
  "no reboot needed" would read as "takes effect now".
- **`.machine.network`** gets `try` and `try_seconds`. A network change that is
  wrong makes the node unreachable, and an unreachable node cannot be told to
  undo it. The countdown is the same number the node uses, or the screen is lying
  about how long is left.
- **a second `staged` apply** is refused with `409 store.staged-pending`. Talos
  accepts it and silently replaces the first, so the operator staged two changes
  and exactly one happens with nothing saying which. The guard is per process and
  in memory — a stored flag would be a claim about the node that only the node can
  answer, and it would go stale the moment somebody rebooted outside holzkube-manager.

### The apply checks what the plan saw

`plan` answers with `base_digest`: the SHA-256 of the snapshot of the active
configuration the plan read — every document, normalised, with the same
redactions as the configuration view, and the same notion of digest as the one
on the drift view. `apply` requires it back, 64 lower-case hex characters. A
missing or malformed value is `400 validation.failed` with the field
`base_digest`; there is no way to leave the check out.

The server reads the node again, forms the digest of that same reading it then
patches from, and compares. If they differ the answer is
`409 conflict.config-changed-since-plan`, nothing is sent, and `detail` says what
changed since the plan: paths with their document prefix and kind (`added`,
`removed`, `modified`, `list changed` with both lengths), at most eight, then
`and N more` — **never values**. When the server no longer holds the earlier
state (it keeps a bounded memory of recent plans in the process, empty after a
restart of the daemon) it refuses all the same, and the sentence says that the
earlier state is no longer available.

Two applies on one node run one after the other. An apply that has to wait for
the first until its own request runs out answers `409 store.conflict` and sends
nothing. A refused apply also leaves the drift baseline alone, which only an
apply that was sent may move.

What this does not do, in so many words:

- A change of nothing but a secret value between plan and apply does not change
  the digest (the snapshot is redacted), so it is not refused, and the apply
  carries the new value on unchanged rather than turning it back.
- The window between reading and sending remains, because Talos's apply call has
  no precondition field. The server keeps it short (one client for reading and
  sending, one lock per node against applies from this process) and cannot close
  it.
- The digest binds the state of the node, not the patch text; the apply sends
  what the request carries.
- A second apply of the same preview after a success is refused, because the
  first apply changed the digest.
- The plan chapter still reads only the first document: the digest
  covers all documents, the diff view of the plan does not.

### Patches are strategic merge only, and append-only

RFC 6902 addresses list entries by index. An index is a claim about a list as it
happened to be when the patch was written; applied to a node whose list is one
longer it edits the wrong entry and reports success. It is refused with its own
code, `validation.patch-not-strategic`, so a client can tell "fix this patch"
from "use the other form".

A patch that is not usable for any other reason — not YAML, or YAML that is not
a mapping — is `validation.patch-invalid`. The two are separate because the
remedies are: one says rewrite the patch in the other form, the other says fix
what you wrote.

Editing a patch writes a **new version** and marks the old one `superseded`. The
old body stays readable, because "what exactly was applied to this node in March"
only has an answer if the thing applied still exists.

### Audit

`config.apply` permits the cluster, the mode, the **patch ids** and
`base_digest` (a hash of the redacted text, not a secret; it says later which
state the operator had looked at). Patch
*bodies* are deliberately absent from the allowlist: a body is arbitrary
configuration, configuration is where the secrets are, and the archive has no
deletion path. A stored patch is readable at its own id for as long as it exists
— which is forever — so the record is complete without the archive holding the
bytes.

## Configuration drift

holzkube-manager reads the active configuration of every node of every cluster
that is not switched off, a minute after it starts and then every three hours,
and keeps one **baseline** per node: the configuration the node had when it was
last known to be right. A later reading that differs from it, and that nothing
this installation did explains, is **drift**. The reading is redacted before it
is compared and before anything is written (see "Nothing leaves this package
unredacted" above); a baseline file holds no secret.

It is a read-only look and runs in `--dry-run` too. Neither route below sends
anything to a node.

### Routes

| Method | Path | Role | Destructive | Action | Notes |
|---|---|---|---|---|---|
| `GET` | `/api/v1/machines/{id}/config/drift` | operator | no | — | the state, the sentence, and the difference over every document when there is drift |
| `POST` | `/api/v1/machines/{id}/config/drift/confirm` | **admin** | **yes** | `config.drift-confirm` | `{ "digest": "<64 hex>" }`; `200` with the same view as the `GET`, now `ok` |

The difference is configuration content, so the `GET` asks for an operator, as
`GET /api/v1/machines/{id}/config` does. `GET /api/v1/clusters`, which a reader
may call, carries states only (below). Neither route is cluster-scoped, so a
cluster adopted read-only can still be confirmed: confirming writes local state
and changes nothing on any node, and neither `--dry-run` nor a cluster lock
refuses it. Neither route has an upstream budget: the answer is worked out from
the last reading held in memory and from the store, and no node is asked while
the request is open.

An instance started without the watch answers both with `502`
`upstream.drift-unavailable`; an unknown machine is `404` `notfound.record`.

The `GET` answers

```json
{
  "machine": "…",
  "state": "ok | baseline-created | settling | drift | unreadable | baseline-damaged | not-read",
  "sentence": "what the state means, in words",
  "checked_at": "…", "read_at": "…",
  "baseline_taken_at": "…", "baseline_source": "first-sight | apply | confirmed",
  "drift_since": "…",
  "digest": "<64 hex>",
  "diff": { "changes": [{ "path": "KubeletConfig.image", "…": "…" }], "paths": ["…"], "duplicates": false },
  "notice": "what a snapshot cannot show"
}
```

`diff` is there only while `state` is `drift`; it is the baseline against the
last good reading, over every document of the configuration, not only the first.
`digest` is the digest of that last good reading and is what the confirmation
sends back. `notice` is part of every answer and says that a change of nothing
but a secret value, such as a rotated token, is not visible: snapshots hold the
redacted configuration. The answer carries no secret value of the cluster.
Lists are never `null`: `changes` and `paths` are empty lists when there is
nothing in them, and so is `items` below.

### The states

| `state` | what it says |
|---|---|
| `not-read` | nothing was read from the node since this daemon started; it is never "ok" and never "no drift" |
| `baseline-created` | the reading just now was the first of this node and is its baseline from here on |
| `ok` | the node has the baseline's configuration |
| `settling` | an apply from this daemon is on its way and has not taken effect yet; a difference is expected for up to 15 minutes |
| `drift` | the node differs from its baseline and nothing this installation did explains it; the only state that has something to confirm |
| `unreadable` | the node could not be read, or its configuration could not be turned into a snapshot; this says nothing about drift in either direction |
| `baseline-damaged` | the stored baseline cannot be trusted; nothing is compared with it and nothing overwrites it |

No path is excepted: every change in any document counts. A node that stops
answering while it drifts keeps `drift_since`; the start of a drift is written
once into the node's record and survives a restart.

### Confirming

`POST .../config/drift/confirm` makes the state the operator looked at the new
baseline ("this is intended"; `baseline_source` becomes `confirmed`). It is
Admin and Destructive, so it needs an open sudo window (`428` without one,
`403` as an operator or reader). The digest is a compare-and-swap: only the state
whose digest was shown is confirmed, and a change after the screen is not
confirmed with it.

| answer | when |
|---|---|
| `400` | the digest is not 64 lower-case hexadecimal characters, or the body is missing; a field error names `digest` |
| `409` `conflict.drift-changed` | the digest is not the one of the reading last taken |
| `409` `conflict.drift-not-read` | no current good reading to confirm: not read since the daemon started, or the last attempt failed |
| `409` `conflict.no-drift` | the node does not differ from its baseline |

The three codes are in the table of codes above. Nothing is written when one of
them is answered.

**An apply from here on top of an open drift does not end it.** When this
daemon sends a configuration to a node that already has a drift, `drift_since`
stays and the sentence names the earlier, never confirmed difference; only
confirming, or the node returning to the baseline, ends it.

### On the cluster list

`GET /api/v1/clusters` and `GET /api/v1/clusters/{id}` carry `config_drift`,
absent until the cluster has been read once and never carrying a difference:

```json
"config_drift": {
  "checked_at": "…",
  "nodes": 3, "read_nodes": 3, "drifted": 1,
  "banner": false, "warning": "",
  "items": [{ "machine": "…", "node": "cp-1", "state": "drift",
              "since": "…", "read_at": "…", "sentence": "…" }]
}
```

`items` is one entry per node by host name; `sentence` is said by the server and
names no path and no value, and for `unreadable` and `baseline-damaged` it is a
fixed sentence without the error text, because a reader may see this list.
`banner` is `true`, with `warning` naming the oldest node and counting the
others, once a drift has run unconfirmed for 24 hours counted from its start;
the server computes it, the interface only shows it.

### Audit

`config.drift-confirm` records the **node** and the **digest in clear**. The node
is `params.machine`, written by the server from the path after the redaction, so
a body key `machine` does not decide it, and any other body key stands as
`<redacted>`; the digest is a hash, harmless, and says which state was declared
right. The node is in `machine_id` as well, as on every node route.

### Metrics

Four series in `/metrics`, derived from the same memory and never from a node at
scrape time, so a value is up to one pass (three hours) old:

- `holzkube_node_config_drift{cluster,node}`: `1` for a known drift, `0` for a
  node that was read and matches. A node nobody has read, cannot read, or whose
  baseline is damaged has no series, never `0`.
- `holzkube_cluster_config_drift{cluster}`: `1` when any node of the cluster
  has a known drift, `0` only when every node has a verdict and none differs;
  absent while part of the cluster is unjudged and none of the rest differs.
- `holzkube_cluster_config_nodes_judged{cluster}`: how many nodes have a verdict
  (compared with a baseline, or known to drift), written for every cluster that
  was read, also with `0`. Compare it with the number of nodes to see partial
  coverage.
- `holzkube_node_config_read_age_seconds{cluster,node}`: the age of the last
  good reading, never present for a node that was not read.

`node` is the host name, the same exception to "no machine is a label value" that
`holzkube_node_certificate_seconds` makes. What the daemon does not see (a field
that `Redact` does not cover, a rotated secret value) and what a read-only
reading costs a node are in `docs/guide.md`.

## Alerting

holzkube-manager looks at what it already knows every 30 seconds and tells one
webhook when something **starts** needing attention, becomes worse, or is fine
again. It reports transitions, not states: a condition that stays is not sent
again. There is no heartbeat, so silence from the channel does not say that all
is well; if the machine holzkube-manager runs on is down, nothing is sent.

Asking a node is not part of it. It reads what the screens and `/metrics` read,
and the temperatures and disks the history sampler reads for the charts.

### Routes

All three are an administrator's, the read too.

| Method | Path | Role | Destructive | Action | Notes |
|---|---|---|---|---|---|
| `GET` | `/api/v1/alerting` | **admin** | no | — | the setting and what became of it; never the address |
| `PUT` | `/api/v1/alerting` | **admin** | **yes** | `alerting.configure` | `{ "url"?, "enabled"?, "disabled_kinds"? }`; `200` with the same view as the `GET` |
| `POST` | `/api/v1/alerting/test` | **admin** | no | `alerting.test` | one test message to the stored address; the body is not read |

**The webhook address goes in and never comes out.** It may carry a token. No
answer of these routes holds it, the one to the `PUT` included, and no error
repeats what was sent. What is shown of it is the scheme, the host and the port.

In the `PUT`, a field left out or `null` stays as it is. An empty `url` removes
the address. A first address with `enabled` left out switches the channel on.
`disabled_kinds` replaces the list of switched-off kinds. `<redacted>` as `url`
is refused, so that an answer or a record sent back does not replace the stored
address with the placeholder.

A new address, or switching the channel on, is confirmed by one message of kind
`test`. Switching it on records what is open at that moment and names it there,
instead of reporting each as new.

### The view

```json
{
  "state": "on",
  "configured": true, "enabled": true, "dry_run": false,
  "target": { "display": "https://ntfy.example.com", "scheme": "https",
              "host": "ntfy.example.com", "port": "", "plain": false, "loopback": false },
  "kinds": [{ "kind": "node-unreachable", "label": "Node not reachable", "enabled": true }],
  "changed_at": "…",
  "delivering": { "at": "…", "attempts": 1, "next_attempt_at": "…", "class": "timeout" },
  "last_delivery": { "at": "…", "ok": true, "class": "ok", "status": 204, "attempts": 1 },
  "last_test": null,
  "open": [{ "kind": "node-unreachable", "severity": "critical",
             "sentence": "cp-1 (homelab) is not reachable.", "since": "…", "announced": true }],
  "events": [{ "id": "e_…", "at": "…", "kind": "node-unreachable", "transition": "attention",
               "severity": "critical", "sentence": "…", "delivery": "delivered" }]
}
```

Lists are never `null`. `target`, `delivering`, `last_delivery` and `last_test`
are `null` when there is nothing to say. `kinds` holds all eight. `events` is the
newest first, at most 50; `delivery` is `pending`, `delivered`, `failed` or
`not-sent`, and one entry with the transition `baseline` stands for what was
open when watching began. `plain` marks `http://`, where the token travels
unencrypted; `loopback` marks an address that does not leave the machine.

| `state` | what it says |
|---|---|
| `not-set-up` | no address is stored |
| `paused` | there is an address and the channel is off |
| `dry-run` | the channel is on and the process runs with `--dry-run`: nothing is sent |
| `on` | changes are sent |

The test message answers `200` also when the receiver did not take it, because
the route made its attempt:

```json
{ "at": "…", "ok": false, "class": "refused-by-endpoint", "status": 401 }
```

### The document

The body of the `POST` to the webhook, `Content-Type: application/json`. It is a
published interface, version 1: keys may be added and the version stays;
renaming or removing one, or changing what one means, needs a new version.

```json
{
  "version": 1,
  "kind": "attention",
  "delivery_id": "d_3f9c0a6e51b24f08",
  "created_at": "2026-10-16T08:05:00Z",
  "source": "holzkube-manager",
  "title": "1 thing needs attention, 1 recovered",
  "message": "cp-1 (R&D) is not reachable.\nThe etcd snapshots of R&D are on schedule again.\n…and 3 more",
  "text": "1 thing needs attention, 1 recovered\ncp-1 (R&D) is not reachable.\nThe etcd snapshots of R&D are on schedule again.\n…and 3 more",
  "open": 2,
  "events": [
    { "id": "e_91b2c4d0a7e35f61", "condition": "node-unreachable", "key": "node-unreachable/n_7d41e8b2c9a05f36",
      "transition": "attention", "severity": "critical",
      "cluster": { "id": "c1", "name": "R&D" }, "node": { "id": "n_7d41e8b2c9a05f36", "name": "cp-1" },
      "since": "2026-10-16T08:00:00Z", "sentence": "cp-1 (R&D) is not reachable." }
  ],
  "more": 3
}
```

| key | what it holds |
|---|---|
| `version` | `1`; read it first |
| `kind` | `attention`, or `test` for the test message and the confirmation of a new address |
| `delivery_id` | the same for every retry of one document |
| `created_at` | when the document was put together, UTC in whole seconds |
| `source` | `holzkube-manager` |
| `title`, `message`, `text` | the same news as prose, for receivers that know nothing of this document and look for one of these keys; `text` is the title and the message |
| `open` | how many conditions are open, whether this document names them or not |
| `events` | what happened, at most 20; empty, never `null`, in a `test` document |
| `more` | how many events did not fit; they follow in the next document |

| key of an event | what it holds |
|---|---|
| `id` | of this event |
| `condition` | the kind of condition, below |
| `key` | stable for one thing from document to document; treat it as opaque |
| `transition` | what happened, below |
| `severity` | `warning` or `critical`; on a recovery, what had been reported |
| `cluster`, `node` | `{ "id", "name" }`; `name` is that of the stored record, `cluster.id` its id, `node.id` as below; left out where it does not apply |
| `since` | when it started; left out when not known |
| `sentence` | one line saying it, at most 300 characters |

`message` and `text` are at most 3500 characters.

`node.id` is made up for this installation (`n_` and 16 hex digits), and the
keys of a node's conditions use the same. It is **not** the node's hardware
UUID, nor the id the other routes of this API call the machine by: it is an
HMAC of that id under a random value kept in `alerting/state.json`, so it
cannot be turned back or checked against a guess without that file. It stays the
same for a node across restarts and updates. A state file that is lost or cannot
be used gives every node a new one.

| `condition` | what it is about |
|---|---|
| `node-unreachable` | a node of a cluster stopped answering |
| `node-temperature` | a sensor of a node is past its line |
| `node-disk` | a filesystem of a node is filling up |
| `host` | temperature or disk of the machine holzkube-manager runs on |
| `backup-overdue` | scheduled etcd snapshots of a cluster stopped |
| `client-certificate` | the certificate this installation talks to a cluster with is running out |
| `cluster-certificate` | a certificate on the control-plane nodes is running out |
| `config-drift` | a node has differed from its baseline for more than a day |

| `transition` | what it says |
|---|---|
| `attention` | it started to need attention |
| `worsened` | it was reported as `warning` and is `critical` now |
| `recovered` | it is fine again; only for something that was reported |

| `severity` | what it says |
|---|---|
| `warning` | needs looking at |
| `critical` | needs looking at now |

**Delivery is at least once.** A retry has the same `delivery_id` and the same
bytes; a receiver drops repetitions by it.

**What is in it:** the names the operator gave to clusters and nodes, sensor
names, and for `node-disk` the mountpoint of the node's filesystem, a volume
somebody named themselves included (`/var/mnt/<name>`). A filesystem of the
`host` is named by its role, not by its path. **What is never in it:** the
webhook address, a node's hardware UUID, an error text of a node, a network
address of a node or of a cluster endpoint, the subject of a certificate, a
digest, a path of the holzkube-manager installation.

### Delivery

One attempt has 10 seconds. A redirect is not followed. The TLS certificate is
always verified and that cannot be switched off; `http://` is allowed. The proxy
variables of the environment apply. At most 4 KiB of the answer are read and
thrown away. There are at least 30 seconds between two documents.

| `class` | when | retried |
|---|---|---|
| `ok` | a 2xx answer | — |
| `timeout` | no answer within the attempt's time | yes |
| `unreachable` | no connection, or one that broke | yes |
| `rate-limited` | `425` or `429` | yes |
| `server-error` | `408`, `5xx` or another odd status | yes |
| `tls` | a certificate that is not trusted, or no TLS at all | no |
| `refused-by-endpoint` | any other `4xx` | no |
| `redirect` | a `3xx` | no |
| `bad-address` | no request could be made from the stored address | no |
| `dry-run` | not sent because of `--dry-run`; no attempt is made | no |

A failed attempt that is retried is tried again 1, 5 and 30 minutes after the
failure, four attempts in all. `Retry-After` on `425`, `429` and `503` is waited
for, up to 5 minutes, when it is longer than the step. After a document was
given up, what has still not been told goes into a new one an hour later, and so
on while it stays. The confirmation of a new address is not sent
again once given up.

The test message is one attempt with no retry, at most one every 10 seconds. It
goes to the stored address, also while the channel is paused.

### Errors

| answer | when |
|---|---|
| `502` `upstream.alerting-unavailable` | this instance was started without alerting; all three routes |
| `400` `validation.failed` | `errors[]` names `url` or `disabled_kinds` with a fixed reason, never with the input |
| `409` `store.conflict` | the settings were written by something else at the same time, several times over; nothing was saved |
| `409` `conflict.alerting-not-configured` | a test message with no stored address |
| `403` `forbidden.dry-run` | a test message in a dry run |
| `429` `ratelimit.delayed` | a test message within 10 seconds of the last one; `Retry-After` is set |

A `PUT` in a dry run is stored: the setting is the operator's own act. Nothing
is sent, and what was told is kept in memory only. This is the one place
`--dry-run` reaches further than the Talos wire (see "Dry-run").

### Audit

`alerting.configure` records `enabled` and `disabled_kinds` in clear and the
address as `<redacted>`: the record says that one was sent and never what it was.
`url` is in no allowlist. `alerting.test` records nothing of the request.

### Budget

The `GET` and the `PUT` wait for nothing outside this process: saving an address
sends nothing while the request is open. The test message waits for one attempt,
10 seconds, under a route deadline of 15.

### Metrics

Four series in `/metrics` (see "`/metrics`: the one route outside the versioned
API"), so that something outside can notice when the channel has gone quiet. Their
only label is `kind`; they name no node, no cluster and no address.

- `holzkube_alerting_enabled`: `1` when alerts go out (an address, switched on,
  not a dry run).
- `holzkube_alerting_conditions_firing`: open conditions by `kind`, all eight
  written, zeros included.
- `holzkube_alerting_last_delivery_age_seconds`: seconds since a document was
  last delivered; absent when none ever was. It grows in quiet times too.
- `holzkube_alerting_delivery_failing`: `1` when the last document was given up.

## Provisioning

### Three reads and one write

| route | method | destructive | what it does |
|---|---|---|---|
| `/api/v1/provision/notices` | GET | no | the sentences the wizard opens with |
| `/api/v1/provision/scan` | POST | no | probes a subnet or a list of addresses |
| `/api/v1/provision/inspect` | POST | no | reads one machine in maintenance mode |
| `/api/v1/provision/plan` | POST | no | validates, warns, and says what would be written |
| `/api/v1/provision/confirm` | POST | no | issues a token bound to exactly this run |
| `/api/v1/provision/apply` | POST | **yes** | submits the job, `202` with a job id |
| `/api/v1/provision/bootstrap-recovery` | GET | no | etcd attempts with no recorded outcome |
| `/api/v1/provision/bootstrap-recovery/{cluster}` | POST | **yes** | records what a person found |

The scan and the inspect are POSTs because they carry a body, not because they
mutate. Nothing on any machine changes until the apply.

`apply` is the only route here marked `Destructive`, so it is the only one
behind the sudo window, and it passes the same per-cluster lock every other
mutation passes.

### A scan never reports "nothing" about a machine

An address that answered is always reported, in one of three states:

- `maintenance` — an unconfigured machine, which is the one the wizard wants.
  It is decided by the certificate being **self-signed**: a node with no cluster
  PKI has nothing to be signed by, and that signature is the only thing a scan
  can read without authenticating.
- `configured` — something presented a certificate a certificate authority
  issued, which is what a machine that already has a configuration looks like.
- `answered` — a connection was accepted and no TLS handshake this could read
  anything from followed.

Only an address where **nothing answered at all** is absent from the result, and
that is a statement about the address rather than about a machine.

The distinction is not pedantry: "nothing found" and "there is
already a node here" lead to opposite actions, and a scan that conflates them
sends the operator to check a cable while a running node sits at the address
they were about to overwrite.

**A scan result carries no UUID.** A probe cannot learn one without connecting,
and a UUID derived from the address the probe was aimed at would be a value that
looks like an identity and is not one. `inspect` is where the identity comes
from. `known` is keyed by address, because the address is what a scan has.

### The identity is read again immediately before the write

`inspect` reads a machine's UUID, MACs, disks and Talos version. The job then
reads the UUID **twice more**: once at the start, and once in the same breath as
the apply. A mismatch is `400 validation.wrong-machine` and nothing is written.

Checking against the identity the wizard read two minutes ago would be checking
a memory. Between an operator reading a screen and clicking apply, a DHCP lease
can move — and applying to the machine that now holds the address wipes it.

### The subnet limit is arithmetic, not taste

`expand` refuses anything larger than a **/23**. 510 addresses at
`ScanConcurrency` with `ScanTimeout` each is 64 seconds of probing, which fits
inside `ScanRouteBudget` — and that budget plus its slack has to fit inside the
server's write timeout, which `cmd/holzkube-managerd/budget_test.go` asserts. A
/22 is twice that and does not fit, so offering it would be offering a scan that
reliably ends as a timeout with no result — which reads, on the screen, as
"nothing is on my network".

IPv6 is refused outright. Scanning an IPv6 subnet is not a scan.

### Confirming a provision is not confirming a node action

`POST /api/v1/provision/confirm` exists rather than reusing
`/api/v1/machines/{id}/confirm`, and the reason is structural: the machine-scoped
route reads the machine out of the inventory to check what was typed against its
hostname, and **a machine being provisioned is not in the inventory**. It has no
UUID recorded, no cluster and no credentials until the run being confirmed has
finished.

What is typed is the **install disk device**. A reset asks for the hostname
because the hostname is what an operator can check against the machine in front
of them; a machine in maintenance mode has no hostname worth checking — it is
whatever the ISO decided — and the thing about to be destroyed is a disk.

### Codes minted here

| code | HTTP | when |
|---|---|---|
| `validation.wrong-machine` | 400 | the machine at the address is not the one the plan names |
| `validation.not-in-maintenance` | 400 | the machine answered and already has a configuration |
| `conflict.bootstrap-unclear` | 409 | a previous etcd bootstrap has no recorded outcome |
| `conflict.bootstrap-in-progress` | 409 | another bootstrap holds the cluster's lease |
| `conflict.already-bootstrapped` | 409 | the cluster already has a running etcd |

The last one is **not a failure**. The cluster is in the state that was wanted,
and reporting it as a failure would send somebody to fix something that works.

`notfound.cluster` is also new here, and it is a correction rather than an
addition: the cluster-lock link used to answer "this cluster is locked
read-only" for every error, including a cluster that does not exist — which sent
an operator looking for an unlock button for something that is not there.

### The bootstrap recovery flow

An etcd bootstrap with no recorded outcome is the one case nothing can decide.
`GET /api/v1/provision/bootstrap-recovery` lists them with the guidance that
says what to look at; the POST records what a person found.

`bootstrapped` has **no default**. A missing field is a `400`, because guessing
there is the operation the whole record exists to prevent. `note` is required
for the same reason: that record is the only account anything will ever have of
that bootstrap.

A `409 conflict.bootstrap-unclear` also comes back from `plan` when the run
would initialise etcd for a cluster with an unresolved attempt. Refusing there
rather than at the job step means the operator learns it on the screen where
they can still go and look, instead of watching a machine install get most of
the way through and stop.

### Audit

The provisioning actions permit the address, the UUID, the cluster, the install
disk, the schematic, the Talos version, the fingerprint and the hostname — every
one of them an identifier or a choice made on a screen. `confirmation` is
deliberately absent from all of them: it is the HMAC that authorises the action,
and an archive with no deletion path is the last place it belongs.

`provision.scan` permits `cidr` and `addrs`. "A scan happened" and "this
installation scanned 10.0.0.0/24" are different events, and the second is the
one somebody reviewing an unexpected connection on their own network is looking
for.

### The allowlist names a type

An entry says what its field holds: a plain name is a string, `:bool` a boolean,
`:number` a number, and a `[]` suffix — `patch_ids[]`, `addrs[]` — a list of
strings. An over-long list is refused, and a list holding anything but strings is
refused whole. `:structure` is an object or a list that the record does not write
down (`labels`, `selector`, `groups`, `command`, `items`): it is `<redacted>`.

The list exists because a record can be incomplete in a way that matters.
`config.apply` names its patches by id, and a run whose ids are `<redacted>` is a
record that says a configuration was applied and cannot say which one.

### Every audited action is in the table

`internal/audit/redact.go` says in three places that it shows the **full set** of
mutations, including the ones listed with nothing permitted. The fail-closed
default makes that claim invisible when it is false — an action nobody listed and
an action deliberately listed as permitting nothing both write `<redacted>` for
everything — and no test inside that package can tell them apart, because only
the route table knows which actions exist.

It shipped false. Phases 6 and 7 added eight audited actions with no entry, so
every parameter of every reboot, reset and configuration apply was a marker while
this document described what those records would contain.
`cmd/holzkube-managerd/allowlist_test.go` now holds both directions: every route
action has an entry, and every entry is emitted by a route.

## Upgrades and etcd

### There is no "latest"

No route accepts it and no screen offers it. "Latest" is a promise this server
cannot keep: the newest Talos release may be two minors away, Talos upgrades one
minor at a time, and an endpoint that quietly did two upgrades in a row would do
the second against a cluster nobody looked at — with the health gate between
them, which is the check that matters most.

`POST /api/v1/clusters/{id}/upgrade/plan` returns the **chain** instead: every
intermediate minor, each with the sentence saying why it exists. A run installs
one of them; the rest are the runs that follow.

`GET /api/v1/upgrade/releases` filters pre-releases out entirely. A chain that
routed a cluster through a release candidate would route it through software its
own project does not call finished.

### The plan is the screen

| field | what it is |
|---|---|
| `chain` | every version to pass through |
| `strand` | whether this would take Kubernetes out of support |
| `gate_preview` | the health gate **as it stands now**, with its inputs |
| `nodes[]` | the walk order, control plane first |
| `nodes[].installer` | the exact installer this node will use |
| `nodes[].skip_reason` | why a locked node is walked past |
| `blocked` / `block_reason` | whether this can be submitted at all |

`gate_preview` is named that because it is not the gate that decides. **The gate
runs inside every node's step**, immediately before that node is touched.
Evaluating it once at the start would be evaluating it against a cluster the
previous node has since changed — which is exactly the cluster the gate exists
for.

A gate that could not be evaluated is a **refusal**, never a blank. A verdict
with neither `ok` nor a `reason` would be the most important check on the screen
silently saying nothing.

### The Kubernetes plan: the chain is advice

`POST /api/v1/clusters/{id}/upgrade/kubernetes/plan` takes `to` and answers with
the plan above. `chain` lists every intermediate minor and, as its last step,
the version that was asked for. **Each intermediate step is the newest stable
patch of its minor**, as `https://dl.k8s.io/release/stable-1.N.txt` names it,
and never the first release of the minor: a cluster sent through `v1.33.0` when
`v1.33.7` exists is sent through the oldest software that minor has.

A target in the running minor (a patch jump) has an empty chain, and one in the
next minor has a single step. Neither asks the source, so neither depends on it.
A target whose chain would have more than sixteen intermediate minors is
refused before anything is asked.

When the newest patch cannot be determined (the source is unreachable, is not
configured, or answers something that is not a stable release of the minor
asked about) the plan is `blocked`. `block_reason` says in one sentence that
the newest patch could not be determined and why, `chain` is empty, and both
`POST /api/v1/clusters/{id}/upgrade/confirm` and
`POST /api/v1/clusters/{id}/upgrade/kubernetes` answer 409
`conflict.upgrade-blocked` with that same sentence. Nothing is filled in with
the oldest version of a minor, neither silently nor with a note: a step shown
to an operator is a step somebody checked.

And the honest limit: **the chain is advice, not a lock.** The job installs the
`to` that was sent, in one run, and no route refuses a target that is several
minors away as long as the source answers. Whoever wants to follow the chain
sends its first step as `to` and plans the next one afterwards.

### The gate shows its inputs, whether it passes or refuses

`gate_preview.input` carries the membership, the voting count, each member's
raft status, the unreachable members and etcd's own alarms. It is present when
the gate says yes as well: "why did it let that through" deserves the same
answer as "why did it not".

The gate refuses on, in order: an etcd alarm, an unreachable member, fewer than
three voting members, raft lag past `MaxRaftLag`, no leader, and any error a
member reports about itself.

**A learner is not a voter.** A cluster of three members with one learner
reports three members everywhere a member count is shown, and has two votes.
Counting the learner is how a rolling upgrade takes down the second of two
voters while believing it is taking down the first of three.

**A single-node cluster is the deliberate exception.** It has no quorum to lose,
and refusing it would make the smallest homelab unupgradeable.

### Workers have a gate of their own

Before the upgrade step of every node, the job `cluster.upgrade-talos` has a step
of its own, `check Kubernetes can spare <machine id>`: the list of steps is gate,
upgrade, gate, upgrade. For a worker it looks at the cluster as it is at that
moment and checks:

- that every other Kubernetes node is Ready (`Ready` is `True`; `False` and
  `Unknown` both refuse). A node whose machine is `disabled` in the inventory is
  off on purpose and is left out, named in the step's `detail`. The node being
  upgraded may itself be not Ready: its reboot takes nothing from a node that is
  not serving, and the `detail` says so.
- for every pod a drain would move, whether the cluster would let it go, as a
  dry-run eviction (`DeleteOptions.dryRun = All`). The server applies its own
  budget logic (selector, `maxUnavailable`, `unhealthyPodEvictionPolicy`, several
  budgets) and nothing of it is recomputed here. **A dry-run eviction changes
  nothing**: no pod is evicted, deleted or marked terminating. A pod the server
  cannot answer for (a pod two budgets select answers `500`) is a refusal that says
  the cluster could not be asked. Pods no controller owns never refuse; they are
  named in the `detail`, because no budget can protect them and Talos stops them at
  the reboot.

A gate that is closed is asked again every `pollInterval` (10 s) until
`WorkerGateBudget` (5 min). The budget is the only time limit the gate has: the
job engine puts none on a step, so the limit lies in the step itself, and it also
bounds a single call to Kubernetes that never answers (the step then ends at the
budget with a sentence that says Kubernetes did not answer, not with a context
error). A cancel of the job ends the wait at once and the job is `cancelled`, not
`failed`. When the budget ends the step is `failed` with a sentence that names the
node, the budget and the pod and says what to do (raise the replica count of the
workload, loosen the budget or move the load), and nothing was called on the node:
no image was pulled and nothing was restarted, and the node's upgrade step stays
`pending`.

The gate is **strict, with no way past it**: a budget that allows no disruption
(a single replica with `minAvailable: 1`) stops every upgrade of that worker until
somebody changes the workload or the budget. Talos drains a worker itself during
the upgrade and gives up after five minutes, so a budget would not protect the pod
for the whole upgrade; the gate exists to say that before the reboot.

Which nodes get what:

| node | the gate step |
|---|---|
| worker | the checks above |
| control-plane node | a declared no-op: etcd's gate stands in its upgrade step; Kubernetes is not asked |
| locked node | a declared no-op: the upgrade step skips it; Kubernetes is not asked |
| a cluster whose stored configuration holds no Kubernetes authority (`ErrNoKubernetesAuthority`) | a visible skip: the `detail` says the gate did not run |
| a machine Kubernetes has no node for | a visible skip: there is nothing to check |
| any other failure to reach Kubernetes (timeout, `5xx`, TLS, `403`), a build wired without a Kubernetes client, a `pods/eviction` that is not answered | refuses (a cluster whose API does not answer is not taken as fine); a build with no client fails at once, the rest are asked again until the budget |

`cluster.upgrade-kubernetes` has no such gate: a change of the kubelet's
configuration restarts the kubelet and not the machine (an assumption, not
measured on hardware).

The limits: the check is a **snapshot** (Talos drains afterwards on its own and
the cluster can change in between); it asks **one pod at a time** (two pods of a
budget that allows one disruption both pass, and the budget that is dangerous is
the one that allows none, which it finds); and `plan` and `gate_preview` **do not
show it**, because it runs only in the job.

### Two voters is the number that decides

Three voting members survive losing one. Two survive losing none: the remaining
member holds one vote out of two, which is not a majority, and the cluster stops
accepting writes until the other comes back. There is no command that recovers
from the second loss without a snapshot — which is why this gate refuses rather
than warns.

### A Talos upgrade that would strand Kubernetes is blocked

`409 conflict.would-strand-kubernetes`, with a remedy rather than only a
complaint. The state it prevents has no good way out: the node comes back on the
new Talos, the cluster is then running a Kubernetes version that Talos does not
support, and the Kubernetes upgrade that would fix it is performed by that same
Talos.

An **unknown** Talos version is blocked too. An extrapolated compatibility window
is an upgrade that is allowed to strand a cluster.

### The schematic is read from the node, never guessed

`nodes[].installer` is built from the schematic Talos recorded at install time
and read back off the node on every plan — not from the stored snapshot, not
from a sibling node, not from what the operator last typed. Two nodes in one
cluster can legitimately have been built from different schematics.

The failure this prevents is silent and permanent: an upgrade to a stock
installer on a node built from a Factory image succeeds, the node comes back,
joins, reports healthy — and every system extension it had is gone. Nothing
reports it. A node whose schematic cannot be read blocks the run.

### "The API said OK" is not proof

The upgrade RPC is `LifecycleService.Upgrade`, a **stream**, not the deprecated
unary `MachineService.Upgrade`. The unary one returns as soon as the node has
accepted the request, so everything the installer says afterwards — which is
everything that says what went wrong — is lost.

The stream ending is the node **leaving**, not the upgrade succeeding: a node
rebooting into what it just wrote and a node that fell over look identical from
here. What settles it is a separate read afterwards, against the node, for three
things: the version that was installed, the schematic that was installed, and
its own services running. A node on the right version with the wrong image is
the case that check exists for.

### The image is pulled before anything is replaced

`ImagePull` then `Upgrade`, in that order, because the API requires it — and
keeping the two calls visible rather than hiding them behind one wrapper is
deliberate. A wrong installer reference, an unreachable registry or a schematic
that does not exist fails at the pull, while the node is still running the system
it is running. Failing there costs nothing.

### Is there a newer Talos, and the snapshot a start requires

`GET /api/v1/upgrade/talos/check` answers, per cluster, whether a node runs
something older than the newest stable Talos this installation can install and
read. It is a read of the inventory (what each node last reported) and of the
Image Factory's release list, and it reaches no node. It starts nothing. Each
cluster entry carries `current` (every distinct version, oldest first), `newest`,
`available`, and — when one is available — `next` (the version the next run
installs: a cluster more than one minor behind is several runs), `runs` and
`notes_url` (the release notes of `next`). When there is nothing to offer,
`reason` says why: up to date, no version reported yet, no release in range.

A release beyond the supported range is never offered, stable or not: this
product could not read that cluster's configuration. The weekly upstream check
is what raises it instead.

**A Talos upgrade cannot be confirmed or started without a fresh etcd snapshot
of the cluster, taken by this instance.** Talos asks for a snapshot before an
upgrade because a cluster that loses its quorum comes back from one or not at
all. The rule is the server's, so no screen and no API client can skip it:
`POST /api/v1/clusters/{id}/upgrade/confirm` and `POST /api/v1/clusters/{id}/upgrade`
answer `409 conflict.snapshot-required` for a Talos upgrade without one. A
Kubernetes upgrade is not held by it.

`POST /api/v1/clusters/{id}/upgrade/snapshot` (operator) takes the snapshot and
keeps it in `upgrade-snapshots/` in the data directory — `0600` files in a `0700`
directory, the newest two per cluster, written atomically so a stream that fails
half way leaves nothing that counts. The file never leaves the server and is not
part of a backup. `GET /api/v1/clusters/{id}/upgrade/snapshot` says whether one
exists: `snapshot` carries `present`, `taken_at`, `bytes`, `fresh`, `valid_until`
and `max_age_minutes`. **Fresh is 60 minutes** (a snapshot dated in the future is
not fresh), and every hop of a chain needs its own. An instance with nowhere to
keep a snapshot answers `available: false` and refuses the start: no snapshot is
never a pass. Only one snapshot per cluster is taken at a time (a second answers
`409 conflict.snapshot-in-progress`), one is cut off after 30 minutes, and asking
for a cluster that has no machines creates nothing.

### Scheduled etcd snapshots

A cluster can have a snapshot schedule (off by default). It is not a second
mechanism: a scheduled snapshot is written by the same store as the one before an
upgrade, into the same per-cluster directory of `upgrade-snapshots/`, atomically,
`0600`. The two are told apart by a **kind** (the file name carries it):
`upgrade` (the newest two are kept) and `scheduled` (the newest *keep* are kept).
Each kind is pruned by its own count, so one can never push the other out. The
fresh-within-60-minutes rule of a Talos upgrade counts a snapshot of **either**
kind. Every snapshot gets a `<name>.sha256` file beside it in `sha256sum -c`
form, written while the bytes stream.

`GET /api/v1/clusters/{id}/backups` (reader) answers `available`, `schedule`
(`interval`: `off`, `6h`, `daily` or `weekly`; `keep`; `since`), `presets`,
`max_keep` (60), a `notice` that the files live on the manager's own device, and
`state`:

- `snapshots`: newest first, each `id` (the file name, which is what a download
  names), `kind`, `taken_at`, `bytes`, and `sha256` (absent for a snapshot from
  before checksums were kept);
- `status`: the last attempt — `last_attempt_at`, `last_trigger` (`schedule` or
  `manual`), `last_result` (`running`, `ok`, `skipped`, `failed`), `last_reason`
  and `last_job`. `skipped` is a run that was not attempted for a stated reason:
  another job held the cluster, the cluster could not be reached, the cluster is
  switched off, or the disk guard refused;
- `health`: `enabled`, `interval`, `last_success_at` (the newest *scheduled*
  snapshot), `newest_at` and `age_seconds` (the newest of *any* kind), `overdue`
  (the schedule is on and the last scheduled snapshot is older than **twice its
  interval**; a schedule that never produced one is measured from when it was
  turned on), `last_result`, `last_reason`;
- `next_due_at` and `free_bytes` (free where the snapshots are kept).

`PUT /api/v1/clusters/{id}/backups/schedule` (**admin, behind the sudo window**)
takes `{"interval": "off"|"6h"|"daily"|"weekly", "keep": 1..60}` (keep defaults
to 7) and answers `{schedule}`. `off` removes the schedule; the files stay. It
changes nothing on any node, so a cluster adopted read-only can still be backed
up. Audit action `cluster.backup-schedule` records `interval` and `keep` in
clear.

`POST /api/v1/clusters/{id}/backups/run` (operator) starts a snapshot as a job
(`cluster.etcd-backup`) and answers `202` with the job and its topic.
Audit action `etcd.backup-run`. It takes the cluster's one lease like any job:
`409 conflict.cluster-busy` when another holds it.

`GET /api/v1/clusters/{id}/backups/{name}` (**admin, recorded in the audit
archive although it is a GET**, `AuditRead`, audit action `etcd.backup-download`
with no parameters) streams one stored snapshot as `application/octet-stream` with
its `Content-Length`. A snapshot holds every Kubernetes secret of the cluster.
`{name}` must be a file name this product wrote; anything else — a path, a
checksum file — is `404`.

**How a run goes.** A scheduler inside the daemon looks every minute and submits
the job when a cluster's schedule is due: `interval` after the newest scheduled
snapshot (or after the schedule was turned on, if there is none), plus a jitter
of up to a twelfth of the interval and at most five minutes, drawn once per
cluster per process. The attempt is written to disk *before* the job is
submitted, so a restart, or a daemon killed in between, waits out the retry gap
(a sixth of the interval, between ten minutes and an hour) instead of running
twice. The job takes the snapshot from the first control-plane node that answers
and applies retention afterwards. The scheduler does not run under `--dry-run`.

**Disk guard.** Before writing, the data directory must have **twice** the
expected size free: the larger of the node's etcd database size, the biggest
snapshot already stored for the cluster, and 16 MiB. Below that the run is
`skipped` with the numbers; nothing is written.

**Metrics.** `GET /metrics` adds, per cluster, `holzkube_etcd_snapshot_age_seconds`
(age of the newest snapshot of any kind; absent when there is none),
`holzkube_etcd_snapshot_schedule_enabled` and `holzkube_etcd_snapshot_overdue`
(1 when overdue). The cluster list and read (`GET /api/v1/clusters`) carry the
`health` object as `backup`.

### Confirming an upgrade types the cluster's name

Not a hostname. A rolling upgrade is not about one machine — there is no single
hostname to type — and the thing being put at risk is the cluster.

The confirmation and the submission both rebuild the plan server-side and refuse
if it is blocked. A token issued against one plan and a run built from another
would be a confirmation of something that did not happen.

### etcd members are named by hostname

`GET /api/v1/clusters/{id}/etcd/members` returns each member as
`"cp-1 (id 8e9e05c52164694d)"`. The id is carried because the removal RPC needs
it, and it is never the only thing on offer: an operator asked to confirm the
removal of `8e9e05c52164694d` is confirming a string, not a machine.

The id travels as a **hex string**, not a number. A 64-bit member id does not
survive a JSON number in a browser, and a screen showing a member id that is not
any member's is worse than one showing none.

`tolerates` is derived once here rather than in every client: a majority of *n*
is *n/2+1*, so the number that may be lost is *n − (n/2+1)*.

Removing a voter from a cluster that cannot spare one is `409
conflict.last-voting-member`. A removal is not an upgrade — there is no node
coming back afterwards — so it is the last point at which anything can say no.

The same decision governs `remove-from-cluster` further down, and it is reached
through one function (`upgrade.RefuseIfCannotSpareAVoter`) rather than
two copies. Two doors into the same rule answering differently is the failure
this is written to avoid, and it had already happened: the member route refused
and the node route read no membership at all.

### The snapshot fallback is stated, not hidden

`GET /api/v1/clusters/{id}/etcd/snapshot` streams bytes. It needs a **quorum**:
the member has to confirm with the others that what it is reading is current, and
a cluster that has lost quorum cannot answer that, so the RPC fails there.

What is still available then is the member's own database file, copied off the
node. That is a snapshot of what one member believed — which is what you restore
from when there is nothing better, and it is not the same thing. The refusal says
so, on both the call's error and the stream's, because for a server stream the
refusal arrives on the first read rather than when the stream is opened.

A snapshot that wrote **zero bytes** is refused rather than reported as success.
A zero-length file looks like a backup in a directory listing.

### Restoring etcd from a snapshot

`POST /api/v1/machines/{id}/etcd/restore` starts etcd on one control-plane node
from an uploaded snapshot. The node's etcd data directory has to be empty. It is the most consequential route in this API and
its shape says so.

**The body is the snapshot**, `application/octet-stream`, and not a field in a
JSON envelope: base64 inside JSON costs a third of a database's size on the wire
and all of it in memory. The two small values that go with it ride in the query
string.

**`?machine=` is a typed confirmation and must equal the `{id}` in the path.**
Every other confirmation in this API asks whether the operator meant to do
something; this one asks whether they meant to do it *here*. A restore aimed at
the wrong control-plane node makes that node's data the cluster's and discards
the rest, and the two nodes are one dropdown apart. A mismatch is **400
`validation.failed`** with `machine` named in `errors`.

**`?skip_hash_check=true`** turns off the snapshot's integrity check on the node.
It exists for one case: a copy of a node's etcd data directory has no hash to
check, and that is what is left on a cluster that had already lost quorum (see
the snapshot fallback above). For a snapshot this API produced, it skips the one
check that would have caught a truncated upload.

The route is **destructive** and therefore behind the sudo window. It is **not**
`Streaming`: that flag is about the response, and the response is a small JSON
object. What it needs instead is the server's *read* deadline cleared for the
request, which the handler does explicitly — an etcd database is as large as it
is, and a read deadline on this route is a bound on how large a cluster may be
before it stops being restorable.

Three refusals happen before anything is sent to the node: a node that is not a
control-plane node, a snapshot with no bytes in it, and a node whose etcd data
directory (`/var/lib/etcd`) is not empty -- **409 `conflict.etcd-data-present`**.
Talos does not replace a running etcd: it refuses a recovery bootstrap with
`AlreadyExists` while there is data. If the directory cannot be listed the
restore is refused too.

```json
{ "uploaded_bytes": 4194304, "notice": "Restoring replaces the cluster's etcd …" }
```

`uploaded_bytes` is the whole of the verdict a client can check for itself,
which is the same reason the snapshot download reports a length.

**A failure between the upload and the bootstrap is named rather than
generalised.** The upload leaves the snapshot on the node and changes nothing;
only the bootstrap that follows starts etcd. When the bootstrap fails, the
detail says the snapshot was uploaded and etcd was not started from it.

**Success means the node accepted the request.** It restores in the background;
a snapshot it cannot read shows up on the node, not in this response. Check the
etcd members afterwards.

**What it does not do:** it wipes nothing. Before a restore, the `EPHEMERAL`
partition of every control-plane node has to be wiped (`talosctl reset
--system-labels-to-wipe=EPHEMERAL`); the other control-plane nodes then join the
recovered member by themselves. This route does not do that wipe; the automated
restore below does.

### The automated etcd restore

Administrators only. All routes are `POST` under
`/api/v1/clusters/{id}/etcd/`, and on a `--dry-run` instance every one of them
answers `403 forbidden.dry-run` before looking at anything.

| route | body | answer |
|---|---|---|
| `restore-snapshot?skip_hash_check=&other_cluster=` | the snapshot file | `{"sha256","bytes","hashed","cluster"}`. Read through and stored in the data directory; no node is asked. `cluster` is `match`, `other` or `unknown`, by the Kubernetes certificate authority in the database. `400 validation.failed` for a file that is not a whole etcd database, fails its hash, or has no hash while the check is not skipped; `409 conflict.restore-refused` for another cluster's without `other_cluster=true`; `409` while a job holds the cluster |
| `restore-plan` | `{"snapshot","target"}` | `{"cluster","snapshot","target","recovery_sent","etcd_answers","acknowledge":[],"warnings":[],"nodes":[{"machine","hostname","has_etcd_data","volumes"}]}` |
| `restore-confirm` | `{"snapshot","target","nodes","acknowledged","typed"}` | `{"token","expires"}`. `typed` is the cluster's name, `nodes` exactly the control-plane nodes, `acknowledged` exactly the plan's `acknowledge` |
| `restore-run` | `{"snapshot","target","nodes","acknowledged","confirmation"}` | `202` with the job (`cluster.restore-etcd`). Destructive; the token is single use and bound to the snapshot, the target, the nodes, the volumes each wipe names, the acknowledged points and whether etcd answered |
| `restore-settle` | `{"typed"}` | `204`. Destructive. Forgets that a recovery was sent, which allows a later restore to wipe again |

The plan is refused with `409 conflict.restore-refused` unless every
control-plane node is in the inventory, answers and is not locked, and after a
recovery was sent also when the target is another node than then.

The job wipes `EPHEMERAL` (and a dedicated `ETCD` volume) on every
control-plane node that has etcd data, all at once, never `STATE` and never a
user disk. Before that, where etcd answers, it takes a snapshot of it (kind
`restore` in the cluster's snapshots) and wipes nothing if it cannot. It waits
until each node has rebooted with no etcd data, uploads the snapshot to the
target, asks for the recovery, and waits until every control-plane node is a
voting member. Once a recovery has been sent, no node is wiped by this job or a
later one until the cluster was seen healthy or an administrator settled it. A
later run then only sends the snapshot, to the same node.

Cancelling this job (`POST /jobs/{id}/cancel`) is for administrators
(`403 forbidden.role`), and from the wipe until the snapshot has been sent it
is refused with `409 conflict.restore-refused`.

### Removing a node from a cluster

`POST /api/v1/machines/{id}/remove-from-cluster` takes `{"cluster", "confirmation"}`
(a token for `node.remove-from-cluster`, bound to that cluster) and **submits a
job**. It answers `202` with `Location: /api/v1/jobs/{job}` and
`{"job", "topic", "notice"}`, like every other job route; `notice` is the text
of the constant `RemoveNodeNotice` (what the removal does to the workloads and to
the node's place in Kubernetes, described below). It used to do the work inside the request and
answer `200` with `{"machine", "notice"}`; a client that went away, a budget that
expired or a restart of the daemon left a node out of etcd and not wiped, and the
route took no cluster lease.

The job's kind is `node.remove-from-cluster` and its parameters are `cluster` and
`role`. Its steps, each recorded on the job:

| step | roles | resumable after a restart? |
|---|---|---|
| `check the node answers` | all | yes (a read) |
| `cordon the node` | all | yes: whether the node is cordoned is read from the node, and repeating a cordon is harmless; a read that cannot be answered runs the step again |
| `drain the node` | all | yes: asks whether anything is left on the node that the drain would move; a read that cannot be answered runs the step again |
| `leave etcd` | control plane | yes: etcd's membership is read through a peer; a node it no longer lists has left, and is **not** told to leave again |
| `let etcd settle` | control plane | yes: waits `EvictionWait` (15 s) so a raft that has just lost a member settles before the wipe; done once that long has passed since it started |
| `wipe the node` | all | **no**: reset of the system disk only, `graceful`, rebooting. Nothing can be asked of a node that tells "wiped a moment ago" from "booting for another reason", so a restart inside this step **parks** the job |
| `delete the Kubernetes node object` | all | yes: the node is in the cluster's list or it is not; deleting twice is harmless |
| `forget the node` | all | yes: the machine is in the inventory or it is not |

The job holds the cluster's lease: a removal while another job runs on the
cluster is `409 store.cluster-busy`. The cluster named in the body must be the
machine's own cluster (`400` otherwise), and a machine in no cluster is `400`.
The route stays `destructive` (sudo window), `operator`, and audited as
`node.remove-from-cluster`.

The refusals below are answered **in the request**, before any job exists. The
quorum rule is checked again inside the `leave etcd` step, immediately before the
leave. A control-plane node etcd no longer lists is not refused for quorum: there
is nothing left to lose, and refusing would make a half-finished removal
impossible to finish.

**Cordon and drain come first.** Talos drains in its own reset, but gives up after
five minutes and goes on, so a PodDisruptionBudget that holds a pod would protect
it for five minutes and then not at all. The job therefore drains through the
Kubernetes API before anything that cannot be taken back, in this order:

- `cordon the node` asks, before it changes anything: for a control-plane node the
  quorum rule (as `failed` of the job with the reason the route's `409` gives; the
  `409` of the request stays reserved for that rule); then whether the identity
  the removal acts as may `patch nodes`, `delete nodes` and `create pods/eviction`
  (a `SelfSubjectAccessReview`: a refusal names verb, resource and identity, and a
  review that cannot be answered is a refusal too); then it cordons the node and
  notes in the job's parameters that the job did. As soon as it finds the node it
  also keeps the name the cluster lists it under in the job's parameters
  (`kubernetes_node`), also when the node was already cordoned, and removes it
  when it skips. A node that was already cordoned stays as it is and is not
  marked.
- `drain the node` acts on the node the cordon step named (`kubernetes_node`), not
  on a new search through the inventory, so a machine the inventory lists under
  another hostname or address since the cordon is still drained; only that name
  missing from the cluster's list of nodes is "nothing to drain". It evicts the
  node's pods through the eviction API and never deletes one. It honours every budget: for a pod a budget refuses it asks again,
  up to ten minutes (`DrainBudget`), and it waits for the evicted pods to leave.
  DaemonSet and static pods stay; a pod with an `emptyDir` is evicted and counted;
  a node whose kubelet is not Ready has its pods evicted but not waited for.

Each of these ends the job `failed` in its step, before the wipe, with the sentence
in the step's `detail`: a budget that holds past the deadline (the sentence names
the budget and the pod); a pod no controller owns (named and never evicted, since
only a person decides what becomes of it); a Kubernetes that does not answer, or a
build wired without a Kubernetes client (a check that cannot look refuses, it does
not skip); a missing permission. Nothing was wiped and the node has not left etcd.
Pods the drain had already evicted stay evicted, and their controllers start them
elsewhere (the drain evicts every pod that may go before it reports the ones a
budget holds). The cordon the job set is taken back, or the job says it could not
be and names `kubectl uncordon <name>`; one that was there before is left. When
Kubernetes stops answering between `cordon the node` and `drain the node`, the
drain step fails with that sentence and makes one attempt, through a fresh client
and its own deadline, to take its cordon back under the kept name: the `detail`
says it was uncordoned again, or that the node is still cordoned by this removal,
with `kubectl uncordon <name>`. A drain interrupted by a shutdown gives nothing
back, because the job is not over: a restart carries on with the cordon in place.
A drain the operator cancels gives nothing back either: the job ends `cancelled`
with its cordon still set, and `kubectl uncordon <name>` takes it back. Only a
failure in `drain the node` gives the cordon back. Every failure after a drain
that finished keeps it: `leave etcd` and `let etcd settle` for a control-plane
node, `wipe the node` for any node. Such a node stays cordoned and drained; run the
removal again, or `kubectl uncordon <name>` if you keep the node.

A cluster whose stored configuration has held no Kubernetes authority from the
start is removed without the cordon, the drain and the deletion of the node object:
those steps end `done` with a `detail` that says they did not run. A machine
Kubernetes has no node for is reported the same way. A job whose `cordon the node`
kept a name had access and is not such a cluster: if it loses the authority, it
fails instead, in `drain the node` before the wipe or in `delete the Kubernetes
node object` after it.

`delete the Kubernetes node object` runs after the wipe, because a kubelet that is
still running puts its object back within seconds. It deletes the name kept in
`kubernetes_node`, not the result of a new search, because the inventory may list a
wiped machine under another hostname or address by then. The steps after the
cordon act on that name too. Only when the cluster no longer lists it does
`drain the node` look the machine up by hostname and address. A kubelet that
registered again under another name is then drained under that name. That name
becomes the kept one, and the `detail` names both. Only a machine found under
neither is "nothing to drain". With a kept name, a
Kubernetes that does not answer, a configuration without Kubernetes authority and
a refused DELETE are each `failed` with a sentence that says the node has been
wiped (and, for a control-plane node, has left etcd), why the object could not be
deleted, and `kubectl delete node <name>` with that name; it never ends `done`
with "nothing to delete". After a restart inside the step it counts as done only
if Kubernetes answers and lists no node of that name. A job without a kept name
(Kubernetes had no node for the machine then, or `cordon the node` was confirmed
after a restart without running) looks the machine up as before. The machine
stays listed until it is forgotten by hand.

A job stored before this change, with the earlier list of steps, is **parked** by
the engine when the daemon starts, because its recorded position no longer means
what it did. The same holds for a `cluster.upgrade-talos` job, whose list of steps
gained the gate described under *Upgrades and etcd*.

**A control-plane node's removal is gated on etcd's membership**, read before
anything is changed, and refused with `409 conflict.last-voting-member` when the
cluster does not survive losing a voter. Two cases, and the refusal says which:

- **the only member** — removing it does not make the cluster smaller, it ends
  it. There is no quorum left to rejoin and no member to add one through, and
  the way back is a restore from a snapshot. To take that node out of service,
  reset it.
- **one of two** — the cluster stops accepting writes and the Kubernetes API
  stops with it. Recoverable by adding a control-plane node back, which the
  first case is not.

The gate and the confirmation are not the same thing and neither substitutes for
the other. This route shipped with the hostname confirmation and no membership
read at all, so a one-node cluster was one correctly-typed hostname from a wipe:
a confirmation dialog asks whether somebody meant what they already clicked, and
a gate is the part that knows what it costs. Both are cheap and only one of them
can answer a question about etcd.

A **worker's removal reads no membership**, deliberately: it is not a member,
and a cluster whose etcd cannot be reached must not be a cluster whose workers
cannot be removed.

The upgrade gate's single-node exemption does not reach this route. A cluster of
one is exempt there because it has no quorum to lose and refusing would make the
smallest homelab unupgradeable — and the node comes back. Nothing comes back
from a removal.

### The per-node lock

`POST /api/v1/machines/{id}/lock` marks a node rolling operations skip.
A locked node is walked past, not failed: the lock is somebody saying "not this
one", and stopping a whole upgrade because of it would make the lock a blunt
instrument nobody uses.

It requires a **reason**. A lock nobody can explain is a lock the next person
clears because it is in the way.

It is deliberately **not** behind the cluster's read-only lock and it reaches no
node, so it works on a machine that is down — which is precisely when somebody
wants to set one.

### Codes minted here

| code | HTTP | when |
|---|---|---|
| `conflict.upgrade-blocked` | 409 | the plan this run was built from has something in the way |
| `conflict.snapshot-required` | 409 | a Talos upgrade was confirmed or submitted without a fresh etcd snapshot taken by this instance |
| `conflict.snapshot-in-progress` | 409 | a snapshot of this cluster is already being taken; a second is refused, not queued |
| `conflict.would-strand-kubernetes` | 409 | this upgrade would leave Kubernetes unsupported |
| `conflict.last-voting-member` | 409 | removing this member would leave etcd without a quorum |
| `conflict.unknown-schematic` | 409 | the node's Image Factory schematic could not be read |
| `conflict.not-upgraded` | 409 | the node came back running something other than what was installed |
| `conflict.node-refused` | 409 | the node answered and the answer was no |
| `conflict.restore-refused` | 409 | an automated etcd restore may not start; the detail says why and no node was changed |
| `conflict.etcd-data-present` | 409 | a restore onto a node that still has etcd data; nothing was uploaded to it |
| `conflict.drift-changed` | 409 | the digest sent is not the one of the reading last taken: the configuration changed again since the difference was shown; nothing was confirmed |
| `conflict.drift-not-read` | 409 | there is no current good reading of the node to confirm: it was not read since the daemon started, or the last attempt failed |
| `conflict.no-drift` | 409 | the node does not differ from its baseline, so there is nothing to confirm |
| `conflict.config-changed-since-plan` | 409 | an apply was refused because the active configuration of the node changed since its plan (the `base_digest` does not match); nothing was sent, plan again |

`conflict.node-refused` exists because `talos.KindRejected` deliberately has no
upstream code — "the node refused" is not an availability problem — and without
one every such refusal arrived as `internal.unexpected`, which by contract
carries no detail. On the etcd routes it almost always means etcd is not running
on the node that was asked.

### Two guards that had holes

`cmd/holzkube-managerd/allowlist_test.go` kept its **own copy** of the route
table, so the upgrade routes were added to `main` and not to the test: the guard
walked every route except the new ones and passed. There is now one `routeTable`
function and the test calls it.

`budget_test.go` had no completeness check at all, so a route with upstream calls
and no row composed to whatever it composed to. The new guard found two routes
— cluster create and talosconfig — that had never had a row.

Both are the same failure: a guard with its own copy of the thing it guards goes
quiet exactly when something is added.

## Operations

### The subcommands

| command | what it does |
|---|---|
| `holzkube-managerd` | serves (the default; no subcommand needed) |
| `holzkube-managerd backup [--label X]` | writes a tarball into the data directory |
| `holzkube-managerd backups` | lists what is there, newest first |
| `holzkube-managerd restore FILE` | backs up what is there, then replaces it with the archive |
| `holzkube-managerd verify-audit` | checks the audit hash chain; exits non-zero on a break |
| `holzkube-managerd break-glass [--ttl=15m]` | mints a short-lived admin token on this machine |

They are subcommands of the same binary rather than a separate tool because the
backup format, the permission rules and the chain's hashing all live in this
build. A backup written by one version and refused by another is not a backup.

### break-glass, and why it is allowed to exist

`break-glass` prints an admin bearer token without anybody signing in. Stated
that plainly it sounds like a back door, so the reasoning has to be stated too.

**It grants nothing new.** Whoever can open the data directory can already read
every cluster secret in it, every session record and every password hash: the
directory IS the authority. What this adds is not access -- it is a supported
and AUDITED way to use access somebody already has, in place of the unsupported
one, which is hand-editing the store and leaves no record at all.

**That reasoning is also its limit.** It holds only because this is a subcommand
operating on a path. Over the network, or from an account that could not already
read the directory, the same act would be a back door -- so no route carries it,
and `TestBreakGlassIsNotAThingTheServerServes` is what keeps one from appearing.

Four things make it defensible in practice:

- **It expires.** Fifteen minutes by default, a day at the very most. A
  credential handed out with no decision behind it must not outlive the errand;
  this is the only reason `token_expires_at` exists on an account at all, and an
  ordinary service account still never expires, because an expiry nobody is
  awake to renew is an outage rather than a safeguard.
- **It is one account, reused.** Minting again rotates the same identity and
  invalidates the previous token, rather than leaving a trail of admin accounts
  nobody remembers creating.
- **It is named `break-glass`**, deliberately obviously, in every list and in
  the archive. A credential of this kind hiding under an innocuous name would be
  the difference between a tool and a back door.
- **The act is recorded before it happens**, with the local user's name, and the
  outcome afterwards -- so a failed attempt is visible too, which is the one an
  operator would most want to see.

The token goes to stdout alone and the explanation to stderr, so
`TOKEN=$(holzkube-managerd break-glass)` picks up a credential and not a
sentence about expiry. Revoke it early by deleting the account.

All of them take the same `--data-dir` and `HOLZKUBE_MANAGER_DATA_DIR` the
server takes, through the same loader.

### A backup is safe while the server runs; a restore is not

**Backup takes no lock.** Every record in the store is written atomically —
temporary file, fsync, rename — so a tarball taken mid-write captures either the
old record or the new one and never half of one. The alternative, refusing to
back up while the server runs, is a backup subcommand nobody runs.

**Restore refuses a directory another process holds.** It takes the store's own
process lock to find out, because that lock is what makes "one writer" true:
restoring underneath a running instance would replace the files it has open with
different ones carrying the same names.

### A restore backs up what it is about to replace

Before a byte is unpacked, the current contents are written to a
`pre-restore-*.tar.gz`. A restore that went wrong without one would have
replaced a working installation with a broken one and left nothing to go back
to. The path is printed whether or not the restore then succeeds.

### Every tar entry is checked against the destination

A path in a tarball is whatever the person who made it wrote. `../../../etc/shadow`
is a valid tar entry, and so is an absolute path.

The check is on the **resolved** path rather than on the text, because
`a/../../b` contains no leading `..` and still escapes. An entry that resolves
outside the data directory is `ErrOutsideDestination` and nothing is written.

Symlinks, hard links and devices are **refused**, not skipped. A symlink in an
archive is a path the next write follows, and silently dropping one produces a
restored directory that is missing something nobody is told about.

Restored file modes are narrowed to `0700`, never widened. A restore that
produced a `0644` would produce a data directory `fsstore` then refuses to open
— which is a restore that appeared to work.

### Pre-releases are opt-in

A node reporting `v1.14.0-rc.2` is **inside** the supported window and is
refused anyway, with `talos.ErrPreRelease`, unless the instance was started with
`--allow-prerelease` / `HOLZKUBE_MANAGER_ALLOW_PRERELEASE=true`.

The two refusals are separate errors because the remedies are opposite kinds of
thing. "This node is outside the supported range" is a fact about the node and
the answer is to change the node; "this instance does not accept pre-releases"
is a setting, and a client showing them as one refusal would send somebody to
reinstall a node they deliberately put a release candidate on.

`v1.14.0+dirty` is build metadata, not a pre-release: a release built from a
modified tree, which must not be refused as one.

### A node outside the range is marked, not hidden

`MachineView` carries `unsupported_version`, `pre_release` and
`version_notice`. All three are derived from the **last version the node
reported**, not from a failed connection — a node outside the range is refused
at connect time, so a marking that depended on connecting would be blank for
exactly the nodes it exists to mark.

A machine whose snapshot carries no version is left unmarked and gets no notice.
"We have never heard a version from this node" is not "this node is fine", and
inventing a verdict about it would be the marking saying something nobody knows.

`GET /api/v1/system/status` serves `talos_range` and `allow_prerelease` so the
screen and the refusal agree; a copy in the browser bundle would drift from the
constants that enforce it.

### There is no backup button

A backup contains every secret in the data directory verbatim, and the file
lands on the **server's** disk rather than the operator's. A button would
produce a file somebody then has to find over SSH anyway — and one that streamed
the archive to the browser would be an endpoint that hands the cluster over to
whoever has a session.

### The container

Non-root (uid 65532) from `scratch`, with the data directory as a declared
volume. Both properties are asserted by `cmd/holzkube-managerd/container_test.go`
against the files themselves, because no Docker daemon runs in CI here and a
comment asking people to keep two files in step is not a mechanism.

Scratch rather than alpine or distroless: the binary is static, embeds its own
web assets, and verifies Talos endpoints against the cluster PKI it holds rather
than against a system trust store. A shell, a package manager and a CA bundle
would each be a way in this product has no use for.

The Compose file binds to `127.0.0.1` by default. The dashboard shows every
node's state and the API can wipe a machine; publishing that on a LAN address is
a deliberate act.
