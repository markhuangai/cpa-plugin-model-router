package main

import (
	"hash/maphash"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

// CPA assigns a new request ID to each provider execution but propagates the inbound trace across fallback.
type usageGap struct {
	refreshReported                atomic.Bool
	id                             string
	started                        time.Time
	seed                           maphash.Seed
	mu                             sync.Mutex
	seen                           map[uint64]struct{}
	order                          []uint64
	next                           int
	paused, delayed, identified    atomic.Uint64
	ambiguous, activities, evicted atomic.Uint64
}

func newUsageGap(id string) *usageGap {
	return &usageGap{id: id, started: time.Now().UTC(), seed: maphash.MakeSeed(), seen: make(map[uint64]struct{})}
}

// Retain only bounded, process-local fingerprints for rejection, never usage payloads or attribution markers.
func (p *modelRouterPlugin) gapOperation(request, trace string) bool {
	g := p.gap
	remember := p.upgrade != nil
	if g == nil || (!remember && time.Since(p.trackingSince) > attributionRetention) {
		return false
	}
	var known bool
	for i, value := range []string{request, trace} {
		value = strings.TrimSpace(value)
		if value == "" {
			continue
		}
		key := maphash.String(g.seed, value)&^1 | uint64(i)
		g.mu.Lock()
		if _, ok := g.seen[key]; ok {
			known = true
		} else if remember {
			if len(g.order) == maxAttributionMarks {
				delete(g.seen, g.order[g.next])
				g.order[g.next] = key
				g.next = (g.next + 1) % len(g.order)
				g.evicted.Add(1)
			} else {
				g.order = append(g.order, key)
			}
			g.seen[key] = struct{}{}
		}
		g.mu.Unlock()
	}
	return known
}

func (p *modelRouterPlugin) skipGapUsage(r pluginapi.UsageRecord) bool {
	g := p.gap
	if g == nil {
		return false
	}
	if p.upgrade != nil {
		g.paused.Add(1)
		p.gapOperation(r.RequestID, r.TraceID)
		return true
	}
	if !r.RequestedAt.IsZero() && r.RequestedAt.Before(p.trackingSince) {
		g.delayed.Add(1)
		return true
	}
	if p.gapOperation(r.RequestID, r.TraceID) {
		g.identified.Add(1)
		return true
	}
	return false
}

func (g *usageGap) counts() map[string]any {
	return map[string]any{
		"gap_started_at": g.started, "skipped_paused": g.paused.Load(), "skipped_before_resume": g.delayed.Load(),
		"skipped_known_operation": g.identified.Load(), "ambiguous_callbacks": g.ambiguous.Load(),
		"omitted_activity": g.activities.Load(), "evicted_identities": g.evicted.Load(), "legacy_writes_observable": false,
	}
}

// A fresh plugin value keeps in-flight requests bound to their original storage and attribution state.
func (p *modelRouterPlugin) withResumedTracking(store *usageStore, since time.Time) *modelRouterPlugin {
	return &modelRouterPlugin{config: p.config, catalog: p.catalog, runtime: p.runtime, store: store,
		attribution: newAttributionTracker(nil), modelsDevFetcher: p.modelsDevFetcher, priceSync: p.priceSync,
		gap: p.gap, trackingSince: since.UTC()}
}
