package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	captchasdk "zcode2api/internal/captcha"
	"zcode2api/internal/fault"
	routing "zcode2api/internal/proxy"
	"zcode2api/internal/shared"
	"zcode2api/internal/storage"
)

const (
	dailyClaimRecoveryWindow = 10 * time.Minute
	dailyClaimRecoveryDelay  = time.Minute
	scheduledClaimLimit      = 2
	scheduledClaimSetting    = "daily_claim_last_run"
)

type scheduledClaimContextKey struct{}

// Versioned checkpoints live in the existing setting. No tickets or proxy
// credentials belong here: the setting is also returned by the admin API.
type scheduledClaimRun struct {
	Version       int                      `json:"version"`
	Day           string                   `json:"day"`
	ScheduledAt   int64                    `json:"scheduled_at"`
	StartedAt     int64                    `json:"started_at"`
	FinishedAt    int64                    `json:"finished_at,omitempty"`
	RetryDeadline int64                    `json:"retry_deadline"`
	NextRetryAt   int64                    `json:"next_retry_at,omitempty"`
	Status        string                   `json:"status"`
	Checked       int                      `json:"checked"`
	Claimed       int                      `json:"claimed"`
	Failed        int                      `json:"failed"`
	Unconfirmed   int                      `json:"unconfirmed,omitempty"`
	PendingManual int                      `json:"pending_manual"`
	Pending       int                      `json:"pending"`
	Accounts      []*scheduledClaimAccount `json:"accounts"`
}

type scheduledClaimAccount struct {
	ID        string                `json:"account_id"`
	Attempts  int                   `json:"attempts"`
	StartedAt int64                 `json:"started_at,omitempty"`
	RetryAt   int64                 `json:"retry_at,omitempty"`
	Status    string                `json:"status"`
	ExitHash  string                `json:"exit_hash,omitempty"`
	Result    shared.M              `json:"result,omitempty"`
	Items     []*scheduledClaimItem `json:"items"`
}

type scheduledClaimItem struct {
	PlanID   string   `json:"plan_id"`
	Attempts int      `json:"attempts"`
	Status   string   `json:"status"`
	Result   shared.M `json:"result,omitempty"`
}

func scheduledClaimOpen(status string) bool {
	return status == "pending" || status == "running" || status == "retry_wait" || status == "interrupted"
}

func claimNeedsConfirmation(result shared.M) bool {
	return shared.Truth(result["requires_confirmation"]) || result["code"] == "claim_result_unknown"
}

// Reaching the submission limit still permits ownership checks within the window.
func (run *scheduledClaimRun) canContinue(account *scheduledClaimAccount, at int64) bool {
	if at >= run.RetryDeadline {
		return false
	}
	if account.Attempts < scheduledClaimLimit {
		return true
	}
	for _, item := range account.Items {
		if item.Status == "running" || scheduledClaimOpen(item.Status) && (claimNeedsConfirmation(item.Result) || item.Result["code"] == "in_progress") {
			return true
		}
	}
	return false
}

// Scheduling only needs scalar fields. Keep the optional fields consistent
// with the checkpoint's JSON representation.
func (run *scheduledClaimRun) snapshot() shared.M {
	state := shared.M{
		"version": run.Version, "day": run.Day, "scheduled_at": run.ScheduledAt, "started_at": run.StartedAt,
		"retry_deadline": run.RetryDeadline, "status": run.Status, "checked": run.Checked, "claimed": run.Claimed,
		"failed": run.Failed, "pending_manual": run.PendingManual, "pending": run.Pending,
	}
	if run.FinishedAt != 0 {
		state["finished_at"] = run.FinishedAt
	}
	if run.NextRetryAt != 0 {
		state["next_retry_at"] = run.NextRetryAt
	}
	if run.Unconfirmed != 0 {
		state["unconfirmed"] = run.Unconfirmed
	}
	return state
}

// Keep one copy of results in the checkpoint; flatten only for API consumers.
func (run *scheduledClaimRun) report() shared.M {
	report := run.snapshot()
	results := []any{}
	for _, account := range run.Accounts {
		if len(account.Result) > 0 {
			results = append(results, shared.Merge(account.Result, shared.M{"account": account.ID, "status": account.Status}))
		}
		for _, item := range account.Items {
			results = append(results, shared.Merge(item.Result, shared.M{"account": account.ID, "plan_id": item.PlanID, "status": item.Status, "attempts": item.Attempts}))
		}
	}
	report["accounts"], report["results"] = run.Accounts, results
	return report
}

func scheduledClaimError(ctx context.Context, err error) shared.M {
	var failure *fault.Failure
	if !errors.As(err, &failure) {
		failure = routing.TransportFailure(context.WithoutCancel(ctx), err)
	}
	failure = fault.Classify(failure)
	detail := fault.FailureDetail(failure)
	if due, scheduled := ctx.Value(scheduledClaimContextKey{}).(int64); scheduled {
		detail["batch_id"], detail["verification_mode"] = fmt.Sprintf("scheduled-%d", due), "server"
	}
	message := fault.ConciseFailureMessage(failure)
	return shared.M{"ok": false, "code": failure.Code, "error": message, "message": message, "failure_kind": failure.Kind, "retryable": failure.Retryable, "retry_after_ms": failure.RetryAfter.Milliseconds(), "requires_verification": captchasdk.ClaimBrowserFallback(failure), "error_detail": detail}
}

// Read existing guards without admitting a request or recording another claim failure.
// The claim path still performs admission, covering cooldowns published after this check.
func (a *App) scheduledClaimCooldown(ctx context.Context, account shared.M) shared.M {
	scope := a.upstreamScope(ctx, account, a.origin, true)
	now := time.Now()
	key := a.captchaSceneKey(ctx)
	a.captcha.mu.Lock()
	if scene, ok := a.captcha.scenes[key]; ok && now.Before(scene.Expires) && shared.Truth(scene.Value["enabled"]) {
		scope = a.captchaRequestScope(scope, scene.Value)
	}
	a.captcha.mu.Unlock()
	var failure *fault.Failure
	a.mu.Lock()
	for _, key := range scope.keys() {
		if entry := a.upstreamCooldowns[key]; entry != nil && (now.Before(entry.until) || entry.probing) {
			failure = entry.refusal()
			break
		}
	}
	a.mu.Unlock()
	if failure == nil {
		return nil
	}
	result := scheduledClaimError(ctx, failure)
	diagnostic := shared.M{"stage": "admission", "sdk_stage": "admission", "sdk_executed": false, "claim_request_started": false, "claim_request_sent": false}
	a.claimDiagnosticRoute(ctx, diagnostic)
	result["message"], result["verification"] = "等待上游冷却结束", diagnostic
	result["error_detail"] = claimLogDetail(shared.Obj(result["error_detail"]), diagnostic)
	return result
}

func scheduledClaimRetryable(result shared.M) bool {
	switch shared.Str(result["code"]) {
	case "captcha_risk_blocked", "F001":
		return false // An explicit risk refusal is not a transient transport error.
	case "captcha_timeout", "captcha_config_timeout", "captcha_expired", "captcha_invalid", "captcha_duplicate_result", "captcha_invalid_result", "captcha_config_changed", "F008", "F014", "F018", "F019", "F020", "CAPTCHA_VERIFY_FAILED", "coding_plan_security_verification_required", "claim_invalid_response", "claim_request_failed", "in_progress", "canceled":
		return true
	case "captcha_runtime_error":
		// SDK initialization failures can be transient; a missing/broken Node
		// runtime cannot be repaired by repeating the same command.
		stage := shared.Str(shared.Obj(result["verification"])["sdk_stage"])
		return stage == "sdk_load" || stage == "sdk_init" || stage == "sdk_ready" || stage == "sdk_verify"
	case "captcha_interaction_required", "captcha_proxy_unsupported", "captcha_config_invalid", "captcha_scene_disabled", "captcha_session_invalid":
		return false
	}
	switch shared.Str(result["failure_kind"]) {
	case "auth", "account_risk", "permission", "invalid":
		return false
	}
	return shared.Truth(result["retryable"])
}

// Waiting for a shared cooldown is not an SDK execution or a claim attempt.
func scheduledClaimWaiting(result shared.M) bool {
	if result["code"] == "in_progress" {
		return true
	}
	diagnostic := shared.Obj(result["verification"])
	return shared.Integer(result["retry_after_ms"]) > 0 && !shared.Truth(diagnostic["sdk_executed"]) && !shared.Truth(diagnostic["claim_request_started"]) &&
		(diagnostic["stage"] == "admission" || diagnostic["sdk_stage"] == "admission")
}

func (run *scheduledClaimRun) summarize() {
	run.Checked, run.Claimed, run.Failed, run.Unconfirmed, run.PendingManual, run.Pending = 0, 0, 0, 0, 0, 0
	run.NextRetryAt = 0
	running := false
	for _, account := range run.Accounts {
		if account.StartedAt > 0 || account.Attempts > 0 {
			run.Checked++
		}
		if scheduledClaimOpen(account.Status) {
			running = running || account.Status == "running"
			run.Pending++
			if run.Pending == 1 || account.RetryAt < run.NextRetryAt {
				run.NextRetryAt = account.RetryAt
			}
		}
		if account.Result != nil {
			if account.Status == "failed" && len(account.Items) == 0 {
				run.Failed++
			}
			if account.Status == "needs_verification" && len(account.Items) == 0 {
				run.PendingManual++
			}
		}
		for _, item := range account.Items {
			switch item.Status {
			case "claimed":
				if countsAsNewClaim(item.Result) {
					run.Claimed++
				}
			case "needs_verification":
				run.PendingManual++
			case "unconfirmed":
				run.Unconfirmed++
			case "failed":
				run.Failed++
			}
		}
	}
	if run.Pending > 0 {
		run.Status = "retry_wait"
		if running {
			run.Status = "running"
		}
		run.FinishedAt = 0
		return
	}
	run.Status = "completed"
	if run.Unconfirmed > 0 {
		run.Status = "unconfirmed"
	}
	if run.PendingManual > 0 {
		run.Status = "needs_verification"
	}
	if run.Failed > 0 {
		run.Status = "failed"
	}
	if run.Claimed > 0 && (run.Failed > 0 || run.PendingManual > 0 || run.Unconfirmed > 0) {
		run.Status = "partial"
	}
	if run.FinishedAt == 0 {
		run.FinishedAt = shared.NowMS()
	}
}

func (a *App) saveScheduledClaims(run *scheduledClaimRun) error {
	run.summarize()
	return a.setSetting(scheduledClaimSetting, run)
}

// Missing data means a first run. A read or decode failure must never authorize
// a new run over an existing checkpoint. Older, non-resumable records stay intact.
func (a *App) loadScheduledClaims() (shared.M, *scheduledClaimRun, error) {
	var raw string
	err := a.db.QueryRow("SELECT v FROM settings WHERE k=?", scheduledClaimSetting).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	invalid := errors.New("自动领卡任务记录无效")
	var run scheduledClaimRun
	if json.Unmarshal([]byte(raw), &run) != nil || run.Version != 2 {
		// A malformed v2 record must never fall back to legacy scheduling.
		last := shared.Obj(shared.Parse(raw, nil))
		if shared.Integer(last["version"]) == 2 || shared.Integer(shared.First(last["scheduled_at"], last["started_at"])) <= 0 {
			return nil, nil, invalid
		}
		return last, nil, nil
	}
	if run.ScheduledAt <= 0 || run.RetryDeadline <= run.ScheduledAt || run.Accounts == nil || run.Status == "" {
		return nil, nil, invalid
	}
	for _, account := range run.Accounts {
		if account == nil || account.ID == "" {
			return nil, nil, invalid
		}
		for _, item := range account.Items {
			if item == nil || item.PlanID == "" {
				return nil, nil, invalid
			}
		}
	}
	return run.snapshot(), &run, nil
}

func finishScheduledAccount(account *scheduledClaimAccount) {
	account.Status, account.RetryAt = "completed", 0
	if len(account.Items) == 0 && account.Result == nil {
		account.Result = shared.M{"ok": false, "message": "本次自动领取未完成，等待下次计划"}
	}
	for _, item := range account.Items {
		if scheduledClaimOpen(item.Status) {
			item.Status = "failed"
			if claimNeedsConfirmation(item.Result) {
				item.Status = "unconfirmed"
			} else if shared.Truth(item.Result["requires_verification"]) {
				item.Status = "needs_verification"
			}
			if item.Result == nil {
				item.Result = shared.M{"ok": false, "message": "本次自动领取已结束，等待下次计划"}
			}
		}
		if item.Status == "failed" {
			account.Status = "failed"
		} else if item.Status == "needs_verification" && account.Status != "failed" {
			account.Status = "needs_verification"
		} else if item.Status == "unconfirmed" && account.Status == "completed" {
			account.Status = "unconfirmed"
		}
	}
	if account.Result != nil && !shared.Truth(account.Result["no_cards"]) {
		account.Status = "failed"
		if shared.Truth(account.Result["requires_verification"]) {
			account.Status = "needs_verification"
		}
	}
}

func (run *scheduledClaimRun) recoverInterrupted(now time.Time) {
	for _, account := range run.Accounts {
		if !scheduledClaimOpen(account.Status) {
			continue
		}
		if !run.canContinue(account, now.UnixMilli()) {
			finishScheduledAccount(account)
			continue
		}
		if account.Status == "running" {
			account.Status = "retry_wait"
			account.RetryAt = max(account.RetryAt, account.StartedAt+dailyClaimRecoveryDelay.Milliseconds())
		}
	}
}

func (a *App) scheduledClaimEnabled(due time.Time) bool {
	return a.ctx.Err() == nil && shared.Truth(a.configValue("daily_claim_enabled")) && a.dailyClaimTime() == due.In(claimTimezone).Format("15:04")
}

func (a *App) runScheduledClaims(ctx context.Context, due time.Time) (shared.M, error) {
	ctx, cancel := context.WithDeadline(ctx, due.Add(dailyClaimRecoveryWindow))
	defer cancel()
	ctx = context.WithValue(ctx, scheduledClaimContextKey{}, due.UnixMilli())
	ctx = context.WithValue(ctx, claimBrowserContextKey{}, &a.scheduledClaimBrowser)
	last, saved, err := a.loadScheduledClaims()
	if err != nil {
		return nil, err
	}
	var run scheduledClaimRun
	if claimRunRecorded(last, due) {
		if saved == nil || saved.ScheduledAt != due.UnixMilli() || !scheduledClaimOpen(saved.Status) {
			return shared.M{"skipped": true}, nil
		}
		run = *saved
		if err := a.reconcileScheduledClaims(&run); err != nil {
			return nil, err
		}
		run.recoverInterrupted(time.Now())
	} else {
		if !time.Now().Before(due.Add(dailyClaimRecoveryWindow)) {
			return shared.M{"skipped": true}, nil
		}
		run = scheduledClaimRun{Version: 2, Day: due.In(claimTimezone).Format("2006-01-02"), ScheduledAt: due.UnixMilli(), StartedAt: shared.NowMS(), RetryDeadline: due.Add(dailyClaimRecoveryWindow).UnixMilli(), Accounts: []*scheduledClaimAccount{}}
		accounts, err := a.claimBatchAccounts(ctx)
		if err != nil {
			return nil, err
		}
		for r := range accounts {
			run.Accounts = append(run.Accounts, &scheduledClaimAccount{ID: shared.Str(r["id"]), Status: "pending", Items: []*scheduledClaimItem{}})
		}
	}
	if err := a.saveScheduledClaims(&run); err != nil {
		return nil, err
	}
	// Keep prepared browsers available, but only start one when verification
	// needs it. Browser availability must not gate discovery or direct claims.
	if run.Pending > 0 {
		a.claimBrowserWindow(due.Add(dailyClaimRecoveryWindow))
	}
	var runErr error
	for index, account := range run.Accounts {
		if ctx.Err() != nil || !a.scheduledClaimEnabled(due) {
			break
		}
		if !scheduledClaimOpen(account.Status) || shared.NowMS() < account.RetryAt {
			continue
		}
		checkpoint := func() error {
			if err := a.saveScheduledClaims(&run); err != nil {
				cancel()
				return err
			}
			return nil
		}
		if !run.canContinue(account, shared.NowMS()) {
			finishScheduledAccount(account)
		} else if err := a.runScheduledClaimAccount(claimBatchAccountProxyContext(ctx, index), due, &run, account, checkpoint); err != nil {
			runErr = err
			cancel()
			break
		}
		if err := checkpoint(); err != nil {
			runErr = err
			break
		}
	}
	if runErr != nil {
		return nil, runErr
	}
	if run.Status == "interrupted" || ctx.Err() != nil || !a.scheduledClaimEnabled(due) {
		run.Status = "interrupted"
		if err := a.setSetting(scheduledClaimSetting, &run); err != nil {
			return nil, err
		}
	}
	return run.report(), nil
}

// Reconcile successes even if the process exited after receiving the claim but
// before updating its checkpoint, including on the final allowed attempt.
func (a *App) reconcileScheduledClaims(run *scheduledClaimRun) error {
	rows, err := storage.Query(a.db, "SELECT account_id,plan_id,trigger,code FROM claim_log WHERE ok=1 AND ts>=? ORDER BY ts", run.ScheduledAt)
	if err != nil {
		return err
	}
	successes := map[string]shared.M{}
	for _, value := range rows {
		r := shared.Obj(value)
		successes[shared.Str(r["account_id"])+"|"+shared.Str(r["plan_id"])] = r
	}
	for _, account := range run.Accounts {
		changed, open, allClaimed := false, false, len(account.Items) > 0
		for _, item := range account.Items {
			if item.Status == "claimed" {
				continue
			}
			if success := successes[account.ID+"|"+item.PlanID]; success != nil {
				item.Status, item.Result = "claimed", recordedClaimResult(success)
				changed = true
			} else if item.Status == "running" && !claimNeedsConfirmation(item.Result) {
				// The process can stop after persisting the submission marker
				// but before the next checkpoint, even on the last attempt.
				var pending bool
				if err := a.db.QueryRow("SELECT EXISTS(SELECT 1 FROM settings WHERE k=?)", pendingClaimKey(account.ID, item.PlanID)).Scan(&pending); err != nil {
					return err
				}
				if pending {
					item.Result = shared.M{"ok": false, "code": "claim_result_unknown", "requires_confirmation": true, "message": "领取结果尚未确认"}
				}
			}
			open = open || scheduledClaimOpen(item.Status)
			allClaimed = allClaimed && item.Status == "claimed"
		}
		if !open && (changed || allClaimed) {
			// A later manual claim can resolve a previous account-level error.
			// Never close sibling cards still waiting for their own checks.
			account.Result = nil
			finishScheduledAccount(account)
		}
	}
	return nil
}

func (a *App) runScheduledClaimAccount(ctx context.Context, due time.Time, run *scheduledClaimRun, account *scheduledClaimAccount, checkpoint func() error) error {
	r, err := a.claimAccount(ctx, account.ID)
	if err != nil {
		return err
	}
	previousStart := account.StartedAt
	confirmationOnly := account.Attempts >= scheduledClaimLimit
	if !confirmationOnly {
		account.Attempts++
	}
	account.StartedAt, account.Status = shared.NowMS(), "running"
	if err := checkpoint(); err != nil {
		return err
	}
	if r == nil || r["status"] == "disabled" || r["status"] == "needs_relogin" || a.loginJWT(r) == "" {
		account.Result = shared.M{"ok": false, "message": "账号不存在、已停用或需要重新登录"}
		finishScheduledAccount(account)
		return nil
	}
	if ctx.Err() != nil || !a.scheduledClaimEnabled(due) {
		return nil
	}
	// Use the same batch selection as page claims; only a prepared verification
	// retains its route. A new attempt may select another healthy exit.
	pinned, release, err := a.pinScheduledClaimProxy(ctx, r)
	if err != nil {
		account.Result = scheduledClaimError(ctx, err)
		return a.deferScheduledClaimAccount(run, account, scheduledClaimRetryable(account.Result))
	}
	defer release()
	account.Result = nil
	// Resolve earlier submissions even if discovery no longer advertises an already-owned card.
	for _, item := range account.Items {
		if !scheduledClaimOpen(item.Status) {
			continue
		}
		unresolved := claimNeedsConfirmation(item.Result)
		var started int64
		if unresolved {
			started = max(previousStart, run.ScheduledAt)
		}
		confirmationCtx := context.WithValue(pinned, claimConfirmationOnlyKey{}, started)
		confirmed, confirmErr := a.claim(confirmationCtx, account.ID, item.PlanID, "scheduled", nil)
		if confirmed != nil && shared.Truth(confirmed["ok"]) {
			item.Status, item.Result = "claimed", confirmed
			if err := checkpoint(); err != nil {
				return err
			}
		} else if confirmErr != nil || !shared.Truth(confirmed["no_pending_claim"]) || unresolved && !shared.Truth(confirmed["not_owned"]) {
			// Contention or a read failure says nothing about the prior POST.
			if !unresolved {
				item.Result = confirmed
				if confirmErr != nil {
					item.Result = shared.Merge(scheduledClaimError(ctx, confirmErr), confirmed)
				}
			}
			item.Status = "retry_wait"
			if !confirmationOnly {
				account.Attempts-- // Ownership checks consume no submission attempts.
			}
			return a.deferScheduledClaimAccount(run, account, unresolved || scheduledClaimRetryable(item.Result))
		} else if shared.Truth(confirmed["not_owned"]) {
			item.Result = shared.M{"ok": false, "code": "claim_not_owned", "message": "持卡查询未发现此卡"}
			if confirmationOnly || item.Attempts >= scheduledClaimLimit {
				item.Status = "failed"
			}
		}
	}
	account.ExitHash = routing.ExitHash(pinned)
	if ctx.Err() != nil || !a.scheduledClaimEnabled(due) {
		return nil
	}
	if confirmationOnly {
		finishScheduledAccount(account)
		return nil
	}
	p, err := a.preview(pinned, r, true)
	if err != nil {
		account.Result = scheduledClaimError(ctx, err)
		if shared.Integer(account.Result["retry_after_ms"]) > 0 {
			account.Attempts--
		}
		return a.deferScheduledClaimAccount(run, account, scheduledClaimRetryable(account.Result))
	}
	// Existing cards stay in checkpoint order even if no longer offered.
	available := make(map[string]bool, len(account.Items))
	for _, item := range account.Items {
		available[item.PlanID] = false
	}
	for _, value := range shared.Arr(p["plans"]) {
		plan := shared.Str(shared.Obj(value)["plan_id"])
		if _, known := available[plan]; !known {
			account.Items = append(account.Items, &scheduledClaimItem{PlanID: plan, Status: "pending"})
		}
		available[plan] = true
	}
	if len(account.Items) == 0 {
		// Campaign delivery may lag the configured minute. Keep discovering
		// within the recovery window without spending actual claim attempts.
		account.Attempts--
		account.Result = shared.M{"no_cards": true, "message": "暂未查询到可领取的每日免费卡"}
		return a.deferScheduledClaimAccount(run, account, true)
	}
	attempted := false
	for i, item := range account.Items {
		if !scheduledClaimOpen(item.Status) {
			continue
		}
		if ctx.Err() != nil || !a.scheduledClaimEnabled(due) {
			return nil // Leave the checkpoint recoverable without another POST.
		}
		if shared.NowMS() >= run.RetryDeadline {
			finishScheduledAccount(account)
			return nil
		}
		recorded, err := a.recordedClaim(account.ID, item.PlanID, due.UnixMilli())
		if err != nil {
			return err
		}
		if recorded != nil {
			item.Status, item.Result = "claimed", recorded
		} else if !available[item.PlanID] {
			item.Status, item.Result = "unavailable", shared.M{"ok": false, "message": "该卡片已不在可领取清单中"}
		} else if item.Attempts >= scheduledClaimLimit {
			item.Status = "failed"
		} else {
			result := a.scheduledClaimCooldown(pinned, r)
			countedAttempt := result == nil
			if countedAttempt {
				item.Attempts++
				item.Status, item.Result = "running", nil
				if err := checkpoint(); err != nil {
					return err
				}
				var claimErr error
				result, claimErr = a.claim(pinned, account.ID, item.PlanID, "scheduled", nil)
				if claimErr != nil {
					result = shared.Merge(scheduledClaimError(ctx, claimErr), result)
				}
			}
			item.Result = result
			if scheduledClaimWaiting(result) {
				if countedAttempt {
					item.Attempts--
				}
				if !attempted {
					account.Attempts--
				}
				item.Status = "retry_wait"
				account.RetryAt = scheduledClaimRetryAt(result)
				return a.deferScheduledClaimAccount(run, account, true)
			}
			attempted = true
			switch {
			case shared.Truth(result["ok"]):
				item.Status = "claimed"
			case claimNeedsConfirmation(result) || scheduledClaimRetryable(result) && account.Attempts < scheduledClaimLimit:
				item.Status = "retry_wait"
				account.RetryAt = max(account.RetryAt, scheduledClaimRetryAt(result))
			case shared.Truth(result["requires_verification"]):
				item.Status = "needs_verification"
			default:
				item.Status = "failed"
			}
		}
		// The caller immediately checkpoints the finished account. Only fold a
		// final success into that write; preserve every pre-submission marker.
		if i+1 < len(account.Items) || item.Status != "claimed" {
			if err := checkpoint(); err != nil {
				return err
			}
		}
		if item.Status == "needs_verification" || item.Result["failure_kind"] == "auth" || item.Result["failure_kind"] == "account_risk" {
			// Do not submit further cards for an account needing intervention.
			for _, remaining := range account.Items {
				if scheduledClaimOpen(remaining.Status) && !claimNeedsConfirmation(remaining.Result) {
					remaining.Status, remaining.Result = item.Status, item.Result
				}
			}
			break
		}
	}
	return a.deferScheduledClaimAccount(run, account, false)
}

func scheduledClaimRetryAt(result shared.M) int64 {
	return shared.NowMS() + max(dailyClaimRecoveryDelay.Milliseconds(), shared.Integer(result["retry_after_ms"]))
}

func (a *App) deferScheduledClaimAccount(run *scheduledClaimRun, account *scheduledClaimAccount, retry bool) error {
	retryAt := max(account.RetryAt, scheduledClaimRetryAt(account.Result))
	for _, item := range account.Items {
		// Relative item delays were already converted to account.RetryAt.
		if account.Result == nil && scheduledClaimOpen(item.Status) {
			retry = true
			break
		}
	}
	if retry && run.canContinue(account, retryAt) {
		account.Status, account.RetryAt = "retry_wait", retryAt
	} else {
		finishScheduledAccount(account)
	}
	return nil
}
