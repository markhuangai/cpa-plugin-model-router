package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

const routeDisplayOrderSchema = `CREATE TABLE IF NOT EXISTS route_display_order (
	id INTEGER PRIMARY KEY CHECK (id = 1),
	revision INTEGER NOT NULL CHECK (revision > 0),
	aliases_json BLOB NOT NULL
)`

var errRouteOrderConflict = errors.New("route display order changed")

type routeDisplayOrder struct {
	StorageGeneration string   `json:"storage_generation"`
	Revision          int64    `json:"revision"`
	Aliases           []string `json:"aliases"`
}

func (s *usageStore) queryRouteOrder() (order routeDisplayOrder, err error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	h := s.current.Load()
	defer func() { h.noteError(err) }()
	if h == nil || s.db == nil {
		return order, errors.New("usage database is closed")
	}
	order.StorageGeneration = h.id
	var raw []byte
	err = s.db.QueryRow(`SELECT revision, aliases_json FROM route_display_order WHERE id = 1`).Scan(&order.Revision, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		order.Aliases = []string{}
		return order, nil
	}
	if err == nil {
		err = json.Unmarshal(raw, &order.Aliases)
	}
	return order, err
}

func (s *usageStore) saveRouteOrder(order routeDisplayOrder) (err error) {
	raw, err := json.Marshal(order.Aliases)
	if err != nil {
		return err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	h := s.current.Load()
	defer func() { h.noteError(err) }()
	if h == nil || s.db == nil {
		return errors.New("usage database is closed")
	}
	// A reconfigured store may have the same revision in a different database.
	if h.id != order.StorageGeneration {
		return errRouteOrderConflict
	}
	if s.corrupt() {
		return errInvalidSQLiteHistory
	}
	// Do not read the revision before writing. The constraint handles competing
	// initial inserts and the UPDATE predicate handles all later comparisons.
	var result sql.Result
	if order.Revision == 0 {
		result, err = s.db.Exec(`INSERT INTO route_display_order(id, revision, aliases_json) VALUES(1, 1, ?)
			ON CONFLICT(id) DO NOTHING`, raw)
	} else {
		result, err = s.db.Exec(`UPDATE route_display_order SET revision = revision + 1, aliases_json = ?
			WHERE id = 1 AND revision = ?`, raw, order.Revision)
	}
	if err != nil {
		return err
	}
	changed, err := result.RowsAffected()
	if err == nil && changed == 0 {
		return errRouteOrderConflict
	}
	return err
}

func handleRouteOrder(plugin *modelRouterPlugin, request pluginapi.ManagementRequest) pluginapi.ManagementResponse {
	if plugin == nil || plugin.store == nil {
		return modelRouterJSONResponse(http.StatusServiceUnavailable, map[string]string{"error": "storage_unavailable", "message": "Route display order storage is not initialized."})
	}
	var order routeDisplayOrder
	var err error
	switch request.Method {
	case http.MethodGet:
		order, err = plugin.store.queryRouteOrder()
	case http.MethodPut:
		var input struct {
			StorageGeneration string   `json:"storage_generation"`
			Revision          *int64   `json:"revision"`
			Aliases           []string `json:"aliases"`
		}
		if err := decodeManagementJSON(request.Body, maxManagementRequestBytes, &input); err != nil {
			return usageBadRequest(err)
		}
		// Revisions must be exact in the dashboard's JSON number representation.
		if input.StorageGeneration == "" || input.Revision == nil || *input.Revision < 0 || *input.Revision >= 1<<53-1 || input.Aliases == nil {
			return usageBadRequest(errors.New("a storage generation, nonnegative revision and aliases array are required"))
		}
		seen := make(map[string]bool, len(input.Aliases))
		for index, alias := range input.Aliases {
			alias = strings.TrimSpace(alias)
			key := routeKey(alias)
			if key == "" || seen[key] {
				return usageBadRequest(errors.New("route order aliases must be nonempty and unique"))
			}
			seen[key] = true
			input.Aliases[index] = alias
		}
		order = routeDisplayOrder{StorageGeneration: input.StorageGeneration, Revision: *input.Revision, Aliases: input.Aliases}
		err = plugin.store.saveRouteOrder(order)
		order.Revision++
	default:
		return usageMethodNotAllowed(http.MethodGet, http.MethodPut)
	}
	if errors.Is(err, errRouteOrderConflict) {
		return modelRouterJSONResponse(http.StatusConflict, map[string]string{"error": "revision_conflict", "message": "Another session changed the route display order."})
	}
	if err != nil {
		logModelRouterEvent("", "error", "model_router.route_order.storage_failed", diagnosticErrorFields(err))
		return modelRouterJSONResponse(http.StatusInternalServerError, map[string]string{"error": "storage_error", "message": "Route display order storage is unavailable."})
	}
	return modelRouterJSONResponse(http.StatusOK, order)
}
