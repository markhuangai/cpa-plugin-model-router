package main

import (
	"crypto/sha256"
	"fmt"
	"strconv"

	"github.com/tidwall/gjson"
)

type requestBudget struct {
	input  int64
	output int64
}

// Estimate once, only when visiting a checked route. Include tool schemas and
// JSON structure, not just messages. This is not a provider tokenizer.
func estimateBudget(body []byte) *requestBudget {
	// ceil(bytes / 3.5 * 1.1)
	budget := &requestBudget{input: (int64(len(body))*11 + 34) / 35}
	for _, path := range []string{"max_tokens", "max_completion_tokens", "max_output_tokens", "generationConfig.maxOutputTokens", "generation_config.max_output_tokens"} {
		value := gjson.GetBytes(body, path)
		if value.Type == gjson.Number {
			if n, err := strconv.ParseInt(value.Raw, 10, 64); err == nil {
				budget.output = max(budget.output, n)
			} else if value.Float() > 0 {
				// Do not let fractional, exponential or overflowing caps wrap to zero.
				budget.output = 1<<63 - 1
			}
		}
	}
	return budget
}

func (budget *requestBudget) fits(target modelTarget) bool {
	reserve := budget.output
	if reserve == 0 {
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
