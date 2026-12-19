package main

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func TestActivityLeasesResetAndReconfigure(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.db")
	store, err := openUsageStore(path, 30)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	other, err := openUsageStore(path, 30)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	now := time.Now().UTC()
	first, err := store.beginActivity("first", "parent", true, now)
	if err != nil {
		t.Fatal(err)
	}
	second, err := other.beginActivity("second", "child", false, now)
	if err != nil {
		t.Fatal(err)
	}
	if first.owner.id == second.owner.id {
		t.Fatal("overlapping generations use the same lease")
	}
	tracker := newAttributionTracker(nil)
	firstPlugin := &modelRouterPlugin{config: routerConfig{Enabled: true}, store: store, attribution: tracker}
	secondPlugin := &modelRouterPlugin{config: routerConfig{Enabled: true}, store: other, attribution: tracker}
	dispatch := pluginapi.HostModelExecutionRequest{Model: "physical", ForcedProvider: "codex"}
	finishFirst := tracker.beginDispatch(first.id, "parent", dispatch, nil, 1, first.id, "", first)
	finishSecond := tracker.beginDispatch(second.id, "child", dispatch, nil, 1, second.id, "", second)
	record := pluginapi.UsageRecord{RequestedAt: time.Now(), Provider: "codex", Model: "physical", TraceID: first.id}
	record.Detail.TotalTokens = 5
	live, err := other.listActivity(true, 0, 5, now)
	if err != nil || live.Total != 2 {
		t.Fatalf("live page = %#v, %v", live, err)
	}
	history, err := other.listActivity(false, 0, 5, now.Add(activityLease+time.Second))
	if err != nil || history.Total != 0 {
		t.Fatalf("a delayed heartbeat hid an admitted operation: %#v, %v", history, err)
	}
	if err := store.Reconfigure(filepath.Join(t.TempDir(), "replacement.db"), 30); err != nil {
		t.Fatal(err)
	}
	if err := first.append(activityEvent{Event: "dispatch", Attempt: 1}); err != nil {
		t.Fatal(err)
	}
	if err := first.finish("success", now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	finishFirst(200, nil)
	firstPlugin.HandleUsage(context.Background(), record)
	found, err := other.activityDetail("first", now)
	if err != nil || found.Outcome != "success" || len(found.Events) != 1 || len(found.Usage) != 1 || found.Usage[0].TotalTokens != 5 {
		t.Fatalf("trace moved off its original store: %#v, %v", found, err)
	}
	filter := usageFilter{From: now.Add(-time.Minute), To: now.Add(time.Minute)}
	if page, err := store.Requests(filter, "time", "asc", 0, 10); err != nil || page.Total != 0 {
		t.Fatalf("delayed usage leaked into replacement database: %#v, %v", page, err)
	}
	if _, err := store.activityDetail("first", now); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("trace leaked into replacement database: %v", err)
	}
	if err := other.ResetUsage(); err != nil {
		t.Fatal(err)
	}
	if err := second.append(activityEvent{Event: "result", Attempt: 1}); err != nil {
		t.Fatal(err)
	}
	if err := second.finish("success", now); err != nil {
		t.Fatal(err)
	}
	finishSecond(200, nil)
	record.TraceID = second.id
	secondPlugin.HandleUsage(context.Background(), record)
	if _, err := other.activityDetail("second", now); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("a late finish recreated cleared history: %v", err)
	}
	if page, err := other.Requests(filter, "time", "asc", 0, 10); err != nil || page.Total != 0 {
		t.Fatalf("a late callback recreated cleared usage: %#v, %v", page, err)
	}
}

func TestActivityUsageLinkAndSQLUpgrade(t *testing.T) {
	path := filepath.Join(privateOfflineTestDirectory(t), "v1.db")
	db, err := sql.Open("sqlite3", sqliteDSN(path, "WAL"))
	if err != nil {
		t.Fatal(err)
	}
	book := modelPriceBook{SchemaVersion: usageSchemaVersion, Revision: 1,
		Prices: map[string]modelPrice{"physical": {tokenRates: tokenRates{Input: 1}}}}
	const legacyDetail = `{"sequence":1,"attribution":"direct","provider_model":"legacy","failed":false,"latency_ns":0,"ttft_ns":0,"input_tokens":4,"output_tokens":0,"reasoning_tokens":0,"cached_tokens":0,"cache_read_tokens":0,"cache_creation_tokens":0,"total_tokens":4}`
	_, err = db.Exec(`CREATE TABLE store_state (
		id INTEGER PRIMARY KEY, storage_schema_version INTEGER NOT NULL, next_sequence INTEGER NOT NULL,
		last_prune_day TEXT, prices_json BLOB, preferences_json BLOB
	); INSERT INTO store_state VALUES (1,1,1,NULL,?,NULL);
	CREATE TABLE requests (sequence INTEGER PRIMARY KEY, requested_at_ns INTEGER NOT NULL, payload BLOB NOT NULL);
	INSERT INTO requests VALUES (1, ?, ?);`, recoveryFixtureJSON(t, book), time.Now().UnixNano(), legacyDetail)
	if err != nil {
		t.Fatal(err)
	}
	checkpointFixtureForOfflineCopy(t, db)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	path = rollbackCopyFromCheckpointedWALFixture(t, path)
	prepareOfflineRecoveryFixture(t, path)
	store, err := openUsageStore(path, 30)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	activity, err := store.beginActivity("linked", "parent", false, now)
	if err != nil {
		t.Fatal(err)
	}
	record := storedUsageRecord{RequestedAt: now, Attribution: attributionRouted, RouterModel: "parent",
		Provider: "codex", ExecutorType: "CodexExecutor", PhysicalModel: "physical", ProviderModel: "physical", InputTokens: 8, TotalTokens: 8}
	if err := store.recordUsage(record, "linked", 1, activity); err != nil {
		t.Fatal(err)
	}
	if err := store.recordUsage(record, "linked", 1, activity); err != nil {
		t.Fatal(err)
	}
	record.Attribution, record.RouterModel = attributionDirect, ""
	if err := store.Record(record); err != nil {
		t.Fatal(err)
	}
	if err := activity.finish("success", now); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	store, err = openUsageStore(path, 30)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	detail, err := store.activityDetail("linked", now)
	if err != nil || len(detail.Usage) != 2 || detail.Usage[0].TotalTokens != 8 ||
		detail.Usage[0].EstimatedUSD == nil || detail.Usage[0].PhysicalModel != "physical" {
		t.Fatalf("linked detail = %#v, %v", detail, err)
	}
	page, err := store.Requests(usageFilter{From: now.Add(-time.Minute), To: now.Add(time.Minute)}, "time", "asc", 0, 10)
	if err != nil || page.Total != 4 || page.Items[0].TotalTokens != 4 {
		t.Fatalf("legacy or official rows changed: %#v, %v", page, err)
	}
}

func TestQualifiedAttributionRequiresAgreement(t *testing.T) {
	now := time.Now().UTC()
	tracker := newAttributionTracker(func() time.Time { return now })
	tracker.add(attributionMarker{target: "shared", routerModel: "left", provider: "openai-compatible-east",
		traceID: "left", operation: "operation-left", routeAttempt: 1}, nil)
	tracker.add(attributionMarker{target: "shared", routerModel: "right", provider: "openai-compatible-west",
		traceID: "right", operation: "operation-right", routeAttempt: 1}, nil)
	record := pluginapi.UsageRecord{RequestedAt: now, Provider: "openai-compatible-west", Alias: "shared", Model: "physical", TraceID: "right"}
	if got := tracker.Match(record); got.Operation != "operation-right" || got.RouteAttempt != 1 {
		t.Fatalf("unique result = %#v", got)
	}
	tracker.add(attributionMarker{target: "shared", routerModel: "left", provider: "openai-compatible-west",
		traceID: "other", operation: "overlap", routeAttempt: 1}, nil)
	if got := tracker.Match(record); got.Operation != "operation-right" {
		t.Fatalf("CPA trace failed to disambiguate: %#v", got)
	}
	record.TraceID = ""
	if got := tracker.Match(record); got.Kind != attributionUnresolved {
		t.Fatalf("overlapping matches must remain unlinked: %#v", got)
	}
}

func TestRouterGroupConfigGraph(t *testing.T) {
	valid := `routes:
- alias: root
  targets:
  - group: Child
  - model: vendor/model
  - model: vendor/model
    provider: codex
  - model: vendor/model
    family: openai-compatible
- alias: child
  models: [compat/model]
`
	if _, err := decodeRouterConfig([]byte(valid)); err != nil {
		t.Fatal(err)
	}
	for _, failure := range []struct{ previous, replacement, reason string }{
		{"group: Child", "group: root", "references itself"},
		{"group: Child", "group: missing", "unknown group"},
		{"models: [compat/model]", "targets: [{group: root}]", "cyclic router groups"},
		{"group: Child", "model: Child(low)", "target must not reference route alias"},
		{"group: Child", "group: Child\n    provider: codex", "mutually exclusive"},
		{"provider: codex", "family: codex", "unsupported provider selector"},
	} {
		_, err := decodeRouterConfig([]byte(strings.Replace(valid, failure.previous, failure.replacement, 1)))
		if err == nil || !strings.Contains(err.Error(), failure.reason) {
			t.Errorf("want %s, got %v", failure.reason, err)
		}
	}
}
