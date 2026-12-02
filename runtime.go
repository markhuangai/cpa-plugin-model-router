package main

import (
	"slices"
	"sync"
	"time"
)

type routeRuntime struct {
	mu     *sync.Mutex
	now    func() time.Time
	states map[string]*routeState
}

type routeState struct {
	signature string
	cursor    int64
	cooldowns map[string]time.Time
	families  map[string]string
}

type routeSelection struct {
	model      string
	target     modelTarget
	cooling    []coolingTarget
	allCooling bool
	retryAfter time.Duration
}

type coolingTarget struct {
	target modelTarget
	wait   time.Duration
}

func newRouteState(signature string) *routeState {
	return &routeState{signature: signature, cooldowns: make(map[string]time.Time), families: make(map[string]string)}
}

func newRouteRuntime(now func() time.Time) *routeRuntime {
	if now == nil {
		now = time.Now
	}
	return &routeRuntime{mu: &sync.Mutex{}, now: now, states: make(map[string]*routeState)}
}

func (runtime *routeRuntime) Sync(routes []modelRoute) {
	if runtime == nil {
		return
	}
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	next := make(map[string]*routeState, len(routes))
	for _, route := range routes {
		key := routeKey(route.Alias)
		signature := routeSignature(route)
		state := runtime.states[key]
		if state == nil || state.signature != signature {
			state = newRouteState(signature)
		}
		next[key] = state
	}
	runtime.states = next
}

func (runtime *routeRuntime) Clone(routes []modelRoute) *routeRuntime {
	if runtime == nil {
		cloned := newRouteRuntime(nil)
		cloned.Sync(routes)
		return cloned
	}
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	cloned := &routeRuntime{mu: runtime.mu, now: runtime.now, states: make(map[string]*routeState, len(routes))}
	for _, route := range routes {
		key := routeKey(route.Alias)
		signature := routeSignature(route)
		old := runtime.states[key]
		if old == nil || old.signature != signature {
			old = newRouteState(signature)
		}
		cloned.states[key] = old
	}
	return cloned
}

func (runtime *routeRuntime) Select(route modelRoute) routeSelection {
	return runtime.SelectExcluding(route, nil)
}

func (runtime *routeRuntime) SelectExcluding(route modelRoute, excluded map[string]struct{}) routeSelection {
	if runtime == nil || len(route.Targets) == 0 {
		return routeSelection{}
	}
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	state := runtime.stateLocked(route)
	if state == nil {
		return routeSelection{}
	}
	now := runtime.now()
	var selection routeSelection
	startIndex := 0
	var startOffset, slot, totalWeight int64
	weighted := route.Strategy == routeStrategyRoundRobin
	if weighted {
		totalWeight = routeTargetWeightTotal(route.Targets)
		if totalWeight <= 0 {
			return selection
		}
		slot = state.cursor % totalWeight
		startIndex, startOffset = weightedTargetAt(route.Targets, slot)
	}
	for offset := range route.Targets {
		target := route.Targets[(startIndex+offset)%len(route.Targets)]
		key := target.key()
		if _, skip := excluded[key]; !skip {
			until := state.cooldowns[key]
			if !now.Before(until) {
				delete(state.cooldowns, key)
				if weighted {
					state.cursor = (slot + 1) % totalWeight
				}
				selection.model, selection.target = target.Model, target
				selection.allCooling = false
				return selection
			}
			wait := until.Sub(now)
			selection.cooling = append(selection.cooling, coolingTarget{target: target, wait: wait})
			if selection.retryAfter == 0 || wait < selection.retryAfter {
				selection.retryAfter = wait
			}
		}
		if weighted {
			weight := int64(target.Weight)
			if offset == 0 {
				weight -= startOffset
			}
			slot = (slot + weight) % totalWeight
		}
	}
	selection.allCooling = selection.retryAfter > 0
	return selection
}

func (runtime *routeRuntime) MarkFailure(route modelRoute, model string) {
	runtime.coolLeaf(route, modelTarget{Model: model})
}

func (runtime *routeRuntime) coolLeaf(route modelRoute, leaf modelTarget) {
	if runtime == nil || leaf.Model == "" {
		return
	}
	cooldown := time.Duration(route.CooldownSeconds) * time.Second
	if cooldown <= 0 {
		cooldown = defaultCooldownSeconds * time.Second
	}
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	if state := runtime.stateLocked(route); state != nil {
		state.cooldowns[leaf.key()] = runtime.now().Add(cooldown)
	}
}

func (runtime *routeRuntime) leafCooldown(route modelRoute, leaf modelTarget) time.Duration {
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	state := runtime.stateLocked(route)
	key := leaf.key()
	if wait := state.cooldowns[key].Sub(runtime.now()); wait > 0 {
		return wait
	}
	delete(state.cooldowns, key)
	return 0
}

func (runtime *routeRuntime) rotateFamily(route modelRoute, family modelTarget, providers []string) []string {
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	state := runtime.stateLocked(route)
	last := state.families[family.key()]
	start, found := slices.BinarySearch(providers, last)
	if found {
		start++
	}
	start %= len(providers)
	state.families[family.key()] = providers[start]
	return append(slices.Clone(providers[start:]), providers[:start]...)
}

func (runtime *routeRuntime) stateLocked(route modelRoute) *routeState {
	key := routeKey(route.Alias)
	if key == "" {
		return nil
	}
	if runtime.states == nil {
		runtime.states = make(map[string]*routeState)
	}
	signature := routeSignature(route)
	state := runtime.states[key]
	if state == nil || state.signature != signature {
		state = newRouteState(signature)
		runtime.states[key] = state
	}
	return state
}

func routeTargetWeightTotal(targets []modelTarget) int64 {
	var total int64
	for _, target := range targets {
		weight := int64(target.Weight)
		if weight < 1 || total > (1<<63-1)-weight {
			return 0
		}
		total += weight
	}
	return total
}

func weightedTargetAt(targets []modelTarget, slot int64) (int, int64) {
	var offset int64
	for index, target := range targets {
		weight := int64(target.Weight)
		if weight < 1 {
			continue
		}
		if slot < offset+weight {
			return index, slot - offset
		}
		offset += weight
	}
	return 0, 0
}
