package protocol

import (
	"maps"
	"math"

	"zcode2api/internal/shared"
)

// Store only counters reported by the provider. Missing and explicit zero have
// different meanings when a stream ends before the final usage event.
func ReportedUsage(u shared.M) shared.M {
	counts := shared.M{}
	add := func(key string, values ...any) {
		for _, value := range values {
			if n, ok := shared.ExactInteger(value); ok && n >= 0 {
				counts[key] = n
				return
			}
		}
	}
	add("inputTokens", u["inputTokens"], u["input_tokens"], u["prompt_tokens"])
	add("outputTokens", u["outputTokens"], u["output_tokens"], u["completion_tokens"])
	add("totalTokens", u["totalTokens"], u["total_tokens"])
	add("reasoningTokens", u["reasoningTokens"], shared.Obj(u["output_tokens_details"])["reasoning_tokens"], shared.Obj(u["completion_tokens_details"])["reasoning_tokens"])
	add("cacheReadTokens", u["cacheReadTokens"], u["cachedInputTokens"], u["cache_read_input_tokens"], shared.Obj(u["input_tokens_details"])["cached_tokens"], shared.Obj(u["prompt_tokens_details"])["cached_tokens"])
	add("cacheWriteTokens", u["cacheWriteTokens"], u["cacheCreationTokens"], u["cache_creation_input_tokens"])
	if u["inputTokens"] == nil && u["input_tokens"] != nil && counts["inputTokens"] != nil {
		// Anthropic input_tokens excludes the cache reads and writes.
		sum := sumTokens(counts["inputTokens"], u["cache_read_input_tokens"], u["cache_creation_input_tokens"])
		if sum != nil {
			counts["inputTokens"] = sum
		}
	}
	return counts
}

// Usage frames carry cumulative counters. A new input or output replaces
// earlier spellings of that counter and invalidates the previous frame's total.
func MergeUsageDelta(usage, delta shared.M) (hasOutputOrTotal bool) {
	counters := ReportedUsage(delta)
	if counters["inputTokens"] != nil {
		delete(usage, "inputTokens")
		delete(usage, "input_tokens")
		delete(usage, "prompt_tokens")
	}
	if counters["outputTokens"] != nil {
		delete(usage, "outputTokens")
		delete(usage, "output_tokens")
		delete(usage, "completion_tokens")
	}
	hasOutputOrTotal = counters["outputTokens"] != nil || counters["totalTokens"] != nil
	if hasOutputOrTotal || counters["inputTokens"] != nil {
		delete(usage, "totalTokens")
		delete(usage, "total_tokens")
	}
	mergeUsageFields(usage, delta)
	return hasOutputOrTotal
}

// Later frames may contain null optional counters or only part of a details
// object. Preserve the reported values and allow an explicit zero to replace them.
func mergeUsageFields(usage, delta shared.M) {
	for key, value := range delta {
		if value == nil {
			continue
		}
		if previous, ok := usage[key].(shared.M); ok {
			if fields, ok := value.(shared.M); ok {
				merged := maps.Clone(previous)
				mergeUsageFields(merged, fields)
				value = merged
			}
		}
		usage[key] = value
	}
}

func sumTokens(values ...any) any {
	var sum int64
	known := false
	for _, value := range values {
		n, ok := shared.ExactInteger(value)
		if !ok || n < 0 {
			continue
		}
		if n > math.MaxInt64-sum {
			return nil
		}
		sum += n
		known = true
	}
	if known {
		return sum
	}
	return nil
}

// Count the known portion once. Cache and reasoning counters are subsets of
// input and output respectively. An explicit provider total takes precedence.
func CountedTokens(u shared.M) any {
	if total := u["totalTokens"]; total != nil {
		return total
	}
	input := u["inputTokens"]
	if input == nil {
		input = sumTokens(u["cacheReadTokens"], u["cacheWriteTokens"])
	}
	return sumTokens(input, shared.First(u["outputTokens"], u["reasoningTokens"]))
}

func chatUsage(u shared.M) shared.M {
	return shared.M{"prompt_tokens": shared.Integer(u["inputTokens"]), "completion_tokens": shared.Integer(u["outputTokens"]), "total_tokens": shared.Integer(CountedTokens(u)), "prompt_tokens_details": shared.M{"cached_tokens": shared.Integer(u["cacheReadTokens"])}, "completion_tokens_details": shared.M{"reasoning_tokens": shared.Integer(u["reasoningTokens"])}}
}

func responsesUsage(u shared.M) shared.M {
	return shared.M{"input_tokens": shared.Integer(u["inputTokens"]), "output_tokens": shared.Integer(u["outputTokens"]), "total_tokens": shared.Integer(CountedTokens(u)), "input_tokens_details": shared.M{"cached_tokens": shared.Integer(u["cacheReadTokens"])}, "output_tokens_details": shared.M{"reasoning_tokens": shared.Integer(u["reasoningTokens"])}}
}
