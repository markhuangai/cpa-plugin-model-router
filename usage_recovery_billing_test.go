package main

import (
	"bytes"
	"encoding/json"
	"errors"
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
				ok := decodeRecoveryRequest(raw, &row, strict)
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
			assertRecoveryFilesUnchanged(t, before, after)
		})
	}
}
