package main

import "encoding/json"

// Released saved books have an explicit version, revision, pricing object
// and sync settings object. Preserve the separately supported SQL NULL and
// empty-value states before decoding. A verified zero rate must be present
// as a number, not a default produced by a missing member or JSON null.
func decodeRecoveryPriceBook(raw []byte, target *modelPriceBook) bool {
	book, ok := recoveryPriceObject(raw, "schema_version", "revision", "prices", "sync_settings")
	if !ok || !decodeRecoverySettings(raw, target) || target.SchemaVersion != usageSchemaVersion {
		return false
	}
	if !recoveryPriceSyncLists(book["sync_settings"]) {
		return false
	}
	models, ok := recoveryJSONMembers(book["prices"])
	if !ok {
		return false
	}
	for name, raw := range models {
		model, ok := recoveryRateObject(raw)
		if !ok || !recoveryContextRates(model["context_tiers"]) {
			return false
		}
		price := target.Prices[name]
		// Unset string selectors are omitted by the writer, not encoded
		// as null. Required numeric rates and nullable rate pointers keep
		// their separate contracts.
		if _, present := model["accounting_mode"]; present &&
			price.AccountingMode != accountingModeInputIncludesCache && price.AccountingMode != accountingModeInputExcludesCache {
			return false
		}
		// SavePriceBook keeps a catalog price sync-owned only if the
		// previous source is exactly models.dev. A trim would conceal an
		// ownership change at the next edit, even with identical rates.
		if _, present := model["source"]; present &&
			price.Source != priceSourceManual && price.Source != priceSourceModelsDev {
			return false
		}
		if services := model["service_tiers"]; nonNullRecoveryMember(services) {
			values, ok := recoveryJSONMembers(services)
			if !ok {
				return false
			}
			for _, raw := range values {
				service, ok := recoveryRateObject(raw)
				if !ok || !recoveryContextRates(service["context_tiers"]) {
					return false
				}
			}
		}
	}
	return true
}

// The write path canonicalizes accounting mode and tier names, but the
// billing path consumes the stored mode and looks up the stored tier keys
// directly. A successful normalization alone does not verify these values.
// Compare those selectors without replacing original rates or optional
// nil/absent overrides with normalized output.
func sameRecoveryBillingSelectors(stored, canonical map[string]modelPrice, settings priceSyncSettings) bool {
	checkAliases := false
	for name, original := range stored {
		normalized, ok := canonical[name] // The resolver lowercases exact keys; it does not trim them.
		if !ok || original.AccountingMode != normalized.AccountingMode {
			return false
		}
		for key := range original.ServiceTiers {
			if _, ok := normalized.ServiceTiers[key]; !ok {
				return false
			}
		}
		// normalizeModelPrice allocates an empty map, but the stock JSON
		// writer omits it and the reader sees nil. Empty context lists
		// are already nil after normalization. Only the private comparison
		// projection changes, never stored bytes or the live resolver.
		if len(normalized.ServiceTiers) == 0 {
			normalized.ServiceTiers = nil
			canonical[name] = normalized
		}
		checkAliases = checkAliases || !sameBillablePrice(original, normalized)
	}
	if !checkAliases {
		return true
	}
	// Billing chooses the highest matching threshold independent of
	// ordering, but fallback names are ambiguous if their raw schedules
	// differ. Refuse only if a group's actual ambiguity changes compared
	// to the stock writer. One schedule's harmless order is not damage.
	fromDisk := newModelPriceResolver(stored, settings)
	afterSave := newModelPriceResolver(canonical, settings)
	for key, price := range fromDisk.normalized {
		if saved, ok := afterSave.normalized[key]; !ok || price.ambiguous != saved.ambiguous {
			return false
		}
	}
	return true
}

func recoveryPriceObject(raw []byte, required ...string) (map[string]json.RawMessage, bool) {
	members, ok := recoveryJSONMembers(raw)
	if !ok || !requiredRecoveryMembers(members, required...) {
		return nil, false
	}
	for name := range members {
		if !lowerASCIIMemberName(name) {
			return nil, false
		}
	}
	// Typed validation is already performed against the released book,
	// including nested numeric rates and any present optional overrides.
	return members, true
}

func recoveryRateObject(raw []byte) (map[string]json.RawMessage, bool) {
	return recoveryPriceObject(raw, "input", "output", "cache_read", "cache_creation")
}

func recoveryContextRates(raw json.RawMessage) bool {
	if !nonNullRecoveryMember(raw) {
		return true // no optional override; explicitly verified base rates still apply
	}
	var tiers []json.RawMessage
	if json.Unmarshal(raw, &tiers) != nil {
		return false
	}
	for _, raw := range tiers {
		tier, ok := recoveryRateObject(raw)
		if !ok || !requiredRecoveryMembers(tier, "threshold") {
			return false
		}
	}
	return true
}

// Stock may serialize an unset list as null, but a null entry is not
// a configured provider, suffix, or mapping. Actual element types also
// have to pass the full modelPriceBook decoder above.
func recoveryPriceSyncLists(raw []byte) bool {
	settings, ok := recoveryPriceObject(raw)
	if !ok {
		return false
	}
	for _, name := range [...]string{"provider_priority", "ignored_suffixes", "mappings"} {
		list := settings[name]
		if !nonNullRecoveryMember(list) {
			continue
		}
		var entries []json.RawMessage
		if json.Unmarshal(list, &entries) != nil {
			return false
		}
		for _, entry := range entries {
			if !nonNullRecoveryMember(entry) {
				return false
			}
			if name == "mappings" {
				if _, ok := recoveryPriceObject(entry, "source", "target"); !ok {
					return false
				}
			}
		}
	}
	return true
}
