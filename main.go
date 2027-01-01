package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

const (
	pluginID   = "model-router"
	pluginName = "Model Router"
)

var pluginVersion = "0.4.2"
var pluginBuildTag string

type modelRouterPlugin struct {
	history          *usageUpgrade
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
	plugin := &modelRouterPlugin{config: cfg, catalog: hostModelCatalog, runtime: newRouteRuntime(nil), priceSync: &priceSyncState{}, attribution: newAttributionTracker(nil)}
	if previous != nil {
		plugin.runtime = previous.runtime.Clone(cfg.Routes)
		plugin.modelsDevFetcher = previous.modelsDevFetcher
		if previous.priceSync != nil {
			plugin.priceSync = previous.priceSync
		}
	} else {
		plugin.runtime.Sync(cfg.Routes)
	}
	if previous != nil && !previous.quiesced.Load() {
		plugin.store, plugin.attribution = previous.store, previous.attribution
		plugin.upgrade, plugin.history, plugin.trackingSince = previous.upgrade, previous.history, previous.trackingSince
		if previous.config.DataPath != cfg.DataPath {
			if status := previous.storageStatus(); status.Pending || status.Locked {
				return nil, pluginapi.Metadata{}, errUsageOwnerIdentity
			}
			plugin.history = nil
			if pending, e := resolveUsageUpgrade(cfg.DataPath); e != nil || pending != nil {
				return nil, pluginapi.Metadata{}, errors.Join(e, errUsageOwnerIdentity)
			}
		}
		if plugin.store != nil {
			path := cfg.DataPath
			if plugin.history != nil {
				path = plugin.history.verified.Destination
			}
			plugin.priceSync.mu.Lock()
			err = plugin.store.Reconfigure(path)
			plugin.priceSync.mu.Unlock()
			if err != nil {
				return nil, pluginapi.Metadata{}, err
			}
		}
	} else {
		plugin.upgrade, err = resolveUsageUpgrade(cfg.DataPath)
		if err != nil {
			return nil, pluginapi.Metadata{}, err
		}
		if plugin.upgrade != nil {
			plugin.store, err = plugin.upgrade.reopen()
			if err != nil {
				plugin.upgrade.admissionErr = err
			} else if plugin.store != nil {
				plugin.history, plugin.upgrade = plugin.upgrade, nil
			}
		}
		if plugin.upgrade == nil && plugin.store == nil {
			plugin.store, err = openUsageStore(cfg.DataPath)
			if err != nil {
				if previous == nil && !needsLegacyImport(err) && !hasSQLiteCorruptionEvidence(err) && !sqliteNotDatabase(err) && !errors.Is(err, errCriticalSQLiteState) {
					return nil, pluginapi.Metadata{}, err
				}
				plugin.upgrade = newUsageUpgrade(cfg.DataPath)
				if !needsLegacyImport(err) {
					plugin.upgrade.admissionErr = err
				}
			}
		}
	}
	if plugin.upgrade != nil {
		plugin.attribution = nil
		plugin.upgradeConfig = sha256.Sum256(configYAML)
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
	if p == nil || !p.config.Enabled || p.quiesced.Load() || (!record.RequestedAt.IsZero() && record.RequestedAt.Before(p.trackingSince)) || p.store == nil {
		return
	}
	if !p.store.admit() {
		return
	}
	defer p.store.admissions.RUnlock()
	started := time.Now()
	var attribution attributionResult
	if !p.trackingSince.IsZero() && record.RequestedAt.IsZero() && record.TraceID == "" {
		attribution = attributionResult{Kind: attributionUnresolved, Reason: "missing_start_and_trace"}
	} else if isRouterOnlyRecord(record) {
		attribution = attributionResult{Kind: attributionRouted, RouterModel: routerAliasFromUsage(record.Model, record.Alias), Reason: "router_without_provider"}
	} else {
		attribution = p.attribution.Match(record)
	}
	stored := storedRecordFromUsage(record, attribution)
	err := p.store.recordUsage(stored, attribution.Operation, attribution.RouteAttempt, attribution.activity)
	logUsageRecord(record, stored, attribution, started, err)
}

func (p *modelRouterPlugin) InterceptRequestBeforeAuth(_ context.Context, request pluginapi.RequestInterceptRequest) (pluginapi.RequestInterceptResponse, error) {
	if p == nil || !p.config.Enabled || p.quiesced.Load() || p.attribution == nil {
		return pluginapi.RequestInterceptResponse{}, nil
	}
	if _, routed := p.matchingRoute(request.RequestedModel); routed {
		return pluginapi.RequestInterceptResponse{}, nil
	}
	p.attribution.MarkDirectRequest(request)
	return pluginapi.RequestInterceptResponse{}, nil
}

func (p *modelRouterPlugin) InterceptRequestAfterAuth(_ context.Context, request pluginapi.RequestInterceptRequest) (pluginapi.RequestInterceptResponse, error) {
	if p != nil && p.config.Enabled && !p.quiesced.Load() && p.attribution != nil {
		p.attribution.updateDirectRequest(request)
	}
	return pluginapi.RequestInterceptResponse{}, nil
}

func main() {}
