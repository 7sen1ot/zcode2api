package server

import (
	"context"
	"errors"
	"fmt"
	"net/http/httptrace"
	"strings"
	"sync/atomic"
	"time"

	accountdata "zcode2api/internal/account"
	captchasdk "zcode2api/internal/captcha"
	"zcode2api/internal/fault"
	routing "zcode2api/internal/proxy"
	"zcode2api/internal/shared"
)

func (a *App) claimAccount(ctx context.Context, id string) (shared.M, error) {
	// Wait for an applying poll to finish updating both last_balance and
	// pending claims. Subsequent polls see the foreground claim lock.
	a.balances.applyMu.Lock()
	defer a.balances.applyMu.Unlock()
	return a.readAccount(ctx, id)
}

func (a *App) claim(ctx context.Context, id, plan, trigger string, verification shared.M) (result shared.M, err error) {
	manual := trigger == "manual"
	automatic := manual && shared.Truth(verification["auto_verify"])
	batch := automatic && shared.Str(verification["batch_id"]) != ""
	if manual {
		ctx = context.WithValue(ctx, manualClaimContextKey{}, true)
	}
	// Serialize all cards for one account, including manual and batch requests.
	a.mu.Lock()
	if a.claimLocks[id] {
		a.mu.Unlock()
		return shared.M{"ok": false, "code": "in_progress", "message": "该奖励正在领取，请稍候"}, nil
	}
	a.claimLocks[id] = true
	a.mu.Unlock()
	defer func() { a.mu.Lock(); delete(a.claimLocks, id); a.mu.Unlock() }()
	r, err := a.claimAccount(ctx, id)
	if err != nil {
		return nil, err
	}
	if r == nil {
		return nil, fmt.Errorf("账号不存在")
	}
	token := a.accountTokens(r)["zcode_jwt"]
	if token == "" {
		return nil, fmt.Errorf("该账号无 zcode_jwt，无法领取")
	}
	if e := captchasdk.ValidateClaimVerification(verification); e != nil {
		return nil, e
	}
	if manual {
		ctx = claimBatchProxyContext(ctx, verification)
	}
	if due, scheduled := ctx.Value(scheduledClaimContextKey{}).(int64); scheduled {
		// Check under the same account lock used by manual claims, closing the
		// race between recovery's preview and a user finishing verification.
		if recorded, e := a.recordedClaim(id, plan, due); e != nil || recorded != nil {
			return recorded, e
		}
	}
	releaseSlot, slotErr := a.acquireClaimSlot(ctx)
	if slotErr != nil {
		return nil, slotErr
	}
	defer releaseSlot()
	if trigger != "scheduled" {
		ctx = context.WithValue(ctx, claimBrowserContextKey{}, &a.manualClaimBrowser)
	}
	diagnostic := shared.M{"stage": "route", "started_at": shared.NowMS(), "verification_mode": "server", "sdk_attempted": false, "sdk_executed": false, "sdk_initialized": false, "ticket_attached": false, "browser_ticket": shared.Str(verification["captcha_verify_param"]) != "", "claim_request_started": false, "claim_request_sent": false, "http_status": 0, "initial_http_status": 0}
	if manual && !automatic {
		diagnostic["verification_mode"] = "browser"
	}
	if batchID := shared.Str(verification["batch_id"]); batchID != "" {
		diagnostic["batch_id"] = batchID
	} else if due, scheduled := ctx.Value(scheduledClaimContextKey{}).(int64); scheduled {
		diagnostic["batch_id"] = fmt.Sprintf("scheduled-%d", due)
	}
	if browser := claimBrowserDiagnostics(verification["verification_diagnostics"]); len(browser) > 0 {
		diagnostic["browser_verification"] = browser
	}
	ctx = context.WithValue(ctx, claimCaptchaDiagnosticKey{}, diagnostic)
	var requestSent atomic.Bool
	var failure *fault.Failure
	requestContext := ctx
	defer func() {
		diagnostic["claim_request_sent"] = requestSent.Load()
		diagnostic["total_ms"] = shared.NowMS() - shared.Integer(diagnostic["started_at"])
		if err != nil {
			failure = routing.TransportFailure(context.WithoutCancel(ctx), err)
			if failure.Code == "network" {
				failure.Code, failure.Message = "claim_request_failed", "领取请求失败，请刷新领取状态后重试"
			}
			var known *fault.Failure
			if errors.As(err, &known) {
				failure = fault.Classify(known)
			}
			if requestContext.Err() != nil && failure.Code != "claim_result_unknown" {
				failure = &fault.Failure{Kind: "canceled", Code: "canceled", Message: "请求已取消"}
			}
			diagnostic["failure_stage"] = diagnostic["stage"]
			claimDetail := claimLogDetail(fault.FailureDetail(failure), diagnostic)
			reason := fault.FailureReason(failure)
			_ = a.recordClaim(claimLogEntry{accountID: id, planID: plan, trigger: trigger,
				code: failure.Code, message: reason, detail: claimDetail}, false)
			result = shared.Merge(result, shared.M{"ok": false, "code": failure.Code, "message": fault.ConciseFailureMessage(failure), "error_reason": reason, "error_detail": claimDetail, "failure_kind": failure.Kind, "retryable": failure.Retryable, "retry_after_ms": failure.RetryAfter.Milliseconds(), "verification": diagnostic})
			if failure.Code == "claim_result_unknown" {
				result["requires_confirmation"] = true
			}
			err = failure
		}
		if !shared.Truth(result["ok"]) {
			diagnostic["failure_stage"] = diagnostic["stage"]
			if result != nil && failure != nil {
				if !manual || automatic {
					result["requires_verification"] = shared.Truth(result["requires_verification"]) || captchasdk.ClaimBrowserFallback(failure)
				}
				result["retry_after_ms"] = failure.RetryAfter.Milliseconds()
				if !manual && shared.Truth(result["requires_verification"]) {
					result["verification_retry_at"] = shared.NowMS() + max(int64(0), failure.RetryAfter.Milliseconds())
					result["manual_verification_failed"] = shared.Truth(diagnostic["browser_ticket"])
				}
			}
		}
		diagnostic["retry_after_ms"] = result["retry_after_ms"]
		diagnostic["requires_verification"] = shared.Truth(result["requires_verification"])
	}()
	if confirmed, confirmErr := a.reconcilePendingClaim(ctx, r, plan, trigger); confirmErr != nil || confirmed != nil {
		return confirmed, confirmErr
	}
	if _, checking := ctx.Value(claimConfirmationOnlyKey{}).(int64); checking {
		return shared.M{"ok": false, "no_pending_claim": true}, nil
	}
	ctx, release, e := a.claimVerificationContext(ctx, r, plan, token, verification)
	if e != nil {
		return nil, e
	}
	defer release()
	a.claimDiagnosticRoute(ctx, diagnostic)
	diagnostic["stage"] = "admission"
	ctx, finish, gateFailure := a.beginUpstreamRequest(ctx, a.upstreamScope(ctx, r, a.origin, true))
	if gateFailure != nil {
		return nil, gateFailure
	}
	var sdkVerification captchaVerification
	defer func() {
		if err != nil || failure != nil {
			a.rejectCaptchaVerification(sdkVerification)
		}
		if err != nil {
			finish(upstreamRequestFailure(ctx, err))
		} else {
			finish(failure)
		}
	}()
	headers := shared.M{"X-Device-Mid": r["device_mid"]}
	if param := shared.Str(verification["captcha_verify_param"]); param != "" {
		if failure := a.reserveCaptchaTicket(param); failure != nil {
			return nil, failure
		}
		headers["X-Aliyun-Captcha-Verify-Param"] = param
		headers["X-Aliyun-Captcha-Verify-Region"] = verification["captcha_region"]
	}
	var verificationFailure *fault.Failure
	// Both manual entry points try the browser SDK first; page tickets are the final fallback.
	if shared.Str(verification["captcha_verify_param"]) == "" {
		diagnostic["stage"] = "scene"
		var scene shared.M
		scene, verificationFailure = a.captchaScene(ctx, r)
		if manual && !automatic && verificationFailure == nil && shared.Truth(scene["enabled"]) {
			verificationFailure = &fault.Failure{Kind: "risk", Code: "coding_plan_security_verification_required", Message: "请重新点击领取并完成安全验证"}
		} else if verificationFailure == nil && shared.Truth(scene["enabled"]) {
			diagnostic["sdk_attempted"], diagnostic["stage"] = true, "sdk"
			purpose := captchasdk.CaptchaPurposeClaim
			if batch {
				purpose = captchasdk.CaptchaPurposeBatchClaim
			} else if trigger == "scheduled" {
				purpose = captchasdk.CaptchaPurposeScheduledClaim
			}
			sdkVerification, verificationFailure = a.captchaHeaders(ctx, r, purpose, true)
		}
		a.prepareProxyFailover(ctx, verificationFailure)
		if verificationFailure == nil {
			token, e = a.currentLoginJWT(ctx, id)
			if e != nil {
				return nil, e
			}
			if failure := validateCaptchaRequestToken(sdkVerification, r, token); failure != nil {
				return nil, failure
			}
			for key := range sdkVerification.Headers {
				headers[key] = sdkVerification.Headers.Get(key)
			}
		}
	}
	res := fault.ApiResult{}
	diagnostic["ticket_attached"] = shared.Str(headers["X-Aliyun-Captcha-Verify-Param"]) != ""
	if verificationFailure == nil {
		if e := a.markPendingClaim(r, plan, trigger); e != nil {
			return nil, e
		}
		diagnostic["stage"], diagnostic["claim_request_started"] = "claim_request", true
		ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{WroteRequest: func(info httptrace.WroteRequestInfo) {
			if info.Err == nil {
				requestSent.Store(true)
			}
		}})
		res, e = a.api(ctx, r, "POST", "/api/v1/zcode-plan/billing/claim", token, shared.M{"plan_id": plan}, headers, a.jar(id))
		diagnostic["claim_request_sent"] = requestSent.Load()
		if e != nil {
			if confirmed, confirmErr := a.reconcilePendingClaim(context.WithoutCancel(ctx), r, plan, trigger); confirmErr != nil || confirmed != nil {
				return confirmed, confirmErr
			}
			return nil, e
		}
		diagnostic["initial_http_status"], diagnostic["http_status"] = res.Status, res.Status
	}
	if captchasdk.ClaimResponseRequiresVerification(res) {
		if shared.Str(headers["X-Aliyun-Captcha-Verify-Param"]) != "" {
			a.rejectCaptchaVerification(sdkVerification)
			if failure := fault.ApiResponseFailure(res); failure.Code == "F014" || failure.Code == "F020" {
				a.invalidateCaptchaScene(a.captchaSceneKey(ctx))
			}
		} else {
			a.prepareCaptchaChallenge(ctx)
		}
	}
	data := shared.Obj(res.JSON["data"])
	p := shared.Obj(data["plan"])
	ok := res.Status == 200 && shared.CodeIs(res.JSON["code"], 0) && len(p) > 0
	var code any
	if raw := shared.First(shared.Obj(res.JSON["error"])["code"], res.JSON["code"]); raw != nil {
		code = shared.Str(raw)
	}
	if verificationFailure == nil && (res.Status >= 500 || res.Status == 408 || (res.Status == 200 && code == nil) || (res.OK && shared.CodeIs(res.JSON["code"], 0) && len(p) == 0)) {
		if confirmed, confirmErr := a.reconcilePendingClaim(context.WithoutCancel(ctx), r, plan, trigger); confirmErr != nil || confirmed != nil {
			return confirmed, confirmErr
		}
	}
	alreadyClaimed := !ok && code == "1003" && (res.Status == 200 || res.Status == 400 || res.Status == 409)
	completed := ok || alreadyClaimed
	message := shared.First(data["message"], res.JSON["msg"], "")
	if !completed {
		failure = fault.ApiResponseFailure(res)
		if res.Status > 0 {
			// Keep the redacted upstream response before the shared classifier's
			// short message hides the claim endpoint's actual business error.
			diagnostic["upstream_error"] = fault.FailureDetail(failure)
		}
		if res.OK && shared.CodeIs(res.JSON["code"], 0) && len(p) == 0 {
			failure = &fault.Failure{Kind: "server", Code: "claim_invalid_response", Message: "领取响应缺少卡片信息，请刷新领取状态"}
		}
	}
	requiresVerification := !completed && captchasdk.ClaimResponseRequiresVerification(res)
	if alreadyClaimed {
		message = "该账号已领取过"
	} else if verificationFailure != nil {
		failure = verificationFailure
		code = verificationFailure.Code
		message = fault.ConciseFailureMessage(verificationFailure)
		if manual {
			requiresVerification = verificationFailure.Code == "coding_plan_security_verification_required"
			if automatic && captchasdk.ClaimBrowserFallback(verificationFailure) {
				requiresVerification = true
				message = "等待浏览器验证后领取"
			}
		} else {
			requiresVerification = captchasdk.ClaimBrowserFallback(verificationFailure)
			if requiresVerification {
				message = shared.Str(message) + "，可在领卡页面继续浏览器验证"
			}
		}
	} else if requiresVerification {
		failure.Kind, failure.Retryable = "risk", false
		message = "请完成浏览器安全验证后领取（" + shared.Str(code) + "）"
		if shared.Truth(diagnostic["sdk_attempted"]) {
			message = "服务器验证后仍需安全验证，请在浏览器完成（" + shared.Str(code) + "）"
		}
	} else if failure != nil {
		code, message = failure.Code, fault.ConciseFailureMessage(failure)
		// Billing quota can mean campaign capacity rather than account balance.
		// Prefer this endpoint's business explanation over the inference summary.
		if businessMessage, ok := data["message"].(string); ok {
			text := []rune(strings.Join(strings.Fields(businessMessage), " "))
			if len(text) > 160 {
				text = append(text[:159], '…')
			}
			if len(text) > 0 {
				message = string(text)
			}
		}
	}
	end := accountdata.SecondsMS(p["ends_at"])
	claimDetail := shared.M{}
	if failure != nil {
		claimDetail = fault.FailureDetail(failure)
	}
	diagnostic["claim_request_sent"] = requestSent.Load()
	diagnostic["initial_http_status"], diagnostic["http_status"], diagnostic["requires_verification"] = res.Status, res.Status, requiresVerification
	if verificationFailure != nil {
		diagnostic["sdk_error"] = verificationFailure.Code
	}
	if !completed {
		diagnostic["failure_stage"] = diagnostic["stage"]
	}
	claimDetail = claimLogDetail(claimDetail, diagnostic)
	if res.Status > 0 {
		claimDetail["http_status"], claimDetail["upstream_code"] = res.Status, code
	}
	reason := shared.Str(message)
	if failure != nil {
		reason = fault.FailureReason(failure)
	}
	entry := claimLogEntry{accountID: id, planID: plan, trigger: trigger, ok: completed, code: code, message: reason, plan: p, detail: claimDetail}
	if logErr := a.recordClaim(entry, shared.Truth(diagnostic["claim_request_started"])); logErr != nil {
		// The upstream result still stands. The transaction leaves the marker for reconciliation.
		a.log.Printf("领取结果保存失败: %v", logErr)
	}
	if ok {
		a.acceptCaptchaVerification(ctx, &sdkVerification)
	}
	if completed {
		a.invalidateClaimBalance(id, true)
	}
	var resultPlan any
	if len(p) > 0 {
		resultPlan = p
	}
	result = shared.M{"ok": completed, "httpStatus": res.Status, "code": code, "message": message, "error_reason": reason, "error_detail": claimDetail, "plan": resultPlan, "endsAt": end, "requires_verification": requiresVerification, "verification": diagnostic}
	if res.Status > 0 {
		result["http_status"] = res.Status
	}
	if alreadyClaimed {
		result["already_claimed"] = true
		result["external_claim"] = true
	}
	if failure != nil {
		result["failure_kind"], result["retryable"] = failure.Kind, failure.Retryable
		if failure.RetryAfter > 0 {
			result["retry_after_ms"] = failure.RetryAfter.Milliseconds()
		}
	}
	return result, nil
}

func countsAsNewClaim(result shared.M) bool {
	// A recovered success from this same run may also have already_claimed set.
	return shared.Truth(result["ok"]) && !shared.Truth(result["external_claim"])
}

func (a *App) claimBatchAccounts(ctx context.Context) ([]any, error) {
	return a.queryRows(ctx, "SELECT * FROM accounts WHERE status IN ('active','unverified','cooldown') ORDER BY created_at,id")
}

func (a *App) runClaimBatch(ctx context.Context, dry bool, scheduledAt time.Time) (result shared.M, err error) {
	if !a.claimBatchMu.TryLock() {
		return shared.M{"checked": 0, "claimed": 0, "results": []any{}, "in_progress": true}, nil
	}
	defer a.claimBatchMu.Unlock()
	if !scheduledAt.IsZero() {
		return a.runScheduledClaims(ctx, scheduledAt)
	}
	accounts, err := a.claimBatchAccounts(ctx)
	if err != nil {
		return nil, err
	}
	checked, claimed := 0, 0
	results := []any{}
	for _, v := range accounts {
		if ctx.Err() != nil {
			break
		}
		r := shared.Obj(v)
		id := shared.Str(r["id"])
		if a.accountTokens(r)["zcode_jwt"] == "" {
			continue
		}
		checked++
		p, e := a.preview(ctx, r, false)
		if e != nil {
			results = append(results, shared.M{"account": id, "error": e.Error()})
			continue
		}
		if p["warning"] != nil {
			results = append(results, shared.M{"account": id, "warning": p["warning"]})
		}
		for _, v := range shared.Arr(p["plans"]) {
			plan := shared.Str(shared.Obj(v)["plan_id"])
			if dry {
				results = append(results, shared.M{"account": id, "plan_id": plan, "would_claim": true})
				continue
			}
			res, e := a.claim(ctx, id, plan, "auto", nil)
			if e != nil {
				// Preserve confirmation and retry fields alongside the batch error.
				results = append(results, shared.Merge(res, shared.M{"account": id, "plan_id": plan, "error": e.Error()}))
				break
			}
			if countsAsNewClaim(res) {
				claimed++
			}
			results = append(results, shared.Merge(res, shared.M{"account": id, "plan_id": plan}))
			if !shared.Truth(res["ok"]) && (shared.Truth(res["requires_verification"]) || res["failure_kind"] == "account_risk" || res["failure_kind"] == "auth" || res["failure_kind"] == "network" || res["failure_kind"] == "rate_limit") {
				break
			}
		}
	}
	return shared.M{"checked": checked, "claimed": claimed, "results": results}, nil
}
