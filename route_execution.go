package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

type routeExecution struct {
	plugin          *modelRouterPlugin
	attribution     *attributionTracker
	request         pluginapi.ExecutorRequest
	requestedModel  string
	body            executionBody
	root            modelRoute
	policy          fallbackPolicy
	ctx             context.Context
	operation       string
	callbackID      string
	traceID         string
	activity        *routeActivity
	started         time.Time
	attempt         int
	groups          map[string]bool
	dispatched      map[dispatchKey]bool
	inventory       func() ([]catalogModel, error)
	budget          *requestBudget
	contextExcluded bool
	lastErr         error
	retryAfter      time.Duration
	dispatch        func(pluginapi.HostModelExecutionRequest, func()) (bool, error)
}

type dispatchKey struct {
	provider string
	model    string
}

func (p *modelRouterPlugin) runRoute(ctx context.Context, request pluginapi.ExecutorRequest, route modelRoute, stream bool, callbackID string,
	dispatch func(pluginapi.HostModelExecutionRequest, func()) (bool, error)) (err error) {
	operation := diagnosticOperationID()
	if call, ok := ctx.Value(nativeStreamContextKey{}).(*nativeStreamCall); ok {
		operation = call.operation
	}
	run := routeExecution{
		plugin: p, request: request, requestedModel: strings.TrimSpace(request.Model),
		body: bodyForExecution(request), root: route, policy: p.config.fallbackPolicy(),
		ctx: ctx, operation: operation, callbackID: callbackID, started: time.Now().UTC(),
		traceID: executorMetadata(request, executor.TraceIDMetadataKey),
		groups:  make(map[string]bool), dispatched: make(map[dispatchKey]bool),
		dispatch:  dispatch,
		inventory: syncCatalog(p.catalog),
	}
	credential := clientCredential(request.Headers)
	safeRoot := diagnosticModelName(route.Alias, credential)
	if !p.quiesced.Load() && p.upgrade == nil {
		run.attribution = p.attribution
		run.activity, err = p.store.beginActivity(operation, safeRoot, stream, run.started)
	}
	run.logStorageError("start", err)
	logFields := map[string]any{
		"operation_id": operation, "route": safeRoot, "stream": stream,
		"trace_id":      diagnosticFilterValue(run.traceID),
		"source_format": run.body.entryProtocol, "exit_protocol": run.body.responseProtocol,
		"fallback_on_status":    sortedStatuses(run.policy.onStatus),
		"no_fallback_on_status": sortedStatuses(run.policy.noFallback),
	}
	logModelRouterEvent(callbackID, "debug", "model_router.route.start", logFields)
	defer func() {
		recovered := recover()
		if recovered != nil {
			err = errors.New("model router dispatch panicked")
		}
		now := time.Now().UTC()
		outcome, level := "success", "info"
		status := http.StatusOK
		if err != nil {
			status, outcome, level = statusFromError(err), "failed", "error"
			if terminalRequestError(err) {
				outcome, level = "cancelled", "info"
			} else if codeFromError(err, "") == "model_route_cooldown" {
				outcome, level = "cooldown", "warn"
			}
		}
		run.logStorageError("finish", run.activity.finish(outcome, now))
		fields := diagnosticErrorFields(err)
		fields["operation_id"], fields["route"], fields["status_code"] = operation, safeRoot, status
		fields["outcome"], fields["attempts"], fields["elapsed_ms"] = outcome, run.attempt, now.Sub(run.started).Milliseconds()
		logModelRouterEvent(callbackID, level, "model_router.route.complete", fields)
		if recovered != nil {
			panic(recovered)
		}
	}()
	succeeded, err := run.visit(route, nil, stream)
	if succeeded || err != nil {
		return err
	}
	if run.contextExcluded {
		return newRouteError(http.StatusRequestEntityTooLarge, "model_route_context_exceeded", route.Alias,
			fmt.Sprintf("no available candidate for model route %q fits the estimated token budget", route.Alias),
			fmt.Sprintf("estimated input %d tokens, requested output %d tokens", run.budget.input, run.budget.output))
	}
	if run.lastErr == nil && run.retryAfter > 0 {
		return cooldownRouteError(route, run.retryAfter)
	}
	var detail string
	if run.lastErr != nil {
		detail = run.lastErr.Error()
	}
	return newRouteError(http.StatusServiceUnavailable, "model_route_unavailable", route.Alias,
		fmt.Sprintf("no available candidate for model route %q", route.Alias), detail)
}

func sortedStatuses(statuses map[int]struct{}) []int {
	result := make([]int, 0, len(statuses))
	for status := range statuses {
		result = append(result, status)
	}
	slices.Sort(result)
	return result
}

func syncCatalog(load func() ([]catalogModel, error)) func() ([]catalogModel, error) {
	return sync.OnceValues(func() ([]catalogModel, error) {
		if load == nil {
			return nil, errors.New("CPA model catalog unavailable")
		}
		return load()
	})
}

func (run *routeExecution) visit(route modelRoute, path []string, stream bool) (bool, error) {
	key := routeKey(route.Alias)
	path = append(path, route.Alias)
	if run.groups[key] {
		run.event("debug", activityEvent{Event: "skip", Path: path, Reason: "group_already_visited"})
		return false, nil
	}
	run.groups[key] = true
	labels := make([]string, 0, len(route.Targets))
	weights := make([]int, 0, len(route.Targets))
	for _, target := range route.Targets {
		labels = append(labels, diagnosticModelName(target.label(), clientCredential(run.request.Headers)))
		weights = append(weights, target.Weight)
	}
	logModelRouterEvent(run.callbackID, "debug", "model_router.route.group", map[string]any{
		"operation_id": run.operation, "path": run.safePath(path), "strategy": route.Strategy,
		"cooldown_seconds": route.CooldownSeconds, "members": labels, "weights": weights,
	})
	excluded := make(map[string]struct{}, len(route.Targets))
	for {
		if err := run.ctx.Err(); err != nil {
			return false, err
		}
		selection := run.plugin.runtime.SelectExcluding(route, excluded)
		for _, cooling := range selection.cooling {
			excluded[cooling.target.key()] = struct{}{}
			run.cooling(path, cooling.target, cooling.wait)
		}
		member := selection.target
		if member.Model == "" && member.Group == "" {
			return false, nil
		}
		excluded[member.key()] = struct{}{}
		if member.Group != "" {
			child, _ := run.plugin.matchingRoute(member.Group)
			run.event("debug", activityEvent{Event: "select_group", Path: path, Target: child.Alias, Reason: route.Strategy})
			if ok, err := run.visit(child, path, stream); ok || err != nil {
				return ok, err
			}
			continue
		}
		if member.Family != "" {
			if ok, err := run.visitFamily(route, path, member, stream); ok || err != nil {
				return ok, err
			}
			continue
		}
		if ok, err := run.tryLeaf(route, path, member, member, stream); ok || err != nil {
			return ok, err
		}
	}
}

func (run *routeExecution) visitFamily(route modelRoute, path []string, member modelTarget, stream bool) (bool, error) {
	inventory, err := run.inventory()
	providers := compatibleProviders(inventory, member.Model)
	if err != nil || len(providers) == 0 {
		reason := "family_empty"
		if err != nil {
			reason = "catalog_unavailable"
		}
		run.event("warn", activityEvent{Event: "skip", Path: path, Target: member.label(), Status: http.StatusServiceUnavailable, Reason: reason})
		failure := statusError{status: http.StatusServiceUnavailable, code: reason, message: "compatible model pool unavailable: " + reason}
		if !eligibleRouteFailure(failure, run.policy) {
			return false, failure
		}
		run.lastErr = failure
		return false, nil
	}
	providers = run.plugin.runtime.rotateFamily(route, member, providers)
	for _, provider := range providers {
		leaf := modelTarget{Provider: provider, Model: member.Model}
		if wait := run.plugin.runtime.leafCooldown(route, leaf); wait > 0 {
			run.cooling(path, leaf, wait)
			continue
		}
		if ok, err := run.tryLeaf(route, path, member, leaf, stream); ok || err != nil {
			return ok, err
		}
	}
	return false, nil
}

func (run *routeExecution) tryLeaf(route modelRoute, path []string, member, leaf modelTarget, stream bool) (bool, error) {
	if err := run.ctx.Err(); err != nil {
		return false, err
	}
	if run.attempt > 0 {
		if err := checkHostRequest(run.callbackID); err != nil {
			return false, err
		}
	}
	if route.CheckContext {
		if run.budget == nil {
			run.budget = estimateBudget(run.body.body)
		}
		if !run.budget.fits(member) {
			run.contextExcluded = true
			run.event("warn", activityEvent{Event: "skip", Path: path, Target: member.label(), Model: leaf.Model, Provider: leaf.Provider,
				Reason: "context_window_exceeded"})
			return false, nil
		}
	}
	model := targetModel(run.requestedModel, leaf.Model)
	key := dispatchKey{provider: leaf.Provider, model: model}
	event := activityEvent{Event: "dispatch", Path: path, Target: member.label(), Model: model, Provider: leaf.Provider}
	if run.dispatched[key] {
		event.Event, event.Reason = "skip", "already_dispatched"
		run.event("debug", event)
		return false, nil
	}
	run.dispatched[key] = true
	run.attempt++
	event.Attempt, event.Reason = run.attempt, route.Strategy
	run.event("debug", event)
	started := time.Now()
	request := hostRequest(run.request, run.body, model, stream)
	request.ForcedProvider = leaf.Provider
	request.CallerScope = executorMetadata(run.request, pluginapi.CallerScopeMetadataKey)
	finish := run.attribution.beginDispatch(run.operation, run.root.Alias, request, run.request.Headers, run.attempt, run.traceID, run.callbackID, run.activity)
	if stream {
		setStreamPhase(run.ctx, "start_stream", model, run.attempt)
	}
	emitted, err := run.dispatch(request, func() {
		first := event
		first.Event, first.ElapsedMS = "first_payload", time.Since(started).Milliseconds()
		run.event("debug", first)
	})
	if stream {
		if requestErr := checkHostRequest(run.callbackID); requestErr != nil && terminalRequestError(requestErr) {
			err = requestErr
		}
	}
	if stream && run.ctx.Err() == nil && (err == nil || !terminalRequestError(err)) {
		setStreamPhase(run.ctx, "dispatch_complete", model, run.attempt)
	}
	event.Event, event.ElapsedMS, event.Status = "result", time.Since(started).Milliseconds(), statusFromError(err)
	if err == nil {
		event.Status = http.StatusOK
	}
	failure := diagnosticErrorFields(err)
	event.ErrorCode, _ = failure["error_code"].(string)
	event.Cause, _ = failure["cause"].(string)
	finish(event.Status, err)
	if ctxErr := run.ctx.Err(); ctxErr != nil {
		event.Reason = "cancelled"
		run.event("debug", event)
		return false, ctxErr
	}
	if err == nil {
		event.Reason = "success"
		run.event("debug", event)
		return true, nil
	}
	retry := eligibleRouteFailure(err, run.policy)
	if retry {
		run.plugin.runtime.coolLeaf(route, leaf)
	}
	level := "debug"
	switch {
	case emitted:
		event.Reason = "payload_started"
	case terminalRequestError(err):
		event.Reason = "cancelled"
	case retry:
		event.Reason, level = "retryable_failure", "warn"
	default:
		event.Reason = "terminal_failure"
	}
	run.event(level, event)
	if emitted || !retry {
		return false, err
	}
	run.lastErr = err
	return false, nil
}

func (run *routeExecution) cooling(path []string, target modelTarget, wait time.Duration) {
	if run.retryAfter == 0 || wait < run.retryAfter {
		run.retryAfter = wait
	}
	run.event("debug", activityEvent{Event: "skip", Path: path, Target: target.label(),
		Model: target.Model, Provider: target.Provider, Reason: "cooldown", RetryMS: wait.Milliseconds()})
}

func (run *routeExecution) safePath(path []string) []string {
	safe := make([]string, len(path))
	credential := clientCredential(run.request.Headers)
	for i, value := range path {
		safe[i] = diagnosticModelName(value, credential)
	}
	return safe
}

func (run *routeExecution) event(level string, event activityEvent) {
	credential := clientCredential(run.request.Headers)
	event.Time = time.Now().UTC()
	event.Path = run.safePath(event.Path)
	event.Target = diagnosticModelName(event.Target, credential)
	event.Model = diagnosticModelName(event.Model, credential)
	event.Provider = diagnosticModelName(event.Provider, credential)
	run.logStorageError(event.Event, run.activity.append(event))
	logModelRouterEvent(run.callbackID, level, "model_router.route."+event.Event, map[string]any{
		"operation_id": run.operation, "path": event.Path, "target": event.Target,
		"provider": event.Provider, "model": event.Model, "attempt": event.Attempt,
		"reason": event.Reason, "cause": event.Cause, "error_code": event.ErrorCode,
		"status_code": event.Status, "elapsed_ms": event.ElapsedMS, "retry_ms": event.RetryMS,
	})
}

func (run *routeExecution) logStorageError(phase string, err error) {
	if err != nil {
		fields := diagnosticErrorFields(err)
		fields["operation_id"], fields["phase"] = run.operation, phase
		fields["reason"] = "activity_storage_unavailable"
		logModelRouterEvent(run.callbackID, "warn", "model_router.route.storage_degraded", fields)
	}
}

func executorMetadata(request pluginapi.ExecutorRequest, key string) string {
	value, _ := request.Metadata[key].(string)
	return strings.TrimSpace(value)
}

func requestedRouteModel(request pluginapi.ExecutorRequest) string {
	model, _, hasSuffix := splitThinkingSuffix(request.Model)
	original := executorMetadata(request, executor.RequestedModelMetadataKey)
	originalBase, _, originalHasSuffix := splitThinkingSuffix(original)
	if !hasSuffix && originalHasSuffix && strings.EqualFold(model, originalBase) {
		return original
	}
	return strings.TrimSpace(request.Model)
}
