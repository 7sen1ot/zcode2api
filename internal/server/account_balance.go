package server

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"time"

	accountdata "zcode2api/internal/account"
	"zcode2api/internal/fault"
	"zcode2api/internal/shared"
	"zcode2api/internal/storage"
)

const balanceSnapshotBaseline = time.Minute

type balanceKey struct {
	id, tokens, device, proxy string
	config, generation        uint64
}

type balanceFlight struct {
	done    chan struct{}
	cancel  context.CancelFunc
	waiters int
	result  shared.M
	err     error
}

type snapshotBucket struct {
	bucket, entitlement, meter string
	total, used, remaining     float64
	expires                    int64
}

type balanceSnapshotState struct {
	buckets map[snapshotBucket]int
	at      int64
}

type balanceManager struct {
	slots       chan struct{}
	mu          sync.Mutex
	flights     map[balanceKey]*balanceFlight
	generations map[string]uint64
	sequence    uint64
	applyMu     sync.Mutex
	applied     map[string]uint64
	snapshots   map[string]balanceSnapshotState // Protected by applyMu.
}

// Generation changes hold both mu and applyMu. Readers hold either lock.
func (m *balanceManager) key(r shared.M, config uint64) balanceKey {
	id := shared.Str(r["id"])
	return balanceKey{
		id: id, tokens: shared.Str(r["enc_tokens"]), device: shared.Str(r["device_mid"]),
		proxy: shared.Str(r["proxy_url"]), config: config, generation: m.generations[id],
	}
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
	a.balances.generations[id]++
}

// The caller holds applyMu through account deletion. Detached flights still
// notify their waiters, but can no longer publish a result.
func (m *balanceManager) forgetAccountLocked(id string) {
	delete(m.applied, id)
	delete(m.snapshots, id)
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.generations, id)
	for key, flight := range m.flights {
		if key.id == id {
			delete(m.flights, key)
			flight.cancel()
		}
	}
}

// All balance-derived state changes are ordered under applyMu, including failures.
func (a *App) canApplyBalanceLocked(account, result shared.M) bool {
	key, ok := result["_balance_key"].(balanceKey)
	sequence, _ := result["_balance_sequence"].(uint64)
	return ok && sequence >= a.balances.applied[key.id] && key == a.balances.key(account, a.balanceConfigVersion())
}

func (m *balanceManager) markAppliedLocked(id string, result shared.M) {
	if sequence, ok := result["_balance_sequence"].(uint64); ok {
		m.applied[id] = sequence
	}
}

func (m *balanceManager) alreadyAppliedLocked(id string, result shared.M) bool {
	seq, ok := result["_balance_sequence"].(uint64)
	return ok && seq != 0 && m.applied[id] == seq
}

func balanceContextChanged() *fault.Failure {
	return &fault.Failure{Kind: "canceled", Code: "balance_context_changed", Message: "余额查询期间账号或额度已更新，请重新刷新", Retryable: true}
}

// A claim or inference may have started with an earlier account snapshot.
func (a *App) fetchBalanceFresh(ctx context.Context, r shared.M) (shared.M, error) {
	r, err := a.readAccount(ctx, shared.Str(r["id"]))
	if err != nil {
		return nil, err
	}
	if r == nil {
		return nil, errAccountRemoved
	}
	if r["status"] == "disabled" {
		return nil, errAccountDisabled
	}
	return a.sharedBalance(ctx, r, a.loginJWT(r))
}

// Share only overlapping requests. The poll schedule determines freshness,
// including when the configured interval is shorter than five seconds.
func (a *App) sharedBalance(ctx context.Context, r shared.M, jwt string) (shared.M, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	config := a.balanceConfigVersion()
	manager := &a.balances
	manager.mu.Lock()
	key := manager.key(r, config)
	id := key.id
	flight := manager.flights[key]
	if flight == nil {
		// One canceled caller must not terminate the request for other waiters.
		requestCtx, cancel := context.WithCancel(a.ctx)
		flight = &balanceFlight{done: make(chan struct{}), cancel: cancel}
		manager.flights[key] = flight
		requestedAt := shared.NowMS()
		a.background(func() {
			defer cancel()
			result, err := a.fetchBalanceUpstream(requestCtx, r, jwt)
			currentConfig := a.balanceConfigVersion()
			manager.mu.Lock()
			if manager.flights[key] != flight || currentConfig != key.config || manager.generations[id] != key.generation {
				err = balanceContextChanged()
			} else {
				if result == nil {
					result = shared.M{}
				}
				result["_balance_key"] = key
				manager.sequence++
				result["_balance_sequence"] = manager.sequence
				result["_balance_requested_at"] = requestedAt
			}
			flight.result, flight.err = result, err
			if manager.flights[key] == flight {
				delete(manager.flights, key)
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
		if flight.waiters == 0 && manager.flights[key] == flight {
			delete(manager.flights, key)
			flight.cancel()
		}
		manager.mu.Unlock()
		return nil, ctx.Err()
	case <-flight.done:
		// Closing done publishes immutable results and detaches this flight.
		result, err := flight.result, flight.err
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		var failure *fault.Failure
		if errors.As(err, &failure) {
			copy := *failure
			return result, &copy
		}
		return result, err
	}
}

func balanceNeedsWrite(account, fields shared.M, checkedAt int64) bool {
	if checkedAt-shared.Integer(account["last_ok_at"]) >= balanceSnapshotBaseline.Milliseconds() {
		return true
	}
	for key, value := range fields {
		switch key {
		case "last_balance", "last_ok_at", "zcode_jwt_last_ok_at":
			continue
		case "capabilities":
			value = shared.JSON(value)
		}
		if account[key] != value {
			return true
		}
	}
	// Both sides are decoded JSON with json.Number. Ignore transport metadata
	// without mutating the shared upstream result or re-encoding either tree.
	previous := accountdata.BalanceData(account)
	current := maps.Clone(accountdata.BalancePayload(fields["last_balance"]))
	for _, key := range []string{"server_time", "logid"} {
		delete(previous, key)
		delete(current, key)
	}
	return !reflect.DeepEqual(previous, current)
}

// Compare only the persisted columns. Counts preserve duplicate buckets when
// the upstream changes their order. SQLite stores expiry in milliseconds.
func snapshotBuckets(rows []any, expiryScale int64) map[snapshotBucket]int {
	values := make(map[snapshotBucket]int, len(rows))
	for _, value := range rows {
		r := shared.Obj(value)
		values[snapshotBucket{
			bucket: shared.Str(r["bucket_id"]), entitlement: shared.Str(r["entitlement_id"]), meter: shared.Str(r["meter"]),
			total: shared.Num(r["total_units"]), used: shared.Num(r["used_units"]), remaining: shared.Num(r["remaining_units"]),
			expires: shared.Integer(shared.First(r["expires_at"], r["period_end"])) * expiryScale,
		}]++
	}
	return values
}

// Called under applyMu. Changes are recorded immediately, with a periodic
// baseline for the existing rolling usage calculations. Commit each set as one
// transaction so a restart cannot leave a partially recorded snapshot.
func (a *App) saveBalanceSnapshot(id string, balances []any) error {
	previous, loaded := a.balances.snapshots[id]
	if !loaded {
		rows, err := storage.Query(a.db, "SELECT * FROM quota_snapshots WHERE account_id=? AND ts=(SELECT MAX(ts) FROM quota_snapshots WHERE account_id=?)", id, id)
		if err != nil {
			return err
		}
		if len(rows) > 0 {
			previous.buckets = snapshotBuckets(rows, 1)
			previous.at = shared.Integer(shared.Obj(rows[0])["ts"])
		}
	}
	buckets := snapshotBuckets(balances, 1000)
	now := shared.NowMS()
	if now-previous.at < balanceSnapshotBaseline.Milliseconds() && maps.Equal(buckets, previous.buckets) {
		a.balances.snapshots[id] = previous
		return nil
	}
	if len(balances) > 0 {
		tx, err := a.db.Begin()
		if err != nil {
			return err
		}
		defer tx.Rollback()
		for _, value := range balances {
			r := shared.Obj(value)
			expiry := accountdata.SecondsMS(shared.First(r["expires_at"], r["period_end"]))
			if _, err := tx.Exec("INSERT INTO quota_snapshots(account_id,ts,bucket_id,entitlement_id,meter,total_units,used_units,remaining_units,expires_at) VALUES(?,?,?,?,?,?,?,?,?)", id, now, r["bucket_id"], r["entitlement_id"], r["meter"], r["total_units"], r["used_units"], r["remaining_units"], expiry); err != nil {
				return err
			}
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	a.balances.snapshots[id] = balanceSnapshotState{buckets: buckets, at: now}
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

func (a *App) fetchBalanceUpstream(ctx context.Context, r shared.M, jwt string) (shared.M, error) {
	select {
	case a.balances.slots <- struct{}{}:
		defer func() { <-a.balances.slots }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if accountdata.LoginJWTExpiredAt(accountdata.JwtExpiresAt(jwt), shared.NowMS()) {
		return shared.M{"ok": false, "authFailed": true, "httpStatus": 401, "failure_kind": "auth", "error_code": "login_expired", "reason": "ZCode 登录已过期，请重新授权"}, nil
	}
	// Only the flight leader checks after waiting for a slot. Do not send a
	// request with credentials that were replaced or disabled while queued.
	var current bool
	const available = `SELECT EXISTS(SELECT 1 FROM accounts WHERE id=? AND status<>'disabled'
		AND enc_tokens=? AND device_mid=? AND proxy_url IS ?)`
	if err := a.db.QueryRowContext(ctx, available, r["id"], r["enc_tokens"], r["device_mid"], r["proxy_url"]).Scan(&current); err != nil {
		return nil, a.databaseReadError(ctx, err)
	}
	if !current {
		return nil, balanceContextChanged()
	}
	res, e := a.api(ctx, r, "GET", "/api/v1/zcode-plan/billing/balance?app_version="+a.zcodeVersion(), jwt, nil, shared.M{"X-Device-Mid": r["device_mid"], "X-Request-Id": shared.UUID()}, a.jar(shared.Str(r["id"])))
	if e != nil {
		return nil, e
	}
	server := shared.NowMS()
	if d, e := http.ParseTime(res.Header.Get("Date")); e == nil {
		server = d.UnixMilli()
	}
	data := accountdata.BalancePayload(res.JSON)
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
	for _, v := range plans {
		p := shared.Obj(v)
		if !accountdata.PlanActiveAt(p, server) {
			if shared.Str(p["status"]) == "active" {
				p["_staleExpired"] = true
			}
			continue
		}
		if out["card"] == nil && (strings.Contains(shared.Lower(p["plan_id"]), "start-plan") || strings.Contains(shared.Lower(p["name"]), "start plan") || strings.Contains(shared.Lower(p["name"]), "start-plan")) {
			out["card"] = shared.M{"userPlanId": p["user_plan_id"], "planId": p["plan_id"], "name": p["name"], "status": p["status"], "startedAt": accountdata.SecondsMS(p["starts_at"]), "endsAt": accountdata.SecondsMS(p["ends_at"])}
		}
	}
	balances, caps := []any{}, []any{}
	snapshots := accountdata.SnapshotBalances(data, server)
	for _, v := range snapshots {
		b := shared.Obj(v)
		if !accountdata.BucketActiveAt(b, server) {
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
	out["_snapshot_balances"] = snapshots
	return out, nil
}

func (a *App) applyBalance(r, b shared.M) (string, error) {
	if !shared.Truth(b["ok"]) {
		return "", errors.New("余额查询未成功")
	}
	id := shared.Str(r["id"])
	a.balances.applyMu.Lock()
	defer a.balances.applyMu.Unlock()
	// Another waiter committed this result. Deletion drops the sequence,
	// and credential, route and quota changes invalidate its generation.
	if a.balances.alreadyAppliedLocked(id, b) && a.canApplyBalanceLocked(r, b) {
		return "active", nil
	}
	r, err := a.accountForUpdateLocked(r, b)
	if err != nil {
		return shared.Str(r["status"]), err
	}
	checkedAt := shared.NowMS()
	fields := shared.M{"status": "active", "zcode_jwt_last_ok_at": checkedAt, "last_ok_at": checkedAt, "fail_streak": int64(0), "last_error": nil, "capabilities": b["capabilities"], "last_balance": b["raw"], "card_expires_at": nil}
	if c := shared.Obj(b["card"]); len(c) > 0 {
		fields["card_started_at"], fields["card_expires_at"] = c["startedAt"], c["endsAt"]
	}
	if balanceNeedsWrite(r, fields, checkedAt) {
		if err := a.persistAccountFields(id, fields); err != nil {
			return shared.Str(r["status"]), err
		}
	}
	a.balances.markAppliedLocked(id, b)
	a.mu.Lock()
	availabilityChanged := false
	if s := a.states[id]; s != nil && (s.QuotaExhausted || len(s.exhaustedModels) > 0) {
		live := accountdata.LiveBalances(accountdata.BalancePayload(b["raw"]), checkedAt)
		if s.QuotaExhausted && accountdata.RemainingInBuckets(live, "") > 0 {
			availabilityChanged = s.QuotaExhausted
			s.QuotaExhausted = false
		}
		for model := range s.exhaustedModels {
			if accountdata.RemainingInBuckets(live, model) > 0 {
				delete(s.exhaustedModels, model)
				availabilityChanged = true
			}
		}
	}
	// Persisted eligibility changes already notify through persistAccountFields.
	if availabilityChanged {
		a.notifyAvailable()
	}
	a.mu.Unlock()
	a.reconcileBalanceClaims(r, b)
	if err := a.saveBalanceSnapshot(id, shared.Arr(b["_snapshot_balances"])); err != nil {
		a.log.Printf("余额快照保存失败: %v", err)
	}
	return "active", nil
}
