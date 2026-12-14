package server

import (
	"time"

	"zcode2api/internal/fault"
	wire "zcode2api/internal/protocol"
	"zcode2api/internal/shared"
)

type requestTiming struct {
	start, preparing, sent    time.Time
	prepare, queue, retry     time.Duration
	upstreamFirst             *int64
	first, reason, text, last *int64
	attemptTrace              []attemptTrace
	attemptSteps              int
	logID, loggedMS           int64
}

type attemptTrace struct {
	Number    int                    `json:"number"`
	AccountID string                 `json:"account_id"`
	Stage     string                 `json:"stage"`
	Delivery  fault.InferenceOutcome `json:"delivery"`
	TraceID   string                 `json:"trace_id,omitempty"`
	Status    int                    `json:"http_status,omitempty"`
	Code      string                 `json:"error_code,omitempty"`
}

func (t *requestTiming) finishStep(step attemptTrace, failure *fault.Failure) {
	const limit = 8
	t.attemptSteps++
	step.Number = t.attemptSteps
	if failure != nil {
		fault.Classify(failure)
		step.Code = failure.Code
		if step.Code == "" || len(step.Code) > 96 {
			step.Code = failure.Kind
		}
	}
	// Keep the first failures and the final outcome. Sequence numbers expose gaps.
	if len(t.attemptTrace) == limit {
		t.attemptTrace[limit-1] = step
	} else {
		t.attemptTrace = append(t.attemptTrace, step)
	}
}

func (t *requestTiming) observeOutput(kind string) {
	v := time.Since(t.start).Milliseconds()
	if t.first == nil {
		t.first = &v
		upstream := time.Since(t.sent).Milliseconds()
		t.upstreamFirst = &upstream
	}
	t.last = &v
	if kind == "reasoning_delta" && t.reason == nil {
		t.reason = &v
	}
	if kind == "text_delta" && t.text == nil {
		t.text = &v
	}
}

func (t *requestTiming) snapshot() shared.M {
	value := func(p *int64) any {
		if p == nil {
			return nil
		}
		return *p
	}
	var generation any
	if t.first != nil {
		generation = *t.last - *t.first
	}
	return shared.M{"origin": "gateway_entry", "prepare_ms": t.prepare.Milliseconds(), "queue_ms": t.queue.Milliseconds(), "retry_ms": t.retry.Milliseconds(), "ttft_ms": value(t.first), "upstream_ttft_ms": value(t.upstreamFirst), "first_reasoning_ms": value(t.reason), "first_text_ms": value(t.text), "generation_ms": generation, "total_ms": time.Since(t.start).Milliseconds()}
}

type attemptUsage struct {
	AccountID string   `json:"account_id"`
	State     string   `json:"state"`
	Usage     shared.M `json:"usage,omitempty"`
}

func (attempt *attemptUsage) record(raw shared.M, finalUsage bool) {
	if len(raw) == 0 {
		return
	}
	reported := wire.ReportedUsage(raw)
	if len(reported) == 0 {
		return
	}
	attempt.Usage, attempt.State = reported, "partial"
	if finalUsage && (reported["totalTokens"] != nil || reported["inputTokens"] != nil && reported["outputTokens"] != nil) {
		attempt.State = "complete"
	}
}

func (a *App) logUsage(o inferOptions, r *wire.Result, f *fault.Failure, account shared.M, attempts []attemptUsage, rotated []any) error {
	status := "success"
	var code, message, detail any
	diagnostic := shared.M{}
	u := shared.M{}
	trace := ""
	if r != nil {
		u = r.Usage
		trace = r.TraceID
		logCode := r.UsageWarning
		if r.Incomplete() {
			status = "incomplete"
			switch r.FinishReason {
			case "refusal":
				status, logCode = "failed", "upstream_content_refusal"
			case "pause_turn":
				logCode = "upstream_turn_paused"
			case "model_context_window_exceeded":
				logCode = "upstream_context_limit"
			default:
				logCode = "upstream_output_limit"
			}
			diagnostic["stop_reason"] = r.FinishReason
			diagnostic["has_output_text"], diagnostic["has_reasoning_text"] = r.Text != "", r.Reasoning != ""
			if len(r.IncompleteCalls) != 0 {
				diagnostic["incomplete_tool_calls"] = len(r.IncompleteCalls)
			}
			if r.UsageWarning != "" {
				diagnostic["usage_warning"] = r.UsageWarning
			}
		}
		if logCode != "" {
			code, message = logCode, fault.ConciseFailureMessage(&fault.Failure{Code: logCode})
			if r.HTTPStatus > 0 {
				diagnostic["http_status"], diagnostic["upstream_response_received"] = r.HTTPStatus, true
			}
		}
	}
	if f != nil {
		status = "failed"
		if f.Kind == "canceled" {
			status = "canceled"
		}
		if f.Kind == "busy" {
			status = "busy"
		}
		code, message = shared.Fallback(f.Code, f.Kind), fault.FailureReason(f)
		diagnostic = fault.FailureDetail(f)
		trace = shared.Str(diagnostic["trace_id"])
	}
	if o.Timing.attemptSteps > 1 {
		diagnostic["attempt_trace"] = o.Timing.attemptTrace
		diagnostic["attempt_steps"] = o.Timing.attemptSteps
	}
	if len(o.Upstream.Compatibility) > 0 {
		diagnostic["compatibility"] = o.Upstream.Compatibility
	}
	if len(diagnostic) > 0 {
		detail = shared.JSON(diagnostic)
	}
	timings := o.Timing.snapshot()
	o.Timing.loggedMS = shared.Integer(timings["total_ms"])
	total := wire.CountedTokens(u)
	const insert = `INSERT INTO usage_log(request_id,ts,key_id,client_ip,account_id,family,model,reasoning_level,stream,attempt_count,rotated_accounts,status,error_code,error_message,ttft_ms,total_ms,tokens_in,tokens_out,tokens_reasoning,cache_read,cache_write,prompt_hash,timings,trace_id,error_detail,attempt_usage,tokens_total)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`
	args := []any{o.ID, shared.NowMS(), o.Key["id"], o.IP, account["id"], account["family"], o.Model, shared.Nullable(o.Level), shared.Integer(o.Stream), len(attempts), shared.JSON(rotated), status, code, message, timings["ttft_ms"], timings["total_ms"], u["inputTokens"], u["outputTokens"], u["reasoningTokens"], u["cacheReadTokens"], u["cacheWriteTokens"], shared.JSONHash(o.Body)[:12], shared.JSON(timings), shared.Nullable(trace), detail, shared.JSON(attempts), total}
	if total == nil {
		row, err := a.db.Exec(insert, args...)
		if err == nil {
			o.Timing.logID, err = row.LastInsertId()
		}
		return err
	}
	tx, err := a.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	change, err := tx.Exec("UPDATE keys SET used_units=used_units+? WHERE id=?", total, o.Key["id"])
	if err != nil {
		return err
	}
	// A key deleted during generation no longer has a balance to debit.
	// Its completed request still belongs in the usage log.
	changed, err := change.RowsAffected()
	if err != nil {
		return err
	}
	row, err := tx.Exec(insert, args...)
	if err != nil {
		return err
	}
	logID, err := row.LastInsertId()
	if err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	o.Timing.logID = logID
	if changed == 0 {
		a.log.Printf("请求 %s 生成期间密钥已删除，已记录用量，未扣量", o.ID)
	}
	return nil
}

// Settlement precedes slot release. Delivery and history storage can take
// longer, so finish the same row after the terminal response write returns.
func (a *App) finishUsageTiming(requestID string, timing *requestTiming, storageReason string) {
	total := time.Since(timing.start).Milliseconds()
	if timing.logID == 0 || total == timing.loggedMS && storageReason == "" {
		return
	}
	query := "UPDATE usage_log SET total_ms=?,timings=json_set(timings,'$.total_ms',?)"
	args := []any{total, total}
	if storageReason != "" {
		query += ",error_detail=json_set(COALESCE(error_detail,'{}'),'$.response_storage_error',?)"
		args = append(args, storageReason)
	}
	if _, err := a.db.Exec(query+" WHERE id=? AND request_id=?", append(args, timing.logID, requestID)...); err != nil {
		a.log.Printf("更新请求 %s 的终态诊断失败: %v", requestID, err)
	}
}
