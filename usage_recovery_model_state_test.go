package main

import (
	"database/sql"
	"testing"
	"time"
)

func TestSQLiteUsageIdentityRequiresReleasedModelStateAndAttribution(t *testing.T) {
	for _, tc := range []struct {
		name, attribution, model, physical, state, explicitState string
		detailOK                                                 bool
	}{
		{"legacy-known-model", attributionRouted, "legacy-model", "", "", "", true},
		{"legacy-literal-unknown-model", attributionDirect, "unknown", "", "", "", true},
		{"identified-current-model", attributionUnresolved, "fixture/model", "model", "", "", true},
		{"unqualified-current-model", attributionDirect, "model", "model", "", "", true},
		{"identified-physical-with-empty-provider", attributionDirect, "", "model", "", "", false},
		{"identified-physical-with-blank-provider", attributionDirect, " \t", "model", "", "", false},
		{"unknown-no-model", attributionUnresolved, "", "", providerModelUnknown, "", true},
		{"not-attempted-no-model", attributionRouted, "", "", providerModelNotAttempted, "", true},
		{"legacy-model-absent", attributionDirect, "", "", "", "", true},
		{"unknown-contradicts-provider-model", attributionDirect, "fixture", "", providerModelUnknown, "", false},
		{"not-attempted-contradicts-provider-model", attributionRouted, "unknown", "", providerModelNotAttempted, "", false},
		{"unknown-contradicts-physical-model", attributionDirect, "", "fixture", providerModelUnknown, "", false},
		{"malformed-present-state", attributionRouted, "fixture", "", "unknown_typo", "", false},
		{"padded-present-state", attributionDirect, "", "", " unknown ", "", false},
		{"explicit-empty-state", attributionDirect, "", "", "", `""`, false},
		{"explicit-null-state", attributionDirect, "", "", "", "null", false},
		{"padded-attribution", " routed ", "fixture", "", "", "", false},
		{"unsupported-attribution", "other", "fixture", "", "", "", false},
		{"empty-attribution", "", "fixture", "", "", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			row := storedUsageRecord{Sequence: 1, RequestedAt: time.Now().UTC(),
				Attribution: tc.attribution, ProviderModel: tc.model, PhysicalModel: tc.physical, ProviderModelState: tc.state}
			raw := recoveryFixtureJSON(t, row)
			if tc.explicitState != "" {
				raw = append(raw[:len(raw)-1], `,"provider_model_state":`+tc.explicitState+"}"...)
			}
			var decoded storedUsageRecord
			if ok := decodeRecoveryRequest(raw, &decoded); ok != tc.detailOK {
				t.Fatalf("detail accepted=%v, want %v", ok, tc.detailOK)
			}
		})
	}
}

func TestSQLiteOrdinaryAndImportedModelStatePreservePricing(t *testing.T) {
	for _, tc := range []struct {
		name                   string
		wantSkipped            int64
		model, physical, state string
	}{
		{"released", 0, "", "", ""},
		{"unrecognized-model-state", 1, "unknown", "", "unsupported"},
		{"identified-physical-without-provider", 1, "", "unknown", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := emptyImportFixture(t)
			stamp := time.Now().UTC().Add(-time.Hour).Truncate(time.Minute)
			// Historical known model literally named "unknown": no state
			// or physical model was encoded and real pricing must survive.
			priced := storedUsageRecord{Sequence: 1, RequestedAt: stamp, Attribution: attributionRouted,
				RouterModel: "fixture-route", ProviderModel: "unknown", InputTokens: 100, TotalTokens: 100}
			unknown := storedUsageRecord{Sequence: 2, RequestedAt: stamp.Add(time.Second), Attribution: attributionUnresolved,
				ProviderModelState: providerModelUnknown}
			attemptless := storedUsageRecord{Sequence: 3, RequestedAt: stamp.Add(2 * time.Second), Attribution: attributionRouted,
				RouterModel: "fixture-no-attempt", ProviderModelState: providerModelNotAttempted}
			book := emptyModelPriceBook()
			book.Prices["unknown"] = modelPrice{tokenRates: tokenRates{Input: 2}}
			bad := priced
			bad.Sequence, bad.RequestedAt = 4, stamp.Add(3*time.Second)
			bad.ProviderModel, bad.PhysicalModel, bad.ProviderModelState = tc.model, tc.physical, tc.state
			resolver := newModelPriceResolver(book.Prices, book.SyncSettings)
			stockRead := bad
			stockRead.recoverProviderModel()
			if !estimateUsageCost(priced, resolver).Priced ||
				tc.wantSkipped > 0 && estimateUsageCost(stockRead, resolver).priceDecision != "no_physical_model" {
				t.Fatal("fixture did not encode the exact stock pricing distinction")
			}
			recoveryFixtureTx(t, f.db, func(tx *sql.Tx) {
				for _, row := range []storedUsageRecord{priced, unknown, attemptless} {
					recoveryFixturePut(t, tx, row)
				}
				if tc.wantSkipped > 0 {
					recoveryFixturePut(t, tx, bad)
				}
				recoveryFixtureExec(t, tx, "UPDATE store_state SET next_sequence=9,prices_json=?", recoveryFixtureJSON(t, book))
			})
			plugin := f.migrate(t)
			if plugin.history.skipped != tc.wantSkipped {
				t.Fatal("wrong omission count", plugin.history.skipped)
			}
			s := plugin.store
			page, err := s.Requests(usageFilter{}, "time", "asc", 0, 10)
			if err != nil || page.Total != 3 || len(page.Items) != 3 ||
				page.Items[0].ProviderModel != "unknown" || page.Items[0].ProviderModelState != "" ||
				page.Items[0].EstimatedCost == nil || !page.Items[0].EstimatedCost.Priced ||
				page.Items[0].EstimatedCost.InputUSD != tokenCostUSD(100, 2) ||
				page.Items[1].ProviderModelState != providerModelUnknown || page.Items[2].ProviderModelState != providerModelNotAttempted {
				t.Fatalf("real dashboard request results lost a model, its pricing or its explicit no-model state: %+v, %v", page, err)
			}
			overview, err := s.Overview(usageFilter{}, "hour")
			foundRoute := false
			for _, model := range overview.RouterModels {
				foundRoute = foundRoute || model.Model == "fixture-route" && model.Attribution == attributionRouted && model.Requests == 1
			}
			if err != nil || !foundRoute {
				t.Fatalf("released routed metric did not preserve the known-model request: %v", err)
			}
			if recoveryFixtureInt(t, s.db, "SELECT next_sequence FROM store_state") != 9 ||
				recoveryFixtureInt(t, s.db, "SELECT count(*) FROM requests") != 3 {
				t.Fatalf("wrong high-water or retained requests: %v", err)
			}
		})
	}
}
