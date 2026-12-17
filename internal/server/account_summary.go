package server

import (
	"context"
	"sort"

	accountdata "zcode2api/internal/account"
	wire "zcode2api/internal/protocol"
	"zcode2api/internal/shared"
)

func (a *App) publicAccount(r shared.M) shared.M {
	m := shared.Clone(r)
	tokens := encryptedAccountTokens(r)
	delete(m, "enc_tokens")
	kinds := make([]any, 0, len(tokens))
	for k := range tokens {
		kinds = append(kinds, k)
	}
	m["token_kinds"] = kinds
	plain := a.decryptAccountTokens(tokens, "active_provider", "business_customer_id", "zcode_jwt")
	m["login_provider"] = accountdata.LoginProvider(shared.Str(r["family"]), plain)
	m["business_customer_id"] = shared.Nullable(plain["business_customer_id"])
	m["zcode_jwt_expires_at"] = accountdata.OptionalExpiry(accountdata.JwtExpiresAt(plain["zcode_jwt"]))
	for _, k := range []string{"zcode_jwt", "web_jwt", "business_token"} {
		m["has_"+k] = shared.Truth(tokens[k])
	}
	m["capabilities"] = shared.Parse(m["capabilities"], []any{})
	m["last_balance"] = shared.Parse(m["last_balance"], nil)
	return m
}

func (a *App) accountOverview(ctx context.Context, now int64) (shared.M, error) {
	rows, err := a.queryRows(ctx, "SELECT status,last_balance,capabilities FROM accounts")
	if err != nil {
		return nil, err
	}
	var remaining float64
	byModel := make(map[string]float64)
	models := wire.SupportedModels()
	active := 0
	for _, v := range rows {
		r := shared.Obj(v)
		if shared.Str(r["status"]) == "active" {
			active++
		}
		caps := accountdata.AccountModels(r)
		for _, value := range accountdata.LiveBalances(accountdata.BalanceData(r), now) {
			bucket := shared.Obj(value)
			units := shared.Num(bucket["remaining_units"])
			// Shared units count once in the total and once per eligible model.
			remaining += units
			names := accountdata.BucketModels(bucket)
			for _, model := range models {
				if accountdata.SupportsModel(caps, model) && accountdata.SupportsModel(names, model) {
					byModel[model] += units
				}
			}
		}
	}
	return shared.M{"count": len(rows), "activeCount": active, "totalRemaining": remaining, "remainingByModel": byModel}, nil
}

func (a *App) summary(ctx context.Context) (shared.M, error) {
	now := shared.NowMS()
	changes, err := a.queryRows(ctx, "SELECT account_id,SUM(delta) n FROM (SELECT account_id,MAX(0,MAX(used_units)-MIN(used_units)) delta FROM quota_snapshots WHERE ts>=? GROUP BY account_id,bucket_id) GROUP BY account_id", now-86400000)
	if err != nil {
		return nil, err
	}
	deltas := map[string]any{}
	for _, v := range changes {
		r := shared.Obj(v)
		deltas[shared.Str(r["account_id"])] = r["n"]
	}
	rows, err := a.queryRows(ctx, "SELECT * FROM accounts ORDER BY created_at")
	if err != nil {
		return nil, err
	}
	a.addPlatformNames(ctx, rows)
	accounts := make([]any, 0, len(rows))
	var totalRemaining, totalUsed, totalGranted, totalPending float64
	var activeCount int
	for _, v := range rows {
		r := shared.Obj(v)
		m := a.publicAccount(r)
		d := accountdata.BalancePayload(m["last_balance"])
		buckets, pending := []any{}, []any{}
		var remaining, used, total, pendingTotal float64
		ents := map[string]bool{}
		for _, x := range accountdata.LiveBalances(d, now) {
			b := shared.Obj(x)
			remaining += shared.Num(b["remaining_units"])
			used += shared.Num(b["used_units"])
			total += shared.Num(b["total_units"])
			buckets = append(buckets, shared.M{"name": shared.First(b["show_name"], b["entitlement_id"], b["meter"], "额度"), "total": shared.Num(b["total_units"]), "used": shared.Num(b["used_units"]), "remaining": shared.Num(b["remaining_units"]), "unit": shared.Fallback(b["unit_type"], ""), "expires_at": accountdata.SecondsMS(shared.First(b["expires_at"], b["period_end"])), "plan_id": b["plan_id"]})
			ents[shared.Str(b["entitlement_id"])] = true
			ents[shared.Str(b["plan_id"])+":"+shared.Str(shared.First(b["show_name"], b["meter"]))] = true
		}
		for _, v := range shared.Arr(d["plans"]) {
			p := shared.Obj(v)
			if !accountdata.PlanActiveAt(p, now) {
				continue
			}
			for _, v := range shared.Arr(p["entitlements"]) {
				e := shared.Obj(v)
				if shared.Integer(e["effective_at"])*1000 <= now || ents[shared.Str(e["entitlement_id"])] || ents[shared.Str(p["plan_id"])+":"+shared.Str(shared.First(e["show_name"], e["meter"]))] {
					continue
				}
				pendingTotal += shared.Num(e["grant_units"])
				pending = append(pending, shared.M{"name": shared.First(e["show_name"], e["entitlement_id"], e["meter"], "额度"), "total": shared.Num(e["grant_units"]), "unit": shared.Fallback(e["unit_type"], ""), "effective_at": accountdata.SecondsMS(e["effective_at"]), "plan_id": p["plan_id"], "plan_name": p["name"]})
			}
		}
		sort.Slice(pending, func(i, j int) bool {
			return shared.Integer(shared.Obj(pending[i])["effective_at"]) < shared.Integer(shared.Obj(pending[j])["effective_at"])
		})
		if len(d) == 0 {
			m["remaining"], m["used"], m["total"] = nil, nil, nil
		} else {
			m["remaining"], m["used"], m["total"] = remaining, used, total
		}
		m["pending_buckets"], m["pending_total"], m["quota_buckets"] = pending, pendingTotal, buckets
		m["balance_checked_at"] = r["zcode_jwt_last_ok_at"]
		m["expiring_in_min"] = nil
		if shared.Truth(r["card_expires_at"]) {
			m["expiring_in_min"] = (shared.Integer(r["card_expires_at"]) - now) / 60000
		}
		m["delta24h"] = shared.Num(deltas[shared.Str(r["id"])])
		accounts = append(accounts, m)
		totalRemaining += remaining
		totalUsed += used
		totalGranted += total
		totalPending += pendingTotal
		if shared.Str(r["status"]) == "active" {
			activeCount++
		}
	}
	return shared.M{
		"accounts": accounts, "count": len(accounts), "activeCount": activeCount,
		"totalRemaining": totalRemaining, "totalUsed": totalUsed,
		"totalGranted": totalGranted, "totalPending": totalPending,
	}, nil
}
