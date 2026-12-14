package server

import (
	"context"
	"math"
	rand "math/rand/v2"
	"time"

	"zcode2api/internal/fault"
	wire "zcode2api/internal/protocol"
	"zcode2api/internal/shared"
)

type inferOptions struct {
	Key, Body                                shared.M
	Upstream                                 *wire.PreparedRequest
	KeyHash                                  string
	Tools                                    *wire.ToolCatalog
	AnthropicBeta                            []string
	Source                                   inferenceSource
	Protocol, Model, Level, ID, IP, Affinity string
	SessionID                                string
	RetryAccount                             string // Preference for this request's next ordinary retry.
	Sticky                                   float64
	Stream                                   bool
	OnEvent                                  func(wire.Event) error
	OnAdmitted                               func()
	Timing                                   *requestTiming
	Admission                                time.Duration
	BudgetDeadline                           time.Time
	Throttle                                 *throttleWindow
	Recovery                                 *poolRecoveryLease
}

func (a *App) retryParams() shared.M {
	return shared.Obj(a.configValue("retry"))
}

func busyWait(p shared.M) time.Duration {
	s := shared.Num(p["busy_wait_sec"])
	if s <= 0 {
		s = 10
	}
	return time.Duration(math.Min(600, s) * float64(time.Second))
}

func (a *App) infer(ctx context.Context, o inferOptions) (*wire.Result, *fault.Failure) {
	o.Recovery = &poolRecoveryLease{}
	defer a.releasePoolRecovery(o.Recovery)
	p := a.retryParams()
	budget := shared.Ms(p["total_budget_ms"])
	if budget <= 0 {
		budget = 10 * time.Second
	}
	budgetDeadline := time.Now().Add(budget)
	o.BudgetDeadline = budgetDeadline
	o.Throttle = &throttleWindow{accounts: map[string]*upstreamCooldown{}}
	excluded := map[string]bool{}
	accountFailures := map[string]int{}
	var last *fault.Failure
	attempts := []attemptUsage{}
	regular := 0
	rotated := []any{}
	var lastAccount shared.M
	fail := func(f *fault.Failure) (*wire.Result, *fault.Failure) {
		if f == nil {
			f = &fault.Failure{Kind: "exhausted", Code: "no_account", Message: "所有账号不可用（到期/冷却/额度/模型不符）"}
		}
		if ctx.Err() != nil {
			f = &fault.Failure{Kind: "canceled", Code: "canceled", Message: "客户端已断开", Detail: fault.FailureDetail(f)}
		}
		if f.LocalOnly && last != nil && !last.LocalOnly {
			f.Detail = fault.FailureDetail(f)
			f.Detail["last_upstream_error"] = fault.FailureDetail(last)
		}
		f.Attempts = len(attempts)
		if err := a.logUsage(o, nil, f, lastAccount, attempts, rotated); err != nil {
			a.log.Printf("记录失败请求 %s: %v", o.ID, err)
		}
		return nil, f
	}
	wait := func(d time.Duration) error {
		start := time.Now()
		e := shared.Pause(ctx, d)
		o.Timing.retry += time.Since(start)
		return e
	}
	for {
		if ctx.Err() != nil {
			return fail(nil)
		}
		deadline := o.Throttle.deadline(budgetDeadline)
		if !time.Now().Before(deadline) {
			return fail(o.Throttle.expired(last))
		}
		start := time.Now()
		assigned, e := a.acquire(ctx, o, excluded, min(busyWait(p), time.Until(budgetDeadline)))
		o.Timing.queue += time.Since(start)
		if e != nil {
			if f, ok := e.(*fault.Failure); ok {
				return fail(f)
			}
			return fail(nil)
		}
		account := assigned.account
		deadline = o.Throttle.deadline(budgetDeadline)
		if !time.Now().Before(deadline) {
			if account != nil {
				a.finishAccountAttempt(assigned, nil, false, nil)
			}
			return fail(o.Throttle.expired(last))
		}
		if account == nil {
			if last != nil {
				return fail(last)
			}
			if assigned.busy {
				return fail(&fault.Failure{Kind: "busy", Code: "account_busy", Message: "账号忙碌，等待超时"})
			}
			return fail(nil)
		}
		id := shared.Str(account["id"])
		o.RetryAccount = ""
		o.Admission = max(time.Nanosecond, time.Until(deadline))
		o.OnAdmitted = func() { a.admitAccount(account) }
		startCount := len(attempts)
		result, f := a.inferHTTP(ctx, account, o, &attempts)
		if len(attempts) > startCount && startCount > 0 && attempts[startCount-1].AccountID != id {
			rotated = append(rotated, id)
		}
		if !f.GatewayAdmissionFailure() || len(attempts) > startCount {
			lastAccount = account
		}
		if f == nil {
			// Queued requests woken by slot release must see this settlement.
			if err := a.logUsage(o, result, nil, account, attempts, rotated); err != nil {
				a.log.Printf("结算已完成的上游请求 %s: %v", o.ID, err)
			}
			a.finishAccountAttempt(assigned, nil, true, p)
			result.Attempts = len(attempts)
			return result, nil
		}
		fault.Classify(f)
		a.publishInferenceFailure(account, o.Model, f)
		a.finishAccountAttempt(assigned, f, !f.GatewayAdmissionFailure(), p)
		if f.GatewayAdmissionFailure() {
			return fail(f)
		}
		last = f
		if !isThrottle(last) && time.Now().Before(deadline) {
			o.Throttle.until, o.Throttle.last = time.Time{}, nil
			deadline = budgetDeadline
		}
		if ctx.Err() != nil || !f.CanReplayInference() {
			return fail(f)
		}
		// A preparatory service can reject its own credentials or quota.
		// That does not identify a bad model account to rotate away from.
		if unconfirmedAccountRefusal(f) {
			return fail(f)
		}
		switch f.Kind {
		case "account_unavailable", "account_risk", "auth", "quota":
			excluded[id] = true
			continue
		case "busy":
			// Busy responses do not consume the ordinary attempt count, but
			// still share the overall admission deadline.
			continue
		case "rate_limit", "overload":
			delay := f.RetryAfter
			if delay <= 0 {
				delay = localRateLimitInterval(p["rate_limit_retry_interval_ms"])
			}
			o.Throttle.accounts[id] = &upstreamCooldown{until: time.Now().Add(max(50*time.Millisecond, delay)), failure: fault.Failure{Kind: f.Kind, Code: f.Code, Message: f.Message, Status: f.Status}}
			continue
		}
		if !f.Retryable {
			return fail(f)
		}
		if !time.Now().Before(deadline) {
			return fail(f)
		}
		regular++
		if regular >= max(1, int(shared.Integer(p["max_attempts"]))) {
			return fail(f)
		}
		o.RetryAccount = id
		if f.ProxyFailover {
			continue
		}
		accountFailures[id]++
		if accountFailures[id] >= 3 {
			excluded[id] = true
			continue
		}
		delay := math.Min(shared.Num(p["max_delay_ms"]), shared.Num(p["base_delay_ms"])*math.Pow(shared.Num(p["backoff_factor"]), float64(regular-1)))
		if shared.Truth(p["jitter"]) {
			delay *= 0.8 + rand.Float64()*0.4
		}
		if wait(min(shared.Ms(delay), max(0, time.Until(deadline)))) != nil {
			return fail(f)
		}
	}
}

func unconfirmedAccountRefusal(f *fault.Failure) bool {
	return f.InferenceOutcome == fault.InferenceNotSent && f.Code != "login_expired" && (f.Kind == "auth" || f.Kind == "quota")
}

// Publish the refusal before releasing the slot. Only confirmed, current
// credentials may change account health; replay policy is decided separately.
func (a *App) publishInferenceFailure(account shared.M, model string, f *fault.Failure) {
	if f.SharedRestriction || f.GatewayAdmissionFailure() || unconfirmedAccountRefusal(f) {
		return
	}
	id := shared.Str(account["id"])
	switch f.Kind {
	case "auth":
		if _, err := a.updateAccountStatusIfCurrent(account, nil, shared.M{"status": "needs_relogin", "fail_streak": shared.Integer(account["fail_streak"]) + 1, "last_error": "ZCode 登录鉴权失效，请重新授权"}); err == nil {
			a.background(func() { _, _ = a.startOAuth(a.ctx, a.accountLoginProvider(account), id, false) })
		}
	case "quota":
		if a.markQuotaExhausted(account, model) {
			a.background(func() {
				if b, e := a.fetchBalanceFresh(a.ctx, account); e == nil {
					if shared.Truth(b["ok"]) {
						_, _ = a.applyBalance(account, b)
					} else if shared.Truth(b["authFailed"]) {
						_, _ = a.updateAccountStatusIfCurrent(account, b, shared.M{"status": "needs_relogin"})
					}
				}
			})
		}
	}
}
