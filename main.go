package main

import (
	"context"
	"crypto/sha256"
	"fmt"
	"reflect"
	"sync/atomic"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

const (
	pluginID   = "model-router"
	pluginName = "Model Router"
)

var pluginVersion = "0.4.2"

type modelRouterPlugin struct {
	generation       *usageImport
	gap              *usageGap
	trackingSince    time.Time
	upgrade          *usageUpgrade
	upgradeConfig    [sha256.Size]byte
	quiesced         atomic.Bool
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
	// Decoding discards host fields such as priority and routes when disabled.
	if previous != nil && previous.upgrade != nil && previous.upgradeConfig != sha256.Sum256(configYAML) {
		previous.upgrade.log("configuration", "blocked", nil)
		return nil, pluginapi.Metadata{}, fmt.Errorf("model router configuration is locked until migration completes")
	}
	cfg, err := decodeRouterConfig(configYAML)
	if err != nil {
		return nil, pluginapi.Metadata{}, err
	}
	var upgrade *usageUpgrade
	retryBlocked := previous != nil && previous.upgrade != nil && previous.quiesced.Load() && reflect.DeepEqual(previous.config, cfg)
	reopeningCurrent := previous != nil && previous.quiesced.Load() && previous.generation == nil && (previous.upgrade == nil || retryBlocked)
	if previous == nil || reopeningCurrent || previous.upgrade == nil && previous.config.DataPath != cfg.DataPath {
		upgrade, err = resolveUsageUpgrade(cfg.DataPath)
		if err != nil {
			return nil, pluginapi.Metadata{}, err
		}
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
		switch {
		case retryBlocked && upgrade == nil && (previous.upgrade.original == nil || verifySnapshotIdentity(cfg.DataPath, previous.upgrade.original) != nil):
			upgrade = newUsageUpgrade(cfg.DataPath)
			upgrade.original = previous.upgrade.original
			upgrade.admissionErr = errUsageOwnerIdentity
		case previous.upgrade != nil && !retryBlocked:
			upgrade = previous.upgrade
		case previous.generation != nil:
			if previous.config.DataPath != cfg.DataPath {
				return nil, pluginapi.Metadata{}, errUsageOwnerIdentity
			}
			if previous.quiesced.Load() {
				upgrade = newUsageUpgrade(cfg.DataPath)
				store = nil
			} else if err = store.Reconfigure(previous.generation.Destination, cfg.RetentionDays); err != nil {
				return nil, pluginapi.Metadata{}, err
			}
		case upgrade != nil && reopeningCurrent:
			store = nil
		case upgrade != nil:
			return nil, pluginapi.Metadata{}, errUsageOwnerIdentity
		default:
			if previous.quiesced.Load() {
				store = &usageStore{}
				attribution = newAttributionTracker(nil)
			}
			priceSync.mu.Lock()
			err = store.Reconfigure(cfg.DataPath, cfg.RetentionDays)
			priceSync.mu.Unlock()
			if err != nil {
				if !previous.quiesced.Load() {
					return nil, pluginapi.Metadata{}, err
				}
				upgrade = newUsageUpgrade(cfg.DataPath)
				if needsLegacyImport(err) {
					upgrade.cold = true
				} else {
					upgrade.stop()
					upgrade.log("rollback", "blocked", err)
				}
				store = nil
			}
		}
	} else {
		runtime.Sync(cfg.Routes)
		if upgrade == nil {
			store, err = openUsageStore(cfg.DataPath, cfg.RetentionDays)
			if needsLegacyImport(err) {
				upgrade = newUsageUpgrade(cfg.DataPath)
				upgrade.cold = true
			} else if err != nil {
				return nil, pluginapi.Metadata{}, err
			}
		}
	}
	if upgrade != nil {
		attribution = nil
	}
	plugin := &modelRouterPlugin{upgrade: upgrade, config: cfg, catalog: hostModelCatalog, runtime: runtime, store: store, attribution: attribution, modelsDevFetcher: fetcher, priceSync: priceSync}
	if upgrade != nil {
		plugin.upgradeConfig = sha256.Sum256(configYAML)
		plugin.gap = upgrade.gap
	} else if previous != nil && previous.config.DataPath == cfg.DataPath {
		plugin.generation = previous.generation
		plugin.gap, plugin.trackingSince = previous.gap, previous.trackingSince
		if retryBlocked {
			plugin.trackingSince = time.Now().UTC()
		}
	}
	metadata := pluginapi.Metadata{
		Name:             pluginName,
		Version:          pluginVersion,
		Author:           "markhuangai",
		GitHubRepository: "https://github.com/markhuangai/cpa-plugin-model-router",
		ConfigFields: []pluginapi.ConfigField{
			{Name: "routes", Type: pluginapi.ConfigFieldTypeArray, Description: "Logical model aliases backed by priority or weighted round-robin target pools."},
			{Name: "data_path", Type: pluginapi.ConfigFieldTypeString, Description: "SQLite usage database path; defaults to model-router.db in the discovered CPA plugins directory."},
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
	if p == nil || !p.config.Enabled || p.quiesced.Load() || p.skipGapUsage(record) || p.store == nil {
		return
	}
	if !p.store.admit() {
		return
	}
	defer p.store.admissions.RUnlock()
	started := time.Now()
	var attribution attributionResult
	if p.gap != nil && record.RequestedAt.IsZero() && record.TraceID == "" {
		attribution = attributionResult{Kind: attributionUnresolved, Reason: "missing_start_and_trace"}
	} else if isRouterOnlyRecord(record) {
		attribution = attributionResult{Kind: attributionRouted, RouterModel: routerAliasFromUsage(record.Model, record.Alias), Reason: "router_without_provider"}
	} else {
		attribution = p.attribution.Match(record)
	}
	if p.gap != nil && attribution.Kind == attributionUnresolved {
		p.gap.ambiguous.Add(1)
	}
	stored := storedRecordFromUsage(record, attribution)
	err := p.store.recordUsage(stored, attribution.Operation, attribution.RouteAttempt, attribution.activity)
	logUsageRecord(record, stored, attribution, started, err)
}

func (p *modelRouterPlugin) InterceptRequestBeforeAuth(_ context.Context, request pluginapi.RequestInterceptRequest) (pluginapi.RequestInterceptResponse, error) {
	if p == nil || !p.config.Enabled || p.quiesced.Load() || p.gapOperation(request.RequestID, request.TraceID) || p.attribution == nil {
		return pluginapi.RequestInterceptResponse{}, nil
	}
	if _, routed := p.matchingRoute(request.RequestedModel); routed {
		return pluginapi.RequestInterceptResponse{}, nil
	}
	p.attribution.MarkDirectRequest(request)
	return pluginapi.RequestInterceptResponse{}, nil
}

func (p *modelRouterPlugin) InterceptRequestAfterAuth(_ context.Context, request pluginapi.RequestInterceptRequest) (pluginapi.RequestInterceptResponse, error) {
	if p != nil && p.config.Enabled && !p.quiesced.Load() && !p.gapOperation(request.RequestID, request.TraceID) && p.attribution != nil {
		p.attribution.updateDirectRequest(request)
	}
	return pluginapi.RequestInterceptResponse{}, nil
}

func main() {}
