package server

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"sort"
	"strings"
	"sync"
	"time"

	accountdata "zcode2api/internal/account"
	"zcode2api/internal/fault"
	"zcode2api/internal/shared"
	"zcode2api/internal/storage"
)

const balanceCacheTTL = 5 * time.Second

const balanceSnapshotBaseline = time.Minute

type balanceFlight struct {
	accountID string
	done      chan struct{}
	cancel    context.CancelFunc
	waiters   int
	completed bool
	result    shared.M
	err       error
}

type balanceCacheEntry struct {
	scope      string
	generation uint64
	until      time.Time
	result     shared.M
}

type balanceSnapshotState struct {
	fingerprint string
	at          int64
}

type balanceManager struct {
	slots       chan struct{}
	mu          sync.Mutex
	flights     map[string]*balanceFlight
	cache       map[string]balanceCacheEntry
	generations map[string]uint64
	sequence    uint64
	applyMu     sync.Mutex
	applied     map[string]uint64
	snapshots   map[string]balanceSnapshotState // Protected by applyMu.
}

func (a *App) balanceScope(r shared.M) string {
	return shared.JSONHash([]any{r["id"], r["enc_tokens"], r["device_mid"], r["proxy_url"], a.origin, a.zcodeVersion(), a.configValue("outbound_proxy")})
}

func (a *App) invalidateClaimBalance(id string, scheduleRefresh bool) bool {
	a.balances.applyMu.Lock()
	defer a.balances.applyMu.Unlock()
	if exists, err := a.accountExists(id); err != nil || !exists {
		return false
	}
	a.invalidateBalanceLocked(id)
	if scheduleRefresh {
		a.scheduleNext(id, 0)
	}
	return true
}

func (a *App) markQuotaExhausted(snapshot shared.M, model string) bool {
	a.balances.applyMu.Lock()
	defer a.balances.applyMu.Unlock()
	id := shared.Str(snapshot["id"])
	if current, err := a.accountForUpdateLocked(snapshot, nil); err != nil || current["status"] != "active" {
		return false
	}
	// A balance query started before this refusal must not unblock the account.
	a.invalidateBalanceLocked(id)
	a.mu.Lock()
	s := a.state(id)
	// Until fresh balance data arrives the scope of the refusal is unknown.
	s.QuotaExhausted = true
	if s.exhaustedModels == nil {
		s.exhaustedModels = make(map[string]bool)
	}
	s.exhaustedModels[strings.ToLower(model)] = true
	a.mu.Unlock()
	return true
}

// The caller holds applyMu across any credential/status update as well, so an
// earlier response cannot reactivate an account between the update and eviction.
func (a *App) invalidateBalanceLocked(id string) {
	a.balances.mu.Lock()
	defer a.balances.mu.Unlock()
	if a.balances.generations == nil {
		a.balances.generations = map[string]uint64{}
	}
	a.balances.generations[id]++
	delete(a.balances.cache, id)
}

// The caller holds applyMu through account deletion. Detached flights still
// notify their waiters, but can no longer publish a cache entry.
func (m *balanceManager) forgetAccountLocked(id string) {
	delete(m.applied, id)
	delete(m.snapshots, id)
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.cache, id)
	delete(m.generations, id)
	for key, flight := range m.flights {
		if flight.accountID == id {
			delete(m.flights, key)
			flight.cancel()
		}
	}
}

func (a *App) balanceResultCurrent(r, result shared.M) bool {
	scope, tracked := result["_balance_scope"].(string)
	if !tracked {
		return true
	}
	if scope != a.balanceScope(r) {
		return false
	}
	a.balances.mu.Lock()
	defer a.balances.mu.Unlock()
	return shared.Integer(result["_balance_generation"]) == int64(a.balances.generations[shared.Str(r["id"])])
}

// All balance-derived state changes are ordered under applyMu, including failures.
func (a *App) canApplyBalanceLocked(account, result shared.M) bool {
	sequence := uint64(shared.Integer(result["_balance_sequence"]))
	return (sequence == 0 || sequence >= a.balances.applied[shared.Str(account["id"])]) && a.balanceResultCurrent(account, result)
}

func (m *balanceManager) markAppliedLocked(id string, result shared.M) {
	if sequence := uint64(shared.Integer(result["_balance_sequence"])); sequence > 0 {
		if m.applied == nil {
			m.applied = make(map[string]uint64)
		}
		m.applied[id] = sequence
	}
}

// Explicit refreshes bypass the short success cache, but can still join a
// current request. Claims and credential changes invalidate earlier flights.
func (a *App) fetchBalanceFresh(ctx context.Context, r shared.M) (shared.M, error) {
	return a.sharedBalance(ctx, r, true)
}

func (a *App) sharedBalance(ctx context.Context, r shared.M, fresh bool) (shared.M, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	id := shared.Str(r["id"])
	r, err := a.readAccount(ctx, id)
	if err != nil {
		return nil, err
	}
	if r == nil {
		return nil, errAccountRemoved
	}
	if r["status"] == "disabled" {
		return nil, errAccountDisabled
	}
	scope := a.balanceScope(r)
	manager := &a.balances
	manager.mu.Lock()
	generation := manager.generations[id]
	if cached, ok := manager.cache[id]; !fresh && ok && cached.scope == scope && cached.generation == generation && time.Now().Before(cached.until) {
		result := cached.result
		manager.mu.Unlock()
		return shared.Clone(result), nil
	}
	key := fmt.Sprintf("%s|%s|%d", id, scope, generation)
	flight := manager.flights[key]
	if flight == nil {
		if manager.flights == nil {
			manager.flights = map[string]*balanceFlight{}
		}
		// One canceled caller must not terminate the request for other waiters.
		requestCtx, cancel := context.WithCancel(a.ctx)
		flight = &balanceFlight{accountID: id, done: make(chan struct{}), cancel: cancel}
		manager.flights[key] = flight
		requestedAt := shared.NowMS()
		a.background(func() {
			defer cancel()
			result, err := a.fetchBalanceUpstream(requestCtx, r)
			current, readErr := a.readAccount(requestCtx, id)
			currentScope := a.balanceScope(current)
			manager.mu.Lock()
			if readErr != nil && manager.flights[key] == flight {
				err = readErr
			} else if manager.flights[key] != flight || current == nil || currentScope != scope || manager.generations[id] != generation {
				err = &fault.Failure{Kind: "canceled", Code: "balance_context_changed", Message: "余额查询期间账号或额度已更新，请重新刷新", Retryable: true}
			} else {
				if result == nil {
					result = shared.M{}
				}
				result["_balance_scope"], result["_balance_generation"] = scope, generation
				manager.sequence++
				result["_balance_sequence"] = manager.sequence
				result["_balance_requested_at"] = requestedAt
			}
			flight.result, flight.err, flight.completed = result, err, true
			if manager.flights[key] == flight {
				delete(manager.flights, key)
				if err == nil && requestCtx.Err() == nil && shared.Truth(result["ok"]) {
					if manager.cache == nil {
						manager.cache = map[string]balanceCacheEntry{}
					}
					if len(manager.cache) >= 128 {
						for accountID := range manager.cache {
							delete(manager.cache, accountID)
							break
						}
					}
					manager.cache[id] = balanceCacheEntry{scope: scope, generation: generation, until: time.Now().Add(balanceCacheTTL), result: result}
				} else if cached := manager.cache[id]; cached.scope == scope && cached.generation == generation && requestCtx.Err() == nil {
					delete(manager.cache, id)
				}
			}
			close(flight.done)
			manager.mu.Unlock()
		})
	}
	flight.waiters++
	manager.mu.Unlock()
	select {
	case <-ctx.Done():
		manager.mu.Lock()
		flight.waiters--
		if flight.waiters == 0 && !flight.completed {
			if manager.flights[key] == flight {
				delete(manager.flights, key)
			}
			flight.cancel()
		}
		manager.mu.Unlock()
		return nil, ctx.Err()
	case <-flight.done:
		manager.mu.Lock()
		flight.waiters--
		result, err := flight.result, flight.err
		manager.mu.Unlock()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if err != nil {
			var failure *fault.Failure
			if errors.As(err, &failure) {
				copy := *failure
				return shared.Clone(result), &copy
			}
			return shared.Clone(result), err
		}
		current, readErr := a.readAccount(ctx, id)
		if readErr != nil {
			return nil, readErr
		}
		if current == nil {
			return nil, errAccountRemoved
		}
		if !a.balanceResultCurrent(current, result) {
			return nil, &fault.Failure{Kind: "canceled", Code: "balance_context_changed", Message: "余额查询结果已失效，请重新刷新", Retryable: true}
		}
		return shared.Clone(result), nil
	}
}

func balancePayloadFingerprint(value any) string {
	payload := maps.Clone(accountdata.BalancePayload(value))
	delete(payload, "server_time")
	delete(payload, "logid")
	return shared.JSONHash(payload)
}

func balanceSnapshotFingerprint(rows []any) string {
	values := make([]string, 0, len(rows))
	for _, value := range rows {
		r := shared.Obj(value)
		values = append(values, shared.JSON([]any{shared.Str(r["bucket_id"]), shared.Str(r["entitlement_id"]), shared.Str(r["meter"]), shared.Num(r["total_units"]), shared.Num(r["used_units"]), shared.Num(r["remaining_units"]), shared.Integer(r["expires_at"])}))
	}
	sort.Strings(values)
	return shared.JSONHash(values)
}

// Called under applyMu. Changes are recorded immediately, with a periodic
// baseline for the existing rolling usage calculations. Commit each set as one
// transaction so a restart cannot leave a partially recorded snapshot.
func (a *App) saveBalanceSnapshot(id string, balances []any) error {
	if a.balances.snapshots == nil {
		a.balances.snapshots = map[string]balanceSnapshotState{}
	}
	previous, loaded := a.balances.snapshots[id]
	if !loaded {
		rows, err := storage.Query(a.db, "SELECT * FROM quota_snapshots WHERE account_id=? AND ts=(SELECT MAX(ts) FROM quota_snapshots WHERE account_id=?)", id, id)
		if err != nil {
			return err
		}
		previous.fingerprint = balanceSnapshotFingerprint(rows)
		if len(rows) > 0 {
			previous.at = shared.Integer(shared.Obj(rows[0])["ts"])
		}
	}
	rows := make([]any, 0, len(balances))
	for _, value := range balances {
		r := shared.Clone(shared.Obj(value))
		r["expires_at"] = accountdata.SecondsMS(r["expires_at"])
		rows = append(rows, r)
	}
	fingerprint := balanceSnapshotFingerprint(rows)
	now := shared.NowMS()
	if fingerprint == previous.fingerprint && now-previous.at < balanceSnapshotBaseline.Milliseconds() {
		a.balances.snapshots[id] = previous
		return nil
	}
	if len(rows) > 0 {
		tx, err := a.db.Begin()
		if err != nil {
			return err
		}
		defer tx.Rollback()
		for _, value := range rows {
			r := shared.Obj(value)
			if _, err := tx.Exec("INSERT INTO quota_snapshots(account_id,ts,bucket_id,entitlement_id,meter,total_units,used_units,remaining_units,expires_at) VALUES(?,?,?,?,?,?,?,?,?)", id, now, r["bucket_id"], r["entitlement_id"], r["meter"], r["total_units"], r["used_units"], r["remaining_units"], r["expires_at"]); err != nil {
				return err
			}
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	a.balances.snapshots[id] = balanceSnapshotState{fingerprint: fingerprint, at: now}
	return nil
}

func (a *App) startBalanceSnapshotCleanup() {
	a.background(func() {
		ticker := time.NewTicker(time.Hour)
		defer ticker.Stop()
		for {
			if a.ctx.Err() != nil {
				return
			}
			_ = a.exec("DELETE FROM quota_snapshots WHERE ts<?", shared.NowMS()-48*time.Hour.Milliseconds())
			select {
			case <-a.ctx.Done():
				return
			case <-ticker.C:
			}
		}
	})
}

func (a *App) fetchBalanceUpstream(ctx context.Context, r shared.M) (shared.M, error) {
	select {
	case a.balances.slots <- struct{}{}:
		defer func() { <-a.balances.slots }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	t := a.accountTokens(r, "zcode_jwt")
	if accountdata.LoginJWTExpired(t) {
		return shared.M{"ok": false, "authFailed": true, "httpStatus": 401, "failure_kind": "auth", "error_code": "login_expired", "reason": "ZCode 登录已过期，请重新授权"}, nil
	}
	res, e := a.api(ctx, r, "GET", "/api/v1/zcode-plan/billing/balance?app_version="+a.zcodeVersion(), t["zcode_jwt"], nil, shared.M{"X-Device-Mid": r["device_mid"], "X-Request-Id": shared.UUID()}, a.jar(shared.Str(r["id"])))
	if e != nil {
		return nil, e
	}
	server := shared.NowMS()
	if d, e := time.Parse(time.RFC1123, res.Header.Get("Date")); e == nil {
		server = d.UnixMilli()
	}
	data := shared.Obj(res.JSON["data"])
	if shared.Truth(data["server_time"]) {
		server = shared.Integer(data["server_time"]) * 1000
	}
	out := shared.M{"ok": res.OK && shared.CodeIs(res.JSON["code"], 0), "authFailed": false, "httpStatus": res.Status, "plans": []any{}, "balances": []any{}, "capabilities": []any{}, "serverNowMs": server, "card": nil, "raw": res.JSON}
	if !shared.Truth(out["ok"]) {
		failure := fault.ApiResponseFailure(res)
		out["authFailed"] = failure.Kind == "auth"
		out["failure_kind"], out["error_code"] = failure.Kind, failure.Code
		out["retry_after_ms"] = failure.RetryAfter.Milliseconds()
		return out, nil
	}
	plans := shared.Arr(data["plans"])
	active := map[string]bool{}
	for _, v := range plans {
		p := shared.Obj(v)
		if !accountdata.PlanActiveAt(p, server) {
			if shared.Str(p["status"]) == "active" {
				p["_staleExpired"] = true
			}
			continue
		}
		active[shared.Str(shared.First(p["user_plan_id"], p["plan_id"]))] = true
		if out["card"] == nil && (strings.Contains(shared.Lower(p["plan_id"]), "start-plan") || strings.Contains(shared.Lower(p["name"]), "start plan") || strings.Contains(shared.Lower(p["name"]), "start-plan")) {
			out["card"] = shared.M{"userPlanId": p["user_plan_id"], "planId": p["plan_id"], "name": p["name"], "status": p["status"], "startedAt": accountdata.SecondsMS(p["starts_at"]), "endsAt": accountdata.SecondsMS(p["ends_at"])}
		}
	}
	balances, caps := []any{}, []any{}
	for _, v := range shared.Arr(data["balances"]) {
		b := shared.Obj(v)
		if shared.Truth(b["user_plan_id"]) && !active[shared.Str(b["user_plan_id"])] {
			continue
		}
		balances = append(balances, b)
		for _, model := range accountdata.BucketModels(b) {
			if !shared.Contains(caps, model) {
				caps = append(caps, model)
			}
		}
	}
	out["plans"], out["balances"], out["capabilities"] = plans, balances, caps
	return out, nil
}

func (a *App) applyBalance(r, b shared.M) (string, error) {
	if !shared.Truth(b["ok"]) {
		return "", errors.New("余额查询未成功")
	}
	id := shared.Str(r["id"])
	a.balances.applyMu.Lock()
	defer a.balances.applyMu.Unlock()
	r, err := a.accountForUpdateLocked(r, b)
	if err != nil {
		return shared.Str(r["status"]), err
	}
	checkedAt := shared.NowMS()
	fields := shared.M{"status": "active", "zcode_jwt_last_ok_at": checkedAt, "last_ok_at": checkedAt, "fail_streak": 0, "last_error": nil, "capabilities": b["capabilities"], "last_balance": b["raw"], "card_expires_at": nil}
	if c := shared.Obj(b["card"]); len(c) > 0 {
		fields["card_started_at"], fields["card_expires_at"] = c["startedAt"], c["endsAt"]
	}
	changed := balancePayloadFingerprint(shared.Parse(r["last_balance"], nil)) != balancePayloadFingerprint(b["raw"])
	for key, value := range fields {
		if changed {
			break
		}
		if key == "last_balance" || key == "last_ok_at" || key == "zcode_jwt_last_ok_at" {
			continue
		}
		previous := r[key]
		if key == "capabilities" {
			previous = shared.Parse(previous, []any{})
		}
		changed = shared.JSON(previous) != shared.JSON(value)
	}
	if changed || checkedAt-shared.Integer(r["last_ok_at"]) >= balanceSnapshotBaseline.Milliseconds() {
		if err := a.persistAccountFields(id, fields); err != nil {
			return shared.Str(r["status"]), err
		}
	}
	a.balances.markAppliedLocked(id, b)
	a.mu.Lock()
	availabilityChanged := false
	if s := a.states[id]; s != nil && (s.QuotaExhausted || len(s.exhaustedModels) > 0) {
		data, now := accountdata.BalancePayload(b["raw"]), shared.NowMS()
		if accountdata.RemainingBalance(data, now) > 0 {
			availabilityChanged = s.QuotaExhausted
			s.QuotaExhausted = false
		}
		for model := range s.exhaustedModels {
			if accountdata.RemainingForModel(data, model, now) > 0 {
				delete(s.exhaustedModels, model)
				availabilityChanged = true
			}
		}
	}
	// Persisted eligibility changes already notify through persistAccountFields.
	if availabilityChanged {
		a.notifyAvailableLocked()
	}
	a.mu.Unlock()
	a.reconcileBalanceClaims(r, b)
	if err := a.saveBalanceSnapshot(id, shared.Arr(b["balances"])); err != nil {
		a.log.Printf("余额快照保存失败: %v", err)
	}
	return "active", nil
}
