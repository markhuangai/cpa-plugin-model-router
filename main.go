package main

import (
	"context"
	"fmt"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

const (
	pluginID   = "model-router"
	pluginName = "Model Router"
)

var pluginVersion = "0.4.2"

type modelRouterPlugin struct {
	config           routerConfig
	catalog          func() ([]catalogModel, error)
	runtime          *routeRuntime
	store            *usageStore
	attribution      *attributionTracker
	modelsDevFetcher modelsDevCatalogFetcher
	priceSync        *priceSyncState
}

var (
	_ pluginapi.ModelRouter        = (*modelRouterPlugin)(nil)
	_ pluginapi.ModelRegistrar     = (*modelRouterPlugin)(nil)
	_ pluginapi.ProviderExecutor   = (*modelRouterPlugin)(nil)
	_ pluginapi.RequestInterceptor = (*modelRouterPlugin)(nil)
	_ pluginapi.UsagePlugin        = (*modelRouterPlugin)(nil)
)

func newModelRouterPlugin(configYAML []byte, previous *modelRouterPlugin) (*modelRouterPlugin, pluginapi.Metadata, error) {
	cfg, err := decodeRouterConfig(configYAML)
	if err != nil {
		return nil, pluginapi.Metadata{}, err
	}
	runtime := newRouteRuntime(nil)
	var store *usageStore
	attribution := newAttributionTracker(nil)
	var fetcher modelsDevCatalogFetcher
	priceSync := &priceSyncState{}
	if previous != nil {
		runtime = previous.runtime.Clone(cfg.Routes)
		store = previous.store
		attribution = previous.attribution
		fetcher = previous.modelsDevFetcher
		priceSync = previous.priceSync
		if priceSync == nil {
			priceSync = &priceSyncState{}
		}
		priceSync.mu.Lock()
		if err := store.Reconfigure(cfg.DataPath, cfg.RetentionDays); err != nil {
			priceSync.mu.Unlock()
			return nil, pluginapi.Metadata{}, err
		}
		priceSync.mu.Unlock()
	} else {
		runtime.Sync(cfg.Routes)
		store, err = openUsageStore(cfg.DataPath, cfg.RetentionDays)
		if err != nil {
			return nil, pluginapi.Metadata{}, err
		}
	}
	plugin := &modelRouterPlugin{config: cfg, catalog: hostModelCatalog, runtime: runtime, store: store, attribution: attribution, modelsDevFetcher: fetcher, priceSync: priceSync}
	metadata := pluginapi.Metadata{
		Name:             pluginName,
		Version:          pluginVersion,
		Author:           "markhuangai",
		GitHubRepository: "https://github.com/markhuangai/cpa-plugin-model-router",
		ConfigFields: []pluginapi.ConfigField{
			{Name: "routes", Type: pluginapi.ConfigFieldTypeArray, Description: "Logical model aliases backed by priority or weighted round-robin target pools."},
			{Name: "data_path", Type: pluginapi.ConfigFieldTypeString, Description: "SQLite usage database path; defaults to model-router.db in the discovered CPA plugins directory."},
			{Name: "retention_days", Type: pluginapi.ConfigFieldTypeInteger, Description: "Number of UTC days of usage aggregates and request details to retain (1-3650)."},
			{Name: "fallback", Type: pluginapi.ConfigFieldTypeObject, Description: "Status codes that move a routed request to the next target: fallback_on_status, no_fallback_on_status, stream_fallback_before_first_chunk_only."},
		},
	}
	return plugin, metadata, nil
}

func (p *modelRouterPlugin) Identifier() string { return pluginID }

func (p *modelRouterPlugin) Execute(_ context.Context, _ pluginapi.ExecutorRequest) (pluginapi.ExecutorResponse, error) {
	return pluginapi.ExecutorResponse{}, fmt.Errorf("%s execution requires the native host callback context", pluginID)
}

func (p *modelRouterPlugin) ExecuteStream(_ context.Context, _ pluginapi.ExecutorRequest) (pluginapi.ExecutorStreamResponse, error) {
	return pluginapi.ExecutorStreamResponse{}, fmt.Errorf("%s streaming requires the native stream bridge", pluginID)
}

func (p *modelRouterPlugin) CountTokens(_ context.Context, _ pluginapi.ExecutorRequest) (pluginapi.ExecutorResponse, error) {
	return pluginapi.ExecutorResponse{}, newRouteError(501, "model_route_count_tokens_unsupported", "", "token counting for routed aliases is not supported by the current CLIProxyAPI plugin ABI", "")
}

func (p *modelRouterPlugin) HttpRequest(_ context.Context, _ pluginapi.ExecutorHTTPRequest) (pluginapi.ExecutorHTTPResponse, error) {
	return pluginapi.ExecutorHTTPResponse{}, fmt.Errorf("%s does not implement executor.http_request", pluginID)
}

func (p *modelRouterPlugin) HandleUsage(_ context.Context, record pluginapi.UsageRecord) {
	if p == nil || !p.config.Enabled || p.store == nil {
		return
	}
	started := time.Now()
	var attribution attributionResult
	if isRouterOnlyRecord(record) {
		attribution = attributionResult{Kind: attributionRouted, RouterModel: routerAliasFromUsage(record.Model, record.Alias), Reason: "router_without_provider"}
	} else {
		attribution = p.attribution.Match(record)
	}
	stored := storedRecordFromUsage(record, attribution)
	err := p.store.recordUsage(stored, attribution.Operation, attribution.RouteAttempt, attribution.activity)
	logUsageRecord(record, stored, attribution, started, err)
}

func (p *modelRouterPlugin) InterceptRequestBeforeAuth(_ context.Context, request pluginapi.RequestInterceptRequest) (pluginapi.RequestInterceptResponse, error) {
	if p == nil || !p.config.Enabled || p.attribution == nil {
		return pluginapi.RequestInterceptResponse{}, nil
	}
	if _, routed := p.matchingRoute(request.RequestedModel); routed {
		return pluginapi.RequestInterceptResponse{}, nil
	}
	p.attribution.MarkDirectRequest(request)
	return pluginapi.RequestInterceptResponse{}, nil
}

func (p *modelRouterPlugin) InterceptRequestAfterAuth(_ context.Context, request pluginapi.RequestInterceptRequest) (pluginapi.RequestInterceptResponse, error) {
	if p != nil && p.config.Enabled && p.attribution != nil {
		p.attribution.updateDirectRequest(request)
	}
	return pluginapi.RequestInterceptResponse{}, nil
}

func main() {}
