package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"iter"
	"net/url"
	"slices"
	"sort"
	"strings"
	"time"

	accountdata "zcode2api/internal/account"
	settings "zcode2api/internal/config"
	"zcode2api/internal/fault"
	"zcode2api/internal/shared"
	"zcode2api/internal/storage"
)

const claimDiscoveryAccountTimeout = 10 * time.Second

const dailyClaimCandidateTTL = 10 * time.Minute

const dailyClaimCandidateRecoveryVersion = 3

// Browser warmup only needs the first eligible account. Decrypt credentials
// as rows are consumed so it can stop without reading every login.
func (a *App) claimAccountsWithLogin(rows []any) iter.Seq[shared.M] {
	return func(yield func(shared.M) bool) {
		for _, row := range rows {
			account := shared.Obj(row)
			if a.loginJWT(account) != "" && !yield(account) {
				return
			}
		}
	}
}

func (a *App) claimBatchAccounts(ctx context.Context) (iter.Seq[shared.M], error) {
	rows, err := a.queryRows(ctx, "SELECT * FROM accounts WHERE status IN ('active','unverified','cooldown') ORDER BY created_at,id")
	if err != nil {
		return nil, err
	}
	return a.claimAccountsWithLogin(rows), nil
}

func (a *App) discover(ctx context.Context, id string, dailyOnly, cachedOnly bool) (shared.M, error) {
	ctx = context.WithValue(ctx, manualClaimContextKey{}, true)
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	statement := "SELECT * FROM accounts"
	args := []any{}
	if id != "" {
		statement += " WHERE id=?"
		args = append(args, id)
	}
	rows, err := a.queryRows(ctx, statement+" ORDER BY created_at", args...)
	if err != nil {
		return nil, fmt.Errorf("账号清单查询失败: %w", err)
	}
	accounts := slices.Collect(a.claimAccountsWithLogin(rows))
	previews := make([]any, len(accounts))
	shared.ParallelFor(len(accounts), settings.AccountOperationConcurrency, func(index int) {
		// Keep account order and explicit errors for canceled or timed-out rows.
		if dailyOnly && cachedOnly {
			previews[index] = a.cachedDailyClaimAccount(accounts[index])
			return
		}
		previews[index] = a.discoverClaimAccount(ctx, accounts[index], dailyOnly)
	})
	failed := 0
	checkedAt := int64(0)
	for _, preview := range previews {
		if shared.Truth(shared.Obj(preview)["error"]) {
			failed++
		}
		checkedAt = max(checkedAt, shared.Integer(shared.Obj(preview)["checked_at"]))
	}
	if !dailyOnly {
		checkedAt = shared.NowMS()
	}
	return shared.M{"previews": previews, "checked": len(accounts), "failed": failed, "complete": failed == 0, "checked_at": checkedAt, "cached": dailyOnly && cachedOnly}, nil
}

func dailyFreePlans(plans []any) []any {
	daily := []any{}
	seen := map[string]bool{}
	for _, v := range plans {
		plan := shared.Obj(v)
		id := strings.TrimSpace(shared.Str(plan["plan_id"]))
		// Global Build and Weekend Build use changing plan IDs. Accept only
		// these free-card campaigns from actionable upstream deliveries.
		name := strings.Join(strings.Fields(strings.ToUpper(shared.Str(plan["name"]))), " ")
		if id == "" || seen[id] || (name != "ZCODE GLOBAL BUILD" && name != "ZCODE WEEKEND BUILD") {
			continue
		}
		seen[id] = true
		daily = append(daily, plan)
	}
	return daily
}

func (a *App) cachedDailyClaimAccount(account shared.M) shared.M {
	result := shared.M{"account_id": account["id"], "label": account["label"], "plans": []any{}, "stale": true}
	plans, checkedAt, err := a.pendingDailyClaimPlans(account, nil)
	if err != nil {
		result["error"] = "已保存卡片读取失败"
		return result
	}
	result["plans"], result["checked_at"] = plans, checkedAt
	return result
}

func (a *App) discoverClaimAccount(ctx context.Context, account shared.M, dailyOnly bool) shared.M {
	ctx, cancel := context.WithTimeout(ctx, claimDiscoveryAccountTimeout)
	defer cancel()
	result := shared.M{"account_id": account["id"], "label": account["label"], "plans": []any{}}
	var preview shared.M
	err := ctx.Err()
	if err == nil {
		preview, err = a.preview(ctx, account, dailyOnly)
	}
	if err == nil {
		result["plans"] = shared.Arr(preview["plans"])
		result["checked_at"] = shared.First(preview["checked_at"], shared.NowMS())
		if preview["warning"] != nil {
			result["warning"] = preview["warning"]
		}
	} else {
		result["error"] = err.Error()
		var failure *fault.Failure
		if errors.As(err, &failure) {
			result["error"] = fault.ConciseFailureMessage(failure)
			result["code"], result["retry_after_ms"] = failure.Code, failure.RetryAfter.Milliseconds()
		} else if errors.Is(err, context.DeadlineExceeded) {
			result["error"] = "查询超时，请刷新重试"
		} else if errors.Is(err, context.Canceled) {
			result["error"] = "查询已中断，请刷新重试"
		}
		if dailyOnly {
			// An upstream failure does not erase an account's known deliveries.
			// Keep the error: cached cards are not a successful fresh query and
			// must not cause the scheduler to proceed after a failed preview.
			if cached, checkedAt, cacheErr := a.pendingDailyClaimPlans(account, nil); cacheErr == nil {
				result["plans"], result["checked_at"], result["stale"] = cached, checkedAt, len(cached) > 0
			} else {
				result["error"] = shared.Str(result["error"]) + "；已保存卡片读取失败"
			}
		}
	}
	if !dailyOnly {
		if reward, err := a.incentives(ctx, account); err == nil {
			result["incentives"] = reward
		} else {
			result["incentives_error"] = err.Error()
		}
	}
	return result
}

func dailyClaimCandidatesKey(id string) string {
	return "daily_claim_candidates:" + id
}

func (a *App) dailyClaimCandidateScope(account shared.M) string {
	identity := accountdata.JwtPayload(a.loginJWT(account))
	return shared.JSONHash([]any{a.origin, shared.Str(account["id"]), account["customer_id"], account["device_mid"], identity["user_id"]})
}

type dailyClaimCandidates map[string]shared.M

// Each delivery has its own cache deadline. Reading the cache or receiving
// other cards on a later visit must not extend an earlier delivery.
func (c dailyClaimCandidates) add(plan shared.M, cachedAt, now int64) {
	ttl := dailyClaimCandidateTTL.Milliseconds()
	if cachedAt <= now-ttl || cachedAt > now {
		return
	}
	end := shared.Integer(accountdata.SecondsMS(plan["ends_at"]))
	if end <= now {
		return // Never retain a delivery with unknown or expired validity.
	}
	c[shared.Str(plan["plan_id"])] = shared.M{"plan": plan, "cached_at": cachedAt, "expires_at": min(end, cachedAt+ttl)}
}

// Older versions discarded delivery metadata. Only a recent attempt on this
// account, after its creation, can identify a missing candidate.
func (c dailyClaimCandidates) recoverLegacy(tx *sql.Tx, account shared.M, now int64) error {
	rows, err := storage.Query(tx, `SELECT plan_id,MAX(ts) AS attempted_at FROM claim_log
		WHERE account_id=? AND ok=0 AND ts>? AND ts>=? AND ts<=?
		AND code IN ('3012','upstream_risk_blocked','F001','captcha_risk_blocked','captcha_interaction_required',
			'captcha_verification_failed','captcha_runtime_error','captcha_timeout','captcha_expired','claim_request_failed')
		GROUP BY plan_id`, account["id"], now-dailyClaimCandidateTTL.Milliseconds(), account["created_at"], now)
	if err != nil {
		return err
	}
	missing := map[string]int64{}
	for _, value := range rows {
		row := shared.Obj(value)
		if id := shared.Str(row["plan_id"]); id != "" && c[id] == nil {
			missing[id] = shared.Integer(row["attempted_at"])
		}
	}
	if len(missing) == 0 {
		return nil
	}
	rows, err = storage.Query(tx, "SELECT last_balance FROM accounts WHERE last_balance IS NOT NULL")
	if err != nil {
		return err
	}
	for _, row := range rows {
		for _, value := range dailyFreePlans(shared.Arr(accountdata.BalanceData(shared.Obj(row))["plans"])) {
			plan := shared.Obj(value)
			if attemptedAt, ok := missing[shared.Str(plan["plan_id"])]; ok {
				// Copy public campaign metadata only, never another account's balance or user_plan_id.
				c.add(shared.M{"plan_id": plan["plan_id"], "name": plan["name"], "ends_at": plan["ends_at"], "entitlements": plan["entitlements"]}, attemptedAt, now)
			}
		}
	}
	return nil
}

func (a *App) pendingDailyClaimPlans(account shared.M, fresh []any) ([]any, int64, error) {
	id := shared.Str(account["id"])
	scope := a.dailyClaimCandidateScope(account)
	key := dailyClaimCandidatesKey(id)
	// Serialize read/merge/write against simultaneous page refreshes and the
	// scheduler. No network request is made while holding this lock.
	a.claimCandidatesMu.Lock()
	defer a.claimCandidatesMu.Unlock()
	tx, err := a.db.Begin()
	if err != nil {
		return nil, 0, err
	}
	defer tx.Rollback()
	// Read ownership and candidates together. Discard a late response if the
	// account was deleted or replaced while the upstream request was in flight.
	rows, err := storage.Query(tx, `SELECT a.id,a.created_at,a.customer_id,a.device_mid,a.enc_tokens,a.last_balance,s.v AS candidate_cache
		FROM accounts a LEFT JOIN settings s ON s.k=? WHERE a.id=?`, key, id)
	if err != nil {
		return nil, 0, err
	}
	current := firstRow(rows)
	if current == nil || current["created_at"] != account["created_at"] ||
		current["customer_id"] != account["customer_id"] || current["device_mid"] != account["device_mid"] ||
		current["enc_tokens"] != account["enc_tokens"] && a.dailyClaimCandidateScope(current) != scope {
		return []any{}, 0, nil
	}
	now := shared.NowMS()
	savedJSON := shared.Str(current["candidate_cache"])
	var saved shared.M
	if savedJSON != "" {
		saved = shared.Obj(shared.Parse(savedJSON, nil))
	}
	needsRecovery := shared.Integer(saved["recovery_version"]) < dailyClaimCandidateRecoveryVersion
	checkedAt := int64(0)
	candidates := dailyClaimCandidates{}
	if saved["scope"] == scope {
		checkedAt = shared.Integer(saved["checked_at"])
		entries := shared.Arr(saved["plans"])
		if fresh == nil && !needsRecovery && len(entries) == 0 {
			return []any{}, checkedAt, nil
		}
		for _, value := range entries {
			entry := shared.Obj(value)
			// Older entries have no per-card timestamp. The account's checked_at
			// may belong to an empty refresh, so it cannot date those cards.
			candidates.add(shared.Obj(entry["plan"]), shared.Integer(entry["cached_at"]), now)
		}
	}
	for _, value := range fresh {
		candidates.add(shared.Obj(value), now, now)
	}
	if needsRecovery && (saved["scope"] == nil || saved["scope"] == scope) {
		if err := candidates.recoverLegacy(tx, current, now); err != nil {
			return nil, 0, err
		}
	}
	claimed := map[string]bool{}
	// Fresh deliveries without an expiry still need the same ownership check.
	if len(candidates) > 0 || len(fresh) > 0 {
		claimCutoff := now - (24 * time.Hour).Milliseconds()
		rows, err = storage.Query(tx, "SELECT DISTINCT plan_id FROM claim_log WHERE account_id=? AND ok=1 AND (ts>=? OR ends_at>?)", id, claimCutoff, now)
		if err != nil {
			return nil, 0, err
		}
		for _, value := range rows {
			claimed[shared.Str(shared.Obj(value)["plan_id"])] = true
		}
		for _, value := range shared.Arr(accountdata.BalanceData(current)["plans"]) {
			plan := shared.Obj(value)
			if shared.Integer(accountdata.SecondsMS(plan["ends_at"])) > now {
				claimed[shared.Str(plan["plan_id"])] = true
			}
		}
	}
	ids := make([]string, 0, len(candidates))
	for planID := range candidates {
		if !claimed[planID] {
			ids = append(ids, planID)
		}
	}
	sort.Strings(ids)
	retained, result := []any{}, []any{}
	for _, planID := range ids {
		retained = append(retained, candidates[planID])
		result = append(result, candidates[planID]["plan"])
	}
	if fresh != nil {
		checkedAt = now
	}
	// Persist a completed upgrade even if it found nothing. A failed recovery
	// rolls back, so the next read can retry it.
	nextJSON := shared.JSON(shared.M{"scope": scope, "plans": retained, "recovery_version": dailyClaimCandidateRecoveryVersion, "checked_at": checkedAt})
	if nextJSON != savedJSON {
		if _, err := tx.Exec(upsertSettingSQL, key, nextJSON); err != nil {
			return nil, 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, 0, err
	}
	// A fresh actionable entry can be shown even without an expiry, but it
	// cannot be carried forward into later discovery responses.
	for _, value := range fresh {
		plan := shared.Obj(value)
		planID := shared.Str(plan["plan_id"])
		if candidates[planID] == nil && !claimed[planID] && shared.Integer(plan["ends_at"]) == 0 {
			result = append(result, plan)
		}
	}
	return result, checkedAt, nil
}

func (a *App) preview(ctx context.Context, r shared.M, dailyOnly bool) (shared.M, error) {
	select {
	case a.claimPreviewSlots <- struct{}{}:
		defer func() { <-a.claimPreviewSlots }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if dailyOnly {
		preview, err := a.marketingPreview(ctx, r)
		if err == nil {
			preview["plans"] = dailyFreePlans(shared.Arr(preview["plans"]))
		}
		return preview, err
	}
	plans, warnings := []any{}, []string{}
	seen := map[string]bool{}
	for _, source := range []struct {
		name string
		load func(context.Context, shared.M) (shared.M, error)
	}{{"活动卡", a.marketingPreview}, {"额度卡", a.billingPreview}} {
		p, e := source.load(ctx, r)
		if e != nil {
			warnings = append(warnings, source.name+": "+e.Error())
			continue
		}
		for _, v := range shared.Arr(p["plans"]) {
			plan := shared.Obj(v)
			id := strings.TrimSpace(shared.Str(plan["plan_id"]))
			if id == "" || seen[id] {
				continue
			}
			seen[id] = true
			plan["plan_id"] = id
			plans = append(plans, plan)
		}
	}
	out := shared.M{"plans": plans}
	if len(warnings) == 2 {
		return out, fmt.Errorf("%s", strings.Join(warnings, "；"))
	}
	if len(warnings) > 0 {
		out["warning"] = strings.Join(warnings, "；")
	}
	return out, nil
}

func (a *App) claimPreviewData(ctx context.Context, r shared.M, path, failureMessage string) (shared.M, error) {
	id := shared.Str(r["id"])
	token, e := a.currentLoginJWT(ctx, id)
	if e != nil {
		return nil, e
	}
	res, e := a.api(ctx, r, "GET", path, token, nil, shared.M{"X-Device-Mid": r["device_mid"]}, a.jar(id))
	if e != nil {
		return nil, e
	}
	if !res.OK || !shared.CodeIs(res.JSON["code"], 0) {
		return nil, fault.ApiFailure(res, failureMessage)
	}
	data, _ := res.JSON["data"].(map[string]any)
	return data, nil
}

func (a *App) billingPreview(ctx context.Context, r shared.M) (shared.M, error) {
	path := "/api/v1/zcode-plan/billing/preview?app_version=" + a.zcodeVersion() + "&platform=" + url.QueryEscape(clientPlatformID())
	d, err := a.claimPreviewData(ctx, r, path, "preview 失败")
	if err != nil {
		return nil, err
	}
	if d == nil {
		return nil, fmt.Errorf("preview 响应缺少 data，无法确认可领取清单")
	}
	if d["plans"] != nil {
		if _, ok := d["plans"].([]any); !ok {
			return nil, fmt.Errorf("preview 响应的 plans 格式无效")
		}
	}
	return d, nil
}

func (a *App) marketingPreview(ctx context.Context, r shared.M) (shared.M, error) {
	data, err := a.claimPreviewData(ctx, r, "/api/v1/marketing/touch", "活动卡查询失败")
	if err != nil {
		return nil, err
	}
	deliveries, ok := data["deliveries"].([]any)
	if !ok {
		return nil, fmt.Errorf("活动卡响应缺少 deliveries 清单或格式无效")
	}
	plans := []any{}
	for _, v := range deliveries {
		delivery := shared.Obj(v)
		position := shared.Str(delivery["resource_position"])
		if position != "banner" && position != "popup" {
			continue
		}
		content := shared.Obj(delivery[position])
		for _, v := range shared.Arr(content["buttons"]) {
			action := shared.Obj(shared.Obj(v)["action"])
			id := strings.TrimSpace(shared.Str(shared.Obj(action["args"])["plan_id"]))
			if shared.Str(action["type"]) != "claim_zcode_plan" || id == "" {
				continue
			}
			// Reward metadata alone does not establish claimability.
			plan := shared.M{"plan_id": id, "name": id, "entitlements": []any{}}
			for _, key := range []string{"background", "hero"} {
				details := shared.Obj(shared.Obj(shared.Obj(content[key])["args"])["zcode_plan"])
				if strings.TrimSpace(shared.Str(details["plan_id"])) == id {
					plan = shared.Merge(details, shared.M{"plan_id": id, "name": shared.Fallback(details["name"], id), "entitlements": shared.Arr(details["entitlements"])})
					break
				}
			}
			plans = append(plans, plan)
		}
	}
	// Every marketing query can consume an impression, including a full
	// preview. Persist daily deliveries here so no discovery path loses them.
	daily := dailyFreePlans(plans)
	pending, checkedAt, err := a.pendingDailyClaimPlans(r, daily)
	if err != nil {
		return nil, err
	}
	dailyIDs := map[string]bool{}
	for _, value := range daily {
		dailyIDs[shared.Str(shared.Obj(value)["plan_id"])] = true
	}
	other := []any{}
	for _, value := range plans {
		if !dailyIDs[shared.Str(shared.Obj(value)["plan_id"])] {
			other = append(other, value)
		}
	}
	plans = append(other, pending...)
	return shared.M{"plans": plans, "checked_at": checkedAt}, nil
}

func (a *App) incentives(ctx context.Context, r shared.M) (shared.M, error) {
	token, e := a.currentLoginJWT(ctx, shared.Str(r["id"]))
	if e != nil {
		return nil, e
	}
	res, e := a.api(ctx, r, "GET", "/api/v1/incentive/referral/summary", token, nil, nil, nil)
	if e != nil {
		return nil, e
	}
	if !res.OK {
		return nil, fault.ApiFailure(res, "奖励任务查询失败")
	}
	d := shared.Obj(res.JSON["data"])
	rewards, tasks := []any{}, []any{}
	for _, role := range []string{"invitee", "inviter"} {
		section := shared.Obj(d[role])
		if section["visible"] == false {
			continue
		}
		for _, v := range shared.Arr(section["rewards"]) {
			r := shared.Obj(v)
			p := shared.Obj(r["progress"])
			var plan any
			if r["plan"] != nil {
				x := shared.Obj(r["plan"])
				plan = shared.M{"name": x["name"], "plan_id": x["plan_id"], "entitlements": shared.Arr(x["entitlements"])}
			}
			rewards = append(rewards, shared.M{"role": role, "title": shared.First(r["title"], r["reward_type"], "活动奖励"), "description": shared.Fallback(r["description"], ""), "rule": shared.Fallback(r["rule"], ""), "state": shared.Fallback(r["state"], ""), "current": shared.First(p["current"], r["current"], 0), "target": shared.First(p["target"], r["target"], 0), "issued": shared.First(r["issued"], 0), "plan": plan})
		}
	}
	for _, v := range shared.Arr(shared.Obj(d["invitee"])["tasks"]) {
		t := shared.Obj(v)
		tasks = append(tasks, shared.M{"key": t["key"], "completed": shared.Truth(t["completed"])})
	}
	return shared.M{"active": shared.Str(shared.Obj(d["gameplay"])["status"]) == "online", "ends_at": shared.Obj(d["gameplay"])["ends_at"], "tasks": tasks, "rewards": rewards}, nil
}
