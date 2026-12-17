package server

import (
	"context"
	"net/http"
	"sort"
	"strings"
	"time"

	"zcode2api/internal/shared"
)

func (a *App) dashboard(r *http.Request) (any, int, error) {
	ctx := r.Context()
	hours, valid := parseUsagePresetHours(r.URL.Query().Get("hours"))
	if !valid {
		return adminError(400, "统计时间范围无效")
	}
	until := shared.NowMS()
	cacheTrend, since24h, err := a.usageTrend(ctx, 24, until)
	if err != nil {
		return nil, 0, err
	}
	cache := shared.M{"cached_tokens": float64(0), "input_tokens": float64(0)}
	for _, value := range shared.Arr(cacheTrend["byHour"]) {
		row := shared.Obj(value)
		cache["cached_tokens"] = shared.Num(cache["cached_tokens"]) + shared.Num(row["cached_tokens"])
		cache["input_tokens"] = shared.Num(cache["input_tokens"]) + shared.Num(row["tin"])
	}
	usageColumns := "COALESCE(SUM(tokens_in),0) input_tokens,COALESCE(SUM(tokens_out),0) output_tokens," + summedUsageTokens + " total_tokens"
	usage, err := a.queryRow(ctx, "SELECT "+usageColumns+",COALESCE(SUM(ts>?),0) busy_total,COALESCE(SUM(ts>? AND status='busy'),0) busy_count FROM usage_log", since24h, since24h)
	if err != nil {
		return nil, 0, err
	}
	busy := shared.M{"total": usage["busy_total"], "busy": usage["busy_count"]}
	delete(usage, "busy_total")
	delete(usage, "busy_count")
	period := usage
	if hours > 0 {
		period, err = a.queryRow(ctx, "SELECT "+usageColumns+" FROM usage_log WHERE ts>=? AND ts<=?", until-hours*3600000, until)
		if err != nil {
			return nil, 0, err
		}
	}
	result := shared.M{
		"busy_24h":        busy,
		"cache_24h":       cache,
		"cache_trend_24h": cacheTrend,
		"usage_total":     usage,
		"usage_period":    shared.Merge(period, shared.M{"hours": hours}),
	}
	if r.URL.Query().Get("view") == "overview" {
		overview, err := a.accountOverview(ctx, until)
		if err != nil {
			return nil, 0, err
		}
		result["summary"] = overview
		return result, 200, nil
	}
	summary, err := a.summary(ctx)
	if err != nil {
		return nil, 0, err
	}
	result["summary"] = summary
	groups, err := a.groups(ctx)
	if err != nil {
		return nil, 0, err
	}
	result["groups"], result["default_chain"] = groups, defaultGroupChain(groups)
	return result, 200, nil
}

func percentiles(values []float64) shared.M {
	if len(values) == 0 {
		return nil
	}
	sort.Float64s(values)
	return shared.M{"p50": values[len(values)/2], "p95": values[min(len(values)-1, int(float64(len(values))*0.95))]}
}

func (a *App) usageTTFTPercentiles(ctx context.Context, since, until int64) (shared.M, error) {
	rows, err := a.db.QueryContext(ctx, "SELECT ttft_ms FROM usage_log WHERE ts>=? AND ts<=? AND status='success' AND ttft_ms IS NOT NULL", since, until)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	// Percentiles need only numbers, not a map and a second row collection per sample.
	values := []float64{}
	var value any
	for rows.Next() {
		if err := rows.Scan(&value); err != nil {
			return nil, err
		}
		if b, ok := value.([]byte); ok {
			value = string(b)
		}
		values = append(values, shared.Num(value))
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return percentiles(values), nil
}

func (a *App) usageTrend(ctx context.Context, hours float64, until int64) (shared.M, int64, error) {
	since := until - int64(hours*3600000)
	_, offset := time.UnixMilli(until).In(time.Local).Zone()
	unit, format := "hour", "%Y-%m-%dT%H:00:00"
	if hours > 24 {
		unit, format = "day", "%Y-%m-%d"
	}
	rows, err := a.queryRows(ctx, `SELECT strftime('`+format+`',u.ts/1000,'unixepoch','localtime') bucket,
		u.model,u.key_id,k.name key_name,COUNT(*) reqs,COALESCE(SUM(CASE WHEN u.status='success' THEN 1 ELSE 0 END),0) ok,
		COALESCE(SUM(u.tokens_in),0) tin,COALESCE(SUM(u.tokens_out),0) tout,`+summedUsageTokens+` tokens,
		COALESCE(SUM(u.cache_read),0) cached_tokens,COALESCE(SUM(u.tokens_reasoning),0) treason,
		COALESCE(SUM(u.ttft_ms),0) ttft_total,COUNT(u.ttft_ms) ttft_count
		FROM usage_log u LEFT JOIN keys k ON k.id=u.key_id WHERE u.ts>=? AND u.ts<=?
		GROUP BY bucket,u.model,u.key_id ORDER BY bucket,u.model,u.key_id`, since, until)
	if err != nil {
		return nil, 0, err
	}
	byHour, breakdown := []any{}, []any{}
	var bucket shared.M
	for _, value := range rows {
		row := shared.Obj(value)
		if bucket == nil || bucket["bucket"] != row["bucket"] {
			bucket = shared.M{"bucket": row["bucket"]}
			byHour = append(byHour, bucket)
		}
		for _, field := range []string{"reqs", "ok", "tin", "tout", "tokens", "cached_tokens", "treason", "ttft_total", "ttft_count"} {
			bucket[field] = shared.Num(bucket[field]) + shared.Num(row[field])
		}
		if tokens := shared.Num(row["tokens"]); tokens > 0 {
			breakdown = append(breakdown, shared.M{"bucket": row["bucket"], "model": row["model"], "key_id": row["key_id"], "key_name": row["key_name"], "tokens": tokens})
		}
	}
	for _, value := range byHour {
		row := shared.Obj(value)
		row["avg_ttft"] = nil
		if count := shared.Num(row["ttft_count"]); count > 0 {
			row["avg_ttft"] = shared.Num(row["ttft_total"]) / count
		}
		delete(row, "ttft_total")
		delete(row, "ttft_count")
	}
	return shared.M{
		"hours":              hours,
		"time_unit":          unit,
		"range_start":        since,
		"range_end":          until,
		"utc_offset_minutes": offset / 60,
		"byHour":             byHour,
		"breakdown":          breakdown,
	}, since, nil
}

func (a *App) usageStats(r *http.Request) (shared.M, error) {
	ctx := r.Context()
	hours := shared.Num(r.URL.Query().Get("hours"))
	if hours <= 0 {
		hours = 24
	}
	hours = min(720, hours)
	until := shared.NowMS()
	stats, since, err := a.usageTrend(ctx, hours, until)
	if err != nil {
		return nil, err
	}
	ttft, err := a.usageTTFTPercentiles(ctx, since, until)
	if err != nil {
		return nil, a.databaseReadError(ctx, err)
	}
	for _, group := range []struct{ name, query string }{
		{"byModel", "SELECT model,COUNT(*) reqs,COALESCE(SUM(tokens_in),0) tin,COALESCE(SUM(tokens_out),0) tout," + summedUsageTokens + " tokens,COALESCE(SUM(CASE WHEN status='success' THEN 1 ELSE 0 END),0) ok FROM usage_log WHERE ts>=? AND ts<=? GROUP BY model ORDER BY reqs DESC"},
		{"byKey", "SELECT k.name,u.key_id,COUNT(*) reqs," + summedUsageTokens + " tokens FROM usage_log u LEFT JOIN keys k ON k.id=u.key_id WHERE u.ts>=? AND u.ts<=? GROUP BY u.key_id ORDER BY reqs DESC"},
		{"byAccount", "SELECT a.label,u.account_id,COUNT(*) reqs,SUM(CASE WHEN u.status='success' THEN 1 ELSE 0 END) ok,SUM(CASE WHEN u.status='busy' THEN 1 ELSE 0 END) busy," + summedUsageTokens + " tokens FROM usage_log u LEFT JOIN accounts a ON a.id=u.account_id WHERE u.ts>=? AND u.ts<=? GROUP BY u.account_id ORDER BY reqs DESC"},
		{"byStatus", "SELECT status,COUNT(*) n FROM usage_log WHERE ts>=? AND ts<=? GROUP BY status"},
	} {
		rows, err := a.queryRows(ctx, group.query, since, until)
		if err != nil {
			return nil, err
		}
		stats[group.name] = rows
	}
	stats["ttft"] = ttft
	return stats, nil
}

func (a *App) performance(ctx context.Context, limit int) (shared.M, error) {
	rows, err := a.queryRows(ctx, "SELECT timings FROM usage_log WHERE timings IS NOT NULL ORDER BY id DESC LIMIT ?", limit)
	if err != nil {
		return nil, err
	}
	for _, value := range rows {
		row := shared.Obj(value)
		row["timings"] = shared.Parse(row["timings"], nil)
	}
	metrics := shared.M{}
	for _, stage := range strings.Fields("prepare_ms queue_ms retry_ms ttft_ms upstream_ttft_ms first_reasoning_ms first_text_ms generation_ms total_ms") {
		xs := []float64{}
		for _, v := range rows {
			m := shared.Obj(shared.Obj(v)["timings"])
			if m[stage] != nil {
				xs = append(xs, shared.Num(m[stage]))
			}
		}
		m := shared.Merge(shared.M{"samples": len(xs), "avg": nil, "p50": nil, "p95": nil}, percentiles(xs))
		if len(xs) > 0 {
			sum := float64(0)
			for _, v := range xs {
				sum += v
			}
			m["avg"] = int(sum/float64(len(xs)) + 0.5)
		}
		metrics[stage] = m
	}
	return shared.M{"requests": len(rows), "metrics": metrics, "note": "新记录从网关入口计时，历史记录从协议准备完成后计时。prepare_ms 包含请求解析、历史恢复和工具准备。upstream_ttft_ms 从本次模型派发到首次输出，包含网络往返。首输出包括思考与工具调用。"}, nil
}
