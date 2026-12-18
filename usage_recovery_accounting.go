package main

import (
	"encoding/json"
	"strings"
)

// The common released wire contract for ordinary verification, offline
// copying and stage/installed verification. Require only fields consumed
// by key or accounting, not later optional dimensions or unused flags.
var recoveredDetailRequired = [...]string{
	"sequence", "attribution", "provider_model", "failed", "latency_ns", "ttft_ns",
	"input_tokens", "output_tokens", "reasoning_tokens", "cached_tokens", "cache_read_tokens", "cache_creation_tokens", "total_tokens",
}
var recoveredDetailOptional = [...]string{
	"requested_at", "router_model", "provider", "provider_model_state", "source", "service_tier", "status_code",
	"accounting_mode", "reasoning_mode", "executor_type", "physical_model", "provider_alias",
	"cache_creation_5m_tokens", "cache_creation_1h_tokens",
}
var recoveredAggregateRequired = [...]string{
	"minute", "attribution", "provider_model", "result", "requests", "failed_requests",
	"input_tokens", "output_tokens", "reasoning_tokens", "cached_tokens", "cache_read_tokens", "effective_cache_read_tokens",
	"cache_creation_tokens", "total_tokens", "latency_total_ns", "ttft_total_ns",
}
var recoveredAggregateOptional = [...]string{
	"router_model", "provider", "provider_model_state", "source", "service_tier",
}

func decodeRecoveryRequest(raw []byte, record *storedUsageRecord, allowMissingTime, strict bool) (map[string]json.RawMessage, bool) {
	members, ok := recoveryAccountingMembers(raw, recoveredDetailRequired[:], recoveredDetailOptional[:], strict)
	if !ok || !allowMissingTime && !nonNullRecoveryMember(members["requested_at"]) {
		return nil, false
	}
	if strict {
		if !decodeRecoverySettings(raw, record) {
			return nil, false
		}
	} else if json.Unmarshal(raw, record) != nil {
		return nil, false
	}
	if !releasedRecoveryAttribution(record.Attribution) ||
		!releasedRecoveryModelState(members, record.ProviderModelState, record.ProviderModel, record.PhysicalModel) {
		return nil, false
	}
	// These optional fields are omitted on older rows. When present they
	// select real billing rules; an empty or unknown mode is not evidence
	// of the provider's default. Other readable extension fields stay opaque.
	if _, present := members["accounting_mode"]; present &&
		record.AccountingMode != accountingModeInputIncludesCache && record.AccountingMode != accountingModeInputExcludesCache {
		return nil, false
	}
	if _, present := members["reasoning_mode"]; present &&
		record.ReasoningMode != reasoningModeIncluded && record.ReasoningMode != reasoningModeSeparate {
		return nil, false
	}
	return members, true
}

func decodeRecoveryAggregate(raw []byte, aggregate *minuteAggregate, strict bool) bool {
	members, ok := recoveryAccountingMembers(raw, recoveredAggregateRequired[:], recoveredAggregateOptional[:], strict)
	if !ok {
		return false
	}
	if strict {
		if !decodeRecoverySettings(raw, aggregate) {
			return false
		}
	} else if json.Unmarshal(raw, aggregate) != nil {
		return false
	}
	return releasedRecoveryAttribution(aggregate.Attribution) &&
		releasedRecoveryModelState(members, aggregate.ProviderModelState, aggregate.ProviderModel, "")
}

func releasedRecoveryAttribution(attribution string) bool {
	// The release encoders always write a tracker result. An unknown
	// value is not the actual unattributed case and can hide routed usage.
	return attribution == attributionRouted || attribution == attributionDirect || attribution == attributionUnresolved
}

func releasedRecoveryModelState(members map[string]json.RawMessage, state, providerModel, physicalModel string) bool {
	// Older writers have no state or physical-model member. A known
	// current physical model always has an identified provider model.
	if _, present := members["provider_model_state"]; !present {
		return physicalModel == "" || strings.TrimSpace(providerModel) != ""
	}
	// Released explicit states describe the absence of an identified
	// model and the reader deliberately excludes them from pricing.
	return (state == providerModelUnknown || state == providerModelNotAttempted) && providerModel == "" && physicalModel == ""
}

func recoveryAccountingMembers(raw []byte, required, optional []string, strict bool) (map[string]json.RawMessage, bool) {
	members, ok := recoveryJSONMembers(raw)
	if !ok || !requiredRecoveryMembers(members, required...) {
		return nil, false
	}
	for _, key := range optional {
		if value, present := members[key]; present && !nonNullRecoveryMember(value) {
			return nil, false
		}
	}
	for name := range members {
		if lowerASCIIMemberName(name) {
			continue
		}
		// Go's typed decoder folds case. An alternate spelling could
		// otherwise silently override a verified consumed accounting field.
		if strict || recoveryMemberAlias(name, required...) || recoveryMemberAlias(name, optional...) {
			return nil, false
		}
	}
	return members, true
}

func recoveryMemberAlias(name string, verified ...string) bool {
	for _, key := range verified {
		if name != key && strings.EqualFold(name, key) {
			return true
		}
	}
	return false
}

func lowerASCIIMemberName(name string) bool {
	for _, ch := range name {
		if ch != '_' && (ch < 'a' || ch > 'z') && (ch < '0' || ch > '9') {
			return false
		}
	}
	return name != ""
}
