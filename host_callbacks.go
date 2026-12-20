package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/mattn/go-sqlite3"
	"log"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"runtime"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

type callbackModelHost struct {
	hostCallbackID string
	streamContext  context.Context
}

type hostModelExecutionRPC struct {
	pluginapi.HostModelExecutionRequest
	HostCallbackID string `json:"host_callback_id,omitempty"`
}

type streamEmitRPC struct {
	StreamID string `json:"stream_id"`
	Payload  []byte `json:"payload,omitempty"`
}

type streamCloseRPC struct {
	StreamID string `json:"stream_id"`
	Error    string `json:"error,omitempty"`
}

func (host callbackModelHost) Execute(request pluginapi.HostModelExecutionRequest) (pluginapi.HostModelExecutionResponse, error) {
	result, err := callHost(pluginabi.MethodHostModelExecute, hostModelExecutionRPC{HostModelExecutionRequest: request, HostCallbackID: host.hostCallbackID})
	if err != nil {
		return pluginapi.HostModelExecutionResponse{}, err
	}
	var response pluginapi.HostModelExecutionResponse
	if err := json.Unmarshal(result, &response); err != nil {
		return pluginapi.HostModelExecutionResponse{}, fmt.Errorf("decode host.model.execute response: %w", err)
	}
	return response, nil
}

func (host callbackModelHost) StartStream(request pluginapi.HostModelExecutionRequest) (pluginapi.HostModelStreamResponse, error) {
	result, err := callHost(pluginabi.MethodHostModelExecuteStream, hostModelExecutionRPC{HostModelExecutionRequest: request, HostCallbackID: host.hostCallbackID})
	if err != nil {
		return pluginapi.HostModelStreamResponse{}, err
	}
	var response pluginapi.HostModelStreamResponse
	if err := json.Unmarshal(result, &response); err != nil {
		return pluginapi.HostModelStreamResponse{}, fmt.Errorf("decode host.model.execute_stream response: %w", err)
	}
	return response, nil
}

func (callbackModelHost) ReadStream(streamID string) (pluginapi.HostModelStreamReadResponse, error) {
	result, err := callHost(pluginabi.MethodHostModelStreamRead, pluginapi.HostModelStreamReadRequest{StreamID: streamID})
	if err != nil {
		return pluginapi.HostModelStreamReadResponse{}, err
	}
	var response pluginapi.HostModelStreamReadResponse
	if err := json.Unmarshal(result, &response); err != nil {
		return pluginapi.HostModelStreamReadResponse{}, fmt.Errorf("decode host.model.stream_read response: %w", err)
	}
	return response, nil
}

func (callbackModelHost) CloseStream(streamID string) error {
	if strings.TrimSpace(streamID) == "" {
		return nil
	}
	_, err := callHost(pluginabi.MethodHostModelStreamClose, pluginapi.HostModelStreamCloseRequest{StreamID: streamID})
	return err
}

func (callbackModelHost) Emit(streamID string, payload []byte) error {
	_, err := callHost(pluginabi.MethodHostStreamEmit, streamEmitRPC{StreamID: streamID, Payload: payload})
	return err
}

func (host callbackModelHost) ClosePluginStream(streamID, errorMessage string) {
	_, err := callHost(pluginabi.MethodHostStreamClose, streamCloseRPC{StreamID: streamID, Error: strings.TrimSpace(errorMessage)})
	if err != nil {
		ctx := host.streamContext
		if ctx == nil {
			ctx = context.Background()
		}
		logStreamCleanupError(ctx, streamID, "close_client", err)
	}
}

func diagnosticOperationID() string {
	return rand.Text()
}

func modelHostCallbackID(host modelHost) string {
	if callback, ok := host.(callbackModelHost); ok {
		return callback.hostCallbackID
	}
	return ""
}

func checkHostRequest(callbackID string) error {
	if callbackID == "" {
		return nil
	}
	raw, err := callHost(pluginabi.MethodHostContextDone, pluginapi.HostContextDoneRequest{HostCallbackID: callbackID})
	if err != nil {
		if strings.Contains(err.Error(), "host plugin callback instance is closed") {
			return context.Canceled
		}
		return err
	}
	var response pluginapi.HostContextDoneResponse
	if err := json.Unmarshal(raw, &response); err != nil {
		return err
	}
	if !response.Done {
		return nil
	}
	if response.Reason == "deadline_exceeded" {
		return context.DeadlineExceeded
	}
	return context.Canceled
}

func nativeDiagnosticsAvailable() bool {
	modelRouterABIState.Lock()
	defer modelRouterABIState.Unlock()
	return modelRouterABIState.hostAttached
}

var diagnosticCode = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9_.-]*$`)

func diagnosticErrorFields(err error) map[string]any {
	fields := map[string]any{}
	if err == nil {
		return fields
	}
	fields["error_kind"] = fmt.Sprintf("%T", err)
	fields["status_code"] = statusFromError(err)
	// Codes emitted by the local route layer are identifiers, not messages.
	code := codeFromError(err, "")
	if len(code) <= 64 && diagnosticCode.MatchString(code) && !hasCredentialPrefix(code) {
		fields["error_code"] = code
	}
	cause, action := "operation_failed", "inspect_operation"
	var sq sqlite3.Error
	var sqp *sqlite3.Error
	if errors.As(err, &sq) || (errors.As(err, &sqp) && sqp != nil) {
		if sqp != nil {
			sq = *sqp
		}
		fields["sqlite_code"], fields["sqlite_extended_code"] = int(sq.Code), int(sq.ExtendedCode)
		switch sq.Code {
		case sqlite3.ErrCorrupt:
			cause, action = "database_corrupt", "reopen_for_verification"
		case sqlite3.ErrNotADB:
			cause, action = "unrecognized_format", "inspect_store_before_retry"
		case sqlite3.ErrFull:
			cause, action = "disk_full", "restore_free_space"
		case sqlite3.ErrBusy, sqlite3.ErrLocked:
			cause, action = "contention", "retry_after_owner_stops"
		case sqlite3.ErrIoErr:
			cause, action = "io_failure", "inspect_storage"
		case sqlite3.ErrPerm, sqlite3.ErrReadonly, sqlite3.ErrAuth:
			cause, action = "permission_denied", "check_permissions"
		case sqlite3.ErrCantOpen:
			cause, action = "cannot_open", "inspect_store_before_retry"
		}
	} else {
		switch {
		case errors.Is(err, context.Canceled):
			cause, action = "cancelled", "none"
		case errors.Is(err, context.DeadlineExceeded):
			cause, action = "deadline_exceeded", "inspect_operation"
		case errors.Is(err, errUsageOwnerBusy):
			cause, action = "ownership_contended", "retry_after_owner_stops"
		case errors.Is(err, errUsageOwnerIdentity):
			cause, action = "identity_mismatch", "inspect_store_before_retry"
		case errors.Is(err, errUsageOwnerClose):
			cause, action = "close_uncertain", "restart_and_inspect"
		case errors.Is(err, os.ErrPermission):
			cause, action = "permission_denied", "check_permissions"
		case errors.Is(err, syscall.ENOSPC) || (runtime.GOOS == "windows" && (errors.Is(err, syscall.Errno(112)) || errors.Is(err, syscall.Errno(39)))):
			cause, action = "disk_full", "restore_free_space"
		case errors.Is(err, syscall.EIO):
			cause, action = "io_failure", "inspect_storage"
		case errors.Is(err, os.ErrNotExist):
			cause, action = "not_found", "inspect_store_before_retry"
		case errors.Is(err, syscall.ENOTDIR):
			cause, action = "not_directory", "check_store_directory"
		case isSQLiteCorruption(err):
			cause, action = "history_invalid", "reopen_for_verification"
		}
	}
	fields["cause"], fields["next_action"] = cause, action
	return fields
}

func diagnosticFilterValue(value string) string {
	if len(value) > 512 {
		return "[omitted: filter exceeds 512 bytes]"
	}
	if hasCredentialPrefix(value) || len(value) >= 32 && looksLikeCredential(value) {
		return "[omitted: credential-shaped filter]"
	}
	if parsed, err := url.Parse(value); err == nil && (parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "") {
		return "[omitted: credential-bearing filter]"
	}
	return value
}

var diagnosticSecretToken = regexp.MustCompile(`^(eyJ[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+|[0-9a-fA-F]{32,})$`)

func diagnosticModelName(value, credential string) string {
	if sameNonemptyValue(value, credential) {
		return "[omitted: credential-shaped model]"
	}
	for _, component := range strings.Split(value, "/") {
		if hasCredentialPrefix(component) || sameNonemptyValue(component, credential) || diagnosticSecretToken.MatchString(component) {
			return "[omitted: credential-shaped model]"
		}
	}
	if len(value) > 512 {
		return "[omitted: model identifier exceeds 512 bytes]"
	}
	if parsed, err := url.Parse(value); err == nil && (parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "") {
		return "[omitted: credential-bearing model]"
	}
	return value
}

func (tracker *attributionTracker) beginDispatch(operation, routerModel string, request pluginapi.HostModelExecutionRequest, headers http.Header, attempt int, traceID, callbackID string, activity *routeActivity) func(int, error) {
	startedAt := time.Now()
	credential := clientCredential(headers)
	fields := map[string]any{
		"operation_id": operation, "router_model": diagnosticModelName(routerModel, credential),
		"target": diagnosticModelName(request.Model, credential), "attempt": attempt, "stream": request.Stream,
	}
	logModelRouterEvent(callbackID, "debug", "model_router.usage.dispatch_started", fields)
	id := tracker.add(attributionMarker{routerModel: routerModel, target: request.Model, routeAttempt: attempt,
		operation: operation, traceID: traceID, provider: request.ForcedProvider, activity: activity}, headers)
	return func(status int, err error) {
		tracker.FinishRouted(id)
		fields["elapsed_ms"] = time.Since(startedAt).Milliseconds()
		fields["status_code"] = status
		fields["outcome"] = "success"
		if err != nil || status < 200 || status >= 300 {
			fields["outcome"] = "failed"
			for key, value := range diagnosticErrorFields(err) {
				if key != "status_code" {
					fields[key] = value
				}
			}
		}
		logModelRouterEvent(callbackID, "debug", "model_router.usage.dispatch_complete", fields)
	}
}

func logUsageRecord(record pluginapi.UsageRecord, stored storedUsageRecord, attribution attributionResult, started time.Time, err error) {
	operation := attribution.Operation
	if operation == "" {
		operation = diagnosticOperationID()
	}
	level := "debug"
	fields := diagnosticErrorFields(err)
	switch {
	case errors.Is(err, errUsageHistoryExpired):
		fields["outcome"] = "skipped"
	case errors.Is(err, errUsageHistoryCleared):
		fields["outcome"] = "skipped"
	case err == nil:
		fields["outcome"] = "recorded"
	default:
		level = "error"
		fields["outcome"] = "write_failed"
	}
	fields["operation_id"] = operation
	fields["elapsed_ms"] = time.Since(started).Milliseconds()
	fields["requested_at"] = record.RequestedAt
	fields["provider_status"] = stored.StatusCode
	fields["provider_failed"] = stored.Failed
	fields["attempt"] = stored.RouteAttempt
	fields["attribution"] = stored.Attribution
	fields["reason"] = attribution.Reason
	if errors.Is(err, errUsageHistoryExpired) {
		fields["reason"] = "outside_retention"
		fields["next_action"] = "none"
	} else if errors.Is(err, errUsageHistoryCleared) {
		fields["reason"] = "history_cleared"
	}
	fields["router_model"] = diagnosticModelName(stored.RouterModel, record.APIKey)
	fields["target"] = diagnosticModelName(firstNonEmpty(attribution.Target, record.Alias), record.APIKey)
	fields["physical_model"] = diagnosticModelName(stored.PhysicalModel, record.APIKey)
	fields["provider"] = diagnosticModelName(stored.Provider, record.APIKey)
	fields["executor_type"] = diagnosticModelName(stored.ExecutorType, record.APIKey)
	fields["provider_model"] = diagnosticModelName(stored.ProviderModel, record.APIKey)
	fields["provider_model_state"] = stored.ProviderModelState
	detail := record.Detail
	fields["stream"] = record.Stream
	fields["host_request_id"] = diagnosticUsageID(record.RequestID, 36)
	fields["host_trace_id"] = diagnosticUsageID(record.TraceID, 8)
	fields["callback_tokens"] = map[string]any{
		"input": detail.InputTokens, "output": detail.OutputTokens, "reasoning": detail.ReasoningTokens,
		"cached": detail.CachedTokens, "read": detail.CacheReadTokens, "write": detail.CacheCreationTokens,
		"write_5m": detail.CacheCreation5mTokens, "write_1h": detail.CacheCreation1hTokens, "total": detail.TotalTokens,
	}
	short, long, splitReason := stored.cacheWriteLifetimes()
	if short+long > stored.CacheCreationTokens {
		short, long, splitReason = 0, 0, "lifetime_counts_exceed_writes"
	}
	fields["recorded_tokens"] = map[string]any{
		"input": stored.InputTokens, "output": stored.OutputTokens, "reasoning": stored.ReasoningTokens,
		"read": effectiveCacheReadTokens(stored), "write": stored.CacheCreationTokens,
		"write_5m": short, "write_1h": long, "total": stored.TotalTokens,
	}
	fields["write_split_reason"] = splitReason
	fields["accounting_mode"] = stored.AccountingMode
	fields["accounting_mode_reason"] = stored.accountingModeReason
	fields["reasoning_mode"] = stored.ReasoningMode
	logModelRouterEvent("", level, "model_router.usage.record", fields)
}

func diagnosticUsageID(value string, length int) string {
	if len(value) != length {
		return ""
	}
	for i, character := range value {
		if length == 36 && (i == 8 || i == 13 || i == 18 || i == 23) {
			if character != '-' {
				return ""
			}
		} else if !strings.ContainsRune("0123456789abcdefABCDEF", character) {
			return ""
		}
	}
	return value
}

func logModelRouterEvent(callbackID, level, event string, fields map[string]any) {
	if !nativeDiagnosticsAvailable() {
		return
	}
	fields["plugin_version"] = pluginVersion
	if pluginBuildTag != "" {
		fields["plugin_build_tag"] = pluginBuildTag
	}
	fields["plugin_id"] = pluginID
	raw, err := json.Marshal(fields)
	if err != nil {
		log.Printf("model-router: diagnostic encoding failed event=%s cause=%T", event, err)
		return
	}
	// CPA's text formatter omits unknown fields, including route and attempt details.
	_, err = callHost(pluginabi.MethodHostLog, struct {
		HostCallbackID string         `json:"host_callback_id,omitempty"`
		Level          string         `json:"level"`
		Message        string         `json:"message"`
		Fields         map[string]any `json:"fields"`
	}{callbackID, level, event + " " + string(raw), fields})
	if err != nil {
		if strings.HasPrefix(event, "model_router.shutdown.") || strings.HasPrefix(event, "model_router.stream.") || level != "debug" {
			log.Printf("[%s] %s %s", level, event, raw)
		}
	}
}

func logModelRouterJSON(operation, event string, value any) {
	raw, err := json.Marshal(value)
	if err != nil {
		logModelRouterEvent("", "error", "model_router.query.diagnostic_failed", diagnosticErrorFields(err))
		return
	}
	var parts []string
	for len(raw) > 0 {
		end := min(len(raw), 32<<10)
		for end < len(raw) && !utf8.RuneStart(raw[end]) {
			end--
		}
		parts = append(parts, string(raw[:end]))
		raw = raw[end:]
	}
	for index, part := range parts {
		logModelRouterEvent("", "debug", event, map[string]any{"operation_id": operation, "chunk": index + 1, "chunks": len(parts), "decision_json": part})
	}
}
