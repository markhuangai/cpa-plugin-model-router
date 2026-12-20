package main

import (
	"bytes"
	"encoding/json"
	"strings"
)

// Older records can omit optional dimensions but must contain every accounting field.
var recoveredDetailRequired = [...]string{
	"sequence", "attribution", "provider_model", "failed", "latency_ns", "ttft_ns",
	"input_tokens", "output_tokens", "reasoning_tokens", "cached_tokens", "cache_read_tokens", "cache_creation_tokens", "total_tokens",
}
var recoveredDetailOptional = [...]string{
	"requested_at", "router_model", "provider", "provider_model_state", "source", "service_tier", "status_code",
	"accounting_mode", "reasoning_mode", "executor_type", "physical_model", "provider_alias",
	"route_attempt", "reasoning_effort", "masked_api_key", "generate",
	"cache_creation_5m_tokens", "cache_creation_1h_tokens",
}

func decodeRecoveryRequest(raw []byte, record *storedUsageRecord) bool {
	if json.Unmarshal(raw, record) != nil || !releasedRecoveryAttribution(record.Attribution) {
		return false
	}
	// A byte-identical round trip proves required fields and spelling for the current writer.
	canonical, err := json.Marshal(record)
	if err != nil {
		return false
	}
	state, accounting, reasoning := record.ProviderModelState != "", record.AccountingMode != "", record.ReasoningMode != ""
	if !bytes.Equal(raw, canonical) {
		members, ok := recoveryAccountingMembers(raw, recoveredDetailRequired[:], recoveredDetailOptional[:])
		if !ok || !nonNullRecoveryMember(members["requested_at"]) {
			return false
		}
		_, state = members["provider_model_state"]
		_, accounting = members["accounting_mode"]
		_, reasoning = members["reasoning_mode"]
	}
	if !releasedRecoveryModelState(state, record.ProviderModelState, record.ProviderModel, record.PhysicalModel) {
		return false
	}
	// These optional fields are omitted on older rows. When present they
	// select real billing rules; an empty or unknown mode is not evidence
	// of the provider's default. Other readable extension fields stay opaque.
	if accounting &&
		record.AccountingMode != accountingModeInputIncludesCache && record.AccountingMode != accountingModeInputExcludesCache {
		return false
	}
	if reasoning &&
		record.ReasoningMode != reasoningModeIncluded && record.ReasoningMode != reasoningModeSeparate {
		return false
	}
	return true
}

func releasedRecoveryAttribution(attribution string) bool {
	// The release encoders always write a tracker result. An unknown
	// value is not the actual unattributed case and can hide routed usage.
	return attribution == attributionRouted || attribution == attributionDirect || attribution == attributionUnresolved
}

func releasedRecoveryModelState(present bool, state, providerModel, physicalModel string) bool {
	// Older writers have no state or physical-model member. A known
	// current physical model always has an identified provider model.
	if !present {
		return physicalModel == "" || strings.TrimSpace(providerModel) != ""
	}
	// Released explicit states describe the absence of an identified
	// model and the reader deliberately excludes them from pricing.
	return (state == providerModelUnknown || state == providerModelNotAttempted) && providerModel == "" && physicalModel == ""
}

func recoveryAccountingMembers(raw []byte, required, optional []string) (map[string]json.RawMessage, bool) {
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
		if recoveryMemberAlias(name, required...) || recoveryMemberAlias(name, optional...) {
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
