package server

import (
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"zcode2api/internal/fault"
	"zcode2api/internal/shared"
)

const (
	// Older rows only stored input and output. New rows also preserve explicit provider totals.
	summedUsageTokens    = "COALESCE(SUM(COALESCE(tokens_total,COALESCE(tokens_in,0)+COALESCE(tokens_out,0))),0)"
	logPageSize          = 20
	usageLogTable        = "usage_log u"
	usageLogWithLabels   = usageLogTable + " LEFT JOIN keys k ON k.id=u.key_id LEFT JOIN accounts a ON a.id=u.account_id"
	usageLogColumns      = "u.*,k.name key_name,a.label account_label"
	usageLogTableColumns = `u.request_id,u.ts,u.key_id,u.account_id,u.model,u.status,u.attempt_count,
		u.error_code,u.error_message,u.error_detail,u.trace_id,u.ttft_ms,
		u.tokens_in,u.tokens_out,u.tokens_total,u.cache_read,u.cache_write,k.name key_name,a.label account_label`
	// Historical unclassified failures belong to the same filter and summary.
	failedLogStatus = "COALESCE(u.status,'') NOT IN ('success','busy','canceled','incomplete')"
	// The error selector also includes successful requests with a warning code.
	nonSuccessLogCondition = "(COALESCE(u.status,'')<>'success' OR COALESCE(u.error_code,'')<>'')"
)

func (a *App) startUsageLogCleanup() {
	a.background(func() {
		ticker := time.NewTicker(time.Hour)
		defer ticker.Stop()
		for {
			a.pruneUsageLogs()
			select {
			case <-a.ctx.Done():
				return
			case <-ticker.C:
			case <-a.usageLogCleanupWake:
			}
		}
	})
}

func (a *App) pruneUsageLogs() {
	const batchSize = 1000
	for a.ctx.Err() == nil {
		// Keep each batch consistent with any concurrent retention change.
		a.configMu.RLock()
		days := shared.Integer(a.cfg["usage_log_retention_days"])
		cutoff := time.Now().Add(-time.Duration(days) * 24 * time.Hour).UnixMilli()
		result, err := a.db.ExecContext(a.ctx, `DELETE FROM usage_log WHERE id IN (
			SELECT id FROM usage_log WHERE ts<? ORDER BY ts LIMIT ?
		)`, cutoff, batchSize)
		a.configMu.RUnlock()
		if err != nil {
			if a.ctx.Err() == nil {
				a.log.Printf("调用记录清理失败: %v", err)
			}
			return
		}
		deleted, err := result.RowsAffected()
		if err != nil || deleted < batchSize {
			return
		}
	}
}

func publicUsageLogs(rows []any) []any {
	for _, v := range rows {
		m := shared.Obj(v)
		for _, field := range []string{"timings", "attempt_usage", "error_detail"} {
			if encoded := m[field]; encoded != nil {
				m[field] = shared.Parse(encoded, nil)
			}
		}
		if m["status"] == "success" && shared.Str(m["error_code"]) == "" && shared.Str(m["error_message"]) == "" &&
			m["ttft_ms"] != nil && m["tokens_in"] != nil && m["tokens_out"] != nil &&
			shared.Num(m["tokens_in"]) == 0 && shared.Num(m["tokens_out"]) == 0 && shared.Num(m["tokens_total"]) == 0 {
			m["error_message"] = "已收到内容，但日志记录的 Token 用量为 0"
		}
		if shared.Str(m["error_message"]) != "" || shared.Str(m["error_code"]) != "" {
			if m["error_detail"] == nil {
				m["error_detail"] = shared.M{"message": m["error_message"]}
			}
			failure := fault.LoggedFailure(shared.Str(m["error_code"]), shared.Str(m["error_message"]), shared.Obj(m["error_detail"]))
			reason, code := fault.FailureReasonAndUpstreamCode(failure)
			if code != "" {
				failure.Detail["upstream_code"] = code
			}
			m["error_message"] = fault.ConciseFailureMessage(failure)
			m["error_reason"] = reason
		}
	}
	return rows
}

type logSelection struct {
	conditions []string
	args       []any
}

func (s *logSelection) add(condition string, args ...any) {
	s.conditions = append(s.conditions, condition)
	s.args = append(s.args, args...)
}

func (s *logSelection) filterStatus(status string) error {
	switch status {
	case "", "all":
	case "failed", "error":
		s.add(failedLogStatus)
	case "non_success":
		s.add(nonSuccessLogCondition)
	case "success", "busy", "canceled", "incomplete":
		s.add("u.status=?", status)
	default:
		return fmt.Errorf("调用状态无效")
	}
	return nil
}

func (s logSelection) where() string {
	if len(s.conditions) == 0 {
		return ""
	}
	return " WHERE " + strings.Join(s.conditions, " AND ")
}

func logInteger(q url.Values, name string, fallback int64) (int64, error) {
	raw := q.Get(name)
	if raw == "" {
		return fallback, nil
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("%s 参数无效", name)
	}
	return n, nil
}

func parseUsagePresetHours(raw string) (int64, bool) {
	if raw == "" || raw == "all" {
		return 0, true
	}
	hours, err := strconv.ParseInt(raw, 10, 64)
	return hours, err == nil && (hours == 24 || hours == 168 || hours == 720)
}

func logChoice(rows []any, value, label string) []any {
	choices := []any{}
	for _, v := range rows {
		r := shared.Obj(v)
		if shared.Str(r[value]) != "" {
			text := shared.Str(r[label])
			if text == "" {
				text = shared.Str(r[value])
			}
			choices = append(choices, shared.M{"value": shared.Str(r[value]), "label": text})
		}
	}
	return choices
}

func (a *App) pagedUsageLogs(r *http.Request) (any, int, error) {
	ctx := r.Context()
	q := r.URL.Query()
	bad := func(err error) (any, int, error) { return adminError(400, err.Error()) }
	snapshot, err := logInteger(q, "snapshot", 0)
	if err != nil {
		return bad(err)
	}
	if q.Get("snapshot") == "" {
		if err := a.db.QueryRowContext(ctx, "SELECT COALESCE(MAX(id),0) FROM usage_log").Scan(&snapshot); err != nil {
			return nil, 0, a.databaseReadError(ctx, err)
		}
	}
	asOf, err := logInteger(q, "as_of", shared.NowMS())
	if err != nil {
		return bad(err)
	}
	since, err := logInteger(q, "since", 0)
	if err != nil {
		return bad(err)
	}
	until, err := logInteger(q, "until", 0)
	if err != nil {
		return bad(err)
	}
	if until != 0 && until < since {
		return bad(fmt.Errorf("结束时间不能早于开始时间"))
	}
	hours, valid := parseUsagePresetHours(q.Get("hours"))
	if !valid {
		return bad(fmt.Errorf("时间范围无效"))
	}
	if hours > 0 {
		since = max(since, asOf-hours*3600000)
	}
	s := logSelection{}
	s.add("u.id<=?", snapshot)
	if since > 0 {
		s.add("u.ts>=?", since)
	}
	if until > 0 {
		s.add("u.ts<=?", until)
	}
	exact := func(name, column string) {
		if value := q.Get(name); value != "" && value != "all" {
			s.add(column+"=?", value)
		}
	}
	if err := s.filterStatus(q.Get("status")); err != nil {
		return bad(err)
	}
	exact("model", "u.model")
	exact("account", "u.account_id")
	exact("key", "u.key_id")
	if code := q.Get("error_code"); code != "" && code != "all" {
		if code == "__uncoded__" {
			s.add("COALESCE(u.error_code,'')='' AND COALESCE(u.status,'')<>'success'")
		} else {
			s.add("u.error_code=?", code)
		}
	}
	term := strings.TrimSpace(q.Get("q"))
	if len([]rune(term)) > 200 {
		return bad(fmt.Errorf("搜索内容最多 200 个字符"))
	}
	page, err := logInteger(q, "page", 1)
	if err != nil {
		return bad(err)
	}
	knownSnapshot, err := logInteger(q, "known_snapshot", -1)
	if err != nil {
		return bad(err)
	}
	// The live client periodically requests a full refresh so renames,
	// retention and rolling time filters still update without new log IDs.
	if page == 1 && q.Get("snapshot") == "" && knownSnapshot == snapshot {
		return shared.M{"unchanged": true}, 200, nil
	}
	choices := shared.M{}
	for _, filter := range []struct{ name, value, label, query string }{
		{"models", "model", "model", "SELECT DISTINCT model FROM usage_log WHERE id<=? AND model<>'' ORDER BY model"},
		{"accounts", "account_id", "label", "SELECT u.account_id,a.label FROM (SELECT DISTINCT account_id FROM usage_log WHERE id<=?) u LEFT JOIN accounts a ON a.id=u.account_id ORDER BY COALESCE(a.label,u.account_id)"},
		{"keys", "key_id", "name", "SELECT u.key_id,k.name FROM (SELECT DISTINCT key_id FROM usage_log WHERE id<=?) u LEFT JOIN keys k ON k.id=u.key_id ORDER BY COALESCE(k.name,u.key_id)"},
	} {
		rows, err := a.queryRows(ctx, filter.query, snapshot)
		if err != nil {
			return nil, 0, err
		}
		choices[filter.name] = logChoice(rows, filter.value, filter.label)
	}
	errorRows, err := a.queryRows(ctx, "SELECT COALESCE(error_code,'') code,error_message message,error_detail FROM usage_log WHERE id IN (SELECT MAX(u.id) FROM "+usageLogTable+" WHERE u.id<=? AND "+nonSuccessLogCondition+" GROUP BY COALESCE(u.error_code,'')) ORDER BY code", snapshot)
	if err != nil {
		return nil, 0, err
	}
	errors := []any{}
	for _, v := range errorRows {
		r := shared.Obj(v)
		code := shared.Str(r["code"])
		label := fault.ConciseFailureMessage(fault.LoggedFailure(code, shared.Str(r["message"]), r["error_detail"]))
		value := code
		if value == "" {
			value, label = "__uncoded__", "未提供错误码"
		} else if !strings.HasSuffix(label, "（"+code+"）") {
			label += "（" + code + "）"
		}
		errors = append(errors, shared.M{"value": value, "label": label})
	}
	choices["errors"] = errors
	summaryFrom := usageLogTable
	if term != "" {
		summaryFrom = usageLogWithLabels
		fields := []string{"u.request_id", "u.trace_id", "u.model", "u.account_id", "a.label", "u.key_id", "k.name", "u.client_ip", "u.error_code", "u.error_message", "u.error_detail", "u.status"}
		parts := []string{}
		args := []any{}
		for _, field := range fields {
			parts = append(parts, "instr(lower(COALESCE("+field+",'')),lower(?))>0")
			args = append(args, term)
		}
		// Search current short summaries as well as the raw text of old records.
		for _, choice := range errors {
			c := shared.Obj(choice)
			if c["value"] != "__uncoded__" && strings.Contains(strings.ToLower(shared.Str(c["label"])), strings.ToLower(term)) {
				parts = append(parts, "u.error_code=?")
				args = append(args, c["value"])
			}
		}
		s.add("("+strings.Join(parts, " OR ")+")", args...)
	}
	where := s.where()
	const aggregate = `COUNT(*) total,
		COALESCE(SUM(u.status='success'),0) success,
		COALESCE(SUM(u.status='busy'),0) busy,
		COALESCE(SUM(u.status='canceled'),0) canceled,
		COALESCE(SUM(u.status='incomplete'),0) incomplete,
		COALESCE(SUM(` + failedLogStatus + `),0) failed,` + summedUsageTokens + " tokens,COUNT(u.ttft_ms) ttft_count"
	summary, err := a.queryRow(ctx, "SELECT "+aggregate+" FROM "+summaryFrom+where, s.args...)
	if err != nil {
		return nil, 0, err
	}
	total := shared.Integer(summary["total"])
	pages := max(int64(1), (total+logPageSize-1)/logPageSize)
	page = min(max(int64(1), page), pages)
	args := append(append([]any{}, s.args...), logPageSize, (page-1)*logPageSize)
	columns := usageLogColumns
	if q.Get("view") == "table" {
		columns = usageLogTableColumns
	}
	items, err := a.queryRows(ctx, "SELECT "+columns+" FROM "+usageLogWithLabels+where+" ORDER BY u.ts DESC,u.id DESC LIMIT ? OFFSET ?", args...)
	if err != nil {
		return nil, 0, err
	}
	if n := shared.Integer(summary["ttft_count"]); n > 0 {
		args := append(append([]any{}, s.args...), n/2)
		median, err := a.queryRow(ctx, "SELECT u.ttft_ms value FROM "+summaryFrom+where+" AND u.ttft_ms IS NOT NULL ORDER BY u.ttft_ms LIMIT 1 OFFSET ?", args...)
		if err != nil {
			return nil, 0, err
		}
		summary["p50"] = median["value"]
	}
	return shared.M{"items": publicUsageLogs(items), "total": total, "page": page, "pages": pages, "page_size": logPageSize, "snapshot": snapshot, "as_of": asOf, "summary": summary, "filters": choices}, 200, nil
}
