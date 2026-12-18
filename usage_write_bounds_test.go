package main

import (
	"database/sql"
	"math"
	"os"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

// Read the actual persistent values, rather than a dashboard view that could
// hide a wrapped row until ordinary reopen. This fixture has one seeded row.
func snapshotUsageCallbackStorage(t *testing.T, db *sql.DB) (durable, pruneDay string) {
	t.Helper()
	err := db.QueryRow(`SELECT json_array(
		storage_schema_version, retention_policy_version, next_sequence, hex(prices_json), hex(preferences_json),
		(SELECT count(*) FROM requests), (SELECT requested_at_ns FROM requests WHERE sequence=1),
		(SELECT hex(payload) FROM requests WHERE sequence=1),
		(SELECT count(*) FROM minute_aggregates), (SELECT minute_ns FROM minute_aggregates LIMIT 1),
		(SELECT hex(key) FROM minute_aggregates LIMIT 1), (SELECT hex(payload) FROM minute_aggregates LIMIT 1),
		(SELECT count(*) FROM route_activity_usage)), coalesce(last_prune_day,'')
		FROM store_state WHERE id=1`).Scan(&durable, &pruneDay)
	if err != nil {
		t.Fatal(err)
	}
	return
}

func TestSQLiteUsageCallbackRefusesUnrepresentableTimestampWithoutChangingStore(t *testing.T) {
	store, _ := newRetentionFixture(t)
	path := store.path
	if _, err := store.SavePriceBook(saveModelPricesRequest{Prices: map[string]modelPrice{
		"synthetic-model": {tokenRates: tokenRates{Input: 2}},
	}}, time.Now()); err != nil {
		t.Fatal(err)
	}
	preferences := defaultDashboardPreferences()
	preferences.RequestPageSize = 25
	if _, err := store.SavePreferences(preferences); err != nil {
		t.Fatal(err)
	}

	plugin := &modelRouterPlugin{config: routerConfig{Enabled: true}, attribution: newAttributionTracker(nil), store: store}
	now := time.Now().UTC().Add(-time.Second)
	record := pluginapi.UsageRecord{Provider: "synthetic-provider", Model: "synthetic-model", RequestedAt: now}
	record.Detail.InputTokens, record.Detail.TotalTokens = 3, 3
	plugin.HandleUsage(t.Context(), record)
	if retentionInt(t, store.db, `SELECT count(*) FROM requests`) != 1 {
		t.Fatal("valid native callback did not seed history")
	}
	original, originalDay := snapshotUsageCallbackStorage(t, store.db)
	status := store.LastError()

	for _, invalid := range []time.Time{
		time.Unix(0, math.MaxInt64).UTC().Add(time.Nanosecond),
		shiftUsageBoundsByNanoCycle(now), // would alias an in-range detailed row's SQL timestamp
	} {
		record.RequestedAt = invalid
		record.Detail.InputTokens, record.Detail.TotalTokens = 121, 121
		plugin.HandleUsage(t.Context(), record)
		got, day := snapshotUsageCallbackStorage(t, store.db)
		if got != original || day != originalDay || status != store.LastError() {
			t.Fatal("invalid callback changed request, aggregate, sequence, settings or storage health")
		}
	}

	before, err := usageFileIdentity(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := openUsageStore(path, defaultRetentionDays)
	if err != nil {
		t.Fatalf("ordinary verified reopen failed: %v", err)
	}
	defer reopened.Close()
	after, err := usageFileIdentity(path)
	if err != nil || !os.SameFile(before, after) || len(recoveryFixtureArchives(t, path)) != 0 {
		t.Fatalf("invalid callback caused a repair or replacement on reopen: %v", err)
	}
	got, _ := snapshotUsageCallbackStorage(t, reopened.db)
	if got != original {
		t.Fatal("ordinary reopen changed surviving history or durable settings")
	}
	recoveryFixtureIntegrity(t, reopened.db)

	// An omitted timestamp still follows the existing native fallback.
	plugin.store = reopened
	record.RequestedAt = time.Time{}
	plugin.HandleUsage(t.Context(), record)
	if retentionInt(t, reopened.db, `SELECT count(*) FROM requests`) != 2 ||
		retentionInt(t, reopened.db, `SELECT next_sequence FROM store_state WHERE id=1`) != 2 {
		t.Fatal("existing missing-timestamp callback behavior changed")
	}
}
