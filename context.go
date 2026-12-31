package main

import (
	"crypto/sha256"
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/tidwall/gjson"
)

type requestBudget struct {
	input     int64
	output    int64 // largest recognized cap, or zero
	hasOutput bool  // output replaces the target's full output reserve
}

// Estimate once, only when visiting a checked route. Include tool schemas and
// JSON structure, not just messages. This is not a provider tokenizer.
func estimateBudget(protocol string, body []byte) *requestBudget {
	// ceil(bytes / 3.5 * 1.1)
	budget := &requestBudget{input: (int64(len(body))*11 + 34) / 35}
	// Some CPA translator reads each of these names, so any of them can rule out
	// a target. Only a cap that every translator for the entry protocol forwards
	// may shrink the output reserve; otherwise CPA can send its own default.
	honored, unusable, configs := false, false, 0
	readLimits := func(obj gjson.Result, inConfig bool) {
		obj.ForEach(func(key, value gjson.Result) bool {
			switch key.Str {
			case "max_tokens", "max_completion_tokens", "maxCompletionTokens", "max_output_tokens", "maxOutputTokens":
				limit, ok := capValue(value)
				if ok {
					budget.output = max(budget.output, limit)
				}
				if value.Type != gjson.Null && forwardsCap(protocol, key.Str, inConfig) {
					honored = true
					// Only native Claude gives zero a meaning. String conversion depends on the target.
					if !ok || value.Type != gjson.Number || (limit == 0 && protocol != "claude") {
						unusable = true
					}
				}
			}
			return true
		})
	}
	root := gjson.ParseBytes(body)
	readLimits(root, false)
	// Only descend into generation config, never tool data.
	root.ForEach(func(key, value gjson.Result) bool {
		if key.Str == "generationConfig" || key.Str == "generation_config" {
			configs++
			if value.IsObject() {
				readLimits(value, true)
			}
		}
		return true
	})
	for _, path := range []string{"agent_config.max_total_tokens", "agentConfig.maxTotalTokens"} {
		if limit, ok := capValue(root.Get(path)); ok {
			budget.output = max(budget.output, limit)
		}
	}
	// With several config objects, the translators do not agree on which one counts.
	budget.hasOutput = honored && !unusable && configs <= 1
	return budget
}

func forwardsCap(protocol, name string, inConfig bool) bool {
	switch protocol {
	case "openai":
		return !inConfig && (name == "max_tokens" || name == "max_completion_tokens")
	case "claude":
		return !inConfig && name == "max_tokens"
	case "openai-response":
		return !inConfig && name == "max_output_tokens"
	case "gemini", "interactions":
		return inConfig && (name == "maxOutputTokens" || name == "max_output_tokens")
	}
	return false
}

// Some CPA translators convert digit-only strings, so those count as caps too.
// Negative and other values are invalid; the provider reports them.
func capValue(value gjson.Result) (int64, bool) {
	switch value.Type {
	case gjson.Number:
		if value.Raw[0] != '-' {
			return outputCap(value.Raw), true
		}
	case gjson.String:
		if value.Str != "" && strings.Trim(value.Str, "0123456789") == "" {
			return outputCap(value.Str), true
		}
	}
	return 0, false
}

// Parse integral JSON numbers exactly. A float64 round trip could admit a
// fraction just above a limit. Never expand an untrusted exponent beyond int64.
func outputCap(raw string) int64 {
	if !strings.ContainsAny(raw, ".eE") {
		n, err := strconv.ParseUint(raw, 10, 63)
		if err != nil {
			return math.MaxInt64
		}
		return int64(n)
	}
	mantissa, exponent := raw, "0"
	if i := strings.IndexAny(raw, "eE"); i >= 0 {
		mantissa, exponent = raw[:i], raw[i+1:]
	}
	whole, fraction, _ := strings.Cut(mantissa, ".")
	digits := strings.TrimLeft(whole+fraction, "0")
	if digits == "" {
		return 0
	}
	significant := strings.TrimRight(digits, "0")
	exp, err := strconv.ParseInt(exponent, 10, 32)
	scale := exp - int64(len(fraction)) + int64(len(digits)-len(significant))
	if err != nil || scale < 0 || int64(len(significant))+scale > 19 {
		return math.MaxInt64
	}
	n, err := strconv.ParseUint(significant+strings.Repeat("0", int(scale)), 10, 63)
	if err != nil {
		return math.MaxInt64
	}
	return int64(n)
}

func (budget *requestBudget) fits(target modelTarget) bool {
	reserve := target.OutputTokens
	if budget.hasOutput {
		reserve = budget.output
	}
	return budget.output <= target.OutputTokens && budget.input <= target.ContextTokens-reserve
}

func (budget *requestBudget) detail() string {
	output := "no usable output cap, full model output limit reserved"
	switch {
	case budget.output == math.MaxInt64:
		output = "output cap is not a supported integer"
	case budget.hasOutput:
		output = fmt.Sprintf("requested output %d tokens", budget.output)
	case budget.output > 0:
		output = fmt.Sprintf("output cap %d tokens, full model output limit reserved", budget.output)
	}
	return fmt.Sprintf("estimated input %d tokens, %s", budget.input, output)
}

// Minimize each usable input window separately: the smallest context and
// largest reserved output can belong to different models.
func windowLimits(route modelRoute) (input, output int64) {
	for i, target := range route.Targets {
		available := target.ContextTokens - target.OutputTokens
		if i == 0 || available < input {
			input = available
		}
		if i == 0 || target.OutputTokens < output {
			output = target.OutputTokens
		}
	}
	return input, output
}

func windowVersion(route modelRoute) string {
	h := sha256.New()
	fmt.Fprintln(h, routeSignature(route))
	for _, target := range route.Targets {
		fmt.Fprintf(h, "%d/%d\n", target.ContextTokens, target.OutputTokens)
	}
	return fmt.Sprintf("cw-%x", h.Sum(nil)[:8])
}
