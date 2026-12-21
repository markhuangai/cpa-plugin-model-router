package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

const maxPriceRequestBytes = 2 << 20

type storageStatus struct {
	Message    string `json:"message"`
	Locked     bool   `json:"locked"`
	Pending    bool   `json:"pending"`
	RecoveryID string `json:"recovery_id,omitempty"`
}

func (p *modelRouterPlugin) storageStatus() storageStatus {
	if p == nil {
		return storageStatus{}
	}
	if p.store != nil && p.store.corrupt() {
		return storageStatus{Message: usageCorruptionWarning, Locked: true}
	}
	if p.quiesced.Load() {
		return storageStatus{Message: "Storage is switching. Tracking and edits are paused.", Locked: true}
	}
	if p.upgrade != nil {
		return p.upgrade.lockedStatus()
	}
	u := p.history
	if u == nil {
		return storageStatus{}
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	var status storageStatus
	switch u.phase {
	case "complete":
		if u.startedFresh {
			status.Message = "The old request counter was inconsistent. Tracking resumed with empty history and your saved prices and preferences. The original database is still on disk."
		}
	case "partial":
		status.Message = "Legacy history is incomplete. The old database is damaged. New usage is being recorded."
	case "failed":
		return storageStatus{Message: "History import stopped. Fix the storage issue and reload the plugin to retry. Usage reset is paused.", Pending: true}
	default:
		return storageStatus{Message: fmt.Sprintf("Importing history. %d requests copied. Tracking and editing are available. Usage reset is paused.", u.copied), Pending: true}
	}
	if u.skipped > 0 {
		status.Message = strings.TrimSpace(fmt.Sprintf("%s History import skipped %d malformed requests.", status.Message, u.skipped))
	}
	return status
}

func handleUsageManagement(plugin *modelRouterPlugin, path string, request pluginapi.ManagementRequest) pluginapi.ManagementResponse {
	if plugin == nil || plugin.store == nil {
		return modelRouterJSONResponse(http.StatusServiceUnavailable, map[string]string{"error": "usage_storage_unavailable", "message": "usage storage is not initialized"})
	}
	switch path {
	case modelRouterUsageBasePath + "/dashboard":
		if !strings.EqualFold(request.Method, http.MethodGet) {
			return usageMethodNotAllowed(http.MethodGet)
		}
		filter, err := parseUsageFilter(request.Query)
		if err != nil {
			return usageBadRequest(err)
		}
		granularity, err := validateQueryChoice(request.Query.Get("granularity"), "hour", []string{"minute", "hour", "day"})
		if err != nil {
			return usageBadRequest(fmt.Errorf("granularity: %w", err))
		}
		groups, err := parseUsageGroupOptions(request.Query, "group_")
		if err != nil {
			return usageBadRequest(err)
		}
		requests, err := parseUsagePageOptions(request.Query, "request_", "time", requestSortFields)
		if err != nil {
			return usageBadRequest(err)
		}
		result, err := plugin.store.Dashboard(filter, granularity, groups, requests)
		if err != nil {
			return usageStorageError(err)
		}
		result.Overview.StorageError = strings.TrimSpace(result.Overview.StorageError + " " + plugin.storageStatus().Message)
		return modelRouterJSONResponse(http.StatusOK, result)
	case modelRouterUsageBasePath + "/overview":
		if !strings.EqualFold(request.Method, http.MethodGet) {
			return usageMethodNotAllowed(http.MethodGet)
		}
		filter, err := parseUsageFilter(request.Query)
		if err != nil {
			return usageBadRequest(err)
		}
		granularity, err := validateQueryChoice(request.Query.Get("granularity"), "hour", []string{"minute", "hour", "day"})
		if err != nil {
			return usageBadRequest(fmt.Errorf("granularity: %w", err))
		}
		overview, err := plugin.store.Overview(filter, granularity)
		if err != nil {
			return usageStorageError(err)
		}
		overview.StorageError = strings.TrimSpace(overview.StorageError + " " + plugin.storageStatus().Message)
		return modelRouterJSONResponse(http.StatusOK, overview)
	case modelRouterUsageBasePath + "/groups":
		if !strings.EqualFold(request.Method, http.MethodGet) {
			return usageMethodNotAllowed(http.MethodGet)
		}
		filter, err := parseUsageFilter(request.Query)
		if err != nil {
			return usageBadRequest(err)
		}
		options, err := parseUsageGroupOptions(request.Query, "")
		if err != nil {
			return usageBadRequest(err)
		}
		page, err := plugin.store.Groups(filter, options.Dimension, options.Sort, options.Order, options.Offset, options.Limit)
		if err != nil {
			return usageStorageError(err)
		}
		return modelRouterJSONResponse(http.StatusOK, page)
	case modelRouterUsageBasePath + "/requests":
		if !strings.EqualFold(request.Method, http.MethodGet) {
			return usageMethodNotAllowed(http.MethodGet)
		}
		filter, err := parseUsageFilter(request.Query)
		if err != nil {
			return usageBadRequest(err)
		}
		options, err := parseUsagePageOptions(request.Query, "", "time", requestSortFields)
		if err != nil {
			return usageBadRequest(err)
		}
		page, err := plugin.store.Requests(filter, options.Sort, options.Order, options.Offset, options.Limit)
		if err != nil {
			return usageStorageError(err)
		}
		return modelRouterJSONResponse(http.StatusOK, page)
	case modelRouterUsageBasePath + "/prices":
		return handleUsagePrices(plugin, request)
	case modelRouterUsageBasePath + "/prices/sync":
		return handleUsagePriceSync(plugin, request)
	case modelRouterUsageBasePath + "/preferences":
		return handleUsagePreferences(plugin, request)
	case modelRouterUsageBasePath + "/reset":
		return handleUsageReset(plugin, request)
	default:
		return modelRouterJSONResponse(http.StatusNotFound, map[string]string{"error": "not_found", "message": "usage management resource not found"})
	}
}

func parseUsagePageOptions(query map[string][]string, prefix, defaultSort string, fields []string) (usagePageOptions, error) {
	var options usagePageOptions
	var err error
	options.Sort, err = validateQueryChoice(firstQuery(query, prefix+"sort"), defaultSort, fields)
	if err != nil {
		return options, fmt.Errorf("%ssort: %w", prefix, err)
	}
	options.Order, err = validateQueryChoice(firstQuery(query, prefix+"order"), "desc", []string{"asc", "desc"})
	if err != nil {
		return options, fmt.Errorf("%sorder: %w", prefix, err)
	}
	options.Offset, options.Limit, err = parsePagination(firstQuery(query, prefix+"offset"), firstQuery(query, prefix+"limit"))
	return options, err
}

func parseUsageGroupOptions(query map[string][]string, prefix string) (usageGroupOptions, error) {
	var options usageGroupOptions
	var err error
	options.Dimension, err = validateQueryChoice(firstQuery(query, prefix+"dimension"), "provider_model", groupDimensions)
	if err != nil {
		return options, fmt.Errorf("%sdimension: %w", prefix, err)
	}
	options.usagePageOptions, err = parseUsagePageOptions(query, prefix, "total_tokens", groupSortFields)
	return options, err
}

func handleUsagePrices(plugin *modelRouterPlugin, request pluginapi.ManagementRequest) pluginapi.ManagementResponse {
	switch {
	case strings.EqualFold(request.Method, http.MethodGet):
		book, err := plugin.store.QueryPriceBook()
		if err != nil {
			return usageStorageError(err)
		}
		return modelRouterJSONResponse(http.StatusOK, book)
	case strings.EqualFold(request.Method, http.MethodPut):
		var input saveModelPricesRequest
		if err := decodeManagementJSON(request.Body, maxPriceRequestBytes, &input); err != nil {
			return usageBadRequest(err)
		}
		book, err := plugin.store.SavePriceBook(input, time.Now().UTC())
		if errors.Is(err, errPriceRevisionConflict) {
			return modelRouterJSONResponse(http.StatusConflict, map[string]string{"error": "revision_conflict", "message": "model prices changed; reload before saving"})
		}
		if err != nil {
			return usageBadRequest(err)
		}
		return modelRouterJSONResponse(http.StatusOK, book)
	default:
		return usageMethodNotAllowed(http.MethodGet, http.MethodPut)
	}
}

func handleUsagePriceSync(plugin *modelRouterPlugin, request pluginapi.ManagementRequest) pluginapi.ManagementResponse {
	if !strings.EqualFold(request.Method, http.MethodPost) {
		return usageMethodNotAllowed(http.MethodPost)
	}
	var input syncModelPricesRequest
	if err := decodeManagementJSON(request.Body, maxPriceRequestBytes, &input); err != nil {
		return usageBadRequest(err)
	}
	if source := strings.TrimSpace(input.Source); source != "" && source != priceSourceModelsDev {
		return usageBadRequest(errors.New(`source must be "models.dev"`))
	}
	book, err := plugin.syncModelsDev(input)
	if errors.Is(err, errPriceRevisionConflict) {
		return modelRouterJSONResponse(http.StatusConflict, map[string]string{"error": "revision_conflict", "message": "model prices changed; reload before synchronizing"})
	}
	if err != nil {
		message := err.Error()
		status := http.StatusBadRequest
		code := "invalid_sync_request"
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
			status, code, message = http.StatusGatewayTimeout, "models_dev_timeout", "models.dev synchronization timed out"
		} else if strings.Contains(message, "models.dev") || strings.Contains(message, "catalog") {
			status, code, message = http.StatusBadGateway, "models_dev_failed", "models.dev synchronization failed"
		} else if strings.Contains(message, "already running") {
			status, code = http.StatusConflict, "sync_in_progress"
		}
		return modelRouterJSONResponse(status, map[string]string{"error": code, "message": message})
	}
	return modelRouterJSONResponse(http.StatusOK, book)
}

func handleUsagePreferences(plugin *modelRouterPlugin, request pluginapi.ManagementRequest) pluginapi.ManagementResponse {
	switch {
	case strings.EqualFold(request.Method, http.MethodGet):
		preferences, err := plugin.store.QueryPreferences()
		if err != nil {
			return usageStorageError(err)
		}
		return modelRouterJSONResponse(http.StatusOK, preferences)
	case strings.EqualFold(request.Method, http.MethodPut):
		var input dashboardPreferences
		if err := decodeManagementJSON(request.Body, maxManagementRequestBytes, &input); err != nil {
			return usageBadRequest(err)
		}
		preferences, err := plugin.store.SavePreferences(input)
		if err != nil {
			return usageBadRequest(err)
		}
		return modelRouterJSONResponse(http.StatusOK, preferences)
	default:
		return usageMethodNotAllowed(http.MethodGet, http.MethodPut)
	}
}

func handleUsageRecovery(plugin *modelRouterPlugin, request pluginapi.ManagementRequest) pluginapi.ManagementResponse {
	if request.Method != http.MethodPost {
		return usageMethodNotAllowed(http.MethodPost)
	}
	var input struct {
		Confirm     string `json:"confirm"`
		OperationID string `json:"operation_id"`
	}
	if err := decodeManagementJSON(request.Body, maxManagementRequestBytes, &input); err != nil {
		return usageBadRequest(err)
	}
	if input.Confirm != "recover" || input.OperationID == "" {
		return usageBadRequest(errors.New("confirm recovery and specify the failed migration operation"))
	}
	if !plugin.startUsageRecovery(input.OperationID) {
		return modelRouterJSONResponse(http.StatusConflict, map[string]string{"error": "stale_recovery", "message": "Storage status changed. Check the current migration alert."})
	}
	return modelRouterJSONResponse(http.StatusAccepted, map[string]bool{"recovering": true})
}

func handleUsageReset(plugin *modelRouterPlugin, request pluginapi.ManagementRequest) pluginapi.ManagementResponse {
	if !strings.EqualFold(request.Method, http.MethodPost) {
		return usageMethodNotAllowed(http.MethodPost)
	}
	var input struct {
		Confirm string `json:"confirm"`
	}
	if err := decodeManagementJSON(request.Body, maxManagementRequestBytes, &input); err != nil {
		return usageBadRequest(err)
	}
	if input.Confirm != "reset" {
		return usageBadRequest(errors.New(`confirm must equal "reset"`))
	}
	if err := plugin.store.ResetUsage(); err != nil {
		return usageStorageError(err)
	}
	return modelRouterJSONResponse(http.StatusOK, map[string]any{"reset": true})
}

func parseUsageFilterTime(field, raw string) (time.Time, error) {
	stamp, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		return time.Time{}, fmt.Errorf("%s must be RFC3339", field)
	}
	if err := validateUsageTimestamp(field, stamp); err != nil {
		return time.Time{}, err
	}
	return stamp.UTC(), nil
}

func parseUsageFilter(query map[string][]string) (usageFilter, error) {
	now := time.Now().UTC()
	filter := usageFilter{From: now.Add(-24 * time.Hour), To: now}
	var err error
	if raw := strings.TrimSpace(firstQuery(query, "from")); raw != "" {
		filter.From, err = parseUsageFilterTime("from", raw)
		if err != nil {
			return usageFilter{}, err
		}
	}
	if raw := strings.TrimSpace(firstQuery(query, "to")); raw != "" {
		filter.To, err = parseUsageFilterTime("to", raw)
		if err != nil {
			return usageFilter{}, err
		}
	}
	if !filter.From.Before(filter.To) {
		return usageFilter{}, errors.New("from must be earlier than to")
	}
	filter.Attribution = strings.TrimSpace(firstQuery(query, "attribution"))
	filter.RouterModel = strings.TrimSpace(firstQuery(query, "router_model"))
	filter.ProviderModel = strings.TrimSpace(firstQuery(query, "provider_model"))
	filter.Source = strings.TrimSpace(firstQuery(query, "source"))
	filter.ServiceTier = strings.TrimSpace(firstQuery(query, "service_tier"))
	filter.Result = strings.TrimSpace(firstQuery(query, "result"))
	return filter, nil
}

func firstQuery(query map[string][]string, name string) string {
	values := query[name]
	if len(values) == 0 {
		return ""
	}
	return values[0]
}

func parsePagination(offsetText, limitText string) (int, int, error) {
	offset, limit := 0, 100
	var err error
	if strings.TrimSpace(offsetText) != "" {
		offset, err = strconv.Atoi(offsetText)
		if err != nil || offset < 0 {
			return 0, 0, errors.New("offset must be a non-negative integer")
		}
	}
	if strings.TrimSpace(limitText) != "" {
		limit, err = strconv.Atoi(limitText)
		if err != nil || limit < 1 || limit > maxDashboardPageSize {
			return 0, 0, fmt.Errorf("limit must be between 1 and %d", maxDashboardPageSize)
		}
	}
	return offset, limit, nil
}

func usageBadRequest(err error) pluginapi.ManagementResponse {
	return modelRouterJSONResponse(http.StatusBadRequest, map[string]string{"error": "invalid_request", "message": err.Error()})
}

func usageStorageError(err error) pluginapi.ManagementResponse {
	return modelRouterJSONResponse(http.StatusInternalServerError, map[string]string{"error": "storage_error", "message": err.Error()})
}

func usageMethodNotAllowed(methods ...string) pluginapi.ManagementResponse {
	return modelRouterJSONResponse(http.StatusMethodNotAllowed, map[string]string{"error": "method_not_allowed", "message": "allowed methods: " + strings.Join(methods, ", ")})
}
