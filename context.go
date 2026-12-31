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
	output    int64
	hasOutput bool
}

// Estimate once, only when visiting a checked route. Include tool schemas and
// JSON structure, not just messages. This is not a provider tokenizer.
func estimateBudget(body []byte) *requestBudget {
	// ceil(bytes / 3.5 * 1.1)
	budget := &requestBudget{input: (int64(len(body))*11 + 34) / 35}
	// CPA accepts the same cap names at the root and inside either spelling
	// of generation config. Only descend into these objects, never tool data.
	readLimits := func(obj gjson.Result) {
		obj.ForEach(func(key, value gjson.Result) bool {
			switch key.Str {
			case "max_tokens", "max_completion_tokens", "maxCompletionTokens", "max_output_tokens", "maxOutputTokens":
				budget.include(value)
			}
			return true
		})
	}
	root := gjson.ParseBytes(body)
	readLimits(root)
	for _, key := range []string{"generationConfig", "generation_config"} {
		if config := root.Get(key); config.IsObject() {
			readLimits(config)
		}
	}
	budget.include(root.Get("agent_config.max_total_tokens"))
	budget.include(root.Get("agentConfig.maxTotalTokens"))
	return budget
}

func (budget *requestBudget) include(value gjson.Result) {
	// A negative cap is invalid. Reserve the full output and let the provider report it.
	if value.Type == gjson.Number && value.Raw[0] != '-' {
		budget.hasOutput = true
		budget.output = max(budget.output, outputCap(value.Raw))
	}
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
	reserve := budget.output
	if !budget.hasOutput {
		reserve = target.OutputTokens
	}
	return reserve <= target.OutputTokens && budget.input <= target.ContextTokens-reserve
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
