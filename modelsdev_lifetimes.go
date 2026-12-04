package main

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

type modelsDevLifetimeProvider struct {
	ID     string                            `json:"id"`
	Models map[string]modelsDevLifetimeModel `json:"models"`
}

type modelsDevLifetimeModel struct {
	ID           string                `json:"id"`
	Cost         modelsDevLifetimeCost `json:"cost"`
	Experimental struct {
		Modes map[string]struct {
			Cost modelsDevLifetimeCost `json:"cost"`
			Body modelsDevModeBody     `json:"body"`
		} `json:"modes"`
	} `json:"experimental"`
}

type modelsDevLifetimeCost struct {
	Text struct {
		Input struct {
			Unit      string                 `json:"unit"`
			Cache     modelsDevLifetimeCache `json:"cache"`
			Overrides []struct {
				When  map[string]json.RawMessage `json:"when"`
				Cache modelsDevLifetimeCache     `json:"cache"`
			} `json:"overrides"`
		} `json:"input"`
	} `json:"text"`
}

type modelsDevLifetimeCache struct {
	Write    json.RawMessage `json:"write"`
	Explicit struct {
		Write json.RawMessage `json:"write"`
	} `json:"explicit"`
}

func enrichModelsDevPrice(price *modelPrice, match modelsDevCandidate, stable map[string]modelsDevProvider, extended map[string]modelsDevLifetimeProvider) error {
	v1Provider := stable[match.providerKey]
	v1Model := v1Provider.Models[match.modelKey]
	v2Provider, ok := extended[match.providerKey]
	if !ok || firstNonEmpty(v2Provider.ID, match.providerKey) != firstNonEmpty(v1Provider.ID, match.providerKey) {
		return nil
	}
	v2Model, ok := v2Provider.Models[match.modelKey]
	if !ok || firstNonEmpty(v2Model.ID, match.modelKey) != firstNonEmpty(v1Model.ID, match.modelKey) {
		return nil
	}
	if err := enrichModelsDevSchedule(&price.tokenRates, price.ContextTiers, v2Model.Cost); err != nil {
		return err
	}
	if v1Model.Experimental == nil {
		return nil
	}
	names := make([]string, 0, len(v1Model.Experimental.Modes))
	for name := range v1Model.Experimental.Modes {
		names = append(names, name)
	}
	sort.Strings(names)
	seen := make(map[string]bool)
	for _, name := range names {
		v1Mode := v1Model.Experimental.Modes[name]
		tier := strings.ToLower(strings.TrimSpace(v1Mode.Provider.Body.ServiceTier))
		schedule, hasSchedule := price.ServiceTiers[tier]
		if v1Mode.Cost == nil || !hasSchedule || seen[tier] {
			continue
		}
		seen[tier] = true
		v2Mode, hasMode := v2Model.Experimental.Modes[name]
		if !hasMode || !equalFold(v2Mode.Body.ServiceTier, tier) {
			continue
		}
		if err := enrichModelsDevSchedule(&schedule.tokenRates, schedule.ContextTiers, v2Mode.Cost); err != nil {
			return err
		}
		price.ServiceTiers[tier] = schedule
	}
	return nil
}

func enrichModelsDevSchedule(base *tokenRates, tiers []contextPriceTier, cost modelsDevLifetimeCost) error {
	input := cost.Text.Input
	if input.Unit != "" && input.Unit != "token" {
		return nil
	}
	if err := applyModelsDevLifetimeRates(base, input.Cache); err != nil {
		return err
	}
	overrides := make(map[uint64]modelsDevLifetimeCache)
	ambiguous := make(map[uint64]bool)
	for _, override := range input.Overrides {
		context, ok := override.When["context"]
		if !ok || len(override.When) != 1 {
			continue
		}
		var boundary map[string]uint64
		if err := json.Unmarshal(context, &boundary); err != nil || len(boundary) != 1 {
			continue
		}
		threshold := max(boundary["gt"], boundary["gte"])
		if threshold == 0 || (len(override.Cache.Write) == 0 && len(override.Cache.Explicit.Write) == 0) {
			continue
		}
		if _, seen := overrides[threshold]; seen {
			ambiguous[threshold] = true
		}
		overrides[threshold] = override.Cache
	}
	for index := range tiers {
		threshold := tiers[index].Threshold
		if cache, ok := overrides[threshold]; ok && !ambiguous[threshold] {
			if err := applyModelsDevLifetimeRates(&tiers[index].tokenRates, cache); err != nil {
				return err
			}
		}
	}
	return nil
}

func applyModelsDevLifetimeRates(rates *tokenRates, cache modelsDevLifetimeCache) error {
	write := cache.Write
	if len(write) == 0 || string(write) == "null" || string(write) == "{}" {
		write = cache.Explicit.Write
	}
	if len(write) == 0 || string(write) == "null" {
		return nil
	}
	if write[0] != '{' {
		var generic float64
		if err := json.Unmarshal(write, &generic); err != nil {
			return fmt.Errorf("invalid cache write rate: %w", err)
		}
		return nil
	}
	var lifetimes map[string]*float64
	if err := json.Unmarshal(write, &lifetimes); err != nil {
		return fmt.Errorf("invalid cache write lifetime rates: %w", err)
	}
	for _, rate := range lifetimes {
		if rate == nil || *rate < 0 || *rate > maxTokenPricePerMillion {
			return fmt.Errorf("invalid cache write lifetime rate")
		}
	}
	for _, rate := range lifetimes {
		if *rate == rates.CacheCreation {
			rates.CacheCreation5m = lifetimes["5m"]
			rates.CacheCreation1h = lifetimes["1h"]
			break
		}
	}
	return nil
}
