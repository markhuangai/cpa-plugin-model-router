package main

import (
	"strings"
	"testing"
)

func TestDiagnosticErrorFieldsLogOnlySafeRouteCodeIdentifiers(t *testing.T) {
	for _, tc := range []struct {
		name, code string
		want       bool
	}{
		{"ordinary-route-code", "model_route_targets_exhausted", true},
		{"allowed-identifier-punctuation", "route.retry-2", true},
		{"exact-length-bound", strings.Repeat("a", 64), true},
		{"over-length-bound", strings.Repeat("a", 65), false},
		{"path-shaped", "fixtures/private.sqlite", false},
		{"message-shaped", "retry after closing the fixture", false},
		{"credential-shaped", "sk-SYNTHETIC-FIXTURE-ONLY", false},
		{"empty", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fields := diagnosticErrorFields(statusError{status: 502, code: tc.code, message: "not logged"})
			got, present := fields["error_code"]
			if present != tc.want || present && got != tc.code || fields["status_code"] != 502 {
				t.Fatalf("wrong code admission or status: present=%v, status=%v", present, fields["status_code"])
			}
		})
	}
}
