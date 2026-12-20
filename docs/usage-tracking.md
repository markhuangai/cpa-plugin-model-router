# Usage Tracking

This document is the implementation contract for Model Router usage tracking. Keep it with the feature when rebasing or syncing changes from another remote.

## Scope

The feature adds a **Usage tracking** tab to the existing Model Router management page. **Configuration** remains the default tab, and the centered tab controls sit above the route table and **Add route** button.

Usage tracking covers both kinds of CPA traffic:

| Attribution | `router_model` | `provider_model` | Stored row |
| --- | --- | --- | --- |
| Routed | Client-visible Model Router alias | Prefixed physical CPA model when available | One row per delivered attempt, including failures before failover |
| Router-only failure | Client-visible Model Router alias | Empty, with state `not_attempted` | One row per delivered CPA record for a failure before dispatch |
| Direct | Empty | Prefixed physical CPA model when available | One row per delivered direct record |
| Unattributed official record | Empty | Physical model when supplied by CPA | One row when a safe correlation cannot be made |

Router and provider identities must remain separate throughout storage, filtering, aggregation, pricing, and display. A routed response can be rewritten to the alias for the client without changing the stored physical provider model.

The feature intentionally does not include:

- encryption or API-key recovery;
- API-key labels;
- batching or flush-interval controls;
- response compression controls;
- CNY conversion;
- CSV or image export;
- database backup or restore endpoints;
- a separate full-mode dashboard.

## Configuration and persistence

```yaml
plugins:
  configs:
    model-router:
      enabled: true
      data_path: "/CLIProxyAPI/plugins/model-router.db"
      routes: []
```

| Field | Default | Validation |
| --- | --- | --- |
| `data_path` | CPA root plus `plugins/model-router.db` | Converted to a clean absolute path; the parent directory is created with mode `0700` |

`data_path` is a filesystem path, not a `file://` URI. Windows examples are `plugins/model-router.db`, `D:/CLIProxyAPI/plugins/model-router.db`, and `'D:\CLIProxyAPI\plugins\model-router.db'` in YAML. Relative paths resolve from the CPA process working directory. Configure drive-letter paths without an extra leading slash; SQLite URI encoding is handled internally.

If `data_path` is absent, resolution checks:

1. the loaded shared-library path for an ancestor named `plugins`;
2. the CPA executable directory for a `plugins` directory;
3. the current working directory for a `plugins` directory;
4. `<absolute working directory>/plugins/model-router.db` when no CPA layout is found.

The resolver does not inspect, copy, or migrate the former default at `<CPA root>/data/model-router-usage.db`. A fresh install uses the resolved default. Configure the former path explicitly when its history must remain active.

The plugins directory must be writable and persistently mounted. Use an explicit absolute path elsewhere when production mounts plugin binaries read-only. Keep the entire parent directory mounted outside the disposable container layer across restarts and replacements.

The database is dedicated to Model Router and uses SQLite WAL with file mode `0600`. A successful record, price edit, or preference edit commits before its API call returns. There is no in-memory write batch to flush during shutdown.

The SQLite schema contains:

```text
model-router.db
├── store_state
│   ├── storage_schema_version
│   ├── next_sequence
│   ├── retention_policy_version (absent from older stores)
│   ├── last_prune_day
│   ├── prices_json
│   └── preferences_json
├── requests
├── route_activity_owners
├── route_activity
├── route_activity_events
└── route_activity_usage
```

The dashboard calculates totals and trends from `requests` using the current filters and prices. Older stores and bbolt conversions may contain `minute_aggregates`. The router cleans up those rows on expiry and reset. New requests and SQLite imports write only request details for usage accounting.

Usage and completed routes are retained for 30 × 24 hours in UTC. A request exactly at the cutoff stays. The router accepts the old YAML key `retention_days` for compatibility and preserves it on save, but ignores its value. Reads exclude expired history immediately.

One runtime holds the database lock until its last SQLite connection closes. Local users of the same database share a pool and one timer. On open and at UTC midnight, the router deletes expired requests, links and activity in batches. Active routes are protected. A failed pass leaves reusable SQLite pages and the next open retries cleanup. Keep the lock beside the database and mount the entire directory.

### Verified open and recovery

Startup checks the storage version, required columns, request sequence key, saved prices and preferences. Extra tables and indexes are allowed. The router also runs SQLite `quick_check` on the active database. Custom constraints and triggers can still change write behavior. Keep a consistent backup before upgrading.

#### Upgrading a legacy SQLite database

1. Keep the same `data_path`. Use CPA’s plugin update flow for a running v0.7.1 installation or start CPA with the new plugin for a closed v0.4.0–v0.7.1 database. Allow space for both databases and their SQLite sidecars.
2. Routing continues. A dashboard alert explains the temporary pause in tracking and edits. Locked operations return HTTP 423. Avoid direct CPA configuration writes during preparation because CPA can persist them independently. Requests during the pause are not buffered. Late writes to the old library may remain only in the original.
3. The router reads the original through the verified live SQLite owner or locks the closed file for a read transaction. It verifies the price book, sync settings, preferences and request sequence, then publishes `<data_path>.router-upgrade-v1/usage.db` with `selection.json`. New requests use sequence numbers above the original range. Confirm a new request appears in Usage.
4. Tracking and edits are available while the router imports individual requests in batches. Only **Reset usage** stays locked. The import preserves original request IDs and includes the exact 30-day cutoff. Old activity, events, links, owners and minute totals stay in the original. The dashboard reports progress and skipped malformed requests.

After repeated hot reloads, CPA can retain several copies of v0.7.1. The router checks each remaining owner and ignores updated plugins that have released storage. For multiple verified owners it runs a bundled, read-only SQLite helper in a private temporary directory. This keeps SQLite locks separate from CPA and requires no restart or separate installation.

CPA’s default relative plugin directory (`plugins`) and absolute paths both work. If migration reports `unverified_legacy_owner`, check `owner_check` in the same log entry. A missing shadow file (`shadow_missing`), a file that differs from the loaded image (`mapping_mismatch`), an unexpected binary (`digest_mismatch`), or a plugin that has yet to release storage (`peer_not_released`) blocks migration. Preserve the loaded libraries and database files while investigating.

**If migration stops**, check `model_router.storage.migration` logs for the operation ID. For `reader_start_failed`, check that CPA can write and execute files in its temporary directory and launch a child process. For `reader_interrupted`, check container process and memory limits. After correcting the cause, reload with the same `data_path`. Committed requests survive replay. Invalid settings, an unsafe sequence or unverified ownership block activation. Physical corruption in the active database stops tracking and edits. Routing remains available. Preserve all files and inspect a consistent backup before attempting repairs.

An interrupted setup can leave unpublished `<data_path>.router-upgrade-v1.pending-<id>` directories. Stop CPA and back up the full set before moving confirmed staging directories off the volume. Leave the active `<data_path>.router-upgrade-v1` directory intact.

**If history is pending**, correct transient issues such as low disk space and reload the plugin through CPA’s plugin update flow or restart CPA. Editing configuration alone does not retry the import. Keep `data_path` unchanged until history finishes. The router reopens the active database immediately and rescans the original up to the saved sequence limit. It skips existing IDs and leaves live requests and settings alone. A missing source or one below the saved limit keeps reset locked. If a legacy page is unreadable, the router saves the readable rows returned before the error and displays a partial-history warning. Reset becomes available once the complete or partial outcome is saved. Neither outcome replays after reset.

**When restoring a backup**, close the plugin and restore the original, the entire `<data_path>.router-upgrade-v1*` set and SQLite sidecars from one backup. Preserve private permissions. The router derives the active path from `data_path` and accepts new file IDs after a restore. It cannot tell whether otherwise compatible files came from different backups. Dated databases from unpublished builds are unsupported. If the active database is missing or selection records conflict, preserve the files and check the dashboard warning. Never delete markers to force a retry or revert to the original, which can lack later usage and edits.

### v0.3 to v0.4 migration

When the configured path is a v0.3 bbolt file, v0.4 creates `<data_path>.migration-v1.json`, copies the source into `<data_path>.sqlite-v1.migrating`, validates row counts, sequence state, metadata, and SHA-256 content digests, then renames the source to `<data_path>.bbolt-v1.bak` before installing the SQLite file. The marker is removed only after the installed database passes `PRAGMA quick_check` and the same parity checks. If CPA or the plugin is interrupted, reopening the same path resumes the recorded phase. A changed source, invalid marker, mismatched digest, or ambiguous artifact set stops with an error and leaves the source/backup available for diagnosis.

The v0.3 to v0.4 update requires one controlled plugin unload/delete/reinstall while CPA remains running so the old bbolt handle is closed. Do not delete the configured data path. To roll back a failed migration while the plugin is unloaded:

```bash
cp -- "<data_path>.bbolt-v1.bak" "<data_path>"
rm -f -- "<data_path>.migration-v1.json" "<data_path>.sqlite-v1.migrating"
```

The backup is the original bbolt file and must not be overwritten with an unverified copy.

**Reset usage** clears request records, legacy minute totals, routing activity, and activity-to-usage links. The price book and dashboard preferences stay in `store_state`.

### Routing activity

The plugin stores route operations, decision events, and links to CPA usage in additive tables in the existing SQLite database. After a legacy SQLite upgrade, the activity list starts with new operations. The same fixed 30-day retention applies to usage and routing. Route events and uniquely linked usage stay in the database where the route started, even when `data_path` changes before the callback arrives. A late callback cannot recreate a route or its usage after reset. A locally admitted unfinished request stays **Live** even if its heartbeat is delayed. For other unfinished requests, a visible owner heartbeat within 20 seconds is evidence of liveness. When that heartbeat is stale or absent and the router no longer has local admission evidence, it can show **Completion unknown** in retained history; expiration does not itself authorize deleting a possibly active foreign route.

The authenticated management prefix is `/v0/management/plugins/model-router`. `GET /catalog` returns registered provider/model pairs. `GET /activity?view=live|history&offset=0&limit=25` lists request summaries. `GET /activity/detail?id=<operation-id>` includes the recorded decisions and uniquely linked CPA usage. A dispatch can produce zero or several usage records. Ambiguous links are left empty.

### Native unload and accounting diagnostics

Native unload closes admission, cancels routed streams, and drains forwarding and cleanup callbacks before closing SQLite and releasing the host callback table. CPA cancels the host-owned upstream model stream. On v8.1.12, the client stream can remain open after native shutdown and end at the client's deadline or disconnect. Reconfiguration keeps active streams running. A stuck callback retains ownership and keeps unload pending; no timeout releases live native resources.

CPA's existing `host.log` callback emits `model_router.shutdown.start`, `model_router.stream.complete` with `cancelled_shutdown`, and `model_router.shutdown.complete` at INFO during unload. `model_router.shutdown.stalled` appears at WARN every five seconds while work remains. `model_router.stream.cleanup_failed` and `model_router.shutdown.storage_failed` are ERROR events. These levels remain visible with debug disabled. Stream events include the operation and stream IDs, available host callback/request correlation, version, target, attempt, forwarding phase, cleanup state and elapsed milliseconds. Shutdown warnings list remaining calls and active stream snapshots; inspect the phase and running cleanup before investigating that host operation. Do not force resource release while it is outstanding.

Before reproducing routing or usage in a disposable CPA instance, use the diagnostic profile.

```yaml
observability:
  logs:
    debug: true
    logging-to-file: true
    logs-max-total-size-mb: 100
    request-log: false
```

Collect the CPA logs and bounded stderr output. The plugin writes sanitized shutdown events to stderr when CPA closes the logging callback. Find the routing operation by alias and filter by its ID.

```bash
rg 'model_router\.(route|usage|stream|shutdown)' <collected-logs>
rg 'model_router\.(route|usage|stream|shutdown)' <collected-logs> | rg -F "$operation_id"
```

For fallback, inspect `route.group` for the effective strategy, weights and cooldown, then read `route.dispatch`, `route.result` and `route.complete`. A 429 and `retryable_failure` explain why the next attempt ran. `route.skip` records skips, including cooldown and missing family members. A stream keeps the same operation ID in `stream.complete` and stall snapshots. `usage.record` uses that ID when the usage has one unambiguous dispatch. DEBUG is required for individual decisions. Recoverable fallbacks, storage degradation and stalls are WARN. Final failures are ERROR and successful outcomes are INFO. The route events omit prompt, response, header and credential data.

For overlap, filter `model_router.usage.dispatch_started`, `model_router.usage.dispatch_complete` and `model_router.usage.record` and compare the record's `requested_at` with the dispatch intervals. With `reason=route_consensus`, candidates agree on the alias and target. An `attempt` of zero means the attempt number is unknown. If the candidates belong to different operations, the usage event has its own `operation_id`. Use the alias, target and interval to explain the stored attribution and keep separate dispatches distinct. With `reason=conflicting_markers`, check for overlapping direct requests or competing routes to the same model.

Each message carries JSON because CPA's text formatter omits arbitrary structured fields. For accounting, correlate by `operation_id` and concatenate the JSON strings in `decision_json` in `chunk` order from 1 through `chunks`, then decode the resulting JSON. Every decision group is retained in batches of at most 32 KiB of decision text; preserve every chunk. The report contains the sanitized range/filters, price-book revision, model/provider/executor identity, explicit override, stored/default/effective accounting modes, request counts and cache overlap totals. `model_router.query.complete` records the outcome and elapsed time under the same operation ID. Query the historical range before and after adding a price without an accounting override: the effective mode and overlap must stay unchanged. The precedence is explicit price override, then stored mode, then provider default. No business-table inspection is needed to explain the decision.

For a cache discrepancy, isolate an affected request and inspect only its numeric usage fields at the upstream boundary. Filter the same CPA logs for the callback and pricing events:

```bash
rg 'model_router\.(usage\.record|accounting\.decisions|query\.complete)' "$log"
```

Find the callback by CPA request or trace ID when available, or by its model, request time and route operation. The callback event includes the original and recorded counts, whether the request streamed, the accounting convention and the write split decision. The query uses its own operation ID. Query an isolated time range and model, then join the accounting chunks in order by query operation ID. The report shows the selected tier, effective read and write rates, overlap and allocations, and estimated cache cost at the logged price book revision. For a reported write without a usable lifetime split, the whole write count appears in the generic allocation. If CPA's callback contains zeros, inspect the numeric usage object or terminal usage event it received. CPA v8.1.12 understands nested OpenAI-compatible cache fields but skips top-level Anthropic cache aliases in Chat responses. LiteLLM can show those aliases independently. Existing history contains counts that reached the plugin. A count dropped earlier cannot be recovered from that history.


Diagnostics omit credentials, headers, prompts, response bodies and raw provider errors. Every free-form filter omits recognized credential prefixes, unspaced credential-shaped values of 32 bytes or more (including JWT, UUID and base64 forms), credential-bearing URLs and values over 512 bytes; source filters additionally use the conservative stored-source credential heuristic. This conservative policy also omits long model filters while preserving short identities and the accounting groups' model identities. Omitted values are explicitly marked. The native integration fixture captures these events through CPA's real logger, verifies batching and INFO/DEBUG filtering, and checks credential and payload sentinels are absent. A disposable CPA source copy adds a test-only logger hook to hold a native callback across the WARN interval, then verifies drain completion after release; cached source and production builds are unchanged. Timing and strict JSON helper extraction preserve existing responses and add no routine events.

## CPA usage delivery and attribution

CPA's `usage_plugin` callback is the sole usage source. CPA normalizes provider metadata, timing, failures, totals, cache reads, cache creation, and reasoning before delivering `usage.handle`; Model Router does not parse response bodies or stream chunks for usage and does not persist a fallback record.

```text
request starts
    |
    +-- routed alias --> mark alias + physical attempt --> host.model.*
    |
    +-- direct model --> request interceptor --> host request

CPA usage.handle callback --> correlate marker and store one request row
                         +--> unmatched or conflicting routes: store as unattributed
```

Correlation uses CPA's request timestamp, model names, and an in-memory keyed fingerprint of the client credential when available. For routed calls, CPA's timestamp must fall within the actual target dispatch. Asynchronous delivery can arrive after that interval. When overlapping dispatches agree on the router alias and target, the row keeps the alias and records an attempt number only when they also agree on it. A disagreement about the route or between direct and routed candidates leaves the row unattributed. Records without a timestamp require a single candidate and have no retry label. Markers expire after 24 hours and are capped at 50,000 entries.

The accounting key combines the visible namespace in CPA's selected target or provider-facing request with the complete physical model reported by CPA. For example, a request targeting `west/chat` and executed by `vendor/gpt-4.1` uses `west/vendor/gpt-4.1`. An identical target and physical path is kept as reported. CPA supplies a model ID without a separate configured-prefix field, so bare requests and callbacks use the physical name and literal slash aliases follow the same namespace convention. Historical rows recover qualified names when their saved alias contains the full physical model. They keep their original name when that evidence is ambiguous.

CPA v8.1.12 or newer is required. When a routing operation and a usage record both carry a CPA trace ID, the IDs must agree. A forced provider must also agree with the observed provider. Token counts come from CPA. Cost estimates come from the plugin's price book.

Routed stream retry behavior is unchanged: an attempt can fail over only before any upstream payload is emitted. CPA remains responsible for stream timing and usage totals.

## Stored data and privacy boundary

Each request row can contain:

- UTC request time and sequence;
- routed, direct, or unattributed classification;
- router alias and physical provider model as separate fields;
- provider, executor protocol, sanitized source, service tier, and reasoning effort;
- success/failure state and numeric status when available;
- latency, time to first token, generation duration, and output throughput;
- input, output, reasoning, cached, cache-read, cache-creation, and total tokens;
- a short masked API-key display value;
- an estimated USD cost resolved at query time.

The plugin does not persist:

- raw API keys or credential fingerprints;
- prompts or request bodies;
- model response bodies;
- failure bodies;
- response headers.

CPA can place an API key in `UsageRecord.Source`. For API-key authentication, source values equal to the API key, values with common credential prefixes, and token-shaped strings with at least eight characters fall back to a provider/executor label. HTTP(S) sources retain only scheme, host, port, and path; URL user info, query strings, and fragments are removed.

The database is not encrypted. The plugin creates and reopens it with `0600` file permissions; protect its directory with filesystem permissions and volume access controls as well.

## Pricing

Prices are USD per one million tokens and are keyed by the physical provider model. Supported rates are:

- input;
- output;
- cache read;
- generic cache write (`cache_creation`);
- optional 5-minute and 1-hour cache writes (`cache_creation_5m` and `cache_creation_1h`).

Enter lifetime rates in the model's advanced pricing controls or in the context and service-tier JSON schedules. Leave a lifetime rate blank to use the selected schedule's generic rate. Zero sets a free rate. For mixed writes, the estimate prices each verified lifetime count once and charges the rest at the generic rate. Older rows and current Codex callbacks without a usable split use the generic rate. CPA can send aggregate OpenAI/Codex writes, but its plugin interface does not send the 30-minute or 12-hour buckets.

The stable models.dev catalog supplies the model match, existing schedules, and generic rates. Sync imports directly published 5-minute and 1-hour rates from the versioned v2 catalog when the provider, model and existing schedule agree. Rates with other lifetimes or unsupported conditions use the generic price. A failed catalog fetch or decode leaves the saved book intact. Sync preserves manual prices.

A model can also define ordered context thresholds, service-tier-specific schedules, and one of these input accounting modes:

| Mode | Meaning |
| --- | --- |
| `input_includes_cache` | Cache-read and cache-creation tokens are already part of input and are subtracted before applying the normal input rate |
| `input_excludes_cache` | Input, cache-read, and cache-creation tokens are billed independently |
| empty | Provider-default calculation |

The price book has a monotonically increasing revision. Save and sync requests must name the revision they loaded; a stale revision returns `409` instead of overwriting another edit.

**Sync models.dev** fetches `https://models.dev/api.json` over HTTPS with a 15-second timeout and response-size limits. Matching uses provider priority, ignored suffixes, and explicit mappings. Manual rows are never overwritten by synchronized values.

Cost is calculated when querying. Changing a price updates estimates for retained history without rewriting request rows. Unmatched requests are counted as unpriced rather than silently treated as zero-cost.

## Dashboard behavior

The Usage tracking tab includes:

- preset and custom local-time ranges converted to UTC;
- minute, hour, and day granularity;
- router model, provider model, source, service tier, and result filters;
- token, cost, request, and top-model summaries;
- token, provider-share, cost, and efficiency charts;
- grouped usage and per-request tables with sorting, column controls, and pagination;
- model pricing and models.dev sync;
- an explicit typed confirmation for history reset.

The token chart shows cache reads and writes separately. It subtracts each visible cache segment from input only when the request's accounting convention includes that segment in input, including when a bucket mixes providers. Reasoning follows the same rule for output. A zero cache value means CPA recorded zero for that counter. Codex subscription responses can carry a zero or omit the write count, and CPA sends zero for both. A cache read does not supply a missing write count.

All four charts expose a viewport-clamped tooltip on pointer hover or keyboard focus. Arrow keys and Home/End move between buckets or provider segments; Escape dismisses the active readout. Token tooltips show visible token series, the visible total, request count, and estimated cost. Cost and efficiency tooltips show the values represented by their lines. Provider-share tooltips show requests, share, tokens, and cost. Clicking an exact provider segment or legend entry, or pressing Enter/Space on a focused segment, toggles the existing provider-model filter. The aggregate Other segment is inspectable but not filterable.

The browser loads overview, groups, and request details through one dashboard query. All three use one SQLite read snapshot and one price-book revision. The query streams matching records into summaries and groups instead of retaining the full history in memory. The router skips malformed requests and shows a warning. It validates the selected time window before counting, filtering and paging so skipped records cannot distort totals or leave gaps. Even a time-sorted page scans that window. Narrow the range to reduce read time.

Range and filter changes are debounced for 250 ms. Changing granularity refreshes only overview; sorting, grouping, and pagination refresh only the affected table. Partial refreshes reuse the displayed time interval. When another change overlaps unfinished work, the latest state receives a complete refresh. Existing metrics, charts, and rows stay mounted during a refresh. Each refresh owns an `AbortController` and generation number; only the newest active generation can render. Browser cancellation does not cancel native query execution. Table scroll positions are restored after row replacement.

Polling runs every 15 seconds only when:

```text
Usage tracking is selected
AND the document is visible
AND no newer refresh has replaced the timer
```

Leaving the tab or hiding the document stops the timer and aborts the active request. Returning starts one fresh request set. Dashboard preferences are saved to SQLite after a short debounce. Usage breakdown defaults to router groups, each with provider subtotals. Pagination counts parent groups. An old saved Provider model grouping starts in Router model on upgrade. Later selections are saved normally. Request details show `<alias>-retry` for confirmed repeat dispatches. A new request that starts on the second configured target because the first is cooling still shows the base alias.

Cost lookup tries the qualified provider model first, then the saved generic price for the complete physical model. Path prefixes stay in scope during suffix and mapping lookup. **No provider attempted** and **Unknown provider model** are unpriced subtotals.

The page follows CPAMC light, white, and dark themes, redraws canvas charts after theme changes, supports keyboard tab and chart navigation, exposes visible focus states, fits metric values without ellipses, and collapses controls and charts for mobile widths. Token trends use packet-style columns, cost and efficiency use halo lines, and provider share uses a gapped donut. Hover and keyboard focus share the same active treatment: packet buckets widen and gain a marker, lines gain a guide and enlarged halo markers, and donut segments lift while peers dim. Successful request results use green pills. Saving valid model pricing closes the modal after the persisted price book is applied; validation or request failures leave it open.

## Management API

All endpoints require CPA Management API authentication.

| Method | Path | Purpose |
| --- | --- | --- |
| `GET` | `/v0/management/plugins/model-router/usage/status` | Storage alert, edit lock and pending history status |
| `GET` | `/v0/management/plugins/model-router/usage/dashboard` | Overview and both tables from one read snapshot |
| `GET` | `/v0/management/plugins/model-router/usage/overview` | Summary, series, filter values, and storage status |
| `GET` | `/v0/management/plugins/model-router/usage/groups` | Sorted and paginated grouped usage |
| `GET` | `/v0/management/plugins/model-router/usage/requests` | Sorted and paginated request details |
| `GET` | `/v0/management/plugins/model-router/usage/prices` | Read the price book |
| `PUT` | `/v0/management/plugins/model-router/usage/prices` | Replace prices and sync settings at an expected revision |
| `POST` | `/v0/management/plugins/model-router/usage/prices/sync` | Synchronize observed models from models.dev |
| `GET` | `/v0/management/plugins/model-router/usage/preferences` | Read dashboard preferences |
| `PUT` | `/v0/management/plugins/model-router/usage/preferences` | Save dashboard preferences |
| `POST` | `/v0/management/plugins/model-router/usage/reset` | Delete usage after receiving `{"confirm":"reset"}` |

Overview, group, and request queries accept RFC3339 `from` and `to` plus optional `attribution`, `router_model`, `provider_model`, `source`, `service_tier`, and `result` filters. `router_model` always matches a literal route alias. Use `attribution=direct`, `attribution=unattributed`, or `attribution=routed` to filter by request origin; this keeps aliases named `direct` or `unattributed` distinct from the synthetic traffic classes. Group and request endpoints also accept `sort`, `order`, `offset`, and `limit`; the maximum page size is 500.

The dashboard endpoint accepts the same filters and `granularity`, plus `group_dimension`, `group_sort`, `group_order`, `group_offset`, `group_limit`, `request_sort`, `request_order`, `request_offset`, and `request_limit`. Defaults and limits match the individual endpoints. It returns `overview`, `groups`, and `requests`, with a shared `generated_at`, `schema_version`, and `price_book_revision` on the outer response. Router groups include `provider_subtotals`. Requests can include `physical_model`, `route_attempt`, and `provider_model_state`.

## Implementation map

```text
config.go                    storage configuration and validation
plugin_path*.go              default database path discovery
main.go                      plugin capabilities and usage callbacks
abi.go                       schema negotiation and usage dispatch
attribution.go               correlation markers and ambiguity handling
usage_types.go               persisted and API data contracts
usage_store.go               SQLite WAL lifecycle, records, reset, prices, preferences
usage_migration.go           v0.3 bbolt parity migration and crash recovery
usage_query.go               filters, aggregation, sorting, pagination
usage_pricing.go             price validation and cost calculation
modelsdev.go                 catalog fetch, matching, and synchronization
usage_management.go          authenticated management endpoints
dashboard.html               Single-page dashboard shell; Go embeds dashboard/ sources into this response
dashboard/shared.*           Shared styles, authentication, theme, and page elements
dashboard/configuration/     Configuration panel, route templates, styles, and behavior
dashboard/usage/             Usage tracking panel, charts, tables, pricing, and reset behavior
dashboard/app.js             Ordered page startup and cross-tab lifecycle events
integration_test.go          real CPA plugin, request, stream, and restart coverage
```

## Validation checklist

Before publishing changes to this feature, run:

```bash
make check
make build
```

Prepare the [pinned integration fixtures](../README.md#integration-fixtures) and run the full integration command there. Public CI uses the same CPA v8.1.12 commit.

For repeatable query performance comparisons, point the optional benchmark at a representative SQLite database:

```bash
CPA_USAGE_BENCH_DB=/path/to/usage-copy.db \
  go test -run '^$' -bench '^BenchmarkUsageQueries$' \
  -benchmem -benchtime=1x -count=5 -timeout=45m
```

Use a closed, expendable copy, not an active database or the only backup. The benchmark opens it in SQLite read-only mode without initialization, migration, pruning, or reset. Both algorithms use one fixed UTC reference immediately after the newest stored request and the same 30-day intersection for all ranges. It compares every ordered request cohort outside the timed work and refuses to benchmark mismatches. It compares the original bulk-query algorithm with the streaming implementation. Its cases cover short, weekly, monthly, custom, and full-retained ranges; all granularities and filters; combined and empty searches; every group dimension and request sort; and pagination. Output includes response serialization, elapsed time, and allocations. Record five-run medians, browser rendering time, and end-to-end time separately; local database results do not establish production performance under unknown container limits.

Then install the built library in a disposable CPA instance and verify:

1. Configuration is the default tab and keyboard tab navigation works.
2. Routed and direct streaming and non-streaming requests remain distinct, and every delivered CPA usage record appears once.
3. A failed routed target appears separately from the successful retry.
4. Refresh keeps old values and scroll positions visible while requests are pending.
5. Every chart tooltip and highlight works with pointer and keyboard input, including after zoom, resize, refresh, and theme changes.
6. Metrics show their complete values without ellipses at desktop, tablet, and mobile widths.
7. Breakdown columns use the default hidden set, and saved column selections survive reload and restart.
8. A successful price save closes the modal; validation failures keep it open.
9. Usage, prices, and preferences remain after process restart and container recreation with the writable plugins directory mounted.
10. Light, white, and dark themes redraw charts without console errors.
11. Reset removes history but preserves prices and preferences.
12. Settled filter changes issue one dashboard query; granularity and table controls issue only their affected endpoint and preserve the displayed interval.
13. Rapid overlapping control changes render only the latest complete state; long minute-level series retain all buckets and support chart navigation without argument-limit errors.

## Origin

The dashboard information architecture, pricing workflow, persistence model, and operational lessons were adapted from [AITNR/cap-token-usage-tracker](https://github.com/AITNR/cap-token-usage-tracker) at commit `056175a7b3165365d0fffa36283430020aa9d900`. Model Router uses its own implementation and reduced scope. See [THIRD_PARTY_NOTICES.md](../THIRD_PARTY_NOTICES.md).
