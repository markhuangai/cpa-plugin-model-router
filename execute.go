package main

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

type modelHost interface {
	Execute(pluginapi.HostModelExecutionRequest) (pluginapi.HostModelExecutionResponse, error)
	StartStream(pluginapi.HostModelExecutionRequest) (pluginapi.HostModelStreamResponse, error)
	ReadStream(string) (pluginapi.HostModelStreamReadResponse, error)
	CloseStream(string) error
	Emit(string, []byte) error
	ClosePluginStream(string, string)
}

func (p *modelRouterPlugin) executeWithHost(request pluginapi.ExecutorRequest, host modelHost) (pluginapi.ExecutorResponse, error) {
	if p == nil || host == nil {
		return pluginapi.ExecutorResponse{}, statusError{status: http.StatusBadGateway, message: "model router host callback is unavailable"}
	}
	request.Model = requestedRouteModel(request)
	route, ok := p.matchingRoute(request.Model)
	if !ok {
		return pluginapi.ExecutorResponse{}, statusError{status: http.StatusBadGateway, message: "no model route matched executor request"}
	}
	requestedModel := strings.TrimSpace(request.Model)
	var result pluginapi.ExecutorResponse
	attempt := -1
	err := p.runRoute(context.Background(), request, route, false, modelHostCallbackID(host),
		func(request pluginapi.HostModelExecutionRequest, _ func()) (bool, error) {
			attempt++
			response, err := host.Execute(request)
			if err != nil {
				return false, err
			}
			status := response.StatusCode
			if status != 0 && (status < 200 || status >= 300) {
				return false, statusError{status: status, message: hostStatusMessage(request.Model, status, response.Body)}
			}
			result = pluginapi.ExecutorResponse{
				Payload: rewriteResponseModel(response.Body, requestedModel),
				Headers: cloneHeader(response.Headers),
				Metadata: map[string]any{
					"route_alias": route.Alias, "selected_model": request.Model, "selected_index": attempt,
				},
			}
			return false, nil
		})
	return result, err
}

func hostRequest(request pluginapi.ExecutorRequest, bodyInfo executionBody, model string, stream bool) pluginapi.HostModelExecutionRequest {
	return pluginapi.HostModelExecutionRequest{
		EntryProtocol: bodyInfo.entryProtocol,
		ExitProtocol:  bodyInfo.responseProtocol,
		Model:         model,
		Stream:        stream,
		Body:          requestBodyForTarget(bodyInfo.body, model),
		Headers:       sanitizeNestedHeaders(request.Headers),
		Query:         cloneValues(request.Query),
		Alt:           request.Alt,
	}
}

func hostStatusMessage(model string, status int, body []byte) string {
	message := fmt.Sprintf("host model %s returned status %d", model, status)
	detail := strings.TrimSpace(string(body))
	if len(detail) > 512 {
		detail = detail[:512]
	}
	if detail != "" {
		message += ": " + detail
	}
	return message
}

func cooldownRouteError(route modelRoute, retryAfter time.Duration) error {
	seconds := int(math.Ceil(retryAfter.Seconds()))
	if seconds < 1 {
		seconds = 1
	}
	return newRouteError(http.StatusTooManyRequests, "model_route_cooldown", route.Alias, fmt.Sprintf("all candidates for model route %q are cooling down", route.Alias), fmt.Sprintf("retry after %d seconds", seconds))
}
