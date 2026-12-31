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
	input  int64
	output int64 // largest recognized cap, or zero
}

// Estimate once, only when visiting a checked route. Include tool schemas and
// JSON structure, not just messages. This is not a provider tokenizer.
func estimateBudget(body []byte) *requestBudget {
	// ceil(bytes / 3.5 * 1.1)
	budget := &requestBudget{input: (int64(len(body))*11 + 34) / 35}
	// CPA reads caps under all of these names, depending on protocol and target.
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
	// Only descend into generation config, never tool data.
	root.ForEach(func(key, value gjson.Result) bool {
		if (key.Str == "generationConfig" || key.Str == "generation_config") && value.IsObject() {
			readLimits(value)
		}
		return true
	})
	budget.include(root.Get("agent_config.max_total_tokens"))
	budget.include(root.Get("agentConfig.maxTotalTokens"))
	return budget
}

// Some CPA translators convert digit-only strings, so those count as caps too.
// Negative and other values are invalid; the provider reports them.
func (budget *requestBudget) include(value gjson.Result) {
	raw := value.Raw
	switch value.Type {
	case gjson.Number:
		if raw[0] == '-' {
			return
		}
	case gjson.String:
		raw = value.Str
		if raw == "" || strings.Trim(raw, "0123456789") != "" {
			return
		}
	default:
		return
	}
	budget.output = max(budget.output, outputCap(raw))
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

// Always reserve the full output limit. CPA can drop or replace a request's cap
// for some providers, so a small cap does not prove that the output stays small.
func (budget *requestBudget) fits(target modelTarget) bool {
	return budget.output <= target.OutputTokens && budget.input <= target.ContextTokens-target.OutputTokens
}

func (budget *requestBudget) detail() string {
	output := "no positive output cap"
	switch {
	case budget.output == math.MaxInt64:
		output = "output cap is not a supported integer"
	case budget.output > 0:
		output = fmt.Sprintf("largest output cap %d tokens", budget.output)
	}
	return fmt.Sprintf("estimated input %d tokens, %s; each target's full output limit is reserved", budget.input, output)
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
