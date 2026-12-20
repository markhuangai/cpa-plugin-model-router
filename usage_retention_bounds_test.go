package main

import (
	"encoding/json"
	"math"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

// Add one complete unsigned nanosecond cycle without calling UnixNano on an
// invalid instant. The result is valid RFC3339 but cannot be bound as int64.
func shiftUsageBoundsByNanoCycle(t time.Time) time.Time {
	return t.Add(time.Duration(math.MaxInt64)).Add(time.Duration(math.MaxInt64)).Add(2 * time.Nanosecond)
}

func TestSQLiteUsageManagementRejectsOverflowedHistoryBounds(t *testing.T) {
	s, _ := newRetentionFixture(t)
	now := time.Now().UTC()
	old := usageRetentionCutoff(now).Add(-time.Hour)
	insertRetentionRecord(t, s, storedUsageRecord{
		RequestedAt: old, Attribution: attributionDirect, ProviderModel: "unpruned-old", TotalTokens: 27,
	}, old)
	if recoveryFixtureInt(t, s.db, `SELECT count(*) FROM requests WHERE requested_at_ns < ?`, usageRetentionCutoff(now).UnixNano()) != 1 {
		t.Fatal("fixture does not contain physically unpruned expired history")
	}

	lower := time.Unix(0, math.MinInt64).UTC()
	upper := time.Unix(0, math.MaxInt64).UTC()
	queryTime := func(v time.Time) []string { return []string{v.Format(time.RFC3339Nano)} }
	for _, tc := range []struct {
		name, field string
		query       url.Values
	}{
		{"wrapped-old-pair", "from", url.Values{
			"from": queryTime(shiftUsageBoundsByNanoCycle(old.Add(-time.Nanosecond))),
			"to":   queryTime(shiftUsageBoundsByNanoCycle(old.Add(time.Nanosecond))),
		}},
		{"out-of-range-upper-only", "to", url.Values{
			"from": queryTime(old), "to": queryTime(upper.Add(time.Nanosecond)),
		}},
		{"out-of-range-lower", "from", url.Values{
			"from": queryTime(lower.Add(-time.Nanosecond)), "to": queryTime(now),
		}},
		{"explicit-zero-is-not-an-omitted-bound", "from", url.Values{
			"from": {"0001-01-01T00:00:00Z"}, "to": queryTime(now),
		}},
	} {
		for _, endpoint := range []string{"/dashboard", "/overview", "/groups", "/requests"} {
			t.Run(tc.name+endpoint, func(t *testing.T) {
				plugin := &modelRouterPlugin{store: s}
				got := handleUsageManagement(plugin, modelRouterUsageBasePath+endpoint, pluginapi.ManagementRequest{Method: http.MethodGet, Query: tc.query})
				var body struct {
					Error   string `json:"error"`
					Message string `json:"message"`
				}
				err := json.Unmarshal(got.Body, &body)
				if err != nil || got.StatusCode != http.StatusBadRequest || body.Error != "invalid_request" ||
					!strings.HasPrefix(body.Message, tc.field+" is outside the supported timestamp range") {
					t.Fatalf("did not reject unrepresentable date: status=%d body=%s err=%v", got.StatusCode, got.Body, err)
				}
			})
		}
	}
}

func TestSQLiteUsageFilterAcceptsExactSignedRangeWithTimeZoneOffsets(t *testing.T) {
	minimum := time.Unix(0, math.MinInt64).UTC()
	maximum := time.Unix(0, math.MaxInt64).UTC()
	got, err := parseUsageFilter(url.Values{
		"from": {minimum.In(time.FixedZone("west", -5*60*60)).Format(time.RFC3339Nano)},
		"to":   {maximum.In(time.FixedZone("east", 9*60*60)).Format(time.RFC3339Nano)},
	})
	if err != nil || !got.From.Equal(minimum) || !got.To.Equal(maximum) || got.From.Location() != time.UTC || got.To.Location() != time.UTC {
		t.Fatalf("valid signed nanosecond bounds changed: %+v, %v", got, err)
	}
}

func TestSQLiteUsageReadFloorPrecedesAllIndexedAndFilteredReads(t *testing.T) {
	s, now := newRetentionFixture(t)
	cutoff := usageRetentionCutoff(now)
	after := cutoff.Add(time.Nanosecond)
	west := time.FixedZone("west", -5*60*60)
	for _, record := range []storedUsageRecord{
		{RequestedAt: cutoff.Add(-time.Nanosecond), ProviderModel: "boundary", TotalTokens: 80},
		{RequestedAt: cutoff, ProviderModel: "boundary", TotalTokens: 4},
		{RequestedAt: after, ProviderModel: "boundary", TotalTokens: 8},
	} {
		insertRetentionRecord(t, s, record, record.RequestedAt)
	}

	groups := &usageGroupOptions{"provider_model", usagePageOptions{"requests", "desc", 0, 10}}
	minimum := time.Unix(0, math.MinInt64)
	maximum := time.Unix(0, math.MaxInt64)
	for _, tc := range []struct {
		name    string
		filter  usageFilter
		options usagePageOptions
		totals  int
		tokens  uint64
		wantSeq uint64 // zero means empty page
	}{
		{"inclusive-floor-exclusive-end", usageFilter{From: minimum, To: after.In(west)}, usagePageOptions{"time", "asc", 0, 1}, 1, 4, 2},
		{"indexed-newest-first", usageFilter{From: minimum, To: maximum}, usagePageOptions{"time", "desc", 0, 1}, 2, 12, 3},
		{"indexed-offset", usageFilter{From: minimum, To: maximum}, usagePageOptions{"time", "asc", 1, 1}, 2, 12, 3},
		{"dimension-filtered-offset", usageFilter{From: minimum, To: maximum, ProviderModel: "boundary"}, usagePageOptions{"time", "asc", 1, 1}, 2, 12, 3},
		{"wholly-expired", usageFilter{From: minimum, To: cutoff.In(west)}, usagePageOptions{"time", "asc", 0, 1}, 0, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := s.queryUsageAt(tc.filter, "minute", groups, &tc.options, now.In(west))
			if err != nil {
				t.Fatal(err)
			}
			if !got.Overview.RetainedSince.Equal(cutoff) || got.Overview.RetainedSince.Location() != time.UTC ||
				got.Overview.Summary.Requests != uint64(tc.totals) || got.Overview.Summary.TotalTokens != tc.tokens || got.Requests.Total != tc.totals {
				t.Fatalf("count/scan ignored the UTC floor: %+v", got)
			}
			if tc.wantSeq != 0 && (len(got.Requests.Items) != 1 || got.Requests.Items[0].Sequence != tc.wantSeq ||
				len(got.Groups.Items) != 1 || got.Groups.Items[0].Requests != uint64(tc.totals)) {
				t.Fatalf("page/group was not restricted to retained history: %+v", got)
			}
			if tc.wantSeq == 0 && (len(got.Requests.Items) != 0 || got.Groups.Total != 0) {
				t.Fatalf("empty half-open past window unexpectedly exposed history: %+v", got)
			}
		})
	}

	// Direct Go calls bypass management parsing, so independently reject
	// unchecked bounds before compiling any SQLite time predicates.
	opts := usagePageOptions{"time", "asc", 0, 1}
	for _, filter := range []usageFilter{
		{From: shiftUsageBoundsByNanoCycle(cutoff.Add(-2 * time.Nanosecond)), To: shiftUsageBoundsByNanoCycle(cutoff)},
		{From: cutoff, To: maximum.Add(time.Nanosecond)},
		{From: minimum.Add(-time.Nanosecond)},
	} {
		got, err := s.queryUsageAt(filter, "", nil, &opts, now)
		if err == nil || got.Requests.Total != 0 || len(got.Requests.Items) != 0 {
			t.Fatalf("direct query compiled overflowing bounds: %+v, %v", got, err)
		}
	}
	if recoveryFixtureInt(t, s.db, `SELECT count(*) FROM requests`) != 3 {
		t.Fatal("read test pruned or mutated its fixture")
	}
}
