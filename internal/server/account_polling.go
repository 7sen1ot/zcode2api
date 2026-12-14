package server

import (
	"context"
	"fmt"
	rand "math/rand/v2"
	"time"

	"zcode2api/internal/fault"
	"zcode2api/internal/shared"
)

func (a *App) scheduleNext(id string, delay time.Duration) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if active, running := a.polling[id]; running && !active {
		return // The account was deleted while this worker was running.
	}
	due := shared.NowMS() + delay.Milliseconds()
	if pending, exists := a.pollDue[id]; !exists || due < pending {
		a.pollDue[id] = due
		shared.Wake(a.pollWake)
	}
}

func (a *App) runAccountPolling() {
	t := time.NewTimer(0)
	defer t.Stop()
	for {
		select {
		case <-a.ctx.Done():
			return
		case <-a.pollWake:
		case <-t.C:
		}
		t.Stop()
		limit := max(1, int(shared.Integer(a.configValue("poll_concurrency"))))
		now, next := shared.NowMS(), int64(0)
		a.mu.Lock()
		active := len(a.polling)
		ids := []string{}
		for id, due := range a.pollDue {
			if a.polling[id] {
				continue
			}
			if due <= now && active < limit {
				a.polling[id] = true
				delete(a.pollDue, id)
				ids = append(ids, id)
				active++
			} else if next == 0 || due < next {
				next = due
			}
		}
		a.mu.Unlock()
		// Full workers wake us when they finish; an empty queue needs no timer.
		if active < limit && next > 0 {
			t.Reset(max(time.Until(time.UnixMilli(next)), time.Millisecond))
		}
		for _, id := range ids {
			a.background(func() {
				defer func() { a.mu.Lock(); delete(a.polling, id); a.mu.Unlock(); shared.Wake(a.pollWake) }()
				a.pollAccount(a.ctx, id)
			})
		}
	}
}

func (a *App) pollAccount(ctx context.Context, id string) {
	r, err := a.readAccount(ctx, id)
	if err != nil {
		if ctx.Err() == nil {
			a.scheduleNext(id, a.balancePollInterval())
		}
		return
	}
	if r == nil || r["status"] == "disabled" {
		return
	}
	tokens := a.accountTokens(r, "zcode_jwt", "web_jwt")
	a.cookieNotice(r, tokens)
	if r["status"] == "web_only" {
		defer a.scheduleNext(id, max(time.Second, time.Duration(shared.Num(a.configValue("web_only_ping_min"))*float64(time.Minute))))
		_, _ = a.checkWebSession(ctx, r, tokens["web_jwt"], false)
		return
	}
	if tokens["zcode_jwt"] == "" {
		a.scheduleNext(id, a.balancePollInterval())
		return
	}
	_, _ = a.checkAccountBalance(ctx, r, false)
}

func (a *App) balancePollInterval() time.Duration {
	cfg := a.config("poll_interval_sec", "poll_jitter_sec")
	return max(time.Second, time.Duration((shared.Num(cfg["poll_interval_sec"])+rand.Float64()*shared.Num(cfg["poll_jitter_sec"]))*float64(time.Second)))
}

func failedVerification(status string, err error) shared.M {
	result := shared.M{"ok": false, "status": shared.Nullable(status), "reason": err.Error()}
	if failure, ok := err.(*fault.Failure); ok {
		result["code"], result["retryable"] = failure.Code, failure.Retryable
	}
	return result
}

func (a *App) checkWebSession(ctx context.Context, r shared.M, token string, manual bool) (shared.M, error) {
	res, err := a.customer(ctx, r, token)
	if err != nil && manual {
		return nil, err
	}
	ok := err == nil && res.OK
	reason := "网页会话检查失败"
	fields := shared.M{"last_error": reason}
	if ok {
		fields["last_ok_at"], fields["last_error"] = shared.NowMS(), nil
		if manual {
			fields["status"] = "web_only"
		}
		reason = "网页会话不可用于推理"
	}
	status, err := a.updateAccountStatusIfCurrent(r, nil, fields)
	if err != nil {
		return failedVerification(status, err), nil
	}
	return shared.M{"ok": ok, "status": status, "reason": reason}, nil
}

// Manual verification bypasses the short balance cache. Both entry points
// apply the same evidence and schedule the next balance check.
func (a *App) checkAccountBalance(ctx context.Context, r shared.M, fresh bool) (shared.M, error) {
	id := shared.Str(r["id"])
	a.mu.Lock()
	previousDue := a.pollDue[id]
	a.mu.Unlock()
	delay := a.balancePollInterval()
	defer func() {
		if ctx.Err() != nil {
			return
		}
		// Manual checks run outside the poll worker registry.
		if fresh {
			a.balances.applyMu.Lock()
			defer a.balances.applyMu.Unlock()
			// A transient database failure must not strand a new account without a poll.
			if exists, err := a.accountExists(id); err == nil && !exists {
				return
			}
		}
		a.mu.Lock()
		// Preserve explicit refreshes queued while the balance call was in flight.
		if (fresh || a.polling[id]) && a.pollDue[id] == previousDue {
			a.pollDue[id] = shared.NowMS() + delay.Milliseconds()
			shared.Wake(a.pollWake)
		}
		a.mu.Unlock()
	}()
	b, err := a.sharedBalance(ctx, r, fresh)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err == errAccountRemoved {
		return failedVerification("", err), nil
	}
	if err == errAccountDisabled {
		return failedVerification("disabled", err), nil
	}
	if err == nil && shared.Truth(b["ok"]) {
		status, err := a.applyBalance(r, b)
		if err != nil {
			return failedVerification(status, err), nil
		}
		result := shared.M{"ok": true, "status": status}
		if fresh {
			delete(b, "_balance_scope")
			delete(b, "_balance_generation")
			delete(b, "_balance_sequence")
			delete(b, "_balance_requested_at")
			result["balance"] = b
		}
		return result, nil
	}
	failure := &fault.Failure{Kind: shared.Str(b["failure_kind"]), Code: shared.Str(b["error_code"]), Status: int(shared.Integer(b["httpStatus"])), RetryAfter: shared.Ms(b["retry_after_ms"])}
	if err != nil {
		failure = upstreamRequestFailure(ctx, err)
		if failure.LocalOnly && failure.Kind == "storage" {
			return failedVerification("", failure), nil
		}
		if failure.Code == "balance_context_changed" {
			delay = time.Second
			a.balances.applyMu.Lock()
			current, cause := a.accountForUpdateLocked(r, nil)
			a.balances.applyMu.Unlock()
			if cause == nil {
				cause = errBalanceStale
			}
			return failedVerification(shared.Str(current["status"]), cause), nil
		}
	}
	reason := shared.Str(shared.Fallback(b["reason"], fault.ConciseFailureMessage(failure)))
	if failure.Status > 0 && !shared.Truth(b["authFailed"]) {
		reason = fmt.Sprintf("余额检查 HTTP %d（%s）：%s", failure.Status, failure.Code, reason)
	}
	fields := shared.M{"last_error": reason}
	streak := shared.Integer(r["fail_streak"]) + 1
	switch {
	case shared.Truth(b["authFailed"]):
		fields["status"], fields["fail_streak"] = "needs_relogin", streak
	case failure.Kind == "rate_limit" || failure.Kind == "account_risk":
		delay = max(delay, failure.RetryAfter)
	default:
		fields["fail_streak"] = streak
		delay = max(failure.RetryAfter, min(time.Hour, delay*time.Duration(1<<min(streak, 6))))
	}
	status, err := a.updateAccountStatusIfCurrent(r, b, fields)
	if err != nil {
		return failedVerification(status, err), nil
	}
	if !fresh && fields["status"] == "needs_relogin" {
		_, _ = a.startOAuth(ctx, a.accountLoginProvider(r), id, false)
	}
	if fresh {
		return shared.M{"ok": false, "status": status, "reason": reason}, nil
	}
	return nil, nil
}

func cookieNoticeKey(id string) string { return "cookie_notice:" + id }

func (a *App) cookieNotice(r shared.M, tokens map[string]string) {
	expiry := shared.Integer(r["web_cookie_expires_at"])
	if expiry <= 0 || tokens["web_jwt"] == "" {
		return
	}
	left := expiry - shared.NowMS()
	stage := ""
	switch {
	case left <= 0:
		stage = "expired"
	case left <= 86400000:
		stage = "day"
	case left <= 7*86400000:
		stage = "week"
	}
	if stage == "" {
		return
	}
	id := shared.Str(r["id"])
	key := cookieNoticeKey(id)
	row, err := a.queryRow(a.ctx, "SELECT v FROM settings WHERE k=?", key)
	if err != nil {
		return
	}
	state := shared.Obj(shared.Parse(row["v"], nil))
	if shared.Integer(state["expiry"]) != expiry {
		state = shared.M{"expiry": expiry}
	}
	if state[stage] == nil {
		a.balances.applyMu.Lock()
		defer a.balances.applyMu.Unlock()
		if exists, err := a.accountExists(id); err != nil || !exists {
			return
		}
		state[stage] = shared.NowMS()
		if err := a.setSetting(key, state); err != nil {
			return
		}
		a.log.Printf("账号 %s 的网页会话到期提醒: %s", shared.Str(r["label"]), stage)
	}
}

func (a *App) verify(ctx context.Context, r shared.M) (shared.M, error) {
	if r["status"] == "disabled" {
		return shared.M{"ok": false, "status": "disabled", "reason": "账号已停用"}, nil
	}
	t := a.accountTokens(r, "zcode_jwt", "web_jwt")
	if t["zcode_jwt"] == "" {
		if t["web_jwt"] != "" {
			return a.checkWebSession(ctx, r, t["web_jwt"], true)
		}
		return shared.M{"ok": false, "status": "unverified", "reason": "缺少可用凭据"}, nil
	}
	return a.checkAccountBalance(ctx, r, true)
}
