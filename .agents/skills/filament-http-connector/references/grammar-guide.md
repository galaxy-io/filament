# Manifest grammar v1, distilled

Authoritative sources: `connectors/http/manifest/grammar.v1.json` (shape),
`manifest.go` (decoding), `validate.go` (normalization and semantics), and the
runtime packages. Comments and this summary can lag behind the implementation.

Parse pipeline: JSON Schema over the raw YAML → strict decode (unknown keys are errors) → `version` must be `1` → Normalize (defaults, desugaring) → semantic validation (all errors aggregated). The concise YAML you write is not the runtime model; Normalize rewrites it.

Except for the complete minimal example, code blocks below show fragments or
alternative strategies. Do not concatenate them into a single manifest.

## Top level

```yaml
version: 1            # required, literally 1
name: <slug>          # required
display_name: Example # required catalog metadata
description: Read records from Example.
dark_logo_url: https://cdn.example.com/example-dark.svg
light_logo_url: https://cdn.example.com/example-light.svg
api_version: "v1"     # upstream API version; omit when the vendor does not version
config: {}            # user-facing connector settings
defaults: {}          # inherited by every resource
field_sets: {}        # reusable field bundles
connection: {}        # required unless every resource is a webhook
resources: []         # required, at least one
includes: []          # optional fragment files that add resources and field_sets
discovery: {}         # static or dynamic
webhook: {}           # optional; the provider pushes records to Filament
```

Metadata belongs in the manifest, not in constructor arguments. Resolve real
logo URLs using [wiring.md](wiring.md).

`api_version` is the version the manifest was researched against: a pinned
header value, a path segment such as `v2`, or a GraphQL schema date. It must
equal any pinned version header (`Stripe-Version`, `Notion-Version`,
`X-GitHub-Api-Version`, `API-Version`). Omit it for unversioned APIs.

## Complete minimal example

This synthetic API contract demonstrates valid syntax. Research the actual
provider before adapting paths, limits, or response fields.

```yaml
version: 1
name: example
display_name: Example
description: Records from Example.
dark_logo_url: https://cdn.example.com/example-dark.svg
light_logo_url: https://cdn.example.com/example-light.svg
api_version: "v1"
config:
  api_key: { type: secret, required: true, help: Example API key }
connection:
  base_url: https://api.example.com
  auth: { bearer: config.api_key }
  headers: { Accept: application/json }
  timeout_seconds: 60
resources:
  - name: items
    path: /v1/items
    method: GET
    primary_key: [id]
    fields:
      id: string
      title: string?
      raw: { path: $, type: json, mode: remainder }
    response:
      records: $.items
      pagination:
        cursor:
          response: next_cursor
          request: query.cursor
          null_terminates: true
discovery:
  mode: static
  default_resources: [items]
```

## config

Each entry becomes a field in the connector's UI config schema:

```yaml
config:
  api_token: { type: secret, required: true, help: API token from Settings > API }
  subdomain: { type: string, required: true, help: Account subdomain }
  region:    { type: enum, enum: [us, eu], default: us }
```

Types: `string | int | bool | duration | enum | object | secret | list`.
Optional `scope: connection | pipeline`. A `list` declares its allowed values
in `enum` and uses an array for `default`. See Slack's `conversation_types`.

A resource can declare `required_config: [key]`, which fails the read when that
setting is empty, and `for_each_config: key`, which repeats the resource once per
comma-separated value and exposes each as `parent.<key>`. Keep the config block
small and read [pitfalls.md](pitfalls.md#configuration-surface) before adding
pipeline settings or either resource field.

## connection

```yaml
connection:
  base_url: https://api.example.com     # required with any request resource; templatable (see below)
  auth: ...                             # one strategy, see below
  headers: { Accept: application/json } # sent on every request
  timeout_seconds: 60
  rate_limit:
    requests_per_second: 5
    dynamic:                            # optional, header-driven
      remaining_header: X-RateLimit-Remaining
      reset_header: X-RateLimit-Reset
      reset_format: unix_seconds        # unix_seconds | seconds_from_now | http_date
      min_floor_rps: 0.5
```

`base_url` accepts a template and is rendered once at Configure, so it carries
auth's scope set (`config`, `state`, `env` — never `parent`/`cursor`). Use it
for APIs with regional or per-tenant hosts rather than pinning one:

```yaml
config:
  host: { type: string, default: https://us.posthog.com }
connection:
  base_url: "{{ config.host }}"
```

See `connectors/http/manifests/posthog/unversioned/manifest.yaml`. Literal base URLs are unaffected. Note that tests for such a
manifest set the host through config instead of the usual
`strings.Replace(manifest, "https://api.example.com", api.URL, 1)` swap.

### auth — exactly one strategy key

```yaml
auth: { bearer: config.token }                       # Authorization: Bearer <token>
auth: { header: { name: X-Api-Key, value: config.key } }
auth: { basic: { username: config.email, password: config.api_token } }
auth: { basic: { username: config.api_key } }        # password optional (Stripe-style)
auth:
  oauth2:                                            # client credentials ONLY
    token_url: https://example.com/oauth/token
    client_id: config.client_id
    client_secret: config.client_secret
    scope: read
auth: { none: {} }
```

Bare dotted references (`config.token`) auto-wrap to `{{ config.token }}`. Auth templates may reference only `config`, `state`, `env` — never `parent` or `cursor`.

## defaults

Resource-local values override inherited defaults. `headers`/`query` merge per
key, so a child can accidentally inherit a list endpoint's query parameters.
Keep only genuinely shared settings here. `response.empty` is resource-local
and is rejected in defaults.

Only some response settings inherit. `records`, `records_path`, `root`,
`pagination`, `error`, `poll_pending` and `cardinality` flow from defaults into
each resource. `match`, `strict_records`, `unwrap`, `required_objects` and
`empty_object` do not, so set them on every resource that needs them. Check `Normalize` in `validate.go` before relying on any other
inherited key.

```yaml
defaults:
  method: GET
  query: { per_page: "100" }
  response:
    records: $              # or $.data.items etc.
    pagination: { link: next }
```

## field_sets / use_fields

```yaml
field_sets:
  lifecycle: { created_at: timestamptz, updated_at: "timestamptz?" }
resources:
  - name: tickets
    use_fields: [lifecycle]      # prepends the bundle's fields
    exclude_fields: [created_at] # drops by name after expansion
```

## includes — split a large manifest

Split a manifest into fragment files once its resources run to several hundred
lines. Group resources by the provider's own API families, as its reference
docs do, and keep `config`, `connection`, `defaults` and `discovery` in the
root. `servicetitan/v2`, `metronome/v2`, `qbo/v3` and the ads connectors show
the layout.

```text
connectors/http/manifests/example/v3/
  manifest.yaml            # metadata, config, connection, defaults, includes, discovery
  fields/shared.yaml       # field_sets used across families
  resources/accounts.yaml  # resources:
  resources/reports.yaml
```

```yaml
# Resources are grouped by Example API family.
includes:
  - fields/shared.yaml
  - resources/accounts.yaml
  - resources/reports.yaml
```

`manifest.ReadFS` in `includes.go` composes the files before parsing.

- A fragment may declare only `resources`, `field_sets` and nested `includes`.
- Paths are relative YAML files inside the manifest directory. Symlinks,
  repeated includes and cycles are rejected.
- A duplicate resource or field set name across files fails the load.
- Resources compose in order, root first, then each include as listed. The
  connection probe is the first top-level resource that is not a stream, export
  or webhook, so list the file that holds it first.
- Static discovery returns resources in that composed order, and the pipeline
  resource table shows them that way until a user sorts it. List core entities
  first, then supporting and reference data, then reports, with a base report
  ahead of its breakdowns.
- Put a field set used by several families in `fields/`. Keep one used by a
  single family beside its resources.
- Do not use YAML anchors across files. Each file parses on its own.

When splitting an existing manifest, change nothing else in the same commit.
The composed manifest should be identical to the original, which
[validation.md](validation.md#restructuring-a-manifest) explains how to check.

## resources

```yaml
- name: tickets            # required, unique
  path: /v2/tickets        # required
  method: GET              # default from defaults.method
  query: { sort: created_at }
  headers: {}
  primary_key: [id]        # entries must be declared field names
  records: $.tickets       # $ = response root is the array; $.a.b = array at path a.b
  fields: ...              # see below
  pagination: ...          # see below
  incremental: ...         # optional
  emit_as: other_name      # optional output stream rename
```

### fields — a map, never a list

```yaml
fields:
  id: int64                                   # shorthand: name is both column and JSON path
  subject: string
  description: string?                        # trailing ? = nullable
  assignee_id: int64?
  status: { path: status, type: string }      # expanded form
  org: { path: organization.name, type: string, nullable: true }
  raw: { path: $, type: json, mode: remainder }   # catch-all: everything not mapped above
```

Types: `string bool int16 int32 int64 float32 float64 decimal date time timestamp timestamptz json uuid`. `mode: remainder` and `shape:` (sub-object projection, see `connectors/http/manifests/linear/unversioned/manifest.yaml`) are json-only and mutually exclusive.

Use strings for opaque IDs, including long numeric identifiers. Use typed
numeric columns for quantities and `timestamptz` for timestamps with offsets.
`timestamp` and `timestamptz` accept ISO 8601 strings and Unix epoch numbers.
Declare the API's unit with `{type: timestamptz, unit: milliseconds}` for
numeric cursors and dates near 1970. Units are `seconds`,
`milliseconds` and `microseconds`. Without a unit, numbers with absolute
value below 10¹⁰ use seconds, below 10¹³ use milliseconds and larger values
use microseconds. Cursor checkpoints use RFC3339.
In expanded fields, nullable is `nullable: true`, not a `?` in `type`.
Fixed decimal fields may set `rounding: half_even` with `precision` and `scale`
to round excess fractional digits. Without it, values that exceed the declared
scale fail.
`primary_key: []` is valid when rows have no stable identity. Do not manufacture
a key from text or timestamps that can repeat.

### Request bodies and singletons

```yaml
method: POST
body:
  encoding: json
  template:
    filter: {}
response:
  records: $.items
```

The body is structured YAML, not a JSON-encoded string. GraphQL uses the same
encoder with `query` and `variables` inside `template`. A mandatory empty filter
object differs from an omitted filter. JSON bodies preserve numbers and
booleans. Query and header values are strings.

```yaml
response:
  records: $
  cardinality: one
  pagination: none
```

Use this for a singleton root object, or use a nested object path in `records`.
Without `cardinality: one`, `records: $` expects an array. For an unpaginated
detail or child resource, explicitly disable any inherited pagination.

### Parent/child fan-out

```yaml
- name: repositories
  path: /orgs/{organization}/repos
  params: { organization: config.organization }   # substitutes {organization} in path
  capture: { repository: name }                    # exposes parent.repository to children
- name: issues
  path: /repos/{organization}/{repository}/issues
  params:
    organization: config.organization
    repository: parent.repository
  for_each: repositories                           # one run per parent record
  fields:
    repository: { path: parent.repository, type: string }  # denormalize the parent key
```

A parent that exists only to drive a child is `capture_only`. It is walked for
captures, never emitted or listed, and runs only when a dependent child is
selected. A child gates its fan-out with `parent.since`, which names a captured
key: empty values never fan out, and on incremental runs values below the
child's lower bound (watermark minus lookback, under the child's comparator)
are skipped. `since` requires an `incremental` block on the child.

```yaml
- name: threads
  path: /conversations.history
  for_each: conversations
  capture_only: true
  capture: { thread_ts: ts, latest_reply: latest_reply }
- name: thread_replies
  path: /conversations.replies
  query: { ts: "{{ parent.thread_ts }}" }
  for_each: threads
  parent: { since: latest_reply }                  # only threads with new replies
  incremental: { cursor_field: ts, start_param: oldest, inject_into: query, comparator: numeric }
```

A normal parent need not be capture-only just because a child depends on it.
The engine fetches required parents even when only the child is selected, and
emits only selected resources. Account for that behavior and parent-scoped keys.

### after — read a header once its lines are done

Top-level resources read at the same time. When top-level rows reference another
top-level resource, a parent created between the two reads lands its children in
this sync and itself only in the next. `after` makes the parent wait for the
listed resources to finish, so every child row it read already has its parent.

```yaml
- name: invoices
  path: /export/invoices
  after: [invoice_items]                           # invoices start once invoice_items finish
```

Both ends must be top-level and the listed resource cannot be a stream. Cycles
are rejected. Listed resources not selected for a run are ignored, not pulled
in. Keep chains one level deep (each header waits on its own line resources).
A chain such as lines → invoices → jobs → customers serializes the largest reads
and stretches backfills. Use it for header/line pairs where an orphan line is a
data-quality failure, not for every foreign key.

### pagination — one strategy key (or inherit from defaults)

```yaml
pagination: { link: next }                # Link response header, rel="next"
pagination: { next_url: paging.next }     # full next-page URL in the response (bare dot-path, no $.)
pagination: { next_url: "link[relation=next].url" }  # [k=v] selects the first array element whose k renders to v
pagination:
  cursor:
    response: response_metadata.next_cursor   # where the cursor appears in the response
    request: query.cursor                      # query.<name> | body.<path> | header.<name>
    more: has_more                             # optional has-more path
    null_terminates: true                      # optional
    stop_on_empty: true                        # optional: stop on an empty records array
pagination:
  offset: { offset: body.offset, limit: body.limit, page_size: 500 }  # both must share query.* or body.*
pagination:
  page: { number: query.page, size: query.per_page, page_size: 100, total_pages: meta.total_pages }  # start: 0 for 0-based pages
pagination:
  last_record: { field: id, request: query.before, page_size: 1000 }  # page_size must match the requested limit
pagination: none
```

Cursor response paths use bare dot paths such as `records.cursor`, not the
`$.items` records shorthand. Missing or empty cursors terminate the walk.
Explicit null requires `null_terminates: true`. A configured `more` flag takes
precedence and a missing, null, or false flag stops pagination, so do not invent
a has-more field. Cursor pagination does not stop merely because a page is short.
Set `stop_on_empty: true` only when the API keeps returning a cursor on its
final, empty page, for example Intercom's `/companies/scroll`. The walk then
ends on a page whose records array is empty, before the cursor or `more` flag
is read. Missing or null records do not end it.

Body injection changes the cursor field while preserving rendered filters and
selectors. Offset targets must both be in query or both in body. Verify page
number conventions and termination against the actual paginator before using it.
The page strategy starts at 1, or at 0 with `start: 0`, and injects into query or body parameters. Offset
starts at 0. By default, both stop on a short page. Offset and page pagination
can instead use `more: info.more_records` when the endpoint documents that signal.
Page pagination also supports `total_pages`. Last-record pagination is for
root-array endpoints with no next-page token: it takes the cursor from a field
of the last record on each page and stops on a short page, so `page_size` must
match the limit the manifest requests.
A configured `more` path takes precedence; missing or false stops the walk.
Do not copy a has-more path from another endpoint that happens to look similar.

### incremental

```yaml
incremental:
  cursor_field: updated_at      # field whose max value is checkpointed
  start_param: updated_since    # request param for the next run's floor
  inject_into: query            # query | body | header (all three keys above required)
  comparator: time              # lex | numeric | time
  checkpoint_key: tickets_updated_at # unique across resources
  overlap_seconds: 60           # optional re-read window
  value_prefix: "ge"            # optional prefix on the injected value only
  value_date_format: epoch_millis # optional wire format for time watermarks
  commit_on_complete: true      # optional, saves the watermark after the whole read
  end_param: until              # optional, sends the run's upper bound too
  end_lag_seconds: 86400        # optional, moves that upper bound back
```

The cursor must be projected, non-nullable, and compatible with its comparator.
`initial` can set a documented first-run lower bound. `overlap_seconds` applies
to `time` or `numeric`, not `lex`. Do not collide with pagination injection.
Checkpoint keys default to the cursor field and must be unique across resources.
`value_prefix` is prepended to the watermark when it is injected into the
request - the checkpoint and all comparisons keep the normalized RFC3339 value. FHIR search
needs `_lastUpdated=ge<timestamp>`; a bare timestamp means "equal" there and
would silently return the wrong result set. `value_date_format` (time
comparator only) reformats the watermark on the wire, as a Go time layout or
`epoch_millis` / `epoch_seconds`, for APIs that reject RFC3339. Jira JQL date
fields take an unquoted epoch-milliseconds number that a raw RFC3339
watermark cannot express. Filament rejects a layout that renders the same
value for every watermark, and a bad initial watermark fails at setup
instead of reaching the API.
`commit_on_complete` applies to paginated resources without `emit_as`. A child
saves its watermark only after every parent finishes. Set it when rows are not
ordered by the cursor, or when one watermark spans several parents.
`end_param` (time comparator only, not `mode: export`) names a second parameter that receives the
extraction's upper bound, the time the run started. Use it for APIs that
require an explicit window end, such as Mixpanel's raw export with
`from_date` and `to_date`. It goes to the same target as `start_param`, uses
`value_date_format`, skips `value_prefix` and `value_suffix`, and stays fixed
for the whole run. With `inject_into: state` read both bounds through
`{{ state.<param> }}` templates, which is how `mode: stream` resources get them.
The end is UTC, so for an API that rejects an end date after "today" in the
account's time zone (Mixpanel), set `end_lag_seconds: 86400` so a run just
after midnight UTC never asks for tomorrow. A full refresh of a resource with
`end_param` sends the window too, from `initial` (no overlap) to the end, and
saves no watermark; without `end_param` a full refresh sends neither bound.
See Slack for `ts` + `oldest` + `numeric`, and Granola for an update timestamp.
Read [research.md](research.md) before deciding that incremental reads are sound.

### Error envelopes in 200 responses

```yaml
response:
  error: { path: error, when_present: true, message_path: error }
```

See `connectors/http/manifests/slack/unversioned/manifest.yaml` (`ok: false` responses).

### Empty-result errors

The current opt-in rule matches a 4xx status and a nonempty array of strings:

```yaml
response:
  empty:
    status: 404
    body_path: errors
    body_equals: [No calls found corresponding to the provided filters]
```

The entire array must match, including case, order, and number of messages.
Invalid JSON, another status, a different body type, or extra messages do not
match. The rule belongs on an individual resource and cannot be set in defaults.
A match ends the page walk before error projection or cursor handling, keeps
prior rows, and adds no rows or watermark. Throttling handling takes precedence.

The Gong message above is an example, not a universal empty-result signature.
Verify the target endpoint's response before using the rule. Never add a blanket
ignore-404 rule or convert authentication failures into empty data. If the API
changes its message, failure is intentional until the rule can be reverified.

### Pending responses and throttling

`response.poll_pending: true` retries HTTP 202 within the existing attempt
budget. It does not implement a create-job / poll-job / download workflow.
HTTP 204 is empty. Invalid JSON in a 200 response remains an error.

HTTP 429 and server-error retries already exist. For other documented throttle
signals, `connection.rate_limit.responses` supports status plus header/body
conditions. Conditions in a rule are conjunctive. `body_contains` matches a
string case-insensitively, unlike exact `response.empty.body_equals` matching.
See GitHub's manifest and `paginate.go` before using these rules. Dynamic budget
headers and provider throttle responses do not implement a daily quota ledger.

## discovery

```yaml
discovery: { mode: static }                       # expose declared selectable resources
discovery: { mode: static, include: [a, b] }      # subset
discovery: { mode: static, default_resources: [a] } # initial selection, not visibility
discovery:                                        # dynamic: surface selectable items
  mode: dynamic
  resources:
    - from: databases                             # a declared resource that lists containers
      map: { kind: database, id: $.id, name_paths: ["$.title"], default_enabled: "true" }
      scope: { field: database_id, inject_into: body, applies_to: [pages] }
```

Static discovery is the current catalog pattern. `default_resources` omitted
selects all by default, `[]` selects none, and a named list selects those resources
without hiding the others. Capture-only resources remain hidden.

Dynamic discovery is supported but is not needed just to represent parent/child
reads. Use `connectors/http/discover_test.go` and the current grammar as examples
when users need to select upstream containers. Do not assume a named catalog
manifest still uses dynamic discovery.

The runtime also supports `mode: stream` with `ndjson`, `sse`, or `chunked_array`.
No catalog manifest currently uses it. If needed, inspect the stream schema and
implementation rather than treating a streaming endpoint as paginated JSON.

## webhook — records the provider pushes

Add a `webhook` block only when the provider documents outbound webhooks with
a stable signing scheme, or lets the user set a header the sender repeats on
every request when it cannot sign (`shared_secret_header`). A header secret
proves the sender, not the body, and a captured request can be replayed, so
prefer a signing scheme whenever the provider has one. Each resource with `mode: webhook` streams deliveries
from Filament's inbox continuously, even in a pipeline that schedules the
manifest's API resources. It makes no request, so it declares only `name`,
`records`, `events`, `primary_key` and `fields`. Validation rejects anything
else, and request defaults never apply to it.

```yaml
webhook:
  verifier: {profile: standard_webhooks}   # a profile in webhooks/, plus optional params
  setup: |                                 # Markdown shown with the delivery URL and key
    In Example, add a webhook pointing at {{delivery_url:orders_webhook}}.
resources:
  - name: orders
    path: /orders
    primary_key: [id]
    fields: {id: string, status: string}
  - name: orders_webhook
    mode: webhook
    records: $.data          # omit when the whole body is one record
    primary_key: [id]
    fields: {id: string, status: string}
```

### Verifiers

Choose the verifier the provider documents. A new scheme is a new profile in
`webhooks/`, never connector code, and most need no new profile.

| Profile | Covers |
|---|---|
| `standard_webhooks` | Standard Webhooks senders. Takes no params |
| `hmac` | An HMAC of the body, optionally with a timestamp and delivery ID, in a header. GitHub, Shopify, Stripe, Slack and most others |
| `shared_secret_header` | Senders that only repeat a secret in a header. `params.delivery_id` names a header or body path |
| `generic_hmac_sha256` | Filament's own scheme. Takes no params |

`hmac` params, all but `signature.header` and `delivery_id` optional.

```yaml
verifier:
  profile: hmac
  params:
    algorithm: sha256              # sha256, sha1 or sha512
    signature:
      header: Stripe-Signature
      pair: v1                     # the header is key=value pairs, read every v1
      separator: ","               # between pairs, default ","
      prefix: ""                   # before each signature, such as "sha256=" or "v0="
      encoding: hex                # hex or base64
    timestamp: {pair: t, tolerance_seconds: 300}   # or {header: X-Slack-Request-Timestamp}, or {body: webhookTimestamp} (Linear)
                                   # format: unix (default), unix_ms or http_date. A body timestamp is signed with the body
    signed: "{timestamp}.{body}"   # over {body}, {timestamp}, {delivery_id}. Default {body}
    delivery_id: {body: id}        # or {header: X-GitHub-Delivery}
    key: {prefix: whsec_, encoding: base64}         # how the stored secret becomes the key. Default raw
```

The delivery ID must stay constant across the provider's retries. Without one,
retries become duplicate rows.

### Verification, delivery ID and deduplication

New manifests declare the three separately. `verifier` with the ID inside the
profile's params still works for existing manifests and keeps its behavior.

```yaml
webhook:
  verify:
    profile: hmac
    params:
      signature: {header: Framer-Signature, prefix: "sha256="}
      signed: "{body}{delivery_id}"
  delivery_id: {header: Framer-Webhook-Submission-Id}   # or {body: id}
  deduplicate: {by: delivery_id}
```

`verify` requires `deduplicate.by`. Pick the policy from what the sender sends.

| Policy | Use when | Effect |
|---|---|---|
| `delivery_id` | The sender has an ID that is stable across retries | A retry is stored once while the inbox retains the original |
| `body` | No ID, but the sender resends the same bytes, as a Clay HTTP API column does | The ID is a hash of the resource and the body. An unchanged body is stored once, a changed body is a new delivery, and two distinct events with identical bodies collapse |
| `none` | No ID, and each request must be kept | Every request is a new delivery, so a retry is a duplicate row |

`delivery_id` and `body` only deduplicate within the inbox retention period.
`body` and `none` take no `delivery_id`. Only `hmac` and
`shared_secret_header` read a configurable ID. Other profiles, such as
`standard_webhooks`, take the ID from their protocol and accept only
`deduplicate: {by: delivery_id}`.

### Delivery metadata fields

A webhook field can read what Filament recorded about the delivery in place of
a body path.

| Field | Value | Type |
|---|---|---|
| `delivery: provider_id` | The sender's delivery ID, or the body hash with `by: body` | `string` |
| `delivery: id` | Filament's receipt ID | `string` |
| `delivery: received_at` | When the inbox accepted the request | `timestamptz` or `string` |

Use `provider_id` as the primary key when the sender's ID arrives only in a
header, as in `submission_id: {delivery: provider_id, type: string}`. It is not
available with `by: none`, which has no ID. A delivery field takes no `path`
and is never null. Every record of one delivery gets the same values, so a
batch needs a per-record or composite key. Only what the verifier extracts is
available, so another header cannot be read this way.

### One URL for every event

Some providers send every event type to one URL and name the type in a header
or the body. Add `route` and list each webhook resource's event types in
`events`. `"*"` takes every type no other resource lists. An event no selected
resource reads is acknowledged and dropped, so the provider does not retry it.
Each resource keeps its own URL as well.

```yaml
webhook:
  verifier: {profile: hmac, params: {signature: {header: X-Hub-Signature-256, prefix: "sha256="}, delivery_id: {header: X-GitHub-Delivery}}}
  route: {event: {header: X-GitHub-Event}}       # or {body: type}
  setup: Point the webhook at {{delivery_url}}.
resources:
  - name: pushes
    mode: webhook
    events: [push]
    ...
```

### Subscription challenges

Providers that verify the URL with a handshake before sending events, such as
Meta's `hub.challenge` GET, Slack's `url_verification` and Zoom's
`endpoint.url_validation`, are not supported yet. Treat one as a blocker and
name it. Support is a new field on `webhooks.Ingress`, answered in
`webhooks/receiver.go` before a delivery is verified. The endpoint stores
ingress as one JSON object, so it needs no migration or proto change.

### Setup text

`setup` is Markdown shown beside the endpoint. Write delivery URLs as
placeholders, which the UI fills in with the connection's URL.
`{{delivery_url}}` is the single routed URL and needs `route`.
`{{delivery_url:<resource>}}` is one webhook resource's URL. Validation rejects
a placeholder that names no webhook resource.

### Notes

- Give a webhook resource its own name, such as `orders_webhook`. When it mirrors
  an API resource, match that resource's field names and types so a pipeline can
  write both to one table.
- Set `secret: provider` when the provider creates each webhook's signing
  secret, as Metronome does. The connection is then given that secret and
  Filament never generates one. The default, `filament`, generates a key for
  the user to copy into the sender, which suits providers that accept any
  secret, such as PostHog's HTTP Webhook destination.
- The source adds an `ingestion` connection field, `api` by default, with
  `webhooks` and `both`, so do not declare that name in `config`. Webhook
  resources are discovered only with `webhooks` or `both`, and bounded runs
  never read them. A `webhooks` connection hides every connection-scoped
  `config` field, skips their validation and the connection probe, and offers
  no API resources. Connection-scoped fields therefore cannot declare
  `visible_when` in a manifest with a webhook block. This applies to a
  manifest that also has API resources.
- A manifest whose resources are all `mode: webhook` is a webhook-only source,
  for a provider with no read API. Omit `connection` and `discovery`.
  Validation rejects a `connection` that sets a base URL, auth or headers
  there. The source adds no `ingestion` field, advertises no bounded modes, has
  no connection probe, and every connection receives webhooks in a continuous
  pipeline.
- Do not add the first API resource to a shipped webhook-only manifest without
  a migration plan. The source then gains the `ingestion` field with its `api`
  default, existing connections have no stored value, and they stop receiving
  webhooks until someone sets it. Its stream route key also changes, which
  orphans stream checkpoints.
- A delivery whose body does not decode as its resource, or fails a field type,
  is skipped whole and counted in `filament.webhook.rejections`.
  It stays in the inbox until retention purges it.
- Only manifests in the catalog or `HTTP_MANIFESTS_DIR` receive webhooks. The
  manifest-path source, which loads its manifest from connection config, cannot,
  because its webhook spec must be known before configuration.
- A connector update that changes the verifier or `route` reaches existing
  endpoints when the server starts or the endpoint is next read.
