package server

import (
	"context"
	"strings"

	accountdata "zcode2api/internal/account"
	"zcode2api/internal/fault"
	routing "zcode2api/internal/proxy"
	"zcode2api/internal/shared"
)

type claimLogEntry struct {
	accountID, planID, trigger string
	ok                         bool
	code                       any
	message                    string
	plan, detail               shared.M
}

// Commit a definitive result and remove its submission marker together.
// A diagnostic or an uncertain outcome must leave any pending claim intact.
func (a *App) recordClaim(entry claimLogEntry, resolvePending bool) error {
	const insert = `INSERT INTO claim_log(account_id,ts,plan_id,ok,code,message,user_plan_id,ends_at,trigger,error_detail)
		VALUES(?,?,?,?,?,?,?,?,?,?)`
	args := []any{entry.accountID, shared.NowMS(), entry.planID, shared.Integer(entry.ok), entry.code, entry.message,
		entry.plan["user_plan_id"], accountdata.SecondsMS(entry.plan["ends_at"]), entry.trigger, shared.JSON(entry.detail)}
	if !resolvePending {
		return a.exec(insert, args...)
	}
	tx, err := a.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(insert, args...); err != nil {
		return err
	}
	if _, err := tx.Exec("DELETE FROM settings WHERE k=?", pendingClaimKey(entry.accountID, entry.planID)); err != nil {
		return err
	}
	return tx.Commit()
}

// Browser diagnostics are client observations, kept separate from server facts.
// Copy only measurements; never accept tickets, cookies or arbitrary SDK payloads.
func claimBrowserDiagnostics(value any) shared.M {
	in, out := shared.Obj(value), shared.M{}
	for _, key := range []string{"sdk_stage", "browser_visibility", "verify_code"} {
		if value, ok := in[key].(string); ok && len(value) <= 64 && !strings.ContainsAny(value, "\r\n\x00") {
			out[key] = value
		}
	}
	for _, key := range []string{"sdk_initialized", "sdk_executed"} {
		if value, ok := in[key].(bool); ok {
			out[key] = value
		}
	}
	for _, key := range []string{"sdk_load_ms", "sdk_init_ms", "sdk_ready_wait_ms", "sdk_verify_ms", "sdk_total_ms"} {
		if value, exists := in[key]; exists && shared.IntegerInRange(value, 0, 600000) {
			out[key] = shared.Integer(value)
		}
	}
	return out
}

// These runtime measurements can be logged. Keep local paths out of the claim log.
func copyCaptchaMeasurements(dst, src shared.M) {
	shared.CopyFields(dst, src,
		"sdk_error_code", "sdk_load_ms", "sdk_init_ms", "sdk_ready_wait_ms", "sdk_prepared_age_ms", "sdk_verify_ms",
		"request_id", "browser_version", "browser_visibility", "session_reused", "browser_backend", "browser_headless",
		"browser_webdriver", "browser_origin", "browser_launch_reason", "slider_attempts", "slider_distance", "ocr_failure",
	)
}

func claimLogDetail(detail, diagnostic shared.M) shared.M {
	out := shared.Clone(detail)
	copyCaptchaMeasurements(out, diagnostic)
	shared.CopyFields(out, diagnostic,
		"batch_id", "verification_mode", "stage", "failure_stage", "sdk_stage", "claim_request_sent", "claim_request_started",
		"sdk_attempted", "sdk_executed", "sdk_initialized", "ticket_attached", "browser_ticket", "runtime",
		"sdk_error", "verify_code", "sdk_http_status", "browser_verification", "proxy_exit_hash", "proxy_node",
	)
	if status := shared.Integer(diagnostic["http_status"]); status > 0 {
		out["http_status"] = status
	}
	if started := shared.Integer(diagnostic["started_at"]); started > 0 {
		out["total_ms"] = max(int64(0), shared.NowMS()-started)
	}
	return out
}

func claimProxyExitHash(ctx context.Context) string {
	if selection, ok := ctx.Value(routing.ProxySelectionKey{}).(routing.ProxySelection); ok {
		return shared.Hash("pool|" + selection.Identity)
	}
	return shared.Hash(routing.SelectedProxy(ctx))
}

func (a *App) claimDiagnosticRoute(ctx context.Context, diagnostic shared.M) {
	proxy := routing.SelectedProxy(ctx)
	diagnostic["proxy_node"], diagnostic["proxy_exit_hash"] = "直连", claimProxyExitHash(ctx)
	if proxy != "" {
		diagnostic["proxy_node"] = "账号代理"
	}
	if selection, ok := ctx.Value(routing.ProxySelectionKey{}).(routing.ProxySelection); ok {
		diagnostic["proxy_node"] = "代理节点"
		a.proxies.mu.Lock()
		for _, endpoint := range a.proxies.endpoints {
			if endpoint.Identity() == selection.Identity {
				diagnostic["proxy_node"] = endpoint.Name
				break
			}
		}
		a.proxies.mu.Unlock()
	}
}

// A session can be consumed by a claim or canceled once, preventing duplicate logs.
func (a *App) logBrowserClaimVerification(session *claimCaptchaSession, body shared.M) error {
	outcome := shared.Obj(body["verification_error"])
	if session == nil || len(outcome) == 0 {
		return nil
	}
	code := shared.Str(outcome["code"])
	if len(code) == 0 || len(code) > 64 || strings.ContainsAny(code, "\r\n\x00") {
		code = "browser_verification_failed"
	}
	message := []rune(shared.Str(outcome["message"]))
	if len(message) > 160 {
		message = message[:160]
	}
	failure := &fault.Failure{Code: code, Message: string(message)}
	if shared.Truth(outcome["canceled"]) {
		failure.Kind, failure.Code = "canceled", "canceled"
	} else if code == "captcha_timeout" {
		failure.Kind = "timeout"
	} else {
		fault.Classify(failure)
	}
	diagnostic := shared.M{"stage": "browser_verification", "verification_mode": "browser", "claim_request_sent": false, "browser_ticket": false,
		"started_at": session.expires.Add(-claimCaptchaSessionTTL).UnixMilli(), "browser_verification": claimBrowserDiagnostics(body["verification_diagnostics"])}
	if batchID := shared.Str(body["batch_id"]); shared.HexIDPattern.MatchString(batchID) {
		diagnostic["batch_id"] = batchID
	}
	ctx := routing.PinnedProxyContext(a.ctx, session.proxyURL)
	if session.scope.pooled {
		ctx = context.WithValue(ctx, routing.ProxySelectionKey{}, session.scope.route)
	}
	a.claimDiagnosticRoute(ctx, diagnostic)
	detail := claimLogDetail(fault.FailureDetail(failure), diagnostic)
	return a.recordClaim(claimLogEntry{accountID: session.scope.accountID, planID: session.planID, trigger: "manual",
		code: failure.Code, message: fault.FailureReason(failure), detail: detail}, false)
}
