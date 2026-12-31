package main

import (
	"encoding/json"
	"net/http"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

const testRouteOrderPath = "/v0/management/plugins/model-router/route-order"

func routeOrderRequest(store *usageStore, method, body string) pluginapi.ManagementResponse {
	return handleModelRouterManagement(&modelRouterPlugin{store: store}, pluginapi.ManagementRequest{
		Method: method, Path: testRouteOrderPath, Body: []byte(body),
	})
}

type testRouteOrder struct {
	StorageGeneration string   `json:"storage_generation,omitempty"`
	Revision          int64    `json:"revision"`
	Aliases           []string `json:"aliases"`
}

func requireRouteOrder(t *testing.T, response pluginapi.ManagementResponse, revision int64, aliases ...string) testRouteOrder {
	t.Helper()
	var result testRouteOrder
	if response.StatusCode != http.StatusOK || json.Unmarshal(response.Body, &result) != nil ||
		result.Revision != revision || result.Aliases == nil || !slices.Equal(result.Aliases, aliases) {
		t.Fatalf("route order = %d %s, want revision %d aliases %v", response.StatusCode, response.Body, revision, aliases)
	}
	return result
}

func routeOrderPut(store *usageStore, base testRouteOrder, aliases ...string) pluginapi.ManagementResponse {
	base.Aliases = aliases
	body, _ := json.Marshal(base)
	return routeOrderRequest(store, http.MethodPut, string(body))
}

func TestSQLiteRouteOrderPersistsSeparately(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.db")
	store := openTestUsageStore(t, path)
	initial := requireRouteOrder(t, routeOrderRequest(store, http.MethodGet, ""), 0)
	prefs := defaultDashboardPreferences()
	prefs.RequestPageSize = 25
	prefs.GroupPageSize = 25
	seeded, err := store.SavePreferences(prefs)
	if err != nil {
		t.Fatal(err)
	}
	requireRouteOrder(t, routeOrderPut(store, initial, "translation-CN", "auto"), 1, "translation-CN", "auto")
	if got, err := store.QueryPreferences(); err != nil || !reflect.DeepEqual(got, seeded) {
		t.Fatalf("route ordering changed saved preferences: %#v, err %v", got, err)
	}
	prefs.RequestPageSize = 10
	updated, err := store.SavePreferences(prefs)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store = openTestUsageStore(t, path)
	requireRouteOrder(t, routeOrderRequest(store, http.MethodGet, ""), 1, "translation-CN", "auto")
	if got, err := store.QueryPreferences(); err != nil || !reflect.DeepEqual(got, updated) {
		t.Fatalf("saved preferences were lost: %#v, err %v", got, err)
	}
	other := openTestUsageStore(t, filepath.Join(t.TempDir(), "other.db"))
	requireRouteOrder(t, routeOrderRequest(other, http.MethodGet, ""), 0)
}

func TestSQLiteRouteOrderOpensExistingDatabaseWithoutOrderTable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.db")
	store := openTestUsageStore(t, path)
	prefs := defaultDashboardPreferences()
	prefs.RequestPageSize = 25
	savedPrefs, err := store.SavePreferences(prefs)
	if err != nil {
		t.Fatal(err)
	}
	// Model a current-schema database created before route ordering existed.
	recoveryFixtureExec(t, store.db, `DROP TABLE route_display_order`)
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store = openTestUsageStore(t, path)
	order := requireRouteOrder(t, routeOrderRequest(store, http.MethodGet, ""), 0)
	requireRouteOrder(t, routeOrderPut(store, order, "translation-CN", "auto"), 1, "translation-CN", "auto")
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store = openTestUsageStore(t, path)
	requireRouteOrder(t, routeOrderRequest(store, http.MethodGet, ""), 1, "translation-CN", "auto")
	if got, err := store.QueryPreferences(); err != nil || !reflect.DeepEqual(got, savedPrefs) {
		t.Fatalf("existing preferences did not survive: %#v, err %v", got, err)
	}
}

func TestSQLiteRouteOrderRejectsStaleDatabaseGeneration(t *testing.T) {
	first := openTestUsageStore(t, filepath.Join(t.TempDir(), "a.db"))
	secondPath := filepath.Join(t.TempDir(), "b.db")
	second := openTestUsageStore(t, secondPath)
	a := requireRouteOrder(t, routeOrderRequest(first, http.MethodGet, ""), 0)
	b := requireRouteOrder(t, routeOrderRequest(second, http.MethodGet, ""), 0)
	stale := requireRouteOrder(t, routeOrderPut(first, a, "auto", "translation-CN"), 1, "auto", "translation-CN")
	requireRouteOrder(t, routeOrderPut(second, b, "translation-CN", "auto"), 1, "translation-CN", "auto")
	if err := first.Reconfigure(secondPath); err != nil {
		t.Fatal(err)
	}
	response := routeOrderPut(first, stale, "auto", "translation-CN")
	if response.StatusCode != http.StatusConflict || !strings.Contains(string(response.Body), `"error":"revision_conflict"`) {
		t.Fatalf("write based on the old database = %d %s", response.StatusCode, response.Body)
	}
	current := requireRouteOrder(t, routeOrderRequest(first, http.MethodGet, ""), 1, "translation-CN", "auto")
	if current.StorageGeneration == "" || current.StorageGeneration == stale.StorageGeneration {
		t.Fatal("database switch did not expose a new storage generation")
	}
	requireRouteOrder(t, routeOrderPut(first, current, "auto", "translation-CN"), 2, "auto", "translation-CN")
}

func TestSQLiteRouteOrderConcurrentWriters(t *testing.T) {
	store := openTestUsageStore(t, filepath.Join(t.TempDir(), "usage.db"))
	var order testRouteOrder
	if err := json.Unmarshal(routeOrderRequest(store, http.MethodGet, "").Body, &order); err != nil {
		t.Fatal(err)
	}
	for revision := range 2 {
		start := make(chan struct{})
		results := make(chan pluginapi.ManagementResponse, 2)
		for _, aliases := range [][]string{{"auto", "translation-CN"}, {"translation-CN", "auto"}} {
			go func() {
				<-start
				results <- routeOrderPut(store, order, aliases...)
			}()
		}
		close(start)
		winner, rejected := <-results, <-results
		if rejected.StatusCode == http.StatusOK {
			winner, rejected = rejected, winner
		}
		if winner.StatusCode != http.StatusOK || rejected.StatusCode != http.StatusConflict ||
			!strings.Contains(string(rejected.Body), `"error":"revision_conflict"`) {
			t.Fatalf("revision %d: winner %d %s, rejected %d %s", revision, winner.StatusCode, winner.Body, rejected.StatusCode, rejected.Body)
		}
		current := routeOrderRequest(store, http.MethodGet, "")
		if current.StatusCode != http.StatusOK || string(current.Body) != string(winner.Body) ||
			json.Unmarshal(current.Body, &order) != nil || order.Revision != int64(revision+1) {
			t.Fatalf("revision %d: wrong persisted winner: %d %s versus %s", revision, current.StatusCode, current.Body, winner.Body)
		}
	}
}

func TestSQLiteRouteOrderWriteFailureKeepsLastSave(t *testing.T) {
	store := openTestUsageStore(t, filepath.Join(t.TempDir(), "usage.db"))
	initial := requireRouteOrder(t, routeOrderRequest(store, http.MethodGet, ""), 0)
	saved := requireRouteOrder(t, routeOrderPut(store, initial, "translation-CN", "auto"), 1, "translation-CN", "auto")
	_, err := store.db.Exec(`CREATE TRIGGER abort_route_order BEFORE UPDATE ON route_display_order
		BEGIN SELECT RAISE(ABORT, 'private fixture detail'); END`)
	if err != nil {
		t.Fatal(err)
	}
	response := routeOrderPut(store, saved, "auto", "translation-CN")
	if response.StatusCode != http.StatusInternalServerError || strings.Contains(string(response.Body), "private fixture detail") {
		t.Fatalf("failed save = %d %s", response.StatusCode, response.Body)
	}
	requireRouteOrder(t, routeOrderRequest(store, http.MethodGet, ""), 1, "translation-CN", "auto")
}

func TestSQLiteRouteOrderRejectsInvalidWrites(t *testing.T) {
	store := openTestUsageStore(t, filepath.Join(t.TempDir(), "usage.db"))
	order := requireRouteOrder(t, routeOrderRequest(store, http.MethodGet, ""), 0)
	storage, _ := json.Marshal(order.StorageGeneration)
	prefix := `{"storage_generation":` + string(storage) + `,`
	for _, body := range []string{`{}`, `{"revision":0,"aliases":[]}`, prefix + `"aliases":[]}`, prefix + `"revision":0,"aliases":null}`,
		prefix + `"revision":-1,"aliases":[]}`, prefix + `"revision":0,"aliases":[" "]}`,
		prefix + `"revision":0,"aliases":["auto","AUTO"]}`, prefix + `"revision":9007199254740992,"aliases":[]}`} {
		if response := routeOrderRequest(store, http.MethodPut, body); response.StatusCode != http.StatusBadRequest {
			t.Errorf("PUT %s = %d %s", body, response.StatusCode, response.Body)
		}
	}
	requireRouteOrder(t, routeOrderRequest(store, http.MethodGet, ""), 0)
}
