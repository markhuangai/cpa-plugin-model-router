# CPA Model Router

[![test](https://github.com/markhuangai/cpa-plugin-model-router/actions/workflows/test.yml/badge.svg)](https://github.com/markhuangai/cpa-plugin-model-router/actions/workflows/test.yml)
[![release](https://github.com/markhuangai/cpa-plugin-model-router/actions/workflows/release.yml/badge.svg)](https://github.com/markhuangai/cpa-plugin-model-router/actions/workflows/release.yml)
[![license](https://img.shields.io/badge/license-MIT-blue.svg)](LICENSE)

CPA Model Router is a native [CLIProxyAPI](https://github.com/router-for-me/CLIProxyAPI) model-router and executor plugin. It ports the configured model alias, priority routing, round-robin routing, cooldown, and failover behavior from `Z-M-Huang/CLIProxyAPI` into a standalone plugin for upstream CPA.

The plugin does not call providers directly. For each selected physical model it calls CPA's host model executor, so CPA keeps control of provider credentials, protocol translation, proxy policy, request logging, and usage capture.

## Features

- Expose logical model aliases through CPA's model registry.
- Route an alias to priority or weighted round-robin pools of models, providers, and other router groups.
- Assign round-robin weights to give models with multiple CPA providers a proportional outer share.
- Fail over on quota, rate-limit, auth, provider, server, and recognized transport failures.
- Cool failed targets in memory and skip them on later requests.
- Preserve a requested thinking suffix unless a target defines its own suffix.
- Rewrite non-streaming and streaming response model fields back to the requested alias.
- Retry a stream only before the first upstream payload is received.
- Preserve unchanged cooldown and round-robin state when CPA reconfigures the plugin.
- Select CPA-managed models, exact provider/model pairs, or matching OpenAI-compatible connections.
- Follow live requests and inspect saved routing decisions in the CPA management page.
- Track routed attempts and direct provider requests with separate router-model and provider-model identities.
- Persist request usage, USD model prices, and dashboard preferences in a dedicated SQLite database with WAL enabled.
- Review tokens, estimated cost, latency, TTFT, throughput, failures, and pricing coverage without replacing visible data during refreshes.

## Compatibility

The plugin uses the CLIProxyAPI v8.1.12 SDK and requires CPA v8.1.12 or newer. This release provides the provider/model catalog, caller scope, usage trace IDs, and ownership of upstream model streams during plugin reload. The plugin requests the host's raw JSON management schema when available. Upgrade CPA before replacing the plugin library. Keep the same route configuration and `data_path` during a hot update.

Build the plugin for the same operating system and architecture as CPA. A Go `c-shared` library is not portable across OS or CPU targets.

Unloading cancels active routed streams and waits for forwarding and native cleanup callbacks before closing usage storage or releasing the host callback table. CPA owns the client connection. On v8.1.12, unloading can leave the client stream open until the client disconnects or reaches its deadline. Reconfiguration keeps active streams running. A callback that does not return keeps unload pending, with a warning every five seconds identifying the outstanding phase.

## Configuration

```yaml
plugins:
  enabled: true
  dir: "/absolute/path/to/plugins"
  configs:
    model-router:
      enabled: true
      priority: 100
      data_path: "/CLIProxyAPI/plugins/model-router.db"
      routes:
        - alias: auto
          strategy: priority
          cooldown_seconds: 60
          targets:
            - model: gpt-5.4-mini
              weight: 1
            - model: claude-sonnet-4-5
              weight: 1
            - model: gemini-2.5-pro(8192)
              weight: 1

        - alias: balanced
          strategy: round-robin
          cooldown_seconds: 30
          targets:
            - model: provider-a/model
              weight: 3
            - model: provider-b/model
              weight: 1
```

`plugins.enabled` and `plugins.configs.model-router.enabled` must both be true. The library basename must be exactly `model-router` with the host extension: `.so`, `.dylib`, or `.dll`.

The only effective usage-storage setting is `data_path`:

| Field | Default | Meaning |
| --- | --- | --- |
| `data_path` | CPA `plugins/model-router.db` | Dedicated SQLite database path. Explicit relative paths resolve from the CPA process working directory. |

Existing `retention_days` YAML is accepted but ignored. The fixed window is 30 days.

`data_path` accepts filesystem paths, not `file://` URIs. On Windows, use a relative path such as `plugins/model-router.db`, an absolute path such as `D:/CLIProxyAPI/plugins/model-router.db`, or a single-quoted YAML path such as `'D:\CLIProxyAPI\plugins\model-router.db'`. Relative paths resolve from the CPA process working directory; do not add a slash before a Windows drive letter.

When `data_path` is omitted, the plugin locates the CPA root from the loaded library, then the CPA executable, then the current working directory. It stores the database at `<CPA root>/plugins/model-router.db`; outside a detected CPA layout it uses `<working directory>/plugins/model-router.db`. The plugins directory must be writable and persistently mounted. Use an explicit absolute `data_path` when the plugin directory is read-only or stored on a disposable container layer.

Version 0.4.0 opens the configured path as SQLite in WAL mode. When that path contains a v0.3.x bbolt database, the first v0.4.0 open performs a one-time, integrity-checked migration and retains the original file as `<data_path>.bbolt-v1.bak`. The migration marker and temporary file make an interrupted copy recoverable; a changed or corrupt source is rejected rather than overwritten. The former omitted-path default at `<CPA root>/data/model-router-usage.db` is not discovered automatically, so set that path explicitly when its history must remain active.

Version 0.4.2 keeps configuration actions out of the way until the draft differs from the loaded CPA configuration. Version 0.4.1 added weighted ordered targets for round-robin routes; the weight is a manual outer-routing share, and CPA still selects the credential behind the chosen model.

The router keeps a rolling 30 days of usage in UTC. Prices, preferences and route configuration are independent of that window. Accepted usage and edits commit synchronously. Mount the entire database directory persistently.

Routing continues during a live v0.7.1 update. The router verifies settings and reserves the legacy request sequence before it starts tracking in `<data_path>.router-upgrade-v1/usage.db`. Usage during preparation can be missed. Dashboard edits resume with tracking. Only reset stays locked while the router imports individual requests from the last 30 days in the background. The same process applies to a closed v0.4.0–v0.7.1 database.

CPA can still have the previous plugin loaded after its library file disappears. If the router cannot verify that library, the packaged plugin automatically reads the database in a separate read-only process. This preserves the old plugin's SQLite locks and lets migration continue without a dashboard visit. The migration log records the failed `owner_check` and the switch to the isolated reader.

The router copies valid requests and reports skipped malformed rows or incomplete history. If the legacy request counter is unusable, for example when request 51 exists but the counter is 50, the router cannot safely assign new IDs alongside the old ones. It verifies your saved prices and dashboard preferences, keeps your routes, and automatically starts tracking with empty history. The original database stays on disk. Reloading the plugin will not replay those requests.

If another current plugin holds storage, the reader cannot run, or the settings cannot be verified, tracking and edits stay paused. Keep the configured path, original files and entire `.router-upgrade-v1*` set together. Find the dashboard operation ID in the `model_router.storage.migration` log, fix the cause and reload the plugin to retry the import.

**Clean request data and recover** is a backup option for eligible failures before a new store becomes active. To skip previous requests and routing activity after resolving the lock or reader problem, select the button in the alert, type `reset` and select **Start recovery**. The same file and settings checks still apply.

### Updating from v0.3.x

The v0.3.x bbolt-to-SQLite transition requires a controlled interruption. Keep CPA running, stop new requests, and use CPA's plugin management update flow to unload and replace the loaded `model-router` library once. Do not delete `model-router.db`; it is the migration source. After the new library registers, verify that `<data_path>.bbolt-v1.bak` exists and that the Usage tracking page still shows the previous history.

If migration reports a source-digest, corruption, or registration error, leave the marker and backup files in place and restore the previous artifact. A v1 copying marker cannot establish ownership of a leftover staging file or an older marker temporary file. The router preserves those artifacts; inspect the complete offline set before a retry. Verified ready, backed-up and installed migration phases can still resume. The exact rollback is:

```bash
cp -- "<data_path>.bbolt-v1.bak" "<data_path>"
rm -f -- "<data_path>.migration-v1.json" "<data_path>.sqlite-v1.migrating"
```

Only run that rollback while the `model-router` plugin is unloaded. The backup is a copy of the original bbolt file; never overwrite it with an unverified database.

### Configuration UI

The **Model Router** management page has Configuration, Usage tracking, and Routing activity tabs. Configuration uses the current CPAMC theme and management session. Its picker offers configured router groups and CPA's registered provider/model pairs. Saved targets that disappear from the catalog remain visible as unavailable choices. YAML and the Management API also accept explicitly configured thinking suffixes.

The fixed **Save changes** and **Discard and reload** dock slides into view only while the current draft differs from the last configuration loaded or saved through CPA. Reverting every edit hides it again; invalid numeric drafts keep it visible so validation feedback and discard remain available. The dock reserves enough page space to avoid covering the final route and moves notifications above itself.

**Save changes** checks duplicate aliases, dangling or cyclic group references, empty pools, duplicate targets, and cooldown values with the plugin's Go parser. The dashboard then sends CPA a v8 PATCH for just `enabled`, `priority`, and `routes`. Loading the page never changes the configuration.

On the first save of a legacy `model-routes` configuration, the dashboard uses a single PUT for the Model Router section. It copies other settings, including store metadata, and replaces `model-routes` with `routes`. V8 PATCH retains null values, so sending null would leave the old key in place. This one-time replacement can remove YAML comments inside the plugin section. CPA can also normalize older configuration files to its latest layout on a successful v8 write.

The dashboard sends the last configuration ETag in `If-Match`. Any change to the CPA file can invalidate it. If CPA returns 409 or 412, copy your unsaved edits, choose **Discard and reload**, and reapply them. The dashboard keeps your draft and never retries automatically. If a proxy strips the ETag, restore the header and reload before saving.

The same page is available directly at:

```text
/v0/resource/plugins/model-router/config
```

The dashboard's shared, Configuration, and Usage tracking source lives under dashboard/; Go embeds these files in the plugin and assembles one HTML response when the plugin starts. CPA exposes that page as a public plugin resource so it can embed it in the frontend. Reading or changing configuration still requires the management key. The page reads CPAMC's persisted `cli-proxy-auth` value from same-origin browser storage; it does not change CPAMC's stored session. If **Remember password** is disabled, the persisted session has no key, so the page reveals a fallback key field. A fallback key is cached only in that tab's session storage and is removed when CPA rejects it. CPA's Management API must be enabled and reachable from the browser.

The page supports CPAMC's `enc::v2::` saved sessions and older `enc::v1::` sessions. A present v2 auth record takes precedence over legacy standalone management keys, including when it contains no remembered key. CPAMC v1.27.0 discards pre-v2 saved logins, so sign into CPA once again with **Remember password** enabled after upgrading. Missing, malformed, or unsupported encoded credentials leave the manual key field available.

#### CPAMP Full Web

The same dashboard can use CPAMP Full Web's authenticated management bridge when its same-origin parent supplies a verified routing context. This mode requires CPA **v8.1.29 or later** and a CPAMP host that exposes versioned configuration and scoped plugin routes. **CPAMP v2.0.0-beta.7 does not meet those requirements.** Direct CPA support remains available starting with v8.1.12.

Open Model Router from Full Web over **HTTPS**. For local development, HTTP is accepted only when the parent hostname is exactly `localhost`, `127.0.0.1`, or `[::1]`. If the parent supplies the Full Web marker on any other HTTP host, the dashboard stops before reading a management key or sending a management request. It does not fall back to direct CPA.

When Full Web provides the [v1 plugin host API](https://github.com/cpamp-hq/cpamp/blob/v2.0.0-rc.1/apps/web/src/features/plugins/pluginHostBridgeRegistry.ts), sign in once in CPAMP and open Model Router. The portal makes requests with your active session even when **Remember credential** is off. The dashboard skips the key prompt and does not read a stored key. If the session expires or the portal can no longer verify the frame, sign in again in CPAMP and reopen Model Router.

On Full Web hosts without the plugin host API, the dashboard uses a matching remembered Manager session or asks for the **CPAMP Manager key**. A manually entered key stays in the current frame. On this path, reads omit the referrer and writes send only the origin so WebKit can send a valid `Origin` header. Keep Ingress checks and versioned configuration writes enabled.

Full Web saves still require an ETag and reject stale edits. If the Manager session changes during a configuration write, the dashboard keeps your draft but discards its saved ETag. Copy your edits, reconnect and reload to check what CPA saved, then reapply any missing changes. A missing registration, changed plugin identity, or unsupported host is reported separately. A failed write is never replayed automatically.

### Usage tracking

Usage tracking stores one row for each delivered CPA record, including failed attempts before failover and router failures before a provider runs. A routed row keeps the client-visible alias in `router_model`. The provider accounting key is the physical model qualified by the prefix carried by CPA's target or request, such as `west/gpt-4.1`. The Usage breakdown defaults to router totals with provider subtotals. Request details append `-retry` to the router alias for confirmed second and later target attempts.

The dashboard provides preset or custom time ranges, minute/hour/day trends, router/provider/source/tier/result filters, USD cost estimates, configurable columns, server-side sorting and pagination, and model pricing with optional models.dev synchronization. Both usage tables start at 50 rows, and Router model joins Provider, Source, Service tier, and Result in the hidden Usage breakdown defaults; existing saved column and page-size preferences remain authoritative. Token trends use packet columns, cost and efficiency use halo lines, and provider share uses a gapped donut. Every chart has stronger pointer and keyboard hover/focus states while preserving the existing tooltips and filter actions. Manual prices take precedence over synchronized catalog prices, and the pricing dialog closes after a successful save. Pricing units are USD per one million tokens; context tiers, service tiers, and cache accounting modes are supported.

Refreshes keep the previous dashboard visible while the overview and both tables load from a single snapshot. Starting a newer refresh aborts the older one, and only the newest generation may update the page. Automatic refresh runs every 15 seconds only while Usage tracking is selected and the document is visible. Reset deletes usage history and routing activity. Prices and dashboard preferences are preserved.

The plugin persists CPA's normalized `usage_plugin` record as its sole usage source. CPA supplies token counters, cache-read and cache-creation counters, timing, provider metadata, and failure state; the plugin only correlates the record to a routed or direct marker, persists it, and applies its local pricing and aggregation. A dispatch can appear in Routing activity even when CPA sends no usage callback.

### Route fields

| Field | Required | Meaning |
| --- | --- | --- |
| `alias` | yes | Client-visible model name. Matching is case-insensitive. Thinking suffixes are not allowed on aliases. |
| `strategy` | no | `priority` by default, or `round-robin`. |
| `cooldown_seconds` | no | Seconds a failed target remains unavailable. Omitted or zero uses 60 seconds. |
| `targets` | yes | Ordered physical model target objects. Each object has a required `model` and an integer `weight` from 1 through 1000000; omitted weight defaults to 1. Empty and duplicate targets are rejected. |
| `models` | legacy | Legacy ordered string targets. Each target is normalized to weight 1; do not provide it together with `targets`. |

A member can name a group with `group: <alias>` or a model with `model: <registered-id>`. Group references are case-insensitive and may appear before the group definition. A child occupies one slot in its parent and follows its own strategy and cooldown. The router exhausts eligible targets within the child before advancing to the next parent member.

| Member | Selection |
| --- | --- |
| `{model: gpt-6-luna}` | CPA selects across all registrations of the ID. |
| `{group: fast, weight: 2}` | Selects the group `fast`, with twice the weight of a default member in a round-robin parent. |
| `{provider: codex, model: gpt-api/gpt-6-luna}` | CPA selects eligible Codex credentials for the exact registered ID, including its prefix. |
| `{family: openai-compatible, model: gpt-6-luna}` | The router rotates between compatible provider keys registering that model. CPA selects credentials and retries within the selected key. |
| `{provider: openai-compatible-gpt-api, model: gpt-6-luna}` | CPA selects eligible credentials for the compatible connection named `gpt-api`. |

Aliases within legacy model lists still require conversion to an explicit `group` reference. Slashes are part of a registered model ID. When multiple credentials publish the same provider/model pair, CPA can pick any eligible credential in that pair.

### Advertised catalog settings

In the route editor, optionally set **Context window (tokens)** or select **Supported reasoning levels**. Leave the window blank or deselect every level to restore that field’s normal catalog value. These settings describe the **alias**, not its targets. A 1,000,000-token window stays 1,000,000 with a 128,000-token fallback. CPA does not enforce the advertised window or effort levels when routing; an upstream may still reject a request.

The equivalent route keys are `context_window` (a positive, JSON-safe integer) and `supported_reasoning_levels` (an ordered list of distinct values: `none`, `minimal`, `low`, `medium`, `high`, `xhigh`, `persistent`). Custom `max` and `ultra` overrides are explicitly rejected to protect older clients sharing the catalog; stock CPA entries may still advertise those levels for compatible clients. Leave either key out for the existing behavior. No additional default-effort setting is needed: the Codex response keeps the original default if selected, otherwise uses Medium if selected, or the first selected value.

**Client discovery setup** (separate from route edits):

- **Codex 0.156.0:** Point an authenticated provider at CPA and set the provider’s `model_catalog_url` to the absolute CPA URL ending in `/v1/models`. The [Codex client](https://github.com/openai/codex/blob/rust-v0.156.0/codex-rs/codex-api/src/endpoint/models.rs) adds `client_version=0.156.0`. That response advertises the alias in `models[].slug` with `context_window` and `supported_reasoning_levels` when configured.
- **Claude Code 2.1.269:** Set `ANTHROPIC_BASE_URL` to CPA, set a gateway credential (such as `ANTHROPIC_AUTH_TOKEN`), and opt in with `CLAUDE_CODE_ENABLE_GATEWAY_MODEL_DISCOVERY=1`. The [discovery request](https://code.claude.com/docs/en/llm-gateway-protocol#model-discovery) is `GET /v1/models?limit=1000` in the Anthropic Messages format. Claude Code accepts IDs containing `claude` or `anthropic`; the managed allowlist and model-picker settings still apply. For the exact configured alias in the response, use a lowercase `claude-` prefix (for example, `claude-my-route`): [stock CPA v8.1.12](https://github.com/router-for-me/CLIProxyAPI/blob/v8.1.12/internal/client/claude/models/models.go#L45-L56) rewrites other IDs by default in the Anthropic model list. Discovery reads `data[].id` and optional display text, not either override.
- **`agy` 1.2.15:** In the [Antigravity Enterprise Gateway](https://docs.cloud.google.com/gemini/enterprise/docs/ai-developer-tools/deploy-enterprise-gateway), configure an authenticated CPA URL with `wireProtocol: openai` and no explicit `models.list` or `models.listSource`. `GET /v1/models` lists the alias by `data[].id`. Neither override is verified in `agy`; the default GenAI discovery format is not covered here. Named efforts are not converted to thinking budgets.

The compatibility checks replay these HTTP requests against stock CPA v8.1.12 with the native plugin. They do not establish that a running client refreshes, displays, or applies these values. No CPA host or SDK patch is required.

### Optional context budget check

Set `check_context_window: true` through the configuration API to skip a model before dispatch when the request appears too large. Supply limits that apply to **every** credential eligible for each target. A group cannot be a target of a checked route. An unchecked parent can still use a checked child. Existing routes without limits are unchanged.

```yaml
routes:
  - alias: mixed
    check_context_window: true
    targets:
      - {model: large, max_context_tokens: 128000, max_output_tokens: 16000}
      - {model: small, max_context_tokens: 32000, max_output_tokens: 4000}
```

The check estimates input from JSON body bytes (3.5 bytes per token plus 10%). This is **not** a tokenizer or a guarantee of provider acceptance. Dense text, media, cached history and provider transformations can change the actual usage. The largest output cap in the request must fit the target. The check always reserves the target's full output limit, even for a smaller cap, because CPA can drop or replace caps for some providers. A skipped target does not enter cooldown. If no available candidate succeeds and a budget check excluded a target, the router returns HTTP 413 (unless a terminal error stopped routing). It does not rewrite the requested cap.

The alias advertises the smallest per-target input allowance (total minus maximum output) and the smallest output limit. In this example those are 28,000 and 4,000 tokens. The dashboard preserves these fields on save. Set or change model limits through the API, including when replacing a model.

### Routing activity

Open **Routing activity** to see requests that are in progress or browse saved history. Selecting a request shows its group path, provider constraints, fallback reasons, timing, and outcome. Linked CPA usage reports the observed provider, physical model, and tokens. Estimated cost uses the current price book. Completion unknown means the writer went away before it recorded an outcome.

### Selection and failover

`priority` selects the first target that is not cooling down and ignores weights. `round-robin` advances through consecutive virtual slots according to each target's weight and skips all slots for targets that are cooling down. For example, weights `3:1` produce `A,A,A,B`; CPA then selects the actual credential configured behind each selected model.

The plugin fails over for these numeric statuses:

- `401`, `402`, `403`, `408`, `429`
- `404`, except request-scoped persisted-item misses such as `store=false`
- all `5xx` statuses

`400` and `422` are treated as request errors and returned immediately by default. CPA's structured `model_not_found` error reporting an unknown or missing provider is an exception: its `400` cools the unavailable target and moves to the next candidate. An explicit `fallback.no_fallback_on_status: [400]` also excludes this exception. Cancellation and deadline errors never fail over. When the host callback loses a numeric status, the plugin fails over only for recognized quota, auth-unavailable, model/provider-unavailable, timeout, DNS, connection, broken-pipe, reset, or EOF messages. Ambiguous errors stop the route to avoid repeating a bad request against every provider.

A stream can move to the next target only when start-up fails before any payload bytes arrive. Startup errors preserve their HTTP status and error details before the stream begins. A failure after payload arrival cools the target but is returned to the client without splicing a second provider stream into the first, including when an incomplete frame is still buffered.

### Thinking suffixes

If a client asks for `auto(high)` and the selected target is `gpt-5.4-mini`, CPA executes `gpt-5.4-mini(high)`. If the selected target is already `gemini-2.5-pro(8192)`, the target suffix wins.

Successful response fields such as `model`, `modelVersion`, `response.model`, and `message.model` are rewritten to the exact requested alias, including its suffix.

## Migrating From The Fork Configuration

Move the old top-level list under the plugin config and rename the canonical cooldown field from a hyphen to an underscore.

```yaml
# Before: Z-M-Huang/CLIProxyAPI fork
model-routes:
  - alias: auto
    strategy: priority
    cooldown-seconds: 60
    models:
      - gpt-5.4-mini
      - claude-sonnet-4-5
```

```yaml
# After: upstream CPA plus this plugin
plugins:
  enabled: true
  dir: "plugins"
  configs:
    model-router:
      enabled: true
      routes:
        - alias: auto
          strategy: priority
          cooldown_seconds: 60
          targets:
            - model: gpt-5.4-mini
              weight: 1
            - model: claude-sonnet-4-5
              weight: 1
```

For staged migration, the plugin accepts `model-routes` instead of `routes` and `cooldown-seconds` instead of `cooldown_seconds` inside its config. Do not provide both forms of either field; registration fails rather than choosing one silently.

The fork-specific `/v0/management/model-routes` endpoints are not part of this plugin. [CPA plans to retire built-in v0 management routes on January 1, 2027 at 00:00 UTC](https://github.com/router-for-me/CLIProxyAPI/blob/v8.1.27/README.md#L6). Use the following built-in paths for automation. The enabled field takes a bare JSON boolean.

```text
GET   /v8/management/config/plugins/configs/model-router
PUT   /v8/management/config/plugins/configs/model-router
PATCH /v8/management/config/plugins/configs/model-router
PUT   /v8/management/config/plugins/configs/model-router/enabled
```

Model Router still serves validation, catalog, activity and usage under `/v0/management/plugins/model-router`. The dashboard resource stays at `/v0/resource/plugins/model-router/config`.

### Diagnosing dashboard configuration requests

In the browser console enable **Preserve log**, include INFO and above, and filter for `model_router.config` or `model_router.bridge` and the page-local operation ID. Events record the logical endpoint, phase, mode, status and elapsed time, with applicable routing, discovery and version metadata. A start without an outcome identifies a pending request. The console does not expose the private control prefix, query values, credentials, headers, digests, ETags, payloads, aliases or raw errors.

With CPA file logging enabled, match browser events to access logs by time, method, path and status. CPA does not assign unique management request IDs.

```bash
rg '/v8/management/config/plugins/configs/model-router|/v0/management/plugins/model-router/validate' logs/main.log
```

A WARN 401 on GET indicates a rejected session. Reconnect and look for INFO 200. Successful validation followed by WARN 412 means another write changed the file. Reload and reapply your edits. In Full Web, a missing route or 404 can mean the host lacks the bridge or the enabled plugin registration. Check the host's supported capabilities and the CPA version. A scoped identity mismatch permits a single fresh discovery for a read. With the v1 host API, the dashboard asks CPAMP to refresh its catalog. If the plugin artifact changed or the portal cannot supply an updated generation, copy your edits, refresh Full Web and reopen Model Router. For a rejected write, review the error and submit again explicitly when ready. For `missing_version`, check that your proxy forwards the ETag.

## Automated code review

The **CodeQL** workflow follows the Dense-Mem matrix pattern: separate Actions,
Go, and JavaScript/TypeScript analyses use CodeQL v4 and distinct categories.
Go retains the plugin's explicit CGO `c-shared` build and its existing scan
identity so GitHub can compare PR results with `main`. The existing `analyze`
check aggregates every language's latest execution, including partial reruns;
a missing, skipped, or failed analysis cannot pass that check.

The repository uses Codex review.

## Remote development

The [Remote development](https://github.com/markhuangai/cpa-plugin-model-router/actions/workflows/remote-dev.yml)
workflow runs approved coding tasks through
[agent-remote-dev](https://github.com/markhuangai/agent-remote-dev). Dispatch it
from `main` as `Z-M-Huang`, the operator in `.remote-dev.yml`. Codex is the
default runner. Set `runner=claude` to use Claude.

```bash
gh workflow run remote-dev.yml --ref main -f runner=codex -F plan=@plan.md
```

To resume a saved conversation, use the original runner and pass
`-f resume-run-id=RUN_ID`. Include `-F plan=@context.md` to add instructions.
Each continuation requires a manual dispatch. Start a fresh run for issues
carried over from the retired maintenance workflow.

Codex uses the Actions secrets `CODEX_CONFIG_TOML` and `CODEX_API_KEY`. Claude
uses `CLAUDE_SETTINGS_JSON` and `ANTHROPIC_API_KEY`. Both use `REMOTE_DEV_PAT`
for authorized Git and GitHub operations. See the
[upstream setup guide](https://github.com/markhuangai/agent-remote-dev/blob/v1.0.2/docs/setup.md)
for the token permissions required for the task.

Inspect the run result artifact for the agent's outcome. For setup or resume
failures, filter the Actions log by run ID:

```bash
gh run view RUN_ID --log | rg 'submission\.|runtime\.|checkpoint\.|resume\.|continuation\.'
```

Audited PR delivery uses the skills pinned in `.remote-dev.yml`. Run
`make check` and `make build`, and run actionlint plus the Go workflow policy
tests for workflow changes. Linux CI tests the CPA v8.1.12 source pinned in
`test.yml`. Verify the native Windows SQLite check, CodeQL, and Codex review on
the latest PR revision. A human reviews and merges each PR.

## Build And Test

Go 1.26.10 and a working C compiler are required. On Linux, `make build` and
the repeated-reload integration tests also need the target compiler’s static
C library (`libc.a`) to build the embedded SQLite reader. This is a build-time
requirement only. Workflow policy tests also require
Node 24 to execute the CodeQL aggregate script against success and failure cases.

```bash
make check
make build
```

`make build` writes the host-platform library to `dist/model-router.<ext>`. The default suite covers strict config parsing, priority and round-robin state, reconfiguration, failure classification, header sanitization, model rewriting, non-stream failover, stream boundaries, CPA usage attribution, persistence, pricing, management endpoints, the management page, and native RPC registration.

### Integration fixtures

Use clean, separate checkouts of [CPA v8.1.12](https://github.com/router-for-me/CLIProxyAPI/commit/1c0d1cd5fea1cb2aeda5a06358bf74ae9277a3cd) at `1c0d1cd5fea1cb2aeda5a06358bf74ae9277a3cd` and [Model Router v0.7.1](https://github.com/markhuangai/cpa-plugin-model-router/commit/5fc1bdc70047df08950ac3855b1af2fb69ea1357) at `5fc1bdc70047df08950ac3855b1af2fb69ea1357`. Download the [v0.7.1 release](https://github.com/markhuangai/cpa-plugin-model-router/releases/tag/v0.7.1) for your platform and extract the library beside the unchanged `model-router_0.7.1_<goos>_<goarch>.zip`. The suite verifies both files. On Linux amd64, set `MODEL_ROUTER_RC1_ARCHIVE` to the unchanged [RC.1 archive](https://github.com/markhuangai/cpa-plugin-model-router/releases/download/v0.8.0-rc.1/model-router_0.8.0-rc.1_linux_amd64.zip) for the repeated reload test. Use `make build` to embed the isolated reader in local plugin builds.

Set absolute paths. For example, on Linux amd64:

```bash
export CPA_SOURCE=/absolute/path/to/CLIProxyAPI
export MODEL_ROUTER_V071_SOURCE=/absolute/path/to/model-router-v071
export MODEL_ROUTER_RELEASE_BIN=/absolute/path/to/release/model-router.so
export MODEL_ROUTER_RC1_ARCHIVE=/absolute/path/to/model-router_0.8.0-rc.1_linux_amd64.zip
go test -tags=integration ./... -count=1 -timeout=20m -v
```

The black-box test builds CPA and the native plugin in a temporary directory, starts logical providers on a local mock OpenAI-compatible server, loads the library through CPA, and verifies all of the following without real provider credentials. Public CI runs it against the minimum supported CPA v8.1.12 commit:

- the logical alias appears in `/v1/models`;
- the Model Router menu and parser-backed validation endpoint are available;
- a `429` from the first target fails over to the second target;
- the client sees the requested alias in the response;
- the failed target remains on cooldown for the next request;
- routed and direct streaming and non-streaming requests remain distinct, and every usage callback delivered by CPA is persisted once;
- cache-creation counters delivered by CPA remain nonzero in the stored request and cost breakdown when the provider reports them;
- usage history, model prices, and dashboard preferences survive a CPA restart.

The test currently runs on Linux and macOS.

The browser suite starts a disposable loopback CPA instance and drives the embedded dashboard through Chromium. It saves groups and provider targets and watches an active request move into history.

```bash
npm ci
CPA_SOURCE=../CLIProxyAPI MODEL_ROUTER_BROWSER_TEST=1 \
  go test -tags=integration -run '^TestRoutingDashboardBrowserWithCLIProxyAPI$' -v
```

Set `PLAYWRIGHT_CHROMIUM_EXECUTABLE` if Chromium is installed somewhere other than `/usr/bin/google-chrome`.

Run the direct browser checks with pinned CPA v8.1.12 and `MODEL_ROUTER_CPAMP_TEST=0`. Point `CPA_SOURCE` to pinned CPA v8.1.29 and use `MODEL_ROUTER_CPAMP_TEST=1` to also exercise Full Web transport. The fixture simulates the signed-in v1 host API and the Manager key flow with disposable loopback CPA and synthetic credentials. It rejects `Origin: null` on validation and save. It does not verify a live CPAMP login or a released CPAMP version.

### Full Codex decoder check

The Go contract checks assert exact advertised fields, while the separate decoder check feeds entire HTTP bodies through `codex_protocol::openai_models::ModelsResponse` from **openai/codex `rust-v0.156.0`**. This covers baseline, 1M + Medium/High, 321k + Low/Medium, Persistent, and cleared settings. It is optional in the default suite because it requires the upstream Rust toolchain and dependencies; run it explicitly for catalog changes:

1. Download that Codex source tag into a disposable test directory; use its Rust 1.95.0 toolchain. Copy `tests/fixtures/codex_decoder.rs` into `codex-rs/protocol/examples/route_catalog_decode.rs`.
2. Run `cargo build --manifest-path /absolute/codex/codex-rs/Cargo.toml -p codex-protocol --example route_catalog_decode` (the added example may require Cargo to refresh the lockfile; the protocol source stays unchanged).
3. Set `MODEL_ROUTER_CODEX_DECODER` to the absolute built example path, then run `CPA_SOURCE=/absolute/CPA go test -tags=integration -run '^TestCodexFullResponseWithPinnedDecoder$' -count=1 -v`.

`TestCodexAcceptedOverridesPreserveLegacyFiltering` compares stock and overridden responses at `client_version=0.137.0`, `0.144.0`, and `0.156.0` against the same CPA process with identical headers. It checks all accepted levels, exact defaults/window, and unchanged unrelated entries. Custom Max/Ultra fail validation rather than being silently filtered.

### Manual local installation

1. Run `make build` on the CPA host machine.
2. Copy `dist/model-router.so` on Linux, `dist/model-router.dylib` on macOS, or `dist/model-router.dll` on Windows into the configured `plugins.dir`. CPA also scans `plugins.dir/<goos>/<goarch>`.
3. Add `plugins.configs.model-router.enabled: true`. Add routes in YAML or through the Model Router management page. Every target model must already be routable by CPA.
4. Start CPA with `go run ./cmd/server --config /path/to/config.yaml` or your normal CPA binary.
5. Verify that the alias is listed:

```bash
curl -fsS http://127.0.0.1:8317/v1/models \
  -H "Authorization: Bearer $CPA_API_KEY" \
  | jq '.data[] | select(.id == "auto")'
```

6. If the Management API is enabled, verify plugin registration:

```bash
curl -fsS http://127.0.0.1:8317/v8/management/plugins \
  -H "Authorization: Bearer $MANAGEMENT_PASSWORD" \
  | jq '.plugins[] | select(.id == "model-router")'
```

`registered`, `enabled`, and `effective_enabled` should all be true. A copied library is trusted in-process code; only load artifacts you built or verified.

## Current ABI Limits

- Routed token-count requests return HTTP `501` with code `model_route_count_tokens_unsupported`. The current host callback contract exposes model execution but not routed token counting. Returning an explicit error avoids reporting a false zero.
- Host execution errors do not expose the upstream `Retry-After` header to the plugin. Cooldowns therefore use `cooldown_seconds`, even when a provider asks for a longer delay.
- Nested host execution has no explicit requested-router metadata field. The plugin correlates CPA usage records to a short-lived in-memory marker; a record that cannot be correlated is stored as `unattributed`.
- Status-less errors lose some structured failure information at the ABI boundary. The failure classifier is conservative and may stop on an unfamiliar transient error until that error is added explicitly.
- Cooldown and round-robin state is process-local. It survives config reconfiguration when a route is unchanged, but not a CPA process restart.

## Security Notes

The plugin removes client `Authorization`, proxy authorization, cookies, host/content-length, and headers whose names contain API key, token, secret, or credential markers before calling `host.model.*`. CPA selects and applies the target provider credential. Other request headers and query parameters are preserved.

Usage storage never includes prompt text, request or response bodies, failure bodies, response headers, or raw API keys. The request table can store a short masked API-key display value. Source URLs are stripped of user info, query strings, and fragments, while values that resemble credentials fall back to a provider label.

The database is not encrypted by the plugin. Protect the configured path with filesystem permissions and volume access controls. Native plugins execute in the CPA process with CPA's permissions. Only load artifacts you built or verified, and do not put credentials in route model names.

## Publishing And Plugin Store Registration

### Build once and promote

1. Push a new candidate tag such as `v0.8.0-rc.1`. Only `vMAJOR.MINOR.PATCH-rc.N` with a positive candidate number is accepted. Direct stable builds are rejected. The release workflow publishes a GitHub prerelease and leaves Latest unchanged.
2. Test the candidate with an authenticated `POST /v0/management/plugin-store/model-router/install?version=v0.8.0-rc.1`. CPA shows the target version `0.8.0` when registered. Check `plugin_build_tag` in plugin diagnostics to identify the exact candidate. For changes, push a new tag such as `v0.8.0-rc.2`.
3. In GitHub Actions, choose **Promote release candidate**, select **Run workflow** on `main`, and enter the tested tag. Promotion checks the six ZIPs against `checksums.txt`, creates `v0.8.0` at the candidate commit and publishes it as Latest. The candidate remains available. Promotion changes only the archive names and checksum manifest. The ZIP bytes and embedded build tag stay identical.

Each release includes amd64 and arm64 ZIPs for Linux, macOS and Windows. Each ZIP contains one root-level library named `model-router.so`, `model-router.dylib` or `model-router.dll`. For example, `model-router_0.8.0-rc.1_linux_amd64.zip` becomes `model-router_0.8.0_linux_amd64.zip`.

### Register the plugin publicly

1. Confirm the promoted release contains all six ZIPs and `checksums.txt`.
2. Fork `router-for-me/CLIProxyAPI-Plugins-Store` and add this object to `registry.json`:

```json
{
  "id": "model-router",
  "name": "Model Router",
  "description": "Adds logical model aliases with priority or round-robin selection, cooldowns, and failover across CPA model targets.",
  "author": "markhuangai",
  "repository": "https://github.com/markhuangai/cpa-plugin-model-router",
  "homepage": "https://github.com/markhuangai/cpa-plugin-model-router",
  "license": "MIT",
  "tags": ["Router", "Model Router", "Fallback"]
}
```

3. Open a Plugin Store pull request that changes `registry.json`. Include the release tag and evidence that the platform archives and checksum file exist.

Do not add a `version` field unless the store maintainers request it. CPA uses GitHub’s latest stable release by default.

After the registry PR is merged, install through the CPA management UI or `POST /v0/management/plugin-store/model-router/install`, then configure routes from the plugin's **Model Router** page or the generic config API.

## License

MIT. See [LICENSE](LICENSE). The usage dashboard and pricing workflow were adapted from AITNR's MIT-licensed CAP Token Usage Tracker; see [THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md).
