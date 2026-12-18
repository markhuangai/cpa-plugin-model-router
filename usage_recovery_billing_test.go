package main

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestSQLiteRequestBillingSelectorsRequireReleasedValues(t *testing.T) {
	base := recoveryFixtureJSON(t, storedUsageRecord{
		Sequence: 1, RequestedAt: time.Now().UTC(), Attribution: attributionDirect,
		ProviderModel: "fixture", InputTokens: 100, CacheReadTokens: 20, OutputTokens: 10, ReasoningTokens: 5,
	})
	book := newModelPriceResolver(map[string]modelPrice{"fixture": {tokenRates: tokenRates{Input: 1, Output: 1}}}, defaultPriceSyncSettings())
	for _, tc := range []struct {
		name, fields  string
		input, output uint64 // zero expected input denotes a refused row
	}{
		{"all-omitted", "", 80, 10},
		{"known-selectors", `,"accounting_mode":"input_excludes_cache","reasoning_mode":"separate"`, 100, 15},
		{"executor-fallback", `,"executor_type":"GeminiExecutor"`, 80, 15},
		{"accounting-folded-overwrite", `,"accounting_mode":"input_includes_cache","ACCOUNTING_MODE":"input_excludes_cache"`, 0, 0},
		{"reasoning-folded-overwrite", `,"reasoning_mode":"included","REASONING_MODE":"separate"`, 0, 0},
		{"duplicate", `,"accounting_mode":"input_includes_cache","accounting_mode":"input_excludes_cache"`, 0, 0},
		{"executor-alias-only", `,"EXECUTOR_TYPE":"GeminiExecutor"`, 0, 0},
		{"null-executor", `,"executor_type":null`, 0, 0},
		{"typed-executor", `,"executor_type":17`, 0, 0},
		{"physical-fallback-alias", `,"PHYSICAL_MODEL":"fallback"`, 0, 0},
		{"provider-alias-folded", `,"PROVIDER_ALIAS":"route/fixture"`, 0, 0},
		{"accounting-padded", `,"accounting_mode":" input_includes_cache "`, 0, 0},
		{"accounting-unsupported", `,"accounting_mode":"fallback"`, 0, 0},
		{"accounting-empty", `,"accounting_mode":""`, 0, 0},
		{"accounting-null", `,"accounting_mode":null`, 0, 0},
		{"reasoning-padded", `,"reasoning_mode":" separate"`, 0, 0},
		{"reasoning-unsupported", `,"reasoning_mode":"extra"`, 0, 0},
		{"reasoning-null", `,"reasoning_mode":null`, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := append(bytes.Clone(base[:len(base)-1]), tc.fields...)
			raw = append(raw, '}')
			for _, strict := range []bool{false, true} {
				var row storedUsageRecord
				_, ok := decodeRecoveryRequest(raw, &row, false, strict)
				if ok != (tc.input != 0) {
					t.Fatalf("strict=%v, accepted=%v", strict, ok)
				}
				if ok {
					cost := estimateUsageCost(row, book)
					if !cost.Priced || cost.BillableInputTokens != tc.input || cost.OutputUSD != tokenCostUSD(tc.output, 1) {
						t.Fatalf("the released billing path disagrees with the accepted selector: %+v", cost)
					}
				}
			}
		})
	}
}

func TestSQLiteMissingTimestampDoesNotReinterpretBilling(t *testing.T) {
	path := filepath.Join(privateOfflineTestDirectory(t), "missing-time.sqlite")
	db := recoveryFixtureNew(t, path, false)
	stamp := time.Now().UTC().Add(-time.Hour)
	book := emptyModelPriceBook()
	book.Prices["fixture"] = modelPrice{tokenRates: tokenRates{Input: 1, Output: 1}}
	record := storedUsageRecord{Sequence: 1, RequestedAt: stamp, Attribution: attributionDirect, ProviderModel: "fixture",
		InputTokens: 100, CacheReadTokens: 20, OutputTokens: 10, ReasoningTokens: 5, TotalTokens: 135,
		AccountingMode: accountingModeInputExcludesCache, ReasoningMode: reasoningModeSeparate}
	bad := record
	bad.Sequence, bad.AccountingMode = 2, accountingModeInputIncludesCache
	stampMember := append([]byte(`,"requested_at":`), recoveryFixtureJSON(t, stamp)...)
	missing := func(r storedUsageRecord) []byte {
		raw := recoveryFixtureJSON(t, r)
		if bytes.Count(raw, stampMember) != 1 {
			t.Fatal("synthetic row did not have its timestamp")
		}
		return bytes.Replace(raw, stampMember, nil, 1)
	}
	// An opaque extension, spacing and non-canonical number spelling must
	// survive the single permitted missing-timestamp correction untouched.
	validRaw := append([]byte(" \n{ \"Opaque_Extension\" : [ 1e+03, \"synthetic\" ] , "), missing(record)[1:]...)
	invalidRaw := missing(bad)
	invalidRaw = append(invalidRaw[:len(invalidRaw)-1], `,"ACCOUNTING_MODE":"input_excludes_cache"}`...)
	recoveryFixtureTx(t, db, func(tx *sql.Tx) {
		recoveryFixturePut(t, tx, record)
		recoveryFixturePut(t, tx, bad)
		recoveryFixtureExec(t, tx, "UPDATE requests SET payload=? WHERE sequence=1", validRaw)
		recoveryFixtureExec(t, tx, "UPDATE requests SET payload=? WHERE sequence=2", invalidRaw)
		recoveryFixtureExec(t, tx, "UPDATE store_state SET next_sequence=17,prices_json=?", recoveryFixtureJSON(t, book))
	})
	recoveryFixtureClose(t, db)
	original := recoveryFixtureFile(t, path)
	id := recoveryFixtureStat(t, path)
	ordinary, err := openUsageStore(path, 30)
	if ordinary != nil {
		_ = ordinary.Close()
		t.Fatal("ordinary open inferred a timestamp or data rescue")
	}
	if !errors.Is(err, errRecoveryOfflineRequired) || !os.SameFile(id, recoveryFixtureStat(t, path)) ||
		!bytes.Equal(original, recoveryFixtureFile(t, path)) || len(recoveryFixtureArchives(t, path)) != 0 {
		t.Fatalf("ordinary refusal did not preserve the unverified source: %v", err)
	}
	prepareOfflineRecoveryFixture(t, path)
	s, err := openUsageStore(path, 30)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	page, err := s.Requests(usageFilter{}, "time", "asc", 0, 10)
	if err != nil || page.Total != 1 || len(page.Items) != 1 || page.Items[0].Sequence != 1 || !page.Items[0].RequestedAt.Equal(stamp) {
		t.Fatalf("recovered request/time or exclusion of ambiguous row: %v", err)
	}
	cost := page.Items[0].EstimatedCost
	if cost == nil || !cost.Priced || cost.BillableInputTokens != 100 || cost.OutputUSD != tokenCostUSD(15, 1) {
		t.Fatalf("missing timestamp changed billable tokens on the stock request path: %+v", cost)
	}
	var after []byte
	if err := s.db.QueryRow("SELECT payload FROM requests WHERE sequence=1").Scan(&after); err != nil {
		t.Fatal(err)
	}
	added := append([]byte(`"requested_at":`), recoveryFixtureJSON(t, stamp)...)
	added = append(added, ',')
	// Check non-timestamp bytes independently of where the writer inserted it.
	if bytes.Count(after, added) != 1 || !bytes.Equal(bytes.Replace(after, added, nil, 1), validRaw) {
		t.Fatal("rewrote bytes outside the reconstructed timestamp")
	}
	archive := recoveryFixtureOnlyArchive(t, path, original)
	receipt, err := decodeRecoveryFile(filepath.Join(filepath.Dir(archive), "verified.json"))
	if err != nil || receipt == nil || !receipt.Damaged || receipt.Loss.Invalid["requests"] != 1 ||
		receipt.Loss.Unknown["requests"] || recoveryFixtureInt(t, s.db, "SELECT next_sequence FROM store_state") != 17 {
		t.Fatalf("unverifiable row was silently repaired, or evidence/high-water mark lost: %v", err)
	}
}

// Exercise actual resolver decisions before asking verification to accept
// the book. Each price is encoded as it would be in a saved raw book.
func TestSQLiteSavedPriceLookupDecisionsMustSurviveRecovery(t *testing.T) {
	r := func(input float64) tokenRates { return tokenRates{Input: input} }
	low, high := contextPriceTier{Threshold: 5, tokenRates: r(2)}, contextPriceTier{Threshold: 20, tokenRates: r(3)}
	ordered := modelPrice{tokenRates: r(1), ContextTiers: []contextPriceTier{low, high}}
	reverse := modelPrice{tokenRates: r(1), ContextTiers: []contextPriceTier{high, low}}
	withTier := func(tiers []contextPriceTier) modelPrice {
		return modelPrice{tokenRates: r(1), ServiceTiers: map[string]serviceTierPrice{"flex": {tokenRates: r(1), ContextTiers: tiers}}}
	}
	for _, tc := range []struct {
		name                      string
		prices                    map[string]modelPrice
		query                     string
		onDiskRate, afterSaveRate float64 // -1 is genuinely ambiguous/unpriced
		valid                     bool
	}{
		{"exact-case-preserved", map[string]modelPrice{"MoDeL": {tokenRates: r(1)}, "model-preview": {tokenRates: r(2)}}, "model", 1, 1, true},
		{"padded-key-loses-exact-match", map[string]modelPrice{" model ": {tokenRates: r(1)}, "model-preview": {tokenRates: r(2)}}, "model", -1, 1, false},
		{"equal-schedules", map[string]modelPrice{"model": ordered, "model-preview": ordered}, "model-high", 3, 3, true},
		{"one-unordered-schedule", map[string]modelPrice{"model": reverse}, "model-high", 3, 3, true},
		{"alias-orders-change-fallback", map[string]modelPrice{"model": ordered, "model-preview": reverse}, "model-high", -1, 3, false},
		{"service-alias-orders-change-fallback", map[string]modelPrice{"model": withTier(ordered.ContextTiers), "model-preview": withTier(reverse.ContextTiers)}, "model-high", -1, 3, false},
		{"already-ambiguous-group", map[string]modelPrice{"model": ordered, "model-preview": reverse, "model-low": {tokenRates: r(9)}}, "model-high", -1, -1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			book := emptyModelPriceBook()
			book.Prices = tc.prices
			raw := recoveryFixtureJSON(t, book)
			checkCost := func(b modelPriceBook, rate float64) {
				t.Helper()
				row := storedUsageRecord{ProviderModel: tc.query, ServiceTier: "flex", InputTokens: 100}
				cost := estimateUsageCost(row, newModelPriceResolver(b.Prices, b.SyncSettings))
				if cost.Priced != (rate >= 0) || rate >= 0 && cost.InputUSD != tokenCostUSD(100, rate) {
					t.Fatalf("stock pricing %q=%+v, expected rate %v", tc.query, cost, rate)
				}
			}
			checkCost(book, tc.onDiskRate)
			// Independently obtain the normalized stock writer and reader
			// projection; validation must never write it over the raw input.
			canonical, err := normalizeModelPrices(tc.prices, time.Unix(1, 0).UTC())
			if err != nil {
				t.Fatal(err)
			}
			var serialized map[string]modelPrice
			if err := json.Unmarshal(recoveryFixtureJSON(t, canonical), &serialized); err != nil {
				t.Fatal(err)
			}
			projected := book
			projected.Prices = serialized
			checkCost(projected, tc.afterSaveRate)
			dir := privateOfflineTestDirectory(t)
			path := filepath.Join(dir, "price-identity.sqlite")
			db := recoveryFixtureNew(t, path, false)
			recoveryFixtureExec(t, db, "UPDATE store_state SET prices_json=?", raw)
			recoveryFixtureClose(t, db)
			prepareOfflineRecoveryFixture(t, path)
			before := snapshotRecoveryFiles(t, dir)
			s, err := openUsageStore(path, 30)
			if tc.valid {
				if err != nil {
					t.Fatal(err)
				}
				defer s.Close()
				loaded, err := s.QueryPriceBook()
				if err != nil || recoveryFixtureInt(t, s.db, "SELECT prices_json IS ? FROM store_state", raw) != 1 {
					t.Fatalf("preserved book reload: %v", err)
				}
				checkCost(loaded, tc.onDiskRate)
				return
			}
			if s != nil {
				_ = s.Close()
				t.Fatal("published price settings with a materially different lookup")
			}
			if !errors.Is(err, errCriticalSQLiteState) {
				t.Fatalf("wrong critical refusal: %v", err)
			}
			after := snapshotRecoveryFiles(t, dir)
			delete(after, path+usageLockSuffix)
			delete(after, path+usageOpenGateSuffix)
			assertRecoveryFilesUnchanged(t, before, after)
		})
	}
}
