package main

import (
	"bytes"
	"database/sql"
	"os"
	"testing"
	"time"
)

func TestSQLiteUsageIdentityRequiresReleasedModelStateAndAttribution(t *testing.T) {
	for _, tc := range []struct {
		name, attribution, model, physical, state, explicitState string
		detailOK, aggregateOK                                    bool
	}{
		{"legacy-known-model", attributionRouted, "legacy-model", "", "", "", true, true},
		{"legacy-literal-unknown-model", attributionDirect, "unknown", "", "", "", true, true},
		{"identified-current-model", attributionUnresolved, "fixture/model", "model", "", "", true, true},
		{"unqualified-current-model", attributionDirect, "model", "model", "", "", true, true},
		{"identified-physical-with-empty-provider", attributionDirect, "", "model", "", "", false, true},
		{"identified-physical-with-blank-provider", attributionDirect, " \t", "model", "", "", false, true},
		{"unknown-no-model", attributionUnresolved, "", "", providerModelUnknown, "", true, true},
		{"not-attempted-no-model", attributionRouted, "", "", providerModelNotAttempted, "", true, true},
		{"legacy-model-absent", attributionDirect, "", "", "", "", true, true},
		{"unknown-contradicts-provider-model", attributionDirect, "fixture", "", providerModelUnknown, "", false, false},
		{"not-attempted-contradicts-provider-model", attributionRouted, "unknown", "", providerModelNotAttempted, "", false, false},
		// A minute does not carry the physical-model field. The exact
		// detail can refute that state even if the minute alone cannot.
		{"unknown-contradicts-physical-model", attributionDirect, "", "fixture", providerModelUnknown, "", false, true},
		{"malformed-present-state", attributionRouted, "fixture", "", "unknown_typo", "", false, false},
		{"padded-present-state", attributionDirect, "", "", " unknown ", "", false, false},
		{"explicit-empty-state", attributionDirect, "", "", "", `""`, false, false},
		{"explicit-null-state", attributionDirect, "", "", "", "null", false, false},
		{"padded-attribution", " routed ", "fixture", "", "", "", false, false},
		{"unsupported-attribution", "other", "fixture", "", "", "", false, false},
		{"empty-attribution", "", "fixture", "", "", "", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			row := storedUsageRecord{Sequence: 1, RequestedAt: time.Now().UTC(),
				Attribution: tc.attribution, ProviderModel: tc.model, PhysicalModel: tc.physical, ProviderModelState: tc.state}
			_, aggregate, err := minuteAggregateFor(row)
			if err != nil {
				t.Fatal(err)
			}
			aggregate.usageCounters.add(row)
			wire := func(v any) []byte {
				raw := recoveryFixtureJSON(t, v)
				if tc.explicitState != "" {
					raw = append(raw[:len(raw)-1], `,"provider_model_state":`+tc.explicitState+"}"...)
				}
				return raw
			}
			for _, strict := range []bool{false, true} {
				var decoded storedUsageRecord
				ok := decodeRecoveryRequest(wire(row), &decoded, strict)
				if ok != tc.detailOK {
					t.Fatalf("detail strict=%v accepted=%v, want %v", strict, ok, tc.detailOK)
				}
				var minute minuteAggregate
				if ok := decodeRecoveryAggregate(wire(aggregate), &minute, strict); ok != tc.aggregateOK {
					t.Fatalf("minute strict=%v accepted=%v, want %v", strict, ok, tc.aggregateOK)
				}
			}
		})
	}
}

func TestSQLiteOrdinaryAndImportedModelStatePreservePricing(t *testing.T) {
	for _, tc := range []struct {
		name                   string
		malformed              bool
		model, physical, state string
	}{
		{"released", false, "", "", ""},
		{"coherent-unverified-request-and-minute", true, "unknown", "", "unsupported"},
		{"identified-physical-without-provider", true, "", "unknown", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := emptyImportFixture(t)
			path, db := f.path, f.db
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
				tc.malformed && estimateUsageCost(stockRead, resolver).priceDecision != "no_physical_model" {
				t.Fatal("fixture did not encode the exact stock pricing distinction")
			}
			recoveryFixtureTx(t, db, func(tx *sql.Tx) {
				for _, row := range []storedUsageRecord{priced, unknown, attemptless} {
					recoveryFixturePut(t, tx, row)
				}
				if tc.malformed {
					// Build a matching real key and counter payload. It
					// cannot be rejected merely for aggregate mismatch.
					recoveryFixturePut(t, tx, bad)
				}
				recoveryFixtureExec(t, tx, "UPDATE store_state SET next_sequence=9,prices_json=?", recoveryFixtureJSON(t, book))
			})
			u, snapshot := detachedImportFixture(t, f)
			before := recoveryFixtureFile(t, path)
			id := recoveryFixtureStat(t, path)
			m, err := u.buildImport(t.Context(), snapshot, time.Now().UTC(), u.id, 1)
			if err != nil {
				t.Fatal(err)
			}
			if (m.Skipped["requests"] == 1) != tc.malformed || !bytes.Equal(before, recoveryFixtureFile(t, path)) {
				t.Fatal("wrong omission count or changed source")
			}
			s, err := openUsageStore(m.Destination, 30)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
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
			if !tc.malformed {
				if !os.SameFile(id, recoveryFixtureStat(t, path)) || len(recoveryFixtureArchives(t, path)) != 0 {
					t.Fatal("healthy ordinary open replaced the file")
				}
				return
			}
			if recoveryFixtureInt(t, s.db, "SELECT next_sequence FROM store_state") != 9 ||
				recoveryFixtureInt(t, s.db, "SELECT count(*) FROM minute_aggregates") != 3 {
				t.Fatalf("wrong high-water or retained groups: %v", err)
			}
		})
	}
}
