package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func openWithSavedSetting(t *testing.T, column string, value any, valid bool) *usageStore {
	t.Helper()
	dir := privateOfflineTestDirectory(t)
	path := filepath.Join(dir, "settings.db")
	db := recoveryFixtureNew(t, path, false)
	recoveryFixtureExec(t, db, "UPDATE store_state SET "+column+"=? WHERE id=1", value)
	recoveryFixtureClose(t, db)
	before := snapshotRecoveryFiles(t, dir)
	s, err := openUsageStore(path, 30)
	if s != nil {
		t.Cleanup(func() {
			if err := s.Close(); err != nil {
				t.Error(err)
			}
		})
	}
	if valid {
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	if s != nil || !errors.Is(err, errCriticalSQLiteState) {
		t.Fatalf("expected refusal of invalid %s: %v", column, err)
	}
	after := snapshotRecoveryFiles(t, dir)
	delete(after, path+usageLockSuffix)
	assertRecoveryFilesUnchanged(t, before, after)
	return nil
}

func TestSQLitePriceRevisionDoesNotInferZeroFromJSON(t *testing.T) {
	for _, tc := range []struct {
		name  string
		value any
		valid bool
	}{
		{"unset-sql-null", nil, true},
		{"unset-empty-text", "", true},
		{"unset-empty-blob", []byte{}, true},
		{"explicit-zero", []byte(`{"schema_version":1,"revision":0,"prices":{},"sync_settings":{}}`), true},
		{"unsupported-schema-zero", `{"schema_version":0,"revision":0,"prices":{},"sync_settings":{}}`, false},
		{"explicit-null", `{"schema_version":1,"revision":null,"prices":{},"sync_settings":{}}`, false},
		{"missing-from-object", `{"schema_version":1,"prices":{},"sync_settings":{}}`, false},
		{"wrong-type", `{"schema_version":1,"revision":"0","prices":{},"sync_settings":{}}`, false},
		{"duplicate", `{"schema_version":1,"revision":0,"revision":1,"prices":{},"sync_settings":{}}`, false},
		{"case-alias", `{"schema_version":1,"revision":0,"REVISION":null,"prices":{},"sync_settings":{}}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {

			s := openWithSavedSetting(t, "prices_json", tc.value, tc.valid)
			if s != nil {
				if recoveryFixtureInt(t, s.db, "SELECT prices_json IS ? FROM store_state WHERE id=1", tc.value) != 1 {
					t.Fatal("empty or explicit price representation changed across recovery")
				}
				book, err := s.QueryPriceBook()
				if err != nil || book.Revision != 0 {
					t.Fatalf("unset or explicit zero changed: %v", err)
				}
				return
			}
		})
	}
}

func TestSQLiteSavedPriceInputsNeverDefaultToFree(t *testing.T) {
	const zeroRates = `"input":0,"output":0,"cache_read":0,"cache_creation":0`
	for _, tc := range []struct {
		name, prices, sync string
		valid              bool
	}{
		{"explicit-free-nullable-overrides", `{"fixture":{"cache_creation_5m":null,` + zeroRates +
			`,"context_tiers":[{"threshold":10,` + zeroRates + `}],"service_tiers":{"flex":{"cache_creation_1h":null,` + zeroRates +
			`,"context_tiers":null}}}}`, `{"provider_priority":null,"mappings":null}`, true},
		{"null-prices-map", `null`, `{}`, false},
		{"null-model", `{"fixture":null}`, `{}`, false},
		{"nonobject-model", `{"fixture":[]}`, `{}`, false},
		{"missing-rate", `{"fixture":{"input":0,"output":0,"cache_read":0}}`, `{}`, false},
		{"null-rate", `{"fixture":{"input":0,"output":0,"cache_read":0,"cache_creation":null}}`, `{}`, false},
		{"wrong-rate-type", `{"fixture":{"input":"0","output":0,"cache_read":0,"cache_creation":0}}`, `{}`, false},
		{"null-accounting-override", `{"fixture":{` + zeroRates + `,"accounting_mode":null}}`, `{}`, false},
		{"empty-accounting-override", `{"fixture":{` + zeroRates + `,"accounting_mode":""}}`, `{}`, false},
		{"null-context-tier", `{"fixture":{` + zeroRates + `,"context_tiers":[null]}}`, `{}`, false},
		{"missing-tier-threshold", `{"fixture":{` + zeroRates + `,"context_tiers":[{` + zeroRates + `}]}}`, `{}`, false},
		{"null-service-tier", `{"fixture":{` + zeroRates + `,"service_tiers":{"flex":null}}}`, `{}`, false},
		{"missing-service-rate", `{"fixture":{` + zeroRates + `,"service_tiers":{"flex":{"input":0}}}}`, `{}`, false},
		{"null-sync-settings", `{}`, `null`, false},
		{"nonobject-sync-settings", `{}`, `[]`, false},
		{"null-sync-list-entry", `{}`, `{"provider_priority":[null]}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := []byte(`{"schema_version":1,"revision":10,"prices":` + tc.prices + `,"sync_settings":` + tc.sync + `,"last_sync":null}`)

			s := openWithSavedSetting(t, "prices_json", raw, tc.valid)
			if s != nil {
				book, err := s.QueryPriceBook()
				price, exists := book.Prices["fixture"]
				if err != nil || book.Revision != 10 || !exists || price.Input != 0 || price.CacheCreation5m != nil ||
					len(price.ContextTiers) != 1 || len(price.ServiceTiers) != 1 ||
					recoveryFixtureInt(t, s.db, "SELECT prices_json IS ? FROM store_state", raw) != 1 {
					t.Fatalf("legitimate price configuration did not survive exactly: %v", err)
				}
				return
			}
		})
	}
}

func TestSQLiteSavedBillingSelectorsMustMatchReleasedWriter(t *testing.T) {
	for _, tc := range []struct {
		name, mode, tier string
		valid            bool
	}{
		{"canonical-overrides", accountingModeInputIncludesCache, "flex", true},
		{"canonical-cache-exclusive-override", accountingModeInputExcludesCache, "flex", true},
		{"mode-trailing-space", accountingModeInputIncludesCache + " ", "flex", false},
		{"mode-whitespace-instead-of-unset", " ", "flex", false},
		{"tier-case", accountingModeInputIncludesCache, "Flex", false},
		{"tier-surrounding-space", accountingModeInputIncludesCache, " flex ", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := []byte(fmt.Sprintf(`{"schema_version":1,"revision":7,"prices":{"fixture":{"input":1,"output":0,"cache_read":0,"cache_creation":0,"cache_creation_5m":null,"accounting_mode":%q,"service_tiers":{%q:{"input":2,"output":0,"cache_read":0,"cache_creation":0,"cache_creation_1h":null,"context_tiers":null}}}},"sync_settings":{}}`, tc.mode, tc.tier))

			s := openWithSavedSetting(t, "prices_json", raw, tc.valid)
			if s != nil {
				book, err := s.QueryPriceBook()
				if err != nil {
					t.Fatal(err)
				}
				cost := estimateUsageCost(storedUsageRecord{
					ProviderModel: "fixture", InputTokens: 100, CacheReadTokens: 20, ServiceTier: " FLEX ",
					AccountingMode: accountingModeInputExcludesCache,
				}, newModelPriceResolver(book.Prices, book.SyncSettings))
				wantInput := uint64(80)
				if tc.mode == accountingModeInputExcludesCache {
					wantInput = 100
				}
				if !cost.Priced || cost.AccountingMode != tc.mode || cost.PriceServiceTier != "flex" ||
					cost.BillableInputTokens != wantInput || cost.InputUSD != tokenCostUSD(wantInput, 2) ||
					recoveryFixtureInt(t, s.db, "SELECT prices_json IS ? FROM store_state", raw) != 1 {
					t.Fatal("canonical accounting mode, tier-specific rate or optional override bytes changed")
				}
				return
			}
		})
	}
}

func TestSQLiteRecoveredPriceOwnershipSurvivesStockSaveAndSync(t *testing.T) {
	for _, tc := range []struct {
		name, sourceMember string
		valid, catalog     bool
	}{
		{"canonical-catalog-price", `,"source":"models.dev"`, true, true},
		{"canonical-manual-price", `,"source":"manual"`, true, false},
		{"legacy-source-omitted", "", true, false},
		{"padded-catalog-price", `,"source":" models.dev "`, false, false},
		{"padded-manual-price", `,"source":" manual "`, false, false},
		{"case-variant-catalog-price", `,"source":"Models.Dev"`, false, false},
		{"null-price-source", `,"source":null`, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// A real nonempty tier makes the stored and re-saved
			// billing schedules structurally identical; this isolates
			// only the source-label branch of the stock no-op save.
			raw := []byte(`{"schema_version":1,"revision":17,"prices":{"fixture":{"input":1,"output":0,"cache_read":0,"cache_creation":0,"service_tiers":{"flex":{"input":2,"output":0,"cache_read":0,"cache_creation":0}}` +
				tc.sourceMember + `}},"sync_settings":{}}`)

			s := openWithSavedSetting(t, "prices_json", raw, tc.valid)
			editAndSync := func(store *usageStore, wantCatalog bool) {
				t.Helper()
				book, err := store.QueryPriceBook()
				if err != nil {
					t.Fatal(err)
				}
				// An unchanged dashboard save keeps source ownership
				// only if the original label is exactly models.dev.
				saved, err := store.SavePriceBook(saveModelPricesRequest{Revision: book.Revision, Prices: book.Prices, SyncSettings: book.SyncSettings}, time.Now().UTC())
				wantSource, wantRate := priceSourceManual, float64(1)
				var updated, skipped int
				skipped = 1
				if wantCatalog {
					wantSource, wantRate, updated, skipped = priceSourceModelsDev, 4, 1, 0
				}
				if err != nil || saved.Prices["fixture"].Source != wantSource || saved.Prices["fixture"].Input != 1 {
					t.Fatalf("unchanged dashboard save diverged from the stock source selector: %+v, %v", saved, err)
				}
				// Apply an already supplied local synthetic catalog
				// record, not a network request to a pricing service.
				synced, err := store.ApplyPriceSync(map[string]modelPrice{
					"fixture": {tokenRates: tokenRates{Input: 4}, Source: priceSourceModelsDev},
				}, saved.SyncSettings, priceSyncMetadata{Source: priceSourceModelsDev}, saved.Revision)
				if err != nil || synced.LastSync == nil || synced.LastSync.Updated != updated || synced.LastSync.SkippedManual != skipped ||
					synced.Prices["fixture"].Source != wantSource || synced.Prices["fixture"].Input != wantRate {
					t.Fatalf("stock catalog synchronization did not preserve the saved ownership: %+v, %v", synced, err)
				}
			}
			if s != nil {
				if recoveryFixtureInt(t, s.db, "SELECT prices_json IS ? FROM store_state", raw) != 1 {
					t.Fatal("successful recovery rewrote the price source bytes")
				}
				editAndSync(s, tc.catalog)
				return
			}
			if tc.name == "padded-catalog-price" {
				// Independent synthetic witness: bypass recovery in
				// an already open disposable store to demonstrate the
				// unchanged live consumer accepts but misclassifies
				// the padded label, unlike the canonical control.
				witness, err := openUsageStore(filepath.Join(t.TempDir(), "live-witness.sqlite"), 30)
				if err != nil {
					t.Fatal(err)
				}
				defer witness.Close()
				recoveryFixtureExec(t, witness.db, "UPDATE store_state SET prices_json=?", raw)
				editAndSync(witness, false)
			}
		})
	}
}

func TestSQLiteGroupingVersionRequiresTypedPresentValue(t *testing.T) {
	for _, tc := range []struct {
		name, field, dimension string
	}{
		{"absent-legacy", "", "router_model"},
		{"explicit-zero", `,"grouping_version":0`, "router_model"},
		{"released-one", `,"grouping_version":1`, "provider_model"},
		{"null", `,"grouping_version":null`, ""},
		{"mistyped", `,"grouping_version":"1"`, ""},
		{"duplicate", `,"grouping_version":1,"grouping_version":1`, ""},
		{"case-alias", `,"GROUPING_VERSION":1`, ""},
		{"unsupported", `,"grouping_version":2`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			value := []byte(`{"request_page_size":23,"group_dimension":"provider_model"` + tc.field + `}`)

			s := openWithSavedSetting(t, "preferences_json", value, tc.dimension != "")
			if s != nil {
				prefs, err := s.QueryPreferences()
				if err != nil || prefs.GroupDimension != tc.dimension || prefs.RequestPageSize != 23 ||
					recoveryFixtureInt(t, s.db, "SELECT preferences_json IS ? FROM store_state", value) != 1 {
					t.Fatalf("the grouping convention or exact stored preference changed: %v", err)
				}
				return
			}
		})
	}
}

func TestSQLiteSavedPreferencesRequireRecognizedTypedScalars(t *testing.T) {
	for _, tc := range []struct {
		name, value string
		valid       bool
	}{
		{"absent-legacy-fields", `{"request_page_size":23}`, true},
		{"both-page-sizes-absent", `{"time_range":"7d"}`, true},
		{"explicit-page-size-limits", `{"request_page_size":1,"group_page_size":500}`, true},
		{"known-nondefault-enums-and-nullable-lists", `{"request_page_size":23,"group_page_size":31,"time_range":"custom","granularity":"minute","request_sort":"latency","request_order":"asc","group_dimension":"source","group_sort":"failed_requests","group_order":"asc","custom_from":"2026-08-19T09:00:00","hidden_request_columns":null,"hidden_group_columns":null,"hidden_token_series":null}`, true},
		{"exact-unordered-set-lists", `{"hidden_request_columns":["source","api_key","source"],"hidden_group_columns":["source","key"],"hidden_token_series":["reasoning","input"]}`, true},
		{"explicit-empty-lists", `{"hidden_request_columns":[],"hidden_group_columns":[],"hidden_token_series":[]}`, true},
		{"padded-hidden-request-column", `{"hidden_request_columns":[" source "]}`, false},
		{"padded-hidden-group-column", `{"hidden_group_columns":[" key "]}`, false},
		{"padded-hidden-token-series", `{"hidden_token_series":[" input "]}`, false},
		{"explicit-zero-request-page-size", `{"request_page_size":0}`, false},
		{"explicit-zero-group-page-size", `{"group_page_size":0}`, false},
		{"out-of-range-present-size", `{"group_page_size":501}`, false},
		{"null-integer", `{"request_page_size":null}`, false},
		{"null-enum", `{"time_range":null}`, false},
		{"null-optional-scalar", `{"custom_to":null}`, false},
		{"wrong-optional-scalar-type", `{"custom_from":23}`, false},
		{"wrong-enum-type", `{"granularity":true}`, false},
		{"wrong-list-element-type", `{"hidden_token_series":[null]}`, false},
		{"empty-present-enum", `{"group_order":""}`, false},
		{"unknown-time-range", `{"time_range":"99m"}`, false},
		{"unknown-granularity", `{"granularity":"second"}`, false},
		{"unknown-request-sort", `{"request_sort":"private_column"}`, false},
		{"unknown-request-order", `{"request_order":"sideways"}`, false},
		{"unknown-dimension", `{"group_dimension":"not_a_dimension"}`, false},
		{"unknown-group-sort", `{"group_sort":"not_a_sort"}`, false},
		{"unknown-group-order", `{"group_order":"sideways"}`, false},
		{"noncanonical-enum", `{"request_order":" ASC "}`, false},
		{"duplicate-scalar", `{"request_order":"desc","request_order":"desc"}`, false},
		{"case-alias", `{"request_order":"desc","REQUEST_ORDER":"desc"}`, false},
		{"unknown-scalar", `{"unrecognized_preference":23}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := []byte(tc.value)

			s := openWithSavedSetting(t, "preferences_json", raw, tc.valid)
			if s != nil {
				prefs, err := s.QueryPreferences()
				want := defaultDashboardPreferences()
				if e := json.Unmarshal(raw, &want); e != nil {
					t.Fatal(e)
				}
				if err != nil || prefs.RequestPageSize != want.RequestPageSize || prefs.GroupPageSize != want.GroupPageSize ||
					!slices.Equal(prefs.HiddenRequestColumns, want.HiddenRequestColumns) || !slices.Equal(prefs.HiddenGroupColumns, want.HiddenGroupColumns) ||
					!slices.Equal(prefs.HiddenTokenSeries, want.HiddenTokenSeries) || (prefs.HiddenGroupColumns == nil) != (want.HiddenGroupColumns == nil) ||
					recoveryFixtureInt(t, s.db, "SELECT preferences_json IS ? FROM store_state", raw) != 1 {
					t.Fatalf("verified preference bytes or semantics changed: %v", err)
				}
				return
			}
		})
	}
}
