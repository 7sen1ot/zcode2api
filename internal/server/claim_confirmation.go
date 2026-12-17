package server

import (
	"context"
	"fmt"
	"time"

	accountdata "zcode2api/internal/account"
	"zcode2api/internal/fault"
	"zcode2api/internal/shared"
	"zcode2api/internal/storage"
)

const claimConfirmationGrace = 30 * time.Second

// The value is the prior attempt's start time, or zero to check only existing markers.
type claimConfirmationOnlyKey struct{}

func pendingClaimPrefix(id string) string { return "pending_claim:" + id + ":" }

func pendingClaimKey(id, plan string) string { return pendingClaimPrefix(id) + shared.Hash(plan) }

func (a *App) claimAccountScope(account shared.M) string {
	identity := accountdata.JwtPayload(a.loginJWT(account))
	return shared.JSONHash([]any{a.origin, account["id"], account["customer_id"], identity["user_id"], identity["sub"]})
}

// Persist before the POST so a crash cannot turn an unconfirmed submission into a new one.
func (a *App) markPendingClaim(account shared.M, plan, trigger string) error {
	id := shared.Str(account["id"])
	pending := shared.M{"scope": a.claimAccountScope(account), "started_at": shared.NowMS(), "trigger": trigger}
	// Account deletion and this write are serialized by SQLite. Never create
	// an orphan marker or submit if the account disappeared during preparation.
	result, err := a.db.Exec(`INSERT INTO settings(k,v) SELECT ?,? FROM accounts WHERE id=?
		ON CONFLICT(k) DO UPDATE SET v=excluded.v`, pendingClaimKey(id, plan), shared.JSON(pending), id)
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return fmt.Errorf("账号已删除，无法领取")
	}
	return nil
}

func claimResultUnknown(started int64) *fault.Failure {
	wait := max(time.Second, time.Until(time.UnixMilli(started).Add(claimConfirmationGrace)))
	return &fault.Failure{Kind: "network", Code: "claim_result_unknown", Message: "领取结果尚未确认，请稍后重试，系统会先查询持卡状态", Retryable: true, RetryAfter: wait, Detail: shared.M{"stage": "claim_confirmation", "result_unknown": true}}
}

func ownedClaimPlan(plan shared.M) bool {
	return shared.Str(plan["plan_id"]) != "" && shared.Str(plan["user_plan_id"]) != "" &&
		shared.Str(plan["status"]) == "active" && !shared.Truth(plan["_staleExpired"])
}

// Missing identifiers and incomplete entries cannot prove absence. A complete
// match still wins if the response contains another copy of the same campaign.
func claimOwnership(plans []any, matches func(string) bool) (shared.M, bool) {
	complete := true
	for _, value := range plans {
		plan := shared.Obj(value)
		planID := shared.Str(plan["plan_id"])
		if planID == "" {
			complete = false
			continue
		}
		if !matches(planID) {
			continue
		}
		if ownedClaimPlan(plan) {
			return plan, true
		}
		if plan["status"] != "expired" && !shared.Truth(plan["_staleExpired"]) {
			complete = false
		}
	}
	return nil, complete
}

const confirmedClaimMessage = "已向上游确认该账号持有此卡"

func confirmedClaimResult(owned shared.M) shared.M {
	return shared.M{"ok": true, "already_claimed": true, "external_claim": true, "reconciled": true,
		"code": "claim_result_confirmed", "message": confirmedClaimMessage, "plan": owned,
		"endsAt": accountdata.SecondsMS(owned["ends_at"]), "requires_verification": false}
}

func (a *App) confirmOwnedClaim(id, trigger string, owned, diagnostic shared.M) error {
	detail := shared.M{"stage": "claim_confirmation", "reconciled": true}
	if diagnostic != nil {
		detail = claimLogDetail(detail, diagnostic)
	}
	return a.recordClaim(claimLogEntry{accountID: id, planID: shared.Str(owned["plan_id"]), trigger: trigger, ok: true,
		code: "claim_result_confirmed", message: confirmedClaimMessage, plan: owned, detail: detail}, true)
}

// Called under applyMu for a current, successful balance. The foreground
// claim owns reconciliation while its POST or confirmation is in progress.
func (a *App) reconcileBalanceClaims(account, balance shared.M) {
	plans, valid := accountdata.BalancePayload(balance["raw"])["plans"].([]any)
	requestedAt := shared.Integer(balance["_balance_requested_at"])
	if !valid || requestedAt == 0 {
		return
	}
	id := shared.Str(account["id"])
	a.mu.Lock()
	busy := a.claimLocks[id]
	a.mu.Unlock()
	if busy {
		return
	}
	prefix := pendingClaimPrefix(id)
	// The suffix is a hexadecimal plan hash. A bounded range uses the settings index.
	rows, err := storage.Query(a.db, "SELECT k,v FROM settings WHERE k>=? AND k<?", prefix, prefix+"g")
	if err != nil {
		a.log.Printf("待确认领取记录读取失败: %v", err)
		return
	}
	if len(rows) == 0 {
		return
	}
	scope := a.claimAccountScope(account)
	for _, value := range rows {
		row := shared.Obj(value)
		key := shared.Str(row["k"])
		pending := shared.Obj(shared.Parse(row["v"], nil))
		started := shared.Integer(pending["started_at"])
		if started <= 0 || requestedAt <= started || pending["scope"] != scope {
			continue
		}
		plan, known := claimOwnership(plans, func(planID string) bool {
			return pendingClaimKey(id, planID) == key
		})
		if plan != nil {
			trigger := shared.Str(shared.Fallback(pending["trigger"], "manual"))
			if err := a.confirmOwnedClaim(id, trigger, plan, nil); err != nil {
				a.log.Printf("持卡确认保存失败: %v", err)
			}
		} else if known && requestedAt >= started+claimConfirmationGrace.Milliseconds() {
			_ = a.exec("DELETE FROM settings WHERE k=?", key)
		}
	}
}

// A poll may have settled a pending claim before the caller came back.
// Match the actual issued card, so a reused campaign ID cannot mask a new one.
func (a *App) previouslyConfirmedClaim(account shared.M, plan string) (shared.M, error) {
	for _, value := range shared.Arr(accountdata.BalanceData(account)["plans"]) {
		owned := shared.Obj(value)
		if shared.Str(owned["plan_id"]) != plan || !ownedClaimPlan(owned) || !accountdata.PlanActiveAt(owned, shared.NowMS()) {
			continue
		}
		rows, err := storage.Query(a.db, "SELECT 1 FROM claim_log WHERE account_id=? AND plan_id=? AND user_plan_id=? AND ok=1 AND code='claim_result_confirmed' LIMIT 1", account["id"], plan, owned["user_plan_id"])
		if err != nil {
			return nil, err
		}
		if len(rows) > 0 {
			return confirmedClaimResult(owned), nil
		}
	}
	return nil, nil
}

// A successful, fresh ownership query is required before an uncertain POST can be repeated.
func (a *App) reconcilePendingClaim(parent context.Context, account shared.M, plan, trigger string) (shared.M, error) {
	id := shared.Str(account["id"])
	key := pendingClaimKey(id, plan)
	rows, err := storage.Query(a.db, "SELECT v FROM settings WHERE k=?", key)
	if err != nil {
		a.log.Printf("待确认领取记录读取失败: %v", err)
		return nil, claimResultUnknown(shared.NowMS())
	}
	started, checking := parent.Value(claimConfirmationOnlyKey{}).(int64)
	if len(rows) == 0 && started <= 0 {
		return a.previouslyConfirmedClaim(account, plan)
	}
	scope := a.claimAccountScope(account)
	if len(rows) > 0 {
		pending := shared.Obj(shared.Parse(shared.Obj(rows[0])["v"], nil))
		started = shared.Integer(pending["started_at"])
		if started <= 0 || shared.Str(pending["scope"]) == "" {
			return nil, claimResultUnknown(shared.NowMS())
		}
		if pending["scope"] != scope {
			if checking {
				return nil, claimResultUnknown(started)
			}
			return nil, a.exec("DELETE FROM settings WHERE k=?", key)
		}
		trigger = shared.Str(shared.Fallback(pending["trigger"], trigger))
	}
	// A poll may have removed the marker. An unresolved checkpoint still
	// requires fresh evidence before resubmission or reporting non-ownership.
	if parent.Err() != nil {
		return nil, claimResultUnknown(started)
	}
	ctx, cancel := a.operationContext(parent, 10*time.Second)
	defer cancel()
	if diagnostic, ok := parent.Value(claimCaptchaDiagnosticKey{}).(shared.M); ok {
		diagnostic["stage"] = "claim_confirmation"
	}
	// A pre-POST balance request cannot resolve this claim.
	if !a.invalidateClaimBalance(id, false) {
		return nil, claimResultUnknown(started)
	}
	balance, err := a.fetchBalanceFresh(ctx, account)
	if err != nil || !shared.Truth(balance["ok"]) {
		return nil, claimResultUnknown(started)
	}
	data := accountdata.BalancePayload(balance["raw"])
	plans, valid := data["plans"].([]any)
	current, err := a.readAccount(ctx, id)
	if err != nil || !valid || current == nil || a.claimAccountScope(current) != scope {
		return nil, claimResultUnknown(started)
	}
	if _, err := a.applyBalance(current, balance); err != nil {
		return nil, claimResultUnknown(started)
	}
	// The foreground caller already has the original plan ID. Only background
	// reconciliation has to match the legacy hashed settings keys.
	owned, known := claimOwnership(plans, func(planID string) bool { return planID == plan })
	if owned != nil {
		diagnostic, _ := parent.Value(claimCaptchaDiagnosticKey{}).(shared.M)
		if err := a.confirmOwnedClaim(id, trigger, owned, diagnostic); err != nil {
			a.log.Printf("持卡确认保存失败: %v", err)
			return nil, claimResultUnknown(started)
		}
		return confirmedClaimResult(owned), nil
	}
	if !known || shared.Integer(balance["_balance_requested_at"]) < started+claimConfirmationGrace.Milliseconds() {
		return nil, claimResultUnknown(started)
	}
	if err := a.exec("DELETE FROM settings WHERE k=?", key); err != nil {
		return nil, claimResultUnknown(started)
	}
	if checking {
		return shared.M{"ok": false, "no_pending_claim": true, "not_owned": true}, nil
	}
	return nil, nil
}

// Only new claims made by the scheduled run count towards its claimed total.
func recordedClaimResult(row shared.M) shared.M {
	external := row["trigger"] != "scheduled" || row["code"] == "1003" || row["code"] == "claim_result_confirmed"
	return shared.M{"ok": true, "external_claim": external, "message": "已确认领取成功"}
}

func (a *App) recordedClaim(id, plan string, since int64) (shared.M, error) {
	rows, err := storage.Query(a.db, "SELECT trigger,code FROM claim_log WHERE account_id=? AND plan_id=? AND ok=1 AND ts>=? ORDER BY ts DESC LIMIT 1", id, plan, since)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	result := recordedClaimResult(shared.Obj(rows[0]))
	result["already_claimed"] = true
	return result, nil
}
