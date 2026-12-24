# Correctness traps and worked examples

Use this reference when reviewing a resource design and before final validation.
Consult only examples relevant to the API, and verify their current contents.

## Choose the nearest working pattern

All manifest paths below are relative to `connectors/http/manifests/`.

| Manifest | Useful patterns |
|---|---|
| `github/2022-11-28/manifest.yaml` | Link pagination, shared fields, path parameters, nested reads, provider throttle signals |
| `linear/unversioned/manifest.yaml` | GraphQL bodies and variables, body cursors, shaped JSON projections |
| `slack/unversioned/manifest.yaml` | 200-wrapped errors, singleton responses, list config, child activity gating, numeric timestamps |
| `attio/v2/manifest.yaml` | POST query reads and body offset pagination |
| `notion/2022-06-28/manifest.yaml` | Nested content and parent/child reads |
| `posthog/unversioned/manifest.yaml` | Configurable host, project-scoped reads, provider-specific query behavior |
| `stripe/2026-07-29.dahlia/manifest.yaml` | Basic auth with optional password, numeric event cursors |
| `granola/v1/manifest.yaml` | Separate paginated transcripts, keyless repeated items, update-based note reads |
| `gong/v2/manifest.yaml` | Account base URL, bulk POST reads, full-only data, exact empty-response rules, folder JSON arrays |
| `servicetitan/v2/manifest.yaml` | Resources split into `includes` by API family, export endpoints with continuation tokens |
| `snapchat_ads/v1/manifest.yaml` | Tagged entity unwrap, stats at several grains, async report jobs per ad account, shared `fields/` |
| `reddit_ads/v3/manifest.yaml` | POST report bodies, daily reports that re-read a trailing window with `overlap_seconds` |
| `meta_ads/v27.0/manifest.yaml` | Graph `paging.next`, fan-out over ad accounts, insights breakdowns as separate resources, throttle codes |

These are implementation examples, not evidence for another company's API.
Do not copy endpoint limits, auth scopes, headers, or timing assumptions across
providers. Avoid fixed counts of catalog connectors in guidance or docs.

## Record identity and completeness

- Define one row before choosing its key. An ID may only be unique within a
  parent. Include the parent key when that is the documented identity.
- Never manufacture uniqueness from speaker, text, timestamps, or list position.
  Transcript items and repeated snippets can legitimately coincide. Preserve
  them in a JSON array on a keyed parent, or use a keyless resource with full
  replacement when that matches the API's row structure.
- Keep opaque identifiers as strings. The shared decoder preserves JSON numbers
  through `json.Number`. When changing shared decoding, test long IDs through projection, captures, nested JSON,
  and raw remainder. Do not reintroduce float64 decoding in an intermediate step.
- Treat fields absent from valid responses as nullable. Distinguish null from an
  empty array or object. Required identity and incremental fields need actual
  guarantees, not merely examples where they happen to be present.
- Use JSON for useful nested structures instead of projecting a few leaves and
  losing the rest. A trailing `raw` remainder preserves unmodeled fields without
  duplicating every projected field.
- Full upsert refreshes keyed rows but does not remove absent ones. Full replace
  can reflect removals only within the upstream account's visibility and retention.

## Configuration surface

A data engineer sets up a source once and expects it to run unattended. Every
setting is a cost to every user, so each one must unlock a table they want.

- Start from credentials plus whatever selects the account's host or region.
  Most shipped manifests stop there or add one shared date window.
- Do not add a setting that only feeds one resource an ID, name, or key copied
  from the provider's UI. If no endpoint lists those values, the resource is a
  lookup, not a table. Exclude it and name the gap in the coverage docs.
- Exclude debug, sampling, and delivery-log endpoints such as event search by
  transaction ID or webhook delivery history. They are operational tools, often
  retention-limited, and rarely what an analyst models.
- An endpoint that answers one parameterized question, such as one metric by
  one grouping, is a saved query, not a table. Leave it out unless another
  resource can enumerate its parameters.
- Fix a sensible value in the manifest instead of exposing a knob. Use the
  aggregation grain analysts expect, the provider's default language, or the
  API's own default. Omit an optional parameter when its default, such as the
  current time or all records, is what users want.
- When a schedule or history read requires a start bound, send a fixed date
  earlier than any account can hold instead of asking for one. Confirm the API
  accepts it, and keep it out of reads where an early bound means a huge scan.
- Share one date window across every resource that needs one. Do not add a
  second date pair or a per-resource date.
- `required_config` fails the read when its setting is empty, and
  `for_each_config` repeats a resource once per comma-separated value. Both mark
  a resource that cannot run without user input, so they should be rare. A
  manifest that needs several of them is scoped to lookups that should be cut.
- Compare settings and default tables with an established connector for the
  same product and with the provider's own warehouse export, when either exists.
  If the manifest asks for much more, each extra setting needs a concrete table
  it unlocks.
- When raw events or large accounts are better served by the provider's native
  export, say so in the docs instead of approximating it with per-record calls.

## Requests, selection, and recovery

- Defaults can leak query parameters or pagination into singleton and child
  endpoints. Put only shared settings there and explicitly use `pagination: none`
  where needed. Recheck body injection and filters on the second page.
- Resource defaults affect initial selection, not access control. Keep optional
  resources discoverable. Selected resources with missing access should fail
  clearly, not vanish from the result.
- An unselected parent may still need to be fetched for selected children. It
  should not be emitted. Use `capture_only` for an internal dependency walk,
  not to hide a useful user-facing resource.
- Cursor recovery is not incremental replication. Top-level reads can resume a
  stored page cursor. The current engine restarts from the beginning if the first
  resumed fetch fails. Child reads restart. Do not document different guarantees.
- Filtering parents by their own update time can miss changed children. A child's
  activity timestamp may need a separate full parent walk. Even with gating,
  child watermarks are shared across parents, not maintained per parent.
- Do not request expiring media URLs or binary downloads by default just because
  the API supports them. Check whether durable data is returned, whether extra
  scope is required, and whether downloads fit the source's JSON model.

## Reporting and analytics APIs

Ads platforms and other metrics APIs share a set of traps.

- Reported numbers change after the fact. Conversions are credited days or
  weeks after the click, and platforms restate recent days. Re-read a trailing
  window with `incremental.overlap_seconds` sized to the attribution window,
  key rows on entity and date, and tell users to write in upsert mode.
- Pin every request setting whose default depends on account settings, such as
  attribution windows, currency or time zone, so numbers stay comparable.
- Look for async report jobs before ruling a report out. `mode: export` creates
  a job, polls it and reads the artifact. A fanned-out export reads one
  artifact per parent, and `export.next` continues only top-level full reads.
- Providers reject some breakdown and metric combinations. Give each breakdown
  its own resource, and keep fields that the docs leave unclear in a separate
  resource that is not selected by default, so one rejection cannot fail a core
  table.
- A static query value with the same name as `incremental.start_param` is
  overwritten by the watermark. Do not set both.
- A fanned-out child keeps one watermark across all parents. Set
  `commit_on_complete` on a paginated child so the watermark is saved only
  after every parent finishes. Without it, a resource that fails in a run that
  otherwise completes can skip a slower parent. A parent added later still starts from the shared watermark,
  so say in the docs that a full read loads its history.
- Templates have no current date, and the `default` filter only takes a quoted
  literal. Use the provider's relative date presets or the watermark for
  rolling windows instead of a config date in a template. When the API requires
  an end date, send a fixed far one such as `2099-12-31` after confirming the
  API accepts it.

## Benchmark against an established connector

When Airbyte, Fivetran or a similar connector covers the product, compare its
stream list with yours before calling coverage complete. For report streams
also compare the metric and dimension lists. Add what is missing or record why
it stays out, such as config-driven custom streams or endpoints the API has
since retired. Their code shows scope, not the API contract. Confirm each
addition against the provider's docs.

## Errors and runtime changes

The status and body jointly determine an empty-result exception. A generic
404 suppression can hide an invalid host, endpoint, parent, or workspace.
`response.empty` is resource-local and opt-in. It matches an entire string array,
not a substring. Its exact syntax is in [grammar-guide.md](grammar-guide.md).
Unverified errors stay errors, and API message changes require renewed evidence.

Before changing shared behavior, check whether a documented request shape or an
existing primitive solves the problem. If a runtime fix is necessary, keep the
unconfigured behavior intact. Test failure paths and an unaffected manifest.
Do not add provider-name branches, permissive fallbacks, arbitrary limits, or
new configuration without a concrete requirement.

A grammar change may involve JSON Schema, typed fields and YAML decoding,
normalization, semantic validation, runtime code, tests, and author docs.
Update `grammar_enums.go` only when changing an enum it defines. Concise auth and
pagination strategies also have custom unmarshalers. Adding a field does not
automatically require changing every one of these files.

## Validation traps

- Unknown properties and invalid strategy shapes fail validation. `fields` is a
  mapping, not a list. Auth and pagination use one strategy key.
- Resource keys must refer to projected fields. Incremental cursor fields must
  be projected and compatible with their comparator. A nullable cursor is
  allowed: full reads accept a null cursor value, while an incremental run
  fails on a record whose cursor is missing or null.
- `mode: remainder` and `shape` are JSON-only and mutually exclusive.
- Parent chains must be acyclic. Checkpoint keys must be unique. Pagination and
  incremental injection must not target the same request field.
- Existing mocks are examples, not live API proof. For shared-runtime changes,
  build fixtures from the
  researched response contract and include cases that would break an incorrect
  implementation.
- Top-level resources can fetch concurrently. Protect mock-server counters and
  maps with mutexes or atomics. Do not assume extraction `Parallelism: 1` makes
  HTTP handlers serial. Use the race detector when testing shared state.
