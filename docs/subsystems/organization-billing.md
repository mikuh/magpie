# Organization billing

An organization owns one prepaid balance. Each of its keys belongs to that
organization for its lifetime. An administrator credits the balance and sets
prices. The gateway authenticates the key, reserves funds, and settles the
final response. The [operator guide](../organization-billing.zh-CN.md)
covers setup and migration in Chinese.

## Source of truth

[`withLedger`](../../internal/billing/store.go) selects the billing store.
Every gateway and platform administrator must use the same ledger. Both
stores commit changes to the totals and their ledger entry together. No
transaction spans inference. Settings sync and usage-log retention never
copy, reset or reprice the ledger.

| Table | Authoritative values |
| --- | --- |
| `ledger_currency` | Currency marker. SQLite version 1 predates the marker and means USD. PostgreSQL records its own schema version here |
| `orgs` | Name, enabled state, factor, cumulative funding, charged amount and current holds |
| `keys` | Immutable organization ID, name, SHA-256 digest, masked suffix, enabled state and lifetime charged calls, tokens and spending |
| `org_admins` | At most one sign-in token digest per organization. SQLite creates this table on the first grant |
| `prices` | Exact model or routing group ID, optional alias, enabled state, input, cache read, output and reasoning rates, model factor |
| `ledger` | Credit receipts, holds and their terminal states, key, product, counts and price snapshot |

With neither PostgreSQL variable set, SQLite uses `billing.db` in
[`appdir.Config()`](../../internal/appdir/appdir.go) on local disk. The first
organization or price write creates the file. A missing file gives an empty
overview and authenticates no key. Writers queue in each process. Immediate
transactions serialize them across processes, with foreign keys, strict
integer columns and full synchronization.

Setting either `MAGPIE_BILLING_DATABASE_URL_FILE` (preferred) or
`MAGPIE_BILLING_DATABASE_URL` selects [PostgreSQL](../../internal/billing/postgres.go).
An empty value, both variables, unreadable file, invalid schema or database
outage blocks billing. There is no fallback. Use a dedicated database and
verified TLS for remote connections. First use requires database `CREATE`
to install the [schema](../../internal/billing/postgres.sql) under
`magpie_billing`. A transaction advisory lock serializes installation.
The first connection adds missing [alias and token rate columns](../../internal/billing/price_alias.go)
to a recognized version 1 ledger under this lock. Use the table owner for
the upgrade. Old SQLite ledgers gain the same columns on the first price
edit. Older rows retain their original amounts and optional fields.

Each process uses a bounded pgx pool. Reads use a repeatable read snapshot.
Writes use read committed isolation. A conditional update rechecks funds
under the organization row lock. Settlement locks the ledger row before
checking its state. A unique receipt ID prevents two writers from applying
the same credit. Different organizations can update concurrently.

## Platform administration

On the dedicated web server [client.js](../../internal/gui/assets/plugins/gateway/client.js)
registers organization management, pricing, usage and top-up history as
separate pages. [billing.js](../../internal/gui/assets/plugins/gateway/billing.js)
shares editors and currency checks with the ordinary Gateway section.
[billing-report.js](../../internal/gui/assets/plugins/gateway/billing-report.js)
keeps separate filters in memory for charges and credits. Opening a report
from an organization or key replaces the previous selection. Export uses the
applied filters across pages and is disabled while changes are pending.
The desktop handler and authenticated web page register
[`billingRoutes`](../../internal/gui/org_billing.go). The gateway management
API and customer endpoints do not expose these handlers. Never distribute
the private web sign-in link or expose the admin port directly. The
[HTTPS administrator login](gui-shell.md#responsibilities-and-sources-of-truth)
in the Compose deployment grants platform access with a separate password
and expiring sessions. Organization tokens cannot start these sessions.

| HTTP route | Contract |
| --- | --- |
| GET `/api/billing` | Backend (`sqlite` or `postgres`), currency, organizations with `adminEnabled`, keys, prices, open holds and the newest 100 posted credits and charges |
| GET `/api/billing/history?orgID=…&beforeID=…` | Up to 100 posted entries for one organization. Omit the cursor initially, then use the last entry ID. A cursor from another organization is rejected |
| GET `/api/billing/report` | Require `kind=charge` or `kind=credit`. Optional `orgID`, `from`, `to`, `beforeID` and, for charges, `keyID`. Returns totals across all matches, up to 100 rows and `more` |
| GET `/api/billing/export.csv` | Same filters without `beforeID`. UTF-8 CSV, HTTP 413 if more than 50,000 rows match |
| POST `/api/billing/org` | Create with `name, factor`. Include `id, off` to update |
| POST `/api/billing/admin-rotate` | Issue or replace the portal token for `orgID`. Only this reply contains its secret |
| POST `/api/billing/admin-revoke` | Revoke portal access for `orgID`. Its inference keys remain unchanged |
| POST `/api/billing/key` | Issue with `orgID, name`. Returns the masked key and the new secret |
| POST `/api/billing/key-reveal` | Supply only `id` in a JSON body. Returns only `secret` for a recoverable key |
| POST `/api/billing/key-state` | Toggle a key with `id, off` |
| POST `/api/billing/price` | Upsert `currency, model, input, output, factor, off` and optional strings `alias, cachedInput, reasoning` |
| POST `/api/billing/credit` | Add `amount` in `currency` to `orgID` with unique `requestID` and optional `note`. Replaying the same receipt is safe. Changing its payload returns 409 |
| POST `/api/billing/resolve` | Confirm the call has ended and the hold is at least 24 hours old. Send `id, input, output` and the subsets `cachedTokens, reasoningTokens`. Two zero totals release it |

[`PlatformReport`](../../internal/billing/report.go) treats an omitted or
empty organization ID as all organizations. Only posted entries count.
Both dates are inclusive at UTC+8. The cursor must match all filters.
Totals and entries share one snapshot. Display names and key masks are
current, prices and factors come from the ledger entry. The shared
[CSV writer](../../internal/billing/csv.go) guards user-entered text against
spreadsheet formulas. The platform adds the organization name and preserves
the portal's existing column order on tenant downloads. The tenant route
rejects an organization parameter and scopes the query by token.

Platform and portal writes use [`DecodeFields`](../../internal/billing/fields.go)
to accept a single JSON object up to 8 KiB with unique, known, non-null
fields. Base prices, receipts and factors are positive decimal strings. Token counts are integers.
Omitting a new price field preserves it. Sending an empty string clears
it. A cache read or reasoning rate of `"0"` is explicitly free.

The [price editor](../../internal/gui/assets/plugins/gateway/billing.js)
and [database check](../../internal/billing/price_alias.go) use one
case-sensitive namespace for model IDs and aliases, including disabled
products. Writers serialize the check and upsert. Each product accepts
one alias of 1 to 128 ASCII characters, starting with a letter or digit
and continuing with letters, digits or `_.:/-`, with no trailing slash.
An alias always points directly to its own price row.
[`Snapshot` and `HistoryPage`](../../internal/billing/overview.go) read lifetime
totals and indexed history. Both include the ledger's `currency` in the same
transaction as the amounts. Price and credit forms echo the original code.
An omitted or unknown currency returns 400. A recognized code that differs
from the ledger returns 409, including on a replay. Organizations aggregate
their keys, including disabled ones. Keys store no cleartext secret. Replace one by issuing a new
key, switching clients and disabling the old one.

### Copying an organization API key

[`issueKey`](../../internal/billing/organizations.go) generates a fresh
128-bit ID. [`deriveKey`](../../internal/billing/key_copy.go) uses HMAC-SHA256
over a versioned domain, the organization ID and the key ID. The result is
encoded as `sk-org-` plus 64 hex digits. Only the digest and mask reach
the database. On explicit copy, the service derives the same value and
checks the stored digest before returning it. Normal authentication never
needs the server key file. The `copyable` field distinguishes new keys
from older random keys, whose original values cannot be recovered.

The configured `MAGPIE_BILLING_KEY_FILE` contains 32 random bytes in hex.
Without that setting the first issuance creates a private `billing.key` in
the configuration directory. Use the same file across all nodes and keep a
separate protected backup. Issuance checks an existing derived key before
adding another. A missing or mismatched file blocks copying and issuance
on a ledger with derived keys. Restore the original file. A database dump
alone cannot restore this capability. SQLite serializes issuance in its
write transaction. PostgreSQL takes an advisory transaction lock for issuance.

Both copy endpoints require JSON and return `Cache-Control: no-store`.
A missing, legacy or out-of-scope key returns 404. The portal uses
`AdminRevealKey` and derives scope exclusively from its administrator token.
Copying a disabled key leaves it disabled. Neither endpoint can recover
a portal token. The UIs send only a key ID, copy locally and offer manual
selection when clipboard access fails. See the [ledger tests](../../internal/billing/key_copy_test.go)
and [portal checks](../../internal/gateway/organization_portal_test.go).

The portal lists active, recoverable keys first. Each copy checks the
returned secret against the selected key's mask. Copying connection
details cancels a pending reveal. A legacy row shows its suffix and
offers a prefilled creation dialog. Only explicit confirmation issues a
new credential. The original keeps its state, ID and usage history.

### Imported history

An `archive_` key ID identifies a disabled, read-only group of imported
calls. It remains available to filters and totals in both consoles.
Issuing credentials uses a different ID prefix. Authentication, copying,
activation and reservation all reject archived IDs. A historical charge
without a rate snapshot shows its recorded amount and blank rates.
Both CSV files append cache read and reasoning counts followed by their
unit prices. See [archived usage tests](../../internal/billing/archive_test.go).

## Organization portal

The gateway serves this page directly. In a shared deployment, the web
port forwards the same [client path](../../internal/gateway/oneport.go)
to the gateway as a remote request, even from loopback.

[`lanGuard`](../../internal/gateway/lan.go) dispatches `/organization/`
on the gateway after the network, address and sharing checks, before
gateway key checks and CORS. [`serveOrganizationPortal`](../../internal/gateway/organization_portal.go)
serves only the embedded login page and assets without credentials.
The [page](../../internal/gateway/organization_portal/portal.js) holds the
token in memory and makes same-origin requests without cookies. Each API
request requires `Authorization: Bearer <organization admin token>`, even
on loopback. Inference keys cannot log in. The `sk-magpie-org-admin-`
token cannot authorize inference.

[`withAdmin`](../../internal/billing/admin.go) derives the organization
from the SHA-256 digest inside the operation's transaction. Disabling the
organization blocks both the portal and inference. Rotation invalidates
the previous token. A portal key write on PostgreSQL holds a shared lock on both
the credential and organization rows until commit. All queries and edits
are scoped to this organization. Only the platform can change prices,
funds, factors, portal tokens or open holds.

| Route under `/organization/api/` | Contract |
| --- | --- |
| GET `overview` | One organization, its currency, keys, lifetime totals, `models` and optional `apiRoot` |
| POST `key` | JSON `name`. Returns the key and its secret |
| POST `key-reveal` | JSON `id`. Copies a recoverable key in this organization only |
| POST `key-state` | JSON `id, off`. A key outside this organization returns 404 |
| GET `history` | Up to 100 posted entries, newest first. Use the last ID as `beforeID` when `more` is true. Totals cover the full filter |
| GET `export.csv` | All matching entries without a cursor. Over 50,000 returns 413 before writing the CSV |

[`AdminOverview`](../../internal/billing/admin.go) reads `models` in the
authenticated transaction using the [same query](../../internal/billing/price.go)
as `GET /v1/models`. This array contains enabled model IDs and aliases.
It excludes rates and does not test upstream availability.
[`portalAPIRoot`](../../internal/gateway/organization_portal.go) derives
`apiRoot` only from a valid `MAGPIE_PUBLIC_URL`, retaining any proxy prefix
and removing a trailing `/v1`. If omitted, the client uses the portal's
origin and mount prefix. The guide appends `/v1` for OpenAI clients and
shows full request URLs in cURL examples. Copying examples never retrieves
a key or sends inference requests. Commands reference `ORG_API_KEY` and
quote the selected model and URL as data. See the [browser tests](../../internal/gui/tests/organization-portal.test.cjs).

[`AdminReport`](../../internal/billing/report.go) accepts optional `kind`
(`charge` or `credit`), `keyID` for charges, and inclusive `from` and `to`
posting dates (`YYYY-MM-DD`, UTC+8). Cursors must match the same scope and
filters. Credit notes are visible to customers. The operator's `requestID`
is withheld. CSV timestamps use UTC+8. The exporter prefixes formula-like
key names, model IDs and notes with an apostrophe.

## Spending trends

For `kind=charge`, the platform report and portal history include `daily`
and `monthly` arrays in ascending order. Each point has a Beijing calendar
`date` (`YYYY-MM-DD` or `YYYY-MM`), `spent` as a decimal string, `calls`,
`input` and `output`. A free charge counts as a call. Only periods with
charges appear. An empty result has two empty arrays. Credits, mixed
history and CSV exports omit trends.

[`Report.load`](../../internal/billing/report.go) applies the same scope,
key and inclusive dates as the statement. Before applying the page cursor,
[`chargeTrends`](../../internal/billing/trend.go) groups signed posting
microseconds into UTC+8 days in the database. The monthly points and
statement totals sum those daily rows using checked integer arithmetic.
This keeps partial months within the selected dates and all results in
the same transaction snapshot. An overflow fails the report.

The [shared chart](../../internal/billing/chart/trend.js) fills gaps with
zero values between the selected endpoints, using the first and last
observations for missing bounds. It plots one of spending, total input
plus output tokens, or calls. The readout formats the original amount.
The two consoles switch period and metric without fetching another page.
They dispose of the chart when the result is replaced or the user leaves.
Older responses without series still show their original statements.
See the [aggregation tests](../../internal/billing/trend_test.go), the
[portal tests](../../internal/gui/tests/organization-portal.test.cjs)
and the [platform tests](../../internal/gui/tests/billing-pages.test.cjs).

## Request and settlement

1. [`identifyCaller`](../../internal/gateway/lan.go) recognizes
   `sk-org-` and legacy `sk-magpie-org-` credentials before ordinary keys. Invalid or disabled
   organization credentials fail even on loopback. The
   [identity](../../internal/access/access.go) carries the organization
   and key IDs. The credential, client session and local agent overrides
   are removed. Origin, address and network sharing guards still apply.
2. [`organizationGuard`](../../internal/gateway/organization.go) permits
   only the priced model list and HTTP Chat Completions, Messages and
   Responses, with or without the `/v1` prefix. New routes default to
   denied. The list includes each enabled ID and its alias. Normal routing
   still determines availability. `organizationBody` limits calls to a
   single stateless text completion, inline history and client-side
   functions. It normalizes JSON, requests Chat stream usage and applies
   the output limit, default 4,096. Decoded bodies are limited to 16 MiB.
3. [`ReserveModel`](../../internal/billing/ledger.go) rechecks the key and
   organization, resolves the ID or alias, and snapshots the rates and both
   factors in the same transaction that tests available funds. It uses
   the normalized body byte count as a conservative input token estimate
   and the maximum output token count at the higher rate on each side.
   The gateway routes and records the resolved product. Responses to an
   alias keep that alias in model fields, including streamed events.
   The gateway skips automatic
   thinking-room increases and retries that raise the token floor. It
   checks the reserved limit again after applying per-attempt overrides.
   Unpriced products return 403.
   Insufficient funds return 402 before any provider is called.
4. [`serveWithMiddleware`](../../internal/gateway/middleware.go) runs the
   operator's synchronous middleware without personal conversation
   recording, previous response lookup or recall hooks.
   [`accountAllowed`](../../internal/gateway/key_models.go) permits API key
   providers and, in dedicated billing mode, [Codex subscriptions](#codex-subscriptions).
   This applies to groups and fallbacks. Operators control the middleware, model
   routing, diagnostics and archives. The billing database has no prompt
   or reply bodies.
5. [`serveTurn`](../../internal/gateway/gateway.go) passes only the final
   client call to `orgCharge`. A fallback or group member uses the original
   product's price. Gateway side calls and failed attempts have no
   independent customer charge. The gateway's [`Usage.billed`](../../internal/gateway/ir.go)
   excludes plugin estimates and includes deferred counts. Input includes
   cache reads and writes once. Output already includes reasoning.
6. A successful call changes `hold` to `charge` at the frozen price.
   A rejection before delivery changes it to `released`. Repeating an
   identical settlement has no effect. Conflicting outcomes are rejected.
   A timeout before any content releases the hold. A timeout after
   content passed to the client needs reconciliation. Interrupted
   responses, absent usage, crashes and failed settlement
   writes can leave an open hold. The response header
   `X-Magpie-Billing-ID` identifies it. Reconcile with provider records
   before resolving it. Open holds never expire automatically. Manual
   settlement requires an explicit count (including zero) whenever a
   nonzero input or output total has a different frozen rate for its
   subset. Each subset must fit within the corresponding total.

[`rates.cost`](../../internal/billing/price.go) computes the sum of
`(input − cacheRead) × inputRate`, `cacheRead × cacheReadRate`,
`(output − reasoning) × outputRate` and `reasoning × reasoningRate`.
It multiplies by both factors and divides by 1,000,000. Cache writes use
the base input rate. Omitted special rates follow the corresponding base
rate. Holds created before this change retain the base rates. New ledgers charge CNY per million tokens with
up to six decimals. Factors have up to four decimals. Integer arithmetic
with a wide intermediate rounds up once to 0.000001 yuan per request.
Available funds are
`max(credited − spent − held, 0)`. A provider may add context or generate
more than reserved. Any excess over cumulative funding is outstanding debt
and blocks new calls until funded. A later credit first clears debt.

### Codex subscriptions

On a gateway running with `MAGPIE_BILLING_ONLY=1`, a priced request may
use a configured [built-in Codex account](../../internal/provider/account.go)
within its usual model and routing restrictions. Other subscriptions stay
private. A mixed personal gateway keeps all subscriptions private.

[`codexBodyOf`](../../internal/provider/codex_request.go) can add instructions
and removes the client's output cap. Before signing each attempt,
[`prepareOrganizationCodex`](../../internal/gateway/organization_codex.go)
checks the final request size and model output limit. An unknown ceiling
blocks transmission. [`ExtendReservation`](../../internal/billing/extend.go)
locks the existing hold then the organization, using the original rate
snapshot. Each estimate can only increase. Insufficient funds return 402
and release the hold. Successful calls settle the actual reported tokens
once, including cached input and reasoning at the configured rates.

Each request uses a fresh upstream session, inline history and `store=false`.
The [Codex transport](../../internal/gateway/codex_socket.go) skips pooled
WebSocket continuations for these turns. Subscription quota errors stay
inside the gateway. The [integration test](../../internal/gateway/organization_codex_test.go)
uses a local Codex fixture to check both Chat and Responses.

## Compatibility and rollout

New SQLite files use schema version 2 and store a mandatory CNY marker. An old
binary rejects this version. A missing or invalid marker in version 2
blocks operations. An existing version 1 file stays in USD at its original
precision, including open holds and prior credits. The operator can start
a separate CNY ledger after reconciling the old one. No exchange rate is
assumed and no historical entry is rewritten. Provider cost estimates
and personal gateway budgets keep their original denominations.

Selecting PostgreSQL starts or opens a ledger. Import is explicit. Drain
calls, stop all writers and back up the SQLite file before running
[`magpie billing migrate`](../../internal/cli/billing_cli.go) with the
original configuration directory and PostgreSQL destination.
[`Migrate`](../../internal/billing/migrate.go) holds the SQLite writer
lock through the PostgreSQL commit and locks destination tables exclusively.
It rejects a nonempty destination, preserves IDs, digests, currency,
receipt history, sequence order and open holds, and checks organization
and key totals against the imported ledger. A mismatch rolls back the
import. The source remains intact. Verify balances and configure every
process to use the destination before resuming traffic. Later writes do
not propagate back to SQLite.

By default existing personal keys, budgets and keyless local callers retain
their behavior. Existing usage is never billed retroactively. For a dedicated
deployment, set `MAGPIE_BILLING_ONLY=1` on the serving gateway process and
restart it. This closes unmetered client routes to ordinary keys and local
callers. The local GET `/` health probe remains available. Configure the
administrator's page separately. Before opening access, verify that a
request through the actual proxy with no key or a personal key fails and
that zero credit prevents a call.

## Verification

Use the [sandbox HOME and pinned caches](provider-plugins.md#verification)
for Go tests. For the [PostgreSQL tests](../../internal/billing/postgres_test.go)
and [migration tests](../../internal/billing/migrate_test.go), set
`MAGPIE_TEST_POSTGRES_URL` to a disposable local database. Each test
creates and drops its own random schema. Without this variable, database
integration tests skip. HTTP tests use local fixtures.

```sh
go test -race -tags nogui ./internal/billing
go test -tags nogui -run '^$' -bench '^BenchmarkConcurrentBilling$' -benchtime=1024x -count=3 ./internal/billing
go test -tags nogui ./internal/gateway ./internal/gui -run 'TestOrganization|TestPublicAdmin|TestWebOnePort|TestReadOnlyKeyEveryRoute|TestKeySurfacesEveryRoute'
go test -tags nogui ./internal/cli -run TestEveryRouteHasACommandOrIsNamed
node --test internal/gui/tests/billing-pages.test.cjs internal/gui/tests/gateway-billing.test.cjs internal/gui/tests/organization-portal.test.cjs
```
