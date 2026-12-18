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

The resolver does not inspect, copy, or migrate the former default at `<CPA root>/data/model-router-usage.db`. An upgrade with no explicit `data_path` starts a new database. Configure the former path explicitly when its history must remain active.

The plugins directory must be writable and persistently mounted. Use an explicit absolute path elsewhere when production mounts plugin binaries read-only. Process restart persistence requires the next process to open the same file. Container replacement persistence requires that file's parent directory to be mounted outside the disposable container layer.

The database is dedicated to Model Router and uses SQLite WAL with file mode `0600`. A successful record, price edit, or preference edit commits before its API call returns. There is no in-memory write batch to flush during shutdown. WAL permits an old and a new plugin generation to overlap during a hot update without holding a process-lifetime bbolt lock.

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
└── minute_aggregates
```

`requests` stores request/attempt details. `minute_aggregates` stores UTC minute aggregates keyed by attribution, router model, provider model, provider, source, service tier, and result. Overview queries currently read request records so filtering and price changes are reflected consistently; the aggregate table is retained for durable minute-level accounting and future query optimization.

Request history, aggregates, finished or abandoned routes, and linked usage share one rolling cutoff: 30 × 24 hours in UTC, inclusive at the boundary. The legacy YAML key `retention_days` is accepted and ignored; dashboard saves preserve its original value. Expired history disappears from reads immediately. Catch-up on open and daily idle maintenance delete it in bounded transactions; deletion may lag a failed pass. Active route owners are protected; a last heartbeat alone is not authority to erase an in-flight route. An unfinished route with a stalled foreign heartbeat is kept on disk, even if it no longer appears as live. Routine deletes leave reusable SQLite pages.

Startup catch-up runs independently on each genuine open. Each active local pool owns one timer, but stock CPA can keep more than one native library loaded during a hot update. Their timers coordinate scheduled work through a stable companion lock and a completed UTC day stored in SQLite. Only one can run a scheduled pass at a time for the same database file set, and a completed day is not repeated. The marker is committed after all batches succeed; a waiting library can retry if its peer stops before finishing. The lock never holds a SQLite write transaction between batches. Version 0.7.1's own last-prune date cannot certify the current 30-day pass because that release used its configurable window. Leave the companion lock beside the active database; never delete a live lock or expose only the main file under another name with distinct sidecars.

### Verified open and recovery

A genuine open checks the WAL-aware snapshot that SQLite exposes, known schema, prices and price revision, preferences, sequence high-water, integrity and references before preparing writes. This check does not establish the provenance of externally copied files or detect every mixed main/WAL backup. Offline authorization instead binds the exact complete file set that the operator independently verified. All write-capable connections use `synchronous=FULL`, including mixed-version opens and delayed usage delivery to an existing file.

A compatible v0.4.0–v0.5.9 SQLite store with the complete released version-1 usage schema, no routing tables, and verified history gets those tables and their indexes in one additive SQLite transaction on the same file. A verified v0.6.0–v0.7.1 layout gets only the new activity-usage lookup index if it is missing. An incomplete routing schema, unrelated table, or history with missing, null or incorrectly typed released accounting fields is not treated as an upgrade. An ordinary open does not fill in absent primary timestamps. No raw rewrite or compaction is implied. Authorized recovery can rebuild a recognized missing derived index after a scheduled pass, retain the independently verified scheduled day, and preserve the exact original in quarantine. That exception does not apply to ordinary serving, an invalid scheduler record or a changed table definition.

**Narrow v0.7.1 compatibility:** Stock pruning could remove the aggregate for its partial cutoff minute while leaving later raw requests in that minute. On the verified legacy WAL layout, ordinary startup can correct absent aggregate keys in the earliest raw UTC minute only. It first verifies the database and exact other keys and values, then uses the same SQLite snapshot for one bounded maintenance transaction. It derives missing aggregates only from in-window original requests and prunes confirmed older rows and links without recreating expired aggregates. This does not prove how a group disappeared, rewrite surviving usage or settings, or alter how CPA hot swaps. Concurrent legacy writes can invalidate the proof; the router retries within a limit and otherwise leaves the usage unchanged. The standard additive lookup index may already be installed.

Other discrepancies still stop ordinary open: an incorrect present aggregate, an interior or second missing minute, unknown or corrupt history, or a boundary beyond bounded verification. A missing or null accounting value is not assumed to be zero; an explicit numeric zero or `false` remains valid. A nonempty saved price book must explicitly use released schema version 1 and include its revision, prices and sync settings. Legitimately absent legacy preference fields and nullable optional lists remain valid. A present scalar must be recognized and correctly typed, not null or duplicated. A saved enum cannot rely on a live default to mask a bad stored value. Model, service and context prices require explicit numeric base rates rather than inferred zeros. Explicit free rates, unset optional overrides and an unset SQL price book remain valid. In v0.4.0–v0.4.3, cached tokens with no explicit cache reads and positive cache creation could legitimately produce a different stored count; that case is not normalized in place and is not by itself evidence of physical corruption. The authorized isolated-copy workflow below can rebuild aggregates from verified in-window requests when the complete input and critical settings can be proved. Verify the result and keep the original. This is not automatic repair of the live database.

**Hot updates have not been fenced.** CPA keeps its existing replacement, reconfigure and unload behavior. Independent healthy libraries may connect to the same WAL; this does not make simultaneous native writers lossless. V0.7.1 does not know the new compatible shared serving guards. Neither an absent WAL nor a briefly available SQLite writer lock proves that the older library is done. Healthy older stores continue on the same writable file with 30-day retention and log `compaction_deferred` if the physical upgrade is pending. Ordinary deletes reuse pages, and a fresh database starts at the current policy. Native replacement remains intentionally unfenced. Late direct usage that was not tied to a route activity keeps v0.7.1 semantics: it may be delivered after a clear or to the current path after reconfiguration. That is distinct from retention's transactional rebuild checks. Do not delete or replace a configured SQLite file while any CPA can still use it.

#### Recover or compact an isolated copy

1. Stop all writers. Keep a restricted backup of the complete database set, including its WAL/SHM and any existing migration or repair artifacts, plus routing YAML. Never copy a single live main file, delete a WAL, or mix sidecars.
2. Prepare a working copy in a **new, private directory**. No old or concurrent process may know or try this path, including during repair retries. On Unix use mode 0700 on the directory and 0600 on its files. On Windows protect the directory ACL from inheritance and allow only the service account, LocalSystem and built-in administrators. Allow space for the source, stage and journals. Use a separate updated router and avoid live providers while verifying the copy.
3. To authorize this exact copy, write a regular, single-link `<data_path>.offline-recovery.json` adjacent to it: `{"version":1,"main_sha256":"<lowercase main SHA-256>","wal_sha256":"<lowercase WAL SHA-256, or an empty string if no WAL exists>"}`. Use those three keys exactly once. An empty WAL checksum is only valid when there is no WAL; missing, null or duplicate keys are not authorization. Compute checksums on the isolated copy. Preserve even ambiguous sidecars (including an empty WAL) for investigation; their presence does not authorize repair. A source WAL must be at most 64 MiB, match both the main-file format and SQLite’s observed mode and page size, and end exactly on a checksummed commit. A valid committed prefix does not verify a torn, stale, or uncommitted tail. The router refuses automatic repair of such a set without changing its original files. SHM cannot substitute for WAL. SQLite, not this envelope check, reads and verifies the database. For example, on Linux:

   ```sh
   db=/path/to/new-private-copy/model-router.db
   main=$(sha256sum -- "$db") || exit
   wal=''
   if [ -e "$db-wal" ]; then wal=$(sha256sum -- "$db-wal") || exit; fi
   (umask 077; set -C; printf '{"version":1,"main_sha256":"%s","wal_sha256":"%s"}\n'       "${main%% *}" "${wal%% *}" > "$db.offline-recovery.json")
   ```

4. Open the copy. The router requires a private non-aliased directory, exact main/WAL contents, and its exclusive maintenance guard. A rollback-mode copy must also pass SQLite write-admission testing. It never opens the authoritative orphan WAL writable just to probe it, since the last close could checkpoint away original committed frames. Once the private journal records the bound set, the one-shot file is consumed. If interrupted, leave the complete directory alone and reopen the same copy: the journal can resume that exact operation but cannot authorize a different file.
5. Automatic replacement does not support a bare WAL-format main (no WAL or SHM). Ordinary healthy serving is unchanged. If you independently know the original was checkpointed completely and stopped, keep its exact complete backup. Make a **second expendable byte copy** under a new name in a different private directory, not a link. **Before opening the copy in SQLite**, record the closed original set (including sidecar absence) and verify that both files are regular, separately named physical files with one native link each, no symlink/reparse alias, and matching full SHA-256. A different path alone is not proof.
   - Linux: compare device/inode/link counts with `stat -c '%d:%i %h %F' -- <file>` and SHA-256 with `sha256sum -- <file>`. macOS: use `stat -f '%d:%i %l %HT' <file>` and `shasum -a 256 -- <file>`. Check separately resolved directory paths too.
   - Windows on local NTFS: use `Get-Item -LiteralPath` to confirm the files are not directories and no path component is a reparse point, `Get-FileHash -LiteralPath <file> -Algorithm SHA256`, and `fsutil file queryfileid <file>` plus `fsutil hardlink list <file>` for the native identifier and one link. Compare physical IDs with their volume, not their displayed paths. If the filesystem, permissions, or tools cannot verify these facts, stop and preserve the original; do not open a possibly aliased file.
   - On the verified expendable copy only, use stock SQLite to run `PRAGMA journal_mode=DELETE;`. Require `delete`, then close SQLite and confirm a regular rollback-format copy (SQLite header bytes at offsets 18 and 19 are both 1) with no journal, WAL or SHM. Create a fresh authorization for that converted copy. Pre-repair integrity does not need to pass: readable settings and critical state with damaged history may still be recoverable. Verify integrity, settings and retained history on the rebuilt result. Recheck the original's complete file list, identities and checksums after conversion and again after recovery; none may change. If the complete checkpoint, conversion or critical state cannot be proved, stop and keep both sets. Never delete, mix or rename sidecars to force this route.
6. The router stages verified in-window history, rebuilds aggregates, validates settings and survivors, and independently verifies the installed file. It never invents missing accounting values. During authorized copy recovery only, it can reconstruct a genuinely absent legacy request timestamp from its validated SQL column; a changed payload keeps the original quarantined. A damaged original is preserved in private quarantine. An unexpectedly missing history table is reported as unknown loss. An unexpectedly missing required released index is reported separately, not as a count of lost rows. An actual pre-activity table layout and a legitimately absent later additive index are not evidence of history loss. A failed or ambiguous operation preserves the available files; an unmarked damaged orphan WAL is never assumed offline. Check the completed result before using it. A binary rollback does not restore expired or previously lost usage. Restore only from a complete backup with CPA stopped. Quarantine cleanup is a separate operator decision.

The isolation and mode checks also apply on restart while the original is still at its configured name. An unknown migration journal or stage blocks recovery. Filesystem aliases reuse the same live pool; on a case-sensitive volume, physically distinct paths remain independent. An alias cannot turn an absent previously used primary into a fresh database. A ready WAL recovery uses the sealed main, WAL and SHM, including expected absence; it never reopens that original to rebuild SHM on restart. Leave all parts of the interrupted set untouched, including its router-generated journal or quarantine receipt. Before changing a name or consuming duplicate authorization on a ready restart, the router reads the sealed private stage without writing and rechecks its full expected settings, schema, integrity and retained history. A restart after installation makes the same read-only check on the bound replacement before opening it for writes, even if its original sealed fingerprint still matches or SQLite has already switched its closed main to WAL mode. Cleanup of a healthy working-copy original requires source verification in the same uninterrupted open and a final check of its identity and bytes; no clean flag in a journal authorizes deletion. A valid interrupted install can finish, but the remaining originals stay private for operator review. Reports distinguish a complete, partial or unavailable archive using the file parts actually verified. If expected original files are already absent, the receipt records which were missing without assuming why. A directory with only a receipt does not mean any original file survived. The separately preserved backup is never part of that cleanup. A leftover WAL, SHM or journal beside the newly installed but unpublished database blocks cleanup of the saved originals. An ordinary open cannot safely retire an older library’s stalled-but-possibly-active lease. It keeps unfinished routes on disk until proven release or isolated maintenance. Corruption found during service stays latched on that handle until a verified reopen; it never triggers in-place raw recovery.

At normal log level, look for `model_router.storage.open`, `model_router.storage.recovery` and `model_router.storage.prune`, then filter by `operation_id` to correlate phases, committed counts, outcome and next action. An incomplete history scan is recorded as **unknown loss**, not an invented count. A storage-integrity warning stays latched on that open handle across unrelated successful operations, even if cleanup also reports a separate error. Such a mixed error is not permission to attempt repair; damage found while running is never repaired in place.

### v0.3 to v0.4 migration

When the configured path is a v0.3 bbolt file, v0.4 creates `<data_path>.migration-v1.json`, copies the source into `<data_path>.sqlite-v1.migrating`, validates row counts, sequence state, metadata, and SHA-256 content digests, then renames the source to `<data_path>.bbolt-v1.bak` before installing the SQLite file. The marker is removed only after the installed database passes `PRAGMA quick_check` and the same parity checks. If CPA or the plugin is interrupted, reopening the same path resumes the recorded phase. A changed source, invalid marker, mismatched digest, or ambiguous artifact set stops with an error and leaves the source/backup available for diagnosis.

The v0.3 to v0.4 update requires one controlled plugin unload/delete/reinstall while CPA remains running so the old bbolt handle is closed. Do not delete the configured data path. After that transition, v0.4.x updates can overlap generations through SQLite WAL. To roll back a failed migration while the plugin is unloaded:

```bash
cp -- "<data_path>.bbolt-v1.bak" "<data_path>"
rm -f -- "<data_path>.migration-v1.json" "<data_path>.sqlite-v1.migrating"
```

The backup is the original bbolt file and must not be overwritten with an unverified copy.

**Reset usage** clears request records, minute aggregates, routing activity, and activity-to-usage links. The price book and dashboard preferences stay in `store_state`.

### Routing activity

The plugin stores route operations, decision events, and links to CPA usage in additive tables in the existing SQLite database. Existing history, prices, and preferences can be read after upgrading. The same fixed 30-day retention applies to usage and routing. Route events and uniquely linked usage stay in the database where the route started, even when `data_path` changes before the callback arrives. A late callback cannot recreate a route or its usage after reset. A locally admitted unfinished request stays **Live** even if its heartbeat is delayed. For other unfinished requests, a visible owner heartbeat within 20 seconds is evidence of liveness. When that heartbeat is stale or absent and the router no longer has local admission evidence, it can show **Completion unknown** in retained history; expiration does not itself authorize deleting a possibly active foreign route.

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

The browser loads overview, groups, and request details through one dashboard query. All three use one SQLite read snapshot and one price-book revision. The query streams matching records into summaries and groups instead of retaining the full history in memory. Unfiltered, time-sorted request pages use the existing timestamp/sequence index; other request sorts retain only the pagination prefix needed to select the requested page. Dimensional filters still scan their selected time window. These paths apply to every range and granularity.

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
CPA_SOURCE=../CLIProxyAPI \
  go test -tags=integration ./... -count=1
```

Public CI runs this suite against the exact CPA v8.1.12 commit so the minimum supported delivery contract remains covered.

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
