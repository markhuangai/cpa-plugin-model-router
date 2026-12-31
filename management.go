package main

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	"gopkg.in/yaml.v3"
)

const (
	modelRouterDashboardPath  = "/v0/resource/plugins/" + pluginID + "/config"
	modelRouterManagementPath = "/v0/management/plugins/" + pluginID
	modelRouterValidationPath = modelRouterManagementPath + "/validate"
	modelRouterUsageBasePath  = modelRouterManagementPath + "/usage"
	maxManagementRequestBytes = 1 << 20
)

type managementRPCRequest struct {
	pluginapi.ManagementRequest
	HostCallbackID string `json:"host_callback_id,omitempty"`
}

type managementRegistrationResponse struct {
	Routes    []managementRoute `json:"routes,omitempty"`
	Resources []resourceRoute   `json:"resources,omitempty"`
}

type managementRoute struct {
	Method      string `json:"Method"`
	Path        string `json:"Path"`
	Description string `json:"Description,omitempty"`
}

type resourceRoute struct {
	Path        string `json:"Path"`
	Menu        string `json:"Menu"`
	Description string `json:"Description"`
}

type modelRouterValidationRequest struct {
	Enabled *bool            `json:"enabled"`
	Routes  []modelRouteYAML `json:"routes"`
}

func modelRouterManagementRegistration() managementRegistrationResponse {
	return managementRegistrationResponse{
		Routes: []managementRoute{
			{Method: http.MethodPost, Path: "/plugins/" + pluginID + "/validate", Description: "Validate Model Router configuration before saving it."},
			{Method: http.MethodGet, Path: "/plugins/" + pluginID + "/catalog", Description: "Read registered CPA provider and model pairs."},
			{Method: http.MethodGet, Path: "/plugins/" + pluginID + "/route-order", Description: "Read Configuration display order."},
			{Method: http.MethodPut, Path: "/plugins/" + pluginID + "/route-order", Description: "Persist revision-protected Configuration display order."},
			{Method: http.MethodGet, Path: "/plugins/" + pluginID + "/activity", Description: "List live or historical routing activity."},
			{Method: http.MethodGet, Path: "/plugins/" + pluginID + "/activity/detail", Description: "Read a routing timeline with linked usage."},
			{Method: http.MethodGet, Path: "/plugins/" + pluginID + "/usage/status", Description: "Read tracking, migration and editing status."},
			{Method: http.MethodPost, Path: "/plugins/" + pluginID + "/usage/recover", Description: "Recover saved settings with empty history after legacy owner verification fails."},
			{Method: http.MethodGet, Path: "/plugins/" + pluginID + "/usage/dashboard", Description: "Read usage summaries and both tables from one snapshot."},
			{Method: http.MethodGet, Path: "/plugins/" + pluginID + "/usage/overview", Description: "Read usage summaries, trends, costs, and model breakdowns."},
			{Method: http.MethodGet, Path: "/plugins/" + pluginID + "/usage/groups", Description: "Read paginated usage dimension groups."},
			{Method: http.MethodGet, Path: "/plugins/" + pluginID + "/usage/requests", Description: "Read paginated request-level usage."},
			{Method: http.MethodGet, Path: "/plugins/" + pluginID + "/usage/prices", Description: "Read the persisted model price book."},
			{Method: http.MethodPut, Path: "/plugins/" + pluginID + "/usage/prices", Description: "Persist a revision-protected model price book."},
			{Method: http.MethodPost, Path: "/plugins/" + pluginID + "/usage/prices/sync", Description: "Synchronize CPA model prices from models.dev."},
			{Method: http.MethodGet, Path: "/plugins/" + pluginID + "/usage/preferences", Description: "Read usage dashboard preferences."},
			{Method: http.MethodPut, Path: "/plugins/" + pluginID + "/usage/preferences", Description: "Persist usage dashboard preferences."},
			{Method: http.MethodPost, Path: "/plugins/" + pluginID + "/usage/reset", Description: "Clear request history and routing activity while preserving prices and preferences."},
		},
		Resources: []resourceRoute{{
			Path:        "/config",
			Menu:        "Model Router",
			Description: "Configure logical aliases and ordered model target pools.",
		}},
	}
}

func (u *usageUpgrade) lockedStatus() storageStatus {
	u.mu.Lock()
	phase, failure, stopped := u.phase, u.failure, u.stopped
	eligible := u.canRecoverLocked()
	u.mu.Unlock()
	status := storageStatus{Locked: true}
	switch {
	case phase == "recovering":
		status.Message = "Verifying saved prices and preferences. Tracking and edits are paused during recovery."
	case phase == "recovery_failed":
		reason := "Recovery stopped. Tracking and edits remain paused."
		switch {
		case errors.Is(failure, errCriticalSQLiteState):
			reason += " The saved settings or database layout could not be verified."
		case errors.Is(failure, errLegacyPeer), errors.Is(failure, errUsageOwnerBusy):
			reason += " Another plugin or process still holds storage."
		case errors.Is(failure, errReaderStart):
			reason += " The isolated reader could not start. Check temporary directory permissions."
		}
		status.Message = reason + " Check model_router.storage.migration for operation " + u.id + ", fix the cause and reload with the same data_path."
	case hasSQLiteCorruptionEvidence(failure):
		status.Message = usageCorruptionWarning
	case errors.Is(failure, errCriticalSQLiteState):
		status.Message = "Stored settings or database layout are invalid. Tracking and edits are paused. Check model_router.storage.migration for operation " + u.id + ", repair the original database and reload the plugin."
	case eligible && absentRecoveryFile(upgradeDirectory(u.source)) == nil:
		// Another process may have published since this worker failed.
		status.RecoveryID = u.id
		reason := "The previous plugin could not be verified."
		switch {
		case errors.Is(failure, errLegacySourceBusy):
			reason = "Another process holds the original database. Release that lock before retrying."
		case errors.Is(failure, errReaderStart), errors.Is(failure, errReaderStream):
			reason = "The isolated reader could not finish. Check temporary directory permissions and execution access."
		}
		status.Message = "Migration stopped. Tracking and edits remain paused. " + reason + " To keep history, check model_router.storage.migration for operation " + u.id + " and reload after fixing the cause."
	case failure != nil || stopped:
		status.Message = "Migration stopped. Tracking and edits remain paused. Check model_router.storage.migration for operation " + u.id + ", fix the cause and reload with the same data_path."
	default:
		status.Message = "Migration in progress. Tracking and edits are paused. Editing will resume when settings are ready."
	}
	return status
}

func handleModelRouterManagement(plugin *modelRouterPlugin, request pluginapi.ManagementRequest) pluginapi.ManagementResponse {
	path := strings.TrimRight(strings.TrimSpace(request.Path), "/")
	if path == modelRouterUsageBasePath+"/status" && request.Method == http.MethodGet {
		return modelRouterJSONResponse(http.StatusOK, plugin.storageStatus())
	}
	if plugin != nil && path != modelRouterDashboardPath && path != modelRouterManagementPath+"/catalog" {
		status := plugin.storageStatus()
		if path == modelRouterUsageBasePath+"/recover" && (!status.Locked || status.RecoveryID != "") {
			return handleUsageRecovery(plugin, request)
		}
		if status.Pending && path == modelRouterUsageBasePath+"/reset" {
			return modelRouterJSONResponse(http.StatusLocked, map[string]string{"error": "history_pending", "message": status.Message})
		}
		if status.Locked || plugin.store != nil && !plugin.store.admit() {
			return modelRouterJSONResponse(http.StatusLocked, map[string]string{"error": "migration_locked", "message": status.Message})
		}
		if plugin.store != nil {
			defer plugin.store.admissions.RUnlock()
		}
	}
	if strings.HasPrefix(path, modelRouterUsageBasePath+"/") {
		return handleUsageManagement(plugin, path, request)
	}
	switch path {
	case modelRouterManagementPath + "/catalog":
		if request.Method != http.MethodGet {
			return usageMethodNotAllowed(http.MethodGet)
		}
		if plugin == nil || plugin.catalog == nil {
			return catalogUnavailable()
		}
		models, err := plugin.catalog()
		if err != nil {
			logModelRouterEvent("", "warn", "model_router.route.catalog_failed", diagnosticErrorFields(err))
			return catalogUnavailable()
		}
		return modelRouterJSONResponse(http.StatusOK, map[string]any{"models": models})
	case modelRouterManagementPath + "/route-order":
		return handleRouteOrder(plugin, request)
	case modelRouterManagementPath + "/activity", modelRouterManagementPath + "/activity/detail":
		return handleActivityManagement(plugin, request, path)
	case modelRouterDashboardPath:
		if !strings.EqualFold(request.Method, http.MethodGet) {
			return modelRouterJSONResponse(http.StatusMethodNotAllowed, map[string]any{
				"error":   "method_not_allowed",
				"message": "dashboard only supports GET",
			})
		}
		if configDashboardError != nil {
			return modelRouterJSONResponse(http.StatusInternalServerError, map[string]any{
				"error":   "dashboard_render_failed",
				"message": configDashboardError.Error(),
			})
		}
		body := bytes.Clone(configDashboardHTML)
		if status := plugin.storageStatus(); status.Message != "" {
			const alert = `<div id="migration-alert" role="alert">`
			body = bytes.Replace(body, []byte(alert), []byte(alert+html.EscapeString(status.Message)), 1)
		}
		return pluginapi.ManagementResponse{
			StatusCode: http.StatusOK,
			Headers: http.Header{
				"Content-Type":            {"text/html; charset=utf-8"},
				"Cache-Control":           {"no-store"},
				"Content-Security-Policy": {"default-src 'none'; style-src 'unsafe-inline'; script-src 'unsafe-inline'; connect-src 'self'; base-uri 'none'; form-action 'none'"},
				"Referrer-Policy":         {"no-referrer"},
				"X-Content-Type-Options":  {"nosniff"},
			},
			Body: body,
		}
	case modelRouterValidationPath:
		if !strings.EqualFold(request.Method, http.MethodPost) {
			return modelRouterJSONResponse(http.StatusMethodNotAllowed, map[string]any{
				"error":   "method_not_allowed",
				"message": "validation only supports POST",
			})
		}
		return validateModelRouterManagementConfig(request.Body)
	default:
		return modelRouterJSONResponse(http.StatusNotFound, map[string]any{
			"error":   "not_found",
			"message": "management resource not found",
		})
	}
}

func catalogUnavailable() pluginapi.ManagementResponse {
	return modelRouterJSONResponse(http.StatusServiceUnavailable, map[string]string{
		"error": "catalog_unavailable", "message": "CPA provider models are unavailable",
	})
}

func handleActivityManagement(plugin *modelRouterPlugin, request pluginapi.ManagementRequest, path string) pluginapi.ManagementResponse {
	if request.Method != http.MethodGet {
		return usageMethodNotAllowed(http.MethodGet)
	}
	if plugin == nil || plugin.store == nil {
		return modelRouterJSONResponse(http.StatusServiceUnavailable, map[string]string{"error": "activity_unavailable", "message": "Routing activity is unavailable"})
	}
	now := time.Now().UTC()
	if path == modelRouterManagementPath+"/activity/detail" {
		id := request.Query.Get("id")
		if id == "" || len(id) > 128 {
			return usageBadRequest(errors.New("a valid activity id is required"))
		}
		detail, err := plugin.store.activityDetail(id, now)
		if errors.Is(err, sql.ErrNoRows) {
			return modelRouterJSONResponse(http.StatusNotFound, map[string]string{"error": "not_found", "message": "Routing activity was not found"})
		}
		if err != nil {
			fields := diagnosticErrorFields(err)
			fields["operation_id"] = diagnosticFilterValue(id)
			logModelRouterEvent("", "error", "model_router.route.activity_query_failed", fields)
			return usageStorageError(err)
		}
		return modelRouterJSONResponse(http.StatusOK, detail)
	}
	view, err := validateQueryChoice(request.Query.Get("view"), "history", []string{"live", "history"})
	if err != nil {
		return usageBadRequest(err)
	}
	offset, limit, err := parsePagination(request.Query.Get("offset"), request.Query.Get("limit"))
	if err != nil {
		return usageBadRequest(err)
	}
	page, err := plugin.store.listActivity(view == "live", offset, limit, now)
	if err != nil {
		logModelRouterEvent("", "error", "model_router.route.activity_query_failed", diagnosticErrorFields(err))
		return usageStorageError(err)
	}
	return modelRouterJSONResponse(http.StatusOK, page)
}

func validateModelRouterManagementConfig(body []byte) pluginapi.ManagementResponse {
	if len(body) > maxManagementRequestBytes {
		return modelRouterJSONResponse(http.StatusRequestEntityTooLarge, map[string]any{
			"valid":   false,
			"error":   "request_too_large",
			"message": "configuration exceeds the 1 MiB validation limit",
		})
	}
	var request modelRouterValidationRequest
	if err := decodeManagementJSON(body, maxManagementRequestBytes, &request); err != nil {
		return modelRouterJSONResponse(http.StatusBadRequest, map[string]any{
			"valid": false, "error": "invalid_request", "message": err.Error(),
		})
	}
	enabled := true
	if request.Enabled != nil {
		enabled = *request.Enabled
	}
	wire := struct {
		Enabled bool             `yaml:"enabled"`
		Routes  []modelRouteYAML `yaml:"routes"`
	}{Enabled: enabled, Routes: request.Routes}
	raw, err := yaml.Marshal(wire)
	if err != nil {
		return modelRouterJSONResponse(http.StatusInternalServerError, map[string]any{
			"valid":   false,
			"error":   "validation_failed",
			"message": err.Error(),
		})
	}
	if _, err := decodeRouterConfig(raw); err != nil {
		return modelRouterJSONResponse(http.StatusBadRequest, map[string]any{
			"valid":   false,
			"error":   "invalid_config",
			"message": err.Error(),
		})
	}
	return modelRouterJSONResponse(http.StatusOK, map[string]any{
		"valid":       true,
		"route_count": len(request.Routes),
	})
}

func decodeManagementJSON(raw []byte, limit int, destination any) error {
	if len(raw) > limit {
		return fmt.Errorf("request exceeds %d bytes", limit)
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(destination); err != nil {
		return err
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		if err == nil {
			return errors.New("multiple JSON values are not supported")
		}
		return err
	}
	return nil
}

func modelRouterJSONResponse(status int, value any) pluginapi.ManagementResponse {
	body, err := json.Marshal(value)
	if err != nil {
		status = http.StatusInternalServerError
		body = []byte(`{"error":"response_encode_failed"}`)
	}
	return pluginapi.ManagementResponse{
		StatusCode: status,
		Headers: http.Header{
			"Content-Type":           {"application/json; charset=utf-8"},
			"Cache-Control":          {"no-store"},
			"X-Content-Type-Options": {"nosniff"},
		},
		Body: body,
	}
}
