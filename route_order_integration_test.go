//go:build integration

package main

import (
	"database/sql"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestRouteOrderDashboardWithCLIProxyAPI(t *testing.T) {
	if os.Getenv("MODEL_ROUTER_BROWSER_TEST") != "1" {
		t.Skip("set MODEL_ROUTER_BROWSER_TEST=1 to exercise display order with Chromium")
	}
	fixture := newRoutingFixture(t, `
      priority: 0
      routes:
        - alias: auto
          strategy: priority
          cooldown_seconds: 7
          targets: [{provider: openai-compatible-west, model: shared, weight: 1}]
        - alias: translation-CN
          strategy: priority
          cooldown_seconds: 1
          targets: [{provider: openai-compatible-east, model: free, weight: 1}, {provider: openai-compatible-west, model: luna, weight: 1}]
        - alias: extra
          strategy: priority
          cooldown_seconds: 13
          targets: [{provider: openai-compatible-west, model: shared, weight: 1}]
`)
	checkRouting := func() {
		t.Helper()
		before := len(fixture.calls())
		status, body := postSmokeChatResponse(t, fixture.baseURL, "translation-CN", false)
		if got := fixture.calls()[before:]; status != http.StatusOK || !strings.Contains(body, `"model":"translation-CN"`) ||
			!slices.Equal(got, []string{"east/free", "west/luna"}) {
			t.Fatalf("translation-CN: status %d, attempts %v, want free then luna", status, got)
		}
	}
	checkRouting()
	beforeOrder := len(fixture.calls())
	// Let the fixture's one-second cooldown expire before testing the same request again.
	time.Sleep(time.Second)

	path := filepath.Join(filepath.Dir(fixture.config), "plugins", defaultDataFileName)
	db, err := sql.Open("sqlite3", sqliteDSN(path, "WAL"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	// Fail the third move from this tab only after the preceding move commits.
	if _, err := db.Exec(`CREATE TRIGGER fixture_route_order_failure BEFORE UPDATE ON route_display_order
		WHEN OLD.revision = 3 AND json_extract(NEW.aliases_json, '$[0]') = 'auto'
		BEGIN SELECT RAISE(ABORT, 'fixture route order write failed'); END`); err != nil {
		t.Fatal(err)
	}
	// FAIL preserves the marker insert but rejects the order update once.
	if _, err := db.Exec(`CREATE TABLE fixture_cleanup_rejected (id INTEGER PRIMARY KEY);
		CREATE TRIGGER fixture_reject_first_cleanup BEFORE UPDATE ON route_display_order
		WHEN EXISTS (SELECT 1 FROM json_each(OLD.aliases_json) WHERE value = 'translation-CN')
		AND NOT EXISTS (SELECT 1 FROM json_each(NEW.aliases_json) WHERE value = 'translation-CN')
		AND NOT EXISTS (SELECT 1 FROM fixture_cleanup_rejected)
		BEGIN
			INSERT INTO fixture_cleanup_rejected VALUES (1);
			SELECT RAISE(FAIL, 'fixture rejects first cleanup');
		END`); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("node", "--test", "--test-name-pattern=route display order", "tests/e2e/dashboard.test.mjs")
	cmd.Env = append(os.Environ(), "DASHBOARD_URL="+fixture.baseURL+modelRouterDashboardPath,
		"DASHBOARD_MANAGEMENT_KEY=local-management-key", "DASHBOARD_E2E_ALLOW_MUTATIONS=1", "MODEL_ROUTER_ORDER_TEST=1")
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("route order browser suite: %v\n%s", err, output)
	} else {
		t.Logf("%s", output)
	}
	if got := fixture.calls()[beforeOrder:]; !slices.Equal(got, []string{"east/free", "west/luna"}) {
		t.Fatalf("after display-only save and before config save: attempts %v, want free then luna", got)
	}
	for _, tc := range []struct{ name, first, second, group string }{
		{"prefixed-first", "alpha", `\uFEFFalpha`, ""},
		{"prefixed-second", "alpha", `\uFEFFalpha`, ""},
		{"prefixed-group", "alpha", `\uFEFFalpha`, `\uFEFFalpha`},
		{"padded-group", "alpha", ` padded-child `, ` padded-child `},
		{"unicode-first", "\uA7CBroute", "\u0264route", ""},
		{"unicode-second", "\uA7CBroute", "\u0264route", ""},
		{"unicode-exact-picker", "\uA7CBroute", "\u0264route", "\u0264route"},
		{"unicode-padded-picker", "\uA7CBroute", "\u0264route", " \u0264route "},
		{"unicode-unmatched-picker", "\uA7CBroute", "\u0264route", "\u0264ROUTE"},
		{"unique-unmatched-picker", "alpha", "child", "CHILD"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if routeKey(tc.first) == routeKey(tc.second) {
				t.Skip("these aliases are no longer distinct under this Go version")
			}
			routeName, target, parent := "", "shared", ""
			if tc.group != "" {
				routeName, target = "parent-route", "luna"
				parent = `
        - alias: parent-route
          strategy: priority
          cooldown_seconds: 7
          targets: [{group: "` + tc.group + `", weight: 1}]
`
			}
			aliasFixture := newRoutingFixture(t, `
      priority: 0
      routes:
        - alias: "`+tc.first+`"
          strategy: priority
          cooldown_seconds: 7
          targets: [{provider: openai-compatible-west, model: shared, weight: 1}]
        - alias: "`+tc.second+`"
          strategy: priority
          cooldown_seconds: 13
          targets: [{provider: openai-compatible-west, model: `+target+`, weight: 1}]
`+parent)
			checkRoute := func() {
				t.Helper()
				before := len(aliasFixture.calls())
				status, body := postSmokeChatResponse(t, aliasFixture.baseURL, routeName, false)
				if got := aliasFixture.calls()[before:]; status != http.StatusOK || !strings.Contains(body, `"model":"`+routeName+`"`) ||
					!slices.Equal(got, []string{"west/luna"}) {
					t.Fatalf("%s: status %d, attempts %v, want west/luna", routeName, status, got)
				}
			}
			if routeName != "" {
				checkRoute()
			}
			cmd := exec.Command("node", "--test", "--test-name-pattern=^route display keeps distinct saved aliases", "tests/e2e/dashboard.test.mjs")
			cmd.Env = append(os.Environ(), "DASHBOARD_URL="+aliasFixture.baseURL+modelRouterDashboardPath,
				"DASHBOARD_MANAGEMENT_KEY=local-management-key", "DASHBOARD_E2E_ALLOW_MUTATIONS=1", "MODEL_ROUTER_ORDER_ALIAS_TEST="+tc.name)
			if output, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("saved alias browser case: %v\n%s", err, output)
			} else {
				t.Logf("%s", output)
			}
			if routeName != "" {
				checkRoute()
			}
		})
	}
}
