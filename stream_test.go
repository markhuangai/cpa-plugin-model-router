package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func TestExecuteStreamAvailabilityFailures(t *testing.T) {
	for _, status := range []int{400, 401, 402, 429} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			plugin := testRouterPlugin(testModelRoute("smart", routeStrategyPriority, 30, "provider-a", "provider-b"))
			host := &fakeModelHost{reads: make(map[string][]pluginapi.HostModelStreamReadResponse)}
			host.start = func(request pluginapi.HostModelExecutionRequest) (pluginapi.HostModelStreamResponse, error) {
				if request.Model == "provider-a" {
					return pluginapi.HostModelStreamResponse{}, statusError{status: status, message: missingProviderErrorBody}
				}
				host.reads["stream-b"] = []pluginapi.HostModelStreamReadResponse{{Payload: []byte("data: {\"model\":\"provider-b\"}\n\n"), Done: true}}
				return pluginapi.HostModelStreamResponse{StatusCode: 200, StreamID: "stream-b"}, nil
			}
			for range 2 {
				if err := plugin.executeStreamWithHost(t.Context(), pluginapi.ExecutorRequest{Model: "smart"}, "plugin-stream", host, nil); err != nil {
					t.Fatal(err)
				}
			}
			if len(host.startCalls) != 3 || host.startCalls[0].Model != "provider-a" || host.startCalls[1].Model != "provider-b" || host.startCalls[2].Model != "provider-b" {
				t.Fatalf("calls = %#v, want first target, fallback, then cooled-target skip", host.startCalls)
			}
			if len(host.emitted) != 2 || !strings.Contains(string(host.emitted[0]), `"model":"smart"`) {
				t.Fatalf("emitted = %q", host.emitted)
			}
		})
	}
}

func TestStartStreamPreservesStartupErrors(t *testing.T) {
	for _, status := range []int{400, 422, 429} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			plugin := testRouterPluginFromConfig(t, `fallback:
  no_fallback_on_status: [400, 429]
routes:
  - alias: smart
    models: [provider-a, provider-b]
`)
			closed := make(chan string, 1)
			host := &fakeModelHost{
				start: func(pluginapi.HostModelExecutionRequest) (pluginapi.HostModelStreamResponse, error) {
					return pluginapi.HostModelStreamResponse{StatusCode: status}, errors.New(missingProviderErrorBody)
				},
				closePlugin: func(_, message string) { closed <- message },
			}
			envelope := startTestStream(t, plugin, host)
			if envelope.OK || envelope.Error == nil || envelope.Error.HTTPStatus != status || envelope.Error.Message != missingProviderErrorBody {
				t.Fatalf("startup envelope = %#v", envelope)
			}
			if message := waitTestStreamClose(t, closed); message != missingProviderErrorBody || len(host.startCalls) != 1 {
				t.Fatalf("close = %q, calls = %#v", message, host.startCalls)
			}
			host.start = func(pluginapi.HostModelExecutionRequest) (pluginapi.HostModelStreamResponse, error) {
				return pluginapi.HostModelStreamResponse{StatusCode: 200, StreamID: "stream-a"}, nil
			}
			host.reads = map[string][]pluginapi.HostModelStreamReadResponse{"stream-a": {{Done: true}}}
			if next := startTestStream(t, plugin, host); !next.OK {
				t.Fatalf("next startup = %#v", next)
			}
			if message := waitTestStreamClose(t, closed); message != "" || len(host.startCalls) != 2 || host.startCalls[1].Model != "provider-a" {
				t.Fatalf("rejected startup cooled preferred target: close = %q, calls = %#v", message, host.startCalls)
			}
		})
	}
}

func TestStartStreamMissingProvidersExhaustRoute(t *testing.T) {
	plugin := testRouterPlugin(testModelRoute("smart", routeStrategyPriority, 30, "provider-a", "provider-b"))
	closed := make(chan string, 1)
	host := &fakeModelHost{
		start: func(pluginapi.HostModelExecutionRequest) (pluginapi.HostModelStreamResponse, error) {
			return pluginapi.HostModelStreamResponse{}, statusError{status: 400, message: missingProviderErrorBody}
		},
		closePlugin: func(_, message string) { closed <- message },
	}
	for _, want := range []struct {
		status int
		code   string
	}{{503, "model_route_unavailable"}, {429, "model_route_cooldown"}} {
		envelope := startTestStream(t, plugin, host)
		if envelope.OK || envelope.Error == nil || envelope.Error.HTTPStatus != want.status || envelope.Error.Code != want.code {
			t.Fatalf("startup envelope = %#v, want %#v", envelope, want)
		}
		waitTestStreamClose(t, closed)
	}
	if len(host.startCalls) != 2 {
		t.Fatalf("exhausted stream calls = %#v", host.startCalls)
	}
}

func TestStartStreamReturnsBeforeBlockedEmit(t *testing.T) {
	plugin := testRouterPlugin(testModelRoute("smart", routeStrategyPriority, 30, "provider-a"))
	closed := make(chan string, 1)
	release := make(chan struct{})
	emitting := make(chan struct{}, 1)
	host := &fakeModelHost{
		start: func(pluginapi.HostModelExecutionRequest) (pluginapi.HostModelStreamResponse, error) {
			return pluginapi.HostModelStreamResponse{StatusCode: 200, StreamID: "stream-a"}, nil
		},
		reads: map[string][]pluginapi.HostModelStreamReadResponse{"stream-a": {{Payload: []byte("data: {\"model\":\"provider-a\"}\n\n"), Done: true}}},
		emit: func(string, []byte) error {
			emitting <- struct{}{}
			<-release
			return nil
		},
		closePlugin: func(_, message string) { closed <- message },
	}
	func() {
		defer close(release)
		if envelope := startTestStream(t, plugin, host); !envelope.OK {
			t.Fatalf("startup envelope = %#v", envelope)
		}
		select {
		case <-emitting:
		case <-time.After(5 * time.Second):
			t.Fatal("stream never reached emission")
		}
	}()
	if message := waitTestStreamClose(t, closed); message != "" || !strings.Contains(string(host.emitted[0]), `"model":"smart"`) {
		t.Fatalf("close = %q, emitted = %q", message, host.emitted)
	}
}

func TestStartStreamCommitsOnPartialPayload(t *testing.T) {
	plugin := testRouterPlugin(testModelRoute("smart", routeStrategyPriority, 30, "provider-a", "provider-b"))
	closed := make(chan string, 1)
	release := make(chan struct{})
	reads := 0
	host := &fakeModelHost{
		start: func(pluginapi.HostModelExecutionRequest) (pluginapi.HostModelStreamResponse, error) {
			return pluginapi.HostModelStreamResponse{StatusCode: 200, StreamID: "stream-a"}, nil
		},
		read: func(string) (pluginapi.HostModelStreamReadResponse, error) {
			reads++
			if reads == 1 {
				return pluginapi.HostModelStreamReadResponse{Payload: []byte(`data: {"model":`)}, nil
			}
			<-release
			return pluginapi.HostModelStreamReadResponse{Error: "status 429: late rate limit", Done: true}, nil
		},
		closePlugin: func(_, message string) { closed <- message },
	}
	func() {
		defer close(release)
		if envelope := startTestStream(t, plugin, host); !envelope.OK {
			t.Fatalf("partial-payload startup = %#v", envelope)
		}
	}()
	if message := waitTestStreamClose(t, closed); !strings.Contains(message, "429") || len(host.startCalls) != 1 || len(host.emitted) != 0 {
		t.Fatalf("close = %q, calls = %#v, emitted = %q", message, host.startCalls, host.emitted)
	}
}

func TestStartStreamPanicBeforePayload(t *testing.T) {
	plugin := testRouterPlugin(testModelRoute("smart", routeStrategyPriority, 30, "provider-a"))
	closed := make(chan string, 1)
	host := &fakeModelHost{
		start: func(pluginapi.HostModelExecutionRequest) (pluginapi.HostModelStreamResponse, error) {
			panic("fixture panic")
		},
		closePlugin: func(_, message string) { closed <- message },
	}
	envelope := startTestStream(t, plugin, host)
	if envelope.OK || envelope.Error == nil || !strings.Contains(envelope.Error.Message, "fixture panic") {
		t.Fatalf("panic startup = %#v", envelope)
	}
	if message := waitTestStreamClose(t, closed); message != envelope.Error.Message {
		t.Fatalf("panic close = %q", message)
	}
}

func startTestStream(t *testing.T, plugin *modelRouterPlugin, host modelHost) abiEnvelope {
	t.Helper()
	result := make(chan abiEnvelope, 1)
	errors := make(chan error, 1)
	go func() {
		raw, err := plugin.startStream(executorRPCRequest{ExecutorRequest: pluginapi.ExecutorRequest{Model: "smart", SourceFormat: "openai"}, StreamID: "plugin-stream"}, host)
		var envelope abiEnvelope
		if err == nil {
			err = json.Unmarshal(raw, &envelope)
		}
		if err != nil {
			errors <- err
			return
		}
		result <- envelope
	}()
	select {
	case envelope := <-result:
		return envelope
	case err := <-errors:
		t.Fatal(err)
	case <-time.After(5 * time.Second):
		t.Fatal("stream startup did not return")
	}
	return abiEnvelope{}
}

func waitTestStreamClose(t *testing.T, closed <-chan string) string {
	t.Helper()
	select {
	case message := <-closed:
		return message
	case <-time.After(5 * time.Second):
		t.Fatal("plugin stream was not closed")
		return ""
	}
}

// StartStream may report the upstream status alongside the error. A 400 carried
// that way must move the request to the next target when the configuration lists
// it, rather than be treated as an ambiguous failure.
func TestExecuteStreamFailsOverWhenStartReturnsStatusWithError(t *testing.T) {
	plugin := testRouterPluginFromConfig(t, `
fallback:
  fallback_on_status: [400]
routes:
  - alias: smart
    cooldown_seconds: 30
    targets:
      - model: provider-a
      - model: provider-b
`)
	host := &fakeModelHost{reads: map[string][]pluginapi.HostModelStreamReadResponse{
		"stream-b": {
			{Payload: []byte(`data: {"model":"provider-b"}` + "\n\n"), Done: true},
		},
	}}
	host.start = func(request pluginapi.HostModelExecutionRequest) (pluginapi.HostModelStreamResponse, error) {
		if request.Model == "provider-a" {
			return pluginapi.HostModelStreamResponse{StatusCode: 400}, errors.New(`{"error":{"message":"reasoning settings conflict","code":"convert_request_failed"}}`)
		}
		return pluginapi.HostModelStreamResponse{StatusCode: 200, StreamID: "stream-b"}, nil
	}
	err := plugin.executeStreamWithHost(context.Background(), pluginapi.ExecutorRequest{Model: "smart", SourceFormat: "openai"}, "plugin-stream", host, nil)
	if err != nil {
		t.Fatalf("executeStreamWithHost() error = %v", err)
	}
	if len(host.startCalls) != 2 {
		t.Fatalf("a 400 reported with the error must fail over, start calls = %d", len(host.startCalls))
	}
}

func TestExecuteStreamDoesNotFailOverOnRequestError(t *testing.T) {
	plugin := testRouterPlugin(testModelRoute("smart", routeStrategyPriority, 30, "provider-a", "provider-b"))
	rejected := &fakeModelHost{start: func(pluginapi.HostModelExecutionRequest) (pluginapi.HostModelStreamResponse, error) {
		return pluginapi.HostModelStreamResponse{StatusCode: 400}, errors.New(`{"error":{"message":"invalid request"}}`)
	}}
	err := plugin.executeStreamWithHost(context.Background(), pluginapi.ExecutorRequest{Model: "smart", SourceFormat: "openai"}, "plugin-stream", rejected, nil)
	if statusFromError(err) != 400 || len(rejected.startCalls) != 1 {
		t.Fatalf("executeStreamWithHost() error = %v, start calls = %d", err, len(rejected.startCalls))
	}
	healthy := &fakeModelHost{reads: map[string][]pluginapi.HostModelStreamReadResponse{
		"stream-a": {
			{Payload: []byte(`data: {"model":"provider-a"}` + "\n\n"), Done: true},
		},
	}}
	healthy.start = func(pluginapi.HostModelExecutionRequest) (pluginapi.HostModelStreamResponse, error) {
		return pluginapi.HostModelStreamResponse{StatusCode: 200, StreamID: "stream-a"}, nil
	}
	if err := plugin.executeStreamWithHost(context.Background(), pluginapi.ExecutorRequest{Model: "smart", SourceFormat: "openai"}, "plugin-stream", healthy, nil); err != nil {
		t.Fatalf("a valid stream after a rejected one must still reach a provider: %v", err)
	}
	if len(healthy.startCalls) != 1 {
		t.Fatalf("valid stream calls = %d, want 1", len(healthy.startCalls))
	}
	if model := healthy.startCalls[0].Model; model != "provider-a" {
		t.Fatalf("the rejected stream must not cool the preferred target, valid stream selected %q", model)
	}
}

func TestExecuteStreamDoesNotFailOverOnExcludedStatusFromError(t *testing.T) {
	plugin := testRouterPluginFromConfig(t, `
fallback:
  fallback_on_status: [400]
  no_fallback_on_status: [429]
routes:
  - alias: smart
    targets:
      - model: provider-a
      - model: provider-b
`)
	host := &fakeModelHost{start: func(pluginapi.HostModelExecutionRequest) (pluginapi.HostModelStreamResponse, error) {
		return pluginapi.HostModelStreamResponse{}, statusError{status: 429, message: "rate limit exceeded"}
	}}
	err := plugin.executeStreamWithHost(context.Background(), pluginapi.ExecutorRequest{Model: "smart"}, "plugin-stream", host, nil)
	if statusFromError(err) != 429 || len(host.startCalls) != 1 {
		t.Fatalf("executeStreamWithHost() error = %v, start calls = %d, want status 429 and one call", err, len(host.startCalls))
	}
}

func TestExecuteStreamFailsOverBeforePayload(t *testing.T) {
	plugin := testRouterPlugin(testModelRoute("smart", routeStrategyPriority, 30, "provider-a", "provider-b"))
	host := &fakeModelHost{reads: map[string][]pluginapi.HostModelStreamReadResponse{
		"stream-b": {
			{Payload: []byte(`data: {"model":"provider-b",`), Done: false},
			{Payload: []byte(`"choices":[]}` + "\n\n"), Done: true},
		},
	}}
	host.start = func(request pluginapi.HostModelExecutionRequest) (pluginapi.HostModelStreamResponse, error) {
		if request.Model == "provider-a" {
			return pluginapi.HostModelStreamResponse{StatusCode: 429}, nil
		}
		return pluginapi.HostModelStreamResponse{StatusCode: 200, StreamID: "stream-b"}, nil
	}
	err := plugin.executeStreamWithHost(context.Background(), pluginapi.ExecutorRequest{Model: "smart", SourceFormat: "openai"}, "plugin-stream", host, nil)
	if err != nil {
		t.Fatalf("executeStreamWithHost() error = %v", err)
	}
	if len(host.startCalls) != 2 || len(host.emitted) != 1 {
		t.Fatalf("start calls = %d, emitted = %d", len(host.startCalls), len(host.emitted))
	}
	if payload := string(host.emitted[0]); !strings.Contains(payload, `"model":"smart"`) || strings.Contains(payload, "provider-b") {
		t.Fatalf("emitted payload = %q", payload)
	}
}

func TestExecuteStreamDoesNotRetryAfterPayload(t *testing.T) {
	plugin := testRouterPlugin(testModelRoute("smart", routeStrategyPriority, 30, "provider-a", "provider-b"))
	host := &fakeModelHost{reads: map[string][]pluginapi.HostModelStreamReadResponse{
		"stream-a": {
			{Payload: []byte(`data: {"model":"provider-a"}` + "\n\n")},
			{Error: "status 429: late rate limit", Done: true},
		},
	}}
	host.start = func(pluginapi.HostModelExecutionRequest) (pluginapi.HostModelStreamResponse, error) {
		return pluginapi.HostModelStreamResponse{StatusCode: 200, StreamID: "stream-a"}, nil
	}
	err := plugin.executeStreamWithHost(context.Background(), pluginapi.ExecutorRequest{Model: "smart"}, "plugin-stream", host, nil)
	if statusFromError(err) != 429 || len(host.startCalls) != 1 || len(host.emitted) != 1 {
		t.Fatalf("error = %v, start calls = %d, emitted = %d", err, len(host.startCalls), len(host.emitted))
	}
}

func TestExecuteStreamAttemptsWeightedTargetOncePerRequest(t *testing.T) {
	route := modelRoute{
		Alias:           "weighted",
		Strategy:        routeStrategyRoundRobin,
		CooldownSeconds: 30,
		Targets: []modelTarget{
			{Model: "a", Weight: 3},
			{Model: "b", Weight: 1},
		},
	}
	plugin := testRouterPlugin(route)
	host := &fakeModelHost{}
	host.start = func(request pluginapi.HostModelExecutionRequest) (pluginapi.HostModelStreamResponse, error) {
		return pluginapi.HostModelStreamResponse{StatusCode: 429}, statusError{status: 429, message: request.Model + " unavailable"}
	}
	err := plugin.executeStreamWithHost(context.Background(), pluginapi.ExecutorRequest{Model: "weighted"}, "plugin-stream", host, nil)
	if statusFromError(err) != 503 || codeFromError(err, "") != "model_route_unavailable" {
		t.Fatalf("executeStreamWithHost() error = %v", err)
	}
	if len(host.startCalls) != 2 || host.startCalls[0].Model != "a" || host.startCalls[1].Model != "b" {
		t.Fatalf("weighted stream calls = %#v, want a then b once", host.startCalls)
	}
}

func TestStreamModelRewriterBuffersSplitSSE(t *testing.T) {
	rewriter := newStreamModelRewriter("smart")
	if first := rewriter.Rewrite([]byte(`data: {"model":"physical",`)); first != nil {
		t.Fatalf("first Rewrite() = %q", first)
	}
	second := rewriter.Rewrite([]byte(`"choices":[]}` + "\n\n"))
	if payload := string(second); !strings.Contains(payload, `"model":"smart"`) || strings.Contains(payload, "physical") {
		t.Fatalf("second Rewrite() = %q", payload)
	}
	if tail := rewriter.Finish(); tail != nil {
		t.Fatalf("Finish() = %q", tail)
	}
}

func TestStreamModelRewriterSeparatesResponsesEventAndDataChunks(t *testing.T) {
	rewriter := newStreamModelRewriter("responses-router-alias")
	if first := rewriter.Rewrite([]byte("event: response.created")); first != nil {
		t.Fatalf("first Rewrite() = %q", first)
	}
	second := rewriter.Rewrite([]byte(`data: {"type":"response.created","response":{"model":"physical-model"}}`))
	payload := string(second)
	if !strings.HasPrefix(payload, "event: response.created\ndata: ") {
		t.Fatalf("second Rewrite() did not preserve the SSE line boundary: %q", payload)
	}
	if !strings.Contains(payload, `"model":"responses-router-alias"`) || strings.Contains(payload, "physical-model") {
		t.Fatalf("second Rewrite() did not rewrite response.model: %q", payload)
	}
	if tail := rewriter.Finish(); tail != nil {
		t.Fatalf("Finish() = %q", tail)
	}
}

func TestStreamModelRewriterPreservesResponsesEventDataPairs(t *testing.T) {
	rewriter := newStreamModelRewriter("responses-router-alias")
	chunks := []string{
		"event: response.created",
		`data: {"type":"response.created","response":{"model":"physical-model"}}`,
		"event: response.output_text.delta",
		`data: {"type":"response.output_text.delta","delta":"OK"}`,
		"event: response.completed",
		`data: {"type":"response.completed","response":{"model":"physical-model"}}`,
	}
	var outputs []string
	for _, chunk := range chunks {
		if rewritten := rewriter.Rewrite([]byte(chunk)); len(rewritten) > 0 {
			outputs = append(outputs, string(rewritten))
		}
	}
	if tail := rewriter.Finish(); len(tail) > 0 {
		outputs = append(outputs, string(tail))
	}
	wantEvents := []string{"response.created", "response.output_text.delta", "response.completed"}
	if len(outputs) != len(wantEvents) {
		t.Fatalf("rewritten outputs = %#v, want %d event/data pairs", outputs, len(wantEvents))
	}
	for index, event := range wantEvents {
		if !strings.HasPrefix(outputs[index], "event: "+event+"\ndata: ") {
			t.Fatalf("rewritten pair %d = %q", index, outputs[index])
		}
	}
	combined := strings.Join(outputs, "\n\n")
	if !strings.Contains(combined, "response.completed") || strings.Count(combined, `"model":"responses-router-alias"`) != 2 || strings.Contains(combined, "physical-model") {
		t.Fatalf("rewritten stream = %q", combined)
	}
}

func TestStreamModelRewriterSeparatesGluedSSEEvents(t *testing.T) {
	rewriter := newStreamModelRewriter("smart")
	payload := rewriter.Rewrite([]byte(`data: {"model":"one"}data: {"model":"two"}`))
	if strings.Count(string(payload), `"model":"smart"`) != 2 || strings.Contains(string(payload), `}data:`) {
		t.Fatalf("Rewrite() = %q", payload)
	}
}

func TestStreamModelRewriterForwardsKeepAliveComments(t *testing.T) {
	rewriter := newStreamModelRewriter("responses-router-alias")
	chunks := []string{
		"event: response.created",
		`data: {"type":"response.created","response":{"model":"physical-model"}}`,
		": keep-alive",
		"event: response.output_item.added",
		`data: {"type":"response.output_item.added","item":{"type":"reasoning"}}`,
		": keep-alive",
		"event: response.completed",
		`data: {"type":"response.completed","response":{"model":"physical-model"}}`,
	}
	var outputs []string
	for _, chunk := range chunks {
		if rewritten := rewriter.Rewrite([]byte(chunk)); len(rewritten) > 0 {
			outputs = append(outputs, string(rewritten))
		}
	}
	if tail := rewriter.Finish(); len(tail) > 0 {
		t.Fatalf("Finish() = %q, want every event forwarded before the stream ends", tail)
	}
	want := []string{"event: response.created\ndata: ", ": keep-alive", "event: response.output_item.added\ndata: ", ": keep-alive", "event: response.completed\ndata: "}
	if len(outputs) != len(want) {
		t.Fatalf("rewritten outputs = %#v, want %d", outputs, len(want))
	}
	for index, prefix := range want {
		if !strings.HasPrefix(outputs[index], prefix) {
			t.Fatalf("output %d = %q, want prefix %q", index, outputs[index], prefix)
		}
	}
	combined := strings.Join(outputs, "\n")
	if strings.Count(combined, `"model":"responses-router-alias"`) != 2 || strings.Contains(combined, "physical-model") {
		t.Fatalf("rewritten stream = %q", combined)
	}
}

func TestStreamModelRewriterForwardsCommentBetweenEventAndData(t *testing.T) {
	rewriter := newStreamModelRewriter("responses-router-alias")
	var outputs []string
	for _, chunk := range []string{
		"event: response.completed",
		": keep-alive\n\n",
		`data: {"type":"response.completed","response":{"model":"physical-model"}}`,
	} {
		if rewritten := rewriter.Rewrite([]byte(chunk)); len(rewritten) > 0 {
			outputs = append(outputs, string(rewritten))
		}
	}
	if tail := rewriter.Finish(); len(tail) > 0 {
		t.Fatalf("Finish() = %q", tail)
	}
	if len(outputs) != 2 || outputs[0] != ": keep-alive\n\n" || !strings.HasPrefix(outputs[1], "event: response.completed\ndata: ") || !strings.Contains(outputs[1], `"model":"responses-router-alias"`) {
		t.Fatalf("rewritten outputs = %#v", outputs)
	}
}

func TestStreamModelRewriterForwardsSplitCommentBeforePendingEvent(t *testing.T) {
	const header = "event: response.completed\n"
	const payload = `data: {"type":"response.completed","response":{"model":"physical"}}` + "\n\n"
	const want = ": keep-alive\n" + header + `data: {"type":"response.completed","response":{"model":"alias"}}` + "\n\n"
	for _, chunks := range [][]string{
		{header, ": keep-", "alive\n", payload},
		{header, ": keep-", "al", "ive\n" + payload},
		{": keep-", "alive\n" + header + payload},
	} {
		rewriter := newStreamModelRewriter("alias")
		var output strings.Builder
		for _, chunk := range chunks {
			output.Write(rewriter.Rewrite([]byte(chunk)))
		}
		if output.String() != want {
			t.Errorf("Rewrite(%q) = %q, want %q", chunks, output.String(), want)
		}
		if tail := rewriter.Finish(); len(tail) != 0 {
			t.Errorf("Finish() = %q", tail)
		}
	}
}

func TestStreamModelRewriterKeepsSplitPayloadStartingWithColon(t *testing.T) {
	rewriter := newStreamModelRewriter("smart")
	if first := rewriter.Rewrite([]byte(`data: {"model"`)); first != nil {
		t.Fatalf("first Rewrite() = %q", first)
	}
	second := string(rewriter.Rewrite([]byte(`:"physical"}` + "\n\n")))
	if !strings.Contains(second, `"model":"smart"`) || strings.Contains(second, "physical") {
		t.Fatalf("second Rewrite() = %q", second)
	}
}

func TestStreamModelRewriterConsumesSplitDelimiterBeforeComment(t *testing.T) {
	for _, eol := range []string{"\n", "\r\n"} {
		delimiter := eol + eol
		frame := func(event, model string) string {
			return fmt.Sprintf("event: %s%sdata: {\"type\":%q,\"response\":{\"model\":%q}}", event, eol, event, model)
		}
		for split := range len(delimiter) {
			for _, comment := range []string{": keep-alive", ": keep-alive" + delimiter} {
				t.Run(fmt.Sprintf("eol=%q/split=%d/comment=%q", eol, split, comment), func(t *testing.T) {
					rewriter := newStreamModelRewriter("alias")
					delta := "event: response.output_text.delta" + eol + `data: {"type":"response.output_text.delta","delta":"hello"}`
					first := rewriter.Rewrite([]byte(frame("response.created", "physical") + delimiter + delta + delimiter[:split]))
					second := rewriter.Rewrite([]byte(delimiter[split:] + comment))
					want := frame("response.created", "alias") + delimiter + delta + delimiter + comment
					if got := string(first) + string(second); got != want {
						t.Fatalf("stream through keep-alive = %q, want %q", got, want)
					}
					completed := rewriter.Rewrite([]byte(frame("response.completed", "physical") + delimiter))
					if want := frame("response.completed", "alias") + delimiter; string(completed) != want {
						t.Fatalf("completed = %q, want %q", completed, want)
					}
					if tail := rewriter.Finish(); len(tail) != 0 {
						t.Fatalf("Finish() = %q", tail)
					}
				})
			}
		}
	}
}

func TestStreamModelRewriterForwardsTrailingComment(t *testing.T) {
	const completed = "event: response.completed\ndata: " + `{"type":"response.completed","response":{"model":"physical"}}` + "\n\n"
	const want = "event: response.completed\ndata: " + `{"type":"response.completed","response":{"model":"alias"}}` + "\n\n"
	rewriter := newStreamModelRewriter("alias")
	if output := rewriter.Rewrite([]byte(completed + ": keep-alive")); string(output) != want+": keep-alive" {
		t.Fatalf("Rewrite() = %q, want %q", output, want+": keep-alive")
	}
	if tail := rewriter.Finish(); len(tail) != 0 {
		t.Fatalf("Finish() = %q", tail)
	}
}
