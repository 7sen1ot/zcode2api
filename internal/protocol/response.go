package protocol

import (
	"strings"
	"time"

	"zcode2api/internal/fault"
	"zcode2api/internal/shared"
)

func lengthFinish(s string) bool {
	s = strings.ToLower(s)
	return s == "model_context_window_exceeded" || strings.Contains(s, "length") || strings.Contains(s, "max_tokens") || strings.Contains(s, "max_output_tokens")
}

func (r *Result) Incomplete() bool {
	return lengthFinish(r.FinishReason) || r.FinishReason == "refusal" || r.FinishReason == "pause_turn"
}

func (r *Result) outputStatus() string {
	if r.Incomplete() {
		return "incomplete"
	}
	return "completed"
}

func chatFinishReason(r *Result) string {
	if r.FinishReason == "refusal" {
		return "content_filter"
	}
	if r.Incomplete() {
		return "length"
	}
	if len(r.Calls) > 0 {
		return "tool_calls"
	}
	return "stop"
}

func BuildResponse(protocol string, r *Result, model, id string) shared.M {
	if protocol == "anthropic" {
		if len(r.IncompleteCalls) > 0 {
			return shared.Merge(r.Native, shared.M{"content": r.completeNativeContent()})
		}
		return r.Native
	}
	if protocol == "chat" {
		m := shared.M{"role": "assistant", "content": shared.Nullable(r.Text)}
		if r.Reasoning != "" {
			m["reasoning_content"] = r.Reasoning
		}
		if len(r.Calls) > 0 {
			m["tool_calls"] = r.Calls
		}
		return shared.M{"id": id, "object": "chat.completion", "created": time.Now().Unix(), "model": model, "choices": []any{shared.M{"index": 0, "message": m, "finish_reason": chatFinishReason(r)}}, "usage": chatUsage(r.Usage)}
	}
	return responsesResult(r, model, id, time.Now().Unix(), r.Output)
}

func responsesResult(r *Result, model, id string, created int64, output []any) shared.M {
	var incomplete any
	if r.Incomplete() {
		details := shared.M{}
		switch {
		case r.FinishReason == "refusal":
			details["reason"] = "content_filter"
		case lengthFinish(r.FinishReason):
			details["reason"] = "max_output_tokens"
		}
		incomplete = details
	}
	return shared.M{"id": id, "object": "response", "created_at": created, "status": r.outputStatus(), "model": model, "output": output, "output_text": r.Text, "incomplete_details": incomplete, "usage": responsesUsage(r.Usage)}
}

func ErrorShape(f *fault.Failure, protocol string) (int, shared.M) {
	status, typ := 502, "server_error"
	switch f.Kind {
	case "key_denied":
		status, typ = f.Status, "permission_error"
		switch status {
		case 401:
			typ = "authentication_error"
		case 429:
			typ = "insufficient_quota"
			if protocol == "anthropic" {
				typ = "rate_limit_error"
			}
		}
	case "exhausted", "account_unavailable":
		status = 503
	case "permission":
		status, typ = 403, "permission_error"
	case "canceled":
		status, typ = 499, "canceled"
	case "busy", "overload":
		status = 529
	case "rate_limit":
		status, typ = 429, "rate_limit_error"
	case "quota":
		status, typ = 403, "insufficient_quota"
	case "auth":
		status, typ = 401, "authentication_error"
	case "context":
		status, typ = 400, "context_length_exceeded"
	case "invalid":
		status, typ = 400, "invalid_request_error"
		if f.LocalOnly && f.Status > 0 {
			status = f.Status
		}
	case "timeout":
		status, typ = 504, "timeout"
	}
	if f.Status > 0 && f.Kind == "" {
		status = f.Status
		if status == 401 {
			typ = "authentication_error"
		}
	}
	if protocol == "anthropic" {
		if typ == "server_error" {
			typ = "api_error"
		}
		switch f.Kind {
		case "exhausted", "account_unavailable", "busy", "overload":
			typ = "overloaded_error"
		case "quota", "context":
			typ = "invalid_request_error"
		case "canceled", "timeout", "risk", "account_risk", "unknown", "server", "network":
			typ = "api_error"
		}
		if status == 413 {
			typ = "request_too_large"
		}
	}
	if f.Code == "account_pool_cooling" {
		status = 503
	}
	shape := shared.M{"type": typ, "code": shared.Fallback(f.Code, f.Kind), "message": f.Message}
	if f.InferenceOutcome == fault.InferenceUnknown {
		shape["message"] = f.Message + "（上游可能已执行，网关未重发本次尝试）"
	}
	if f.RetryAfter > 0 {
		// Streaming headers are already committed. Carry the same delay in the
		// error event so streaming clients can also avoid immediate retries.
		shape["retry_after"] = fault.RetryAfterSeconds(f.RetryAfter)
	}
	return status, shape
}
