package server

import (
	"context"
	"maps"
	"sort"
	"strings"
	"time"

	accountdata "zcode2api/internal/account"
	"zcode2api/internal/fault"
	"zcode2api/internal/shared"
	"zcode2api/internal/storage"
)

const accountConcurrencyLimit = 3

type accountState struct {
	Inflight        int
	LastUsed        int64
	BusyUntil       int64
	BusyGeneration  int64
	BusyProbe       bool
	BusyBackoffStep int
	QuotaExhausted  bool
	exhaustedModels map[string]bool
}

func (s *accountState) quotaBlocked(model string) bool {
	return s.QuotaExhausted || s.exhaustedModels[strings.ToLower(model)]
}

func (a *App) state(id string) *accountState {
	s := a.states[id]
	if s == nil {
		s = &accountState{}
		a.states[id] = s
	}
	return s
}

// The ten-second window begins when dispatch first finds all available
// candidates throttled. The same deadline follows the request across retries.
type throttleWindow struct {
	accounts map[string]*upstreamCooldown
	until    time.Time
	ready    time.Time
	last     *fault.Failure
}

func (t *throttleWindow) deadline(budget time.Time) time.Time {
	if !t.until.IsZero() && t.until.Before(budget) {
		return t.until
	}
	return budget
}

func (t *throttleWindow) expired(last *fault.Failure) *fault.Failure {
	if t.last != nil {
		f := *t.last
		f.RetryAfter = max(time.Second, time.Until(t.ready))
		return &f
	}
	if last != nil {
		return last
	}
	return &fault.Failure{Kind: "timeout", Code: "retry_budget_exhausted", Message: "故障重试超时"}
}

func isThrottle(f *fault.Failure) bool {
	return f != nil && (f.Kind == "rate_limit" || f.Kind == "overload")
}

type schedulingAccount struct {
	row           shared.M
	id            string
	jwtExpiresAt  int64
	cardExpiresAt int64
	// Decoded on first use during the dispatch pass.
	models  []string
	balance shared.M
}

// An absent balance list is unknown. An empty list confirms zero quota.
func (account *schedulingAccount) balanceData() (shared.M, bool) {
	if account.balance == nil {
		account.balance = accountdata.BalanceData(account.row)
	}
	_, known := account.balance["balances"].([]any)
	return account.balance, known
}

type schedulingPool struct {
	group    shared.M
	accounts []schedulingAccount
}

type schedulingCandidate struct {
	*schedulingAccount
	remaining float64
}

type eligibleSchedulingPool struct {
	group    shared.M
	accounts []schedulingCandidate
}

type poolRecoveryLease struct {
	key        string
	generation uint64
}

// Keep one serial recovery round across requests. A canceled caller releases
// ownership, but the next caller continues with the accounts still unchecked.
type poolRecoveryRound struct {
	owner      *poolRecoveryLease
	checked    map[string]bool
	allBlocked bool
	refused    bool
	retryAt    time.Time
}

const schedulingAccountMember = `a.group_id=g.id AND a.status='active'
	AND (coalesce(g.family_filter,'')='' OR g.family_filter=a.family)`

// A nil chain uses the first enabled primary and backup groups, even when
// either group is empty. An explicitly empty chain authorizes no accounts.
func schedulingGroupFilter(chain []any) string {
	if chain == nil {
		return `g.role IN ('primary','backup') AND g.id=(
			SELECT id FROM groups WHERE enabled=1 AND role=g.role ORDER BY created_at,id LIMIT 1)`
	}
	if len(chain) == 0 {
		return "0"
	}
	return "g.id IN (" + strings.TrimSuffix(strings.Repeat("?,", len(chain)), ",") + ")"
}

func (a *App) accountPools(ctx context.Context, groupOrder, accountColumns string) ([]schedulingPool, error) {
	chain := parseKeyGroupOrder(groupOrder)
	query := "SELECT " + accountColumns + `,g.id AS _gid,g.name AS _name,g.role AS _role,g.policy AS _policy,g.urgent_window_min AS _urgent
		FROM groups g LEFT JOIN accounts a ON ` + schedulingAccountMember + " WHERE g.enabled=1 AND " + schedulingGroupFilter(chain)
	query += " ORDER BY g.created_at,g.id,a.created_at,a.id"
	pools := map[string]*schedulingPool{}
	order := []any{}
	rows, err := storage.QueryContext(ctx, a.db, query, chain...)
	if err != nil {
		return nil, err
	}
	for _, v := range rows {
		r := shared.Obj(v)
		gid := shared.Str(r["_gid"])
		pool := pools[gid]
		if pool == nil {
			pool = &schedulingPool{group: shared.M{"id": gid, "name": r["_name"], "role": r["_role"], "policy": r["_policy"], "urgent_window_min": r["_urgent"], "enabled": 1}}
			pools[gid] = pool
			order = append(order, pool.group)
		}
		if r["id"] != nil {
			pool.accounts = append(pool.accounts, schedulingAccount{row: r, id: shared.Str(r["id"])})
		}
	}
	if chain == nil {
		chain = defaultGroupChain(order)
	}
	out := make([]schedulingPool, 0, len(chain))
	seen := map[string]bool{}
	for _, id := range chain {
		gid := shared.Str(id)
		if p := pools[gid]; p != nil && !seen[gid] {
			out = append(out, *p)
			seen[gid] = true
		}
	}
	return out, nil
}

func (a *App) schedulingPools(groupOrder string) ([]schedulingPool, error) {
	// The selected row also carries the credential snapshot used to guard later status updates.
	const columns = "a.id,a.family,a.enc_tokens,a.device_mid,a.proxy_url,a.fail_streak,a.capabilities,a.card_expires_at,a.last_balance"
	pools, err := a.accountPools(a.ctx, groupOrder, columns)
	for _, pool := range pools {
		for i := range pool.accounts {
			account := &pool.accounts[i]
			// Only a known expiry filters a candidate. Dispatch re-reads the current
			// credential and reports a missing or malformed token for this account.
			token, _ := a.decodeInferenceJWT(shared.Str(account.row["enc_tokens"]))
			account.jwtExpiresAt = accountdata.JwtExpiresAt(token)
			account.cardExpiresAt = shared.Integer(account.row["card_expires_at"])
		}
	}
	return pools, err
}

func (a *App) eligibleSchedulingPools(snapshot []schedulingPool, model string, now, minWindow int64) []eligibleSchedulingPool {
	pools := make([]eligibleSchedulingPool, 0, len(snapshot))
	for _, pool := range snapshot {
		eligible := eligibleSchedulingPool{group: pool.group, accounts: make([]schedulingCandidate, 0, len(pool.accounts))}
		for i := range pool.accounts {
			account := &pool.accounts[i]
			if accountdata.LoginJWTExpiredAt(account.jwtExpiresAt, now) {
				a.scheduleNext(account.id, 0)
				continue
			}
			if shared.Truth(account.row["card_expires_at"]) && account.cardExpiresAt-now < minWindow {
				continue
			}
			if account.models == nil {
				account.models = accountdata.AccountModels(account.row)
			}
			if !accountdata.SupportsModel(account.models, model) {
				continue
			}
			balance, known := account.balanceData()
			if !known {
				continue
			}
			if remaining := accountdata.RemainingForModel(balance, model, now); remaining > 0 {
				eligible.accounts = append(eligible.accounts, schedulingCandidate{account, remaining})
			}
		}
		pools = append(pools, eligible)
	}
	return pools
}

// Only queued requests need time-based eligibility checks. Share the next
// boundary across a dispatch snapshot instead of reloading it every second.
func nextSchedulingExpiry(pools []schedulingPool, now, minWindow int64) int64 {
	var next int64
	include := func(at int64) {
		if at > now && (next == 0 || at < next) {
			next = at
		}
	}
	for _, pool := range pools {
		for i := range pool.accounts {
			account := &pool.accounts[i]
			include(account.jwtExpiresAt - accountdata.LoginJWTExpiryMarginMS)
			if shared.Truth(account.row["card_expires_at"]) {
				include(account.cardExpiresAt - minWindow + 1)
			}
			balance, _ := account.balanceData()
			for _, value := range shared.Arr(balance["plans"]) {
				plan := shared.Obj(value)
				if plan["status"] == "active" {
					include(shared.Integer(plan["ends_at"]) * 1000)
				}
			}
			for _, value := range shared.Arr(balance["balances"]) {
				bucket := shared.Obj(value)
				include(shared.Integer(shared.First(bucket["expires_at"], bucket["period_end"])) * 1000)
			}
		}
	}
	return next
}

func (a *App) selectAccount(o inferOptions, excluded map[string]bool, snapshot []schedulingPool, minWindow int64) (assignment accountAssignment, upstreamBusy bool) {
	now := shared.NowMS()
	pools := a.eligibleSchedulingPools(snapshot, o.Model, now, minWindow)
	a.mu.Lock()
	defer a.mu.Unlock()
	poolKey, poolCooldown := a.accountPoolCooldownLocked(pools, o.Model)
	if o.Recovery != nil && o.Recovery.key != poolKey {
		a.releasePoolRecoveryLocked(o.Recovery)
	}
	var cooling *upstreamCooldown
	var coolingWait time.Duration
	if poolCooldown != nil && (time.Now().Before(poolCooldown.until) || poolCooldown.probing && (poolCooldown.recovery == nil || poolCooldown.recovery.owner != o.Recovery)) {
		return accountAssignment{failure: poolCooldown.refusal()}, false
	}
	if poolCooldown != nil {
		if poolCooldown.recovery == nil {
			poolCooldown.recovery = &poolRecoveryRound{checked: map[string]bool{}, allBlocked: true}
		}
		round := poolCooldown.recovery
		eligible := map[string]bool{}
		for _, pool := range pools {
			for _, c := range pool.accounts {
				id := c.id
				if !a.state(id).quotaBlocked(o.Model) {
					eligible[id] = true
					if _, exists := round.checked[id]; !exists {
						round.checked[id] = false
					}
				}
			}
		}
		for id := range round.checked {
			if !eligible[id] {
				delete(round.checked, id)
			}
		}
		if a.completePoolRecoveryLocked(poolKey, poolCooldown) {
			return accountAssignment{failure: poolCooldown.refusal()}, false
		}
		round.owner, poolCooldown.probing = o.Recovery, true
		if o.Recovery != nil {
			o.Recovery.key, o.Recovery.generation = poolKey, poolCooldown.generation
		}
		// Check every eligible account at most once, including backup groups.
		probePool := eligibleSchedulingPool{group: shared.M{"policy": "risk_probe"}}
		for _, pool := range pools {
			probePool.accounts = append(probePool.accounts, pool.accounts...)
		}
		pools = []eligibleSchedulingPool{probePool}
	}
	binding := a.sticky.current(o.Affinity, o.Sticky, now)
	for _, p := range pools {
		policy := shared.Str(p.group["policy"])
		urgentWindow := int64(shared.Num(shared.Fallback(p.group["urgent_window_min"], 180)) * 60000)
		preferred := func(x, y *schedulingCandidate) bool {
			xs, ys := a.state(x.id), a.state(y.id)
			if poolCooldown != nil {
				return xs.LastUsed < ys.LastUsed
			}
			if o.RetryAccount != "" {
				xp, yp := x.id == o.RetryAccount, y.id == o.RetryAccount
				if xp != yp {
					return xp
				}
			}
			if binding != nil {
				xp, yp := x.id == binding.account, y.id == binding.account
				if xp != yp {
					return xp
				}
			}
			switch policy {
			case "remaining_desc":
				return x.remaining > y.remaining
			case "expiring_first":
				xe, ye := x.cardExpiresAt, y.cardExpiresAt
				xu, yu := xe > 0 && xe-now < urgentWindow, ye > 0 && ye-now < urgentWindow
				if xu != yu {
					return xu
				}
				if xu {
					return xe < ye
				}
				return xs.LastUsed > ys.LastUsed
			default:
				if xs.Inflight != ys.Inflight {
					return xs.Inflight < ys.Inflight
				}
				return xs.LastUsed < ys.LastUsed
			}
		}
		var picked *schedulingCandidate
		for i := range p.accounts {
			c := &p.accounts[i]
			s := a.state(c.id)
			if s.quotaBlocked(o.Model) || poolCooldown != nil && poolCooldown.recovery.checked[c.id] {
				continue
			}
			if excluded[c.id] {
				continue
			}
			// One account must clear every applicable restriction. Across
			// eligible accounts only the earliest such recovery matters.
			var blocked *upstreamCooldown
			var blockedWait time.Duration
			for _, entry := range []*upstreamCooldown{a.upstreamCooldowns[a.accountCooldownKey(c.id)], a.upstreamCooldowns[a.modelCooldownKey(c.id, o.Model)], o.Throttle.accounts[c.id]} {
				if entry != nil && (time.Now().Before(entry.until) || entry.probing) {
					if delay := entry.retryAfter(); blocked == nil || delay > blockedWait {
						blocked, blockedWait = entry, delay
					}
				}
			}
			if blocked != nil {
				if cooling == nil || blockedWait < coolingWait {
					cooling, coolingWait = blocked, blockedWait
				}
				continue
			}
			if s.BusyUntil > now || s.BusyUntil != 0 && (s.BusyProbe || s.Inflight > 0) {
				assignment.busy, upstreamBusy = true, true
				continue
			}
			if s.Inflight >= accountConcurrencyLimit {
				assignment.busy = true
				continue
			}
			if picked == nil || preferred(c, picked) {
				picked = c
			}
		}
		if picked != nil {
			state := a.state(picked.id)
			state.Inflight++
			assigned := maps.Clone(picked.row)
			assigned["_busy_generation"] = state.BusyGeneration
			assigned["_busy_probe"] = state.BusyUntil != 0
			if poolCooldown != nil {
				assigned["_risk_pool"] = poolKey
				assigned["_risk_generation"] = poolCooldown.generation
			}
			if state.BusyUntil != 0 {
				state.BusyProbe = true
			}
			assignment.account = assigned
			if o.Sticky > 0 {
				migrate := binding != nil && binding.account != picked.id && stickyOwnerUnavailable(snapshot, binding.account, o, now)
				assignment.binding = a.sticky.reserve(o.Affinity, picked.id, binding, migrate)
			}
			return assignment, upstreamBusy
		}
	}
	if cooling != nil && (!assignment.busy || isThrottle(&cooling.failure)) {
		// Candidate comparison needs only deadlines. Clone diagnostic details
		// once, only when this refusal is actually returned to the caller.
		assignment.failure = cooling.refusal()
		assignment.failure.RetryAfter = coolingWait
	}
	return assignment, upstreamBusy
}

func (a *App) accountCooldownKey(id string) string { return "account|" + a.origin + "|" + id }

func (a *App) modelCooldownKey(id, model string) string {
	return a.accountCooldownKey(id) + "|model|" + strings.ToLower(model)
}

// Pool identity is the authorized group set and model, independent of API key
// and ordering. Quota/card expiry must not reset a pool's backoff progression.
// Call with a.mu held, after the scheduler's ordinary eligibility filters.
func (a *App) accountPoolCooldownLocked(pools []eligibleSchedulingPool, model string) (string, *upstreamCooldown) {
	groups := make([]string, 0, len(pools))
	eligible := 0
	allBlocked := true
	recovered := false
	var until time.Time
	for _, pool := range pools {
		groups = append(groups, shared.Str(pool.group["id"]))
		for _, c := range pool.accounts {
			id := c.id
			if a.state(id).quotaBlocked(model) {
				continue
			}
			eligible++
			entry := a.upstreamCooldowns[a.accountCooldownKey(id)]
			if entry == nil {
				recovered = true
			}
			if entry == nil || entry.failure.Kind != "account_risk" {
				allBlocked = false
			} else {
				until = shared.MaxTime(until, entry.until)
			}
		}
	}
	if eligible == 0 {
		return "", nil
	}
	sort.Strings(groups)
	key := "inference-pool|" + a.origin + "|" + shared.JSONHash([]any{strings.ToLower(model), groups})
	entry := a.upstreamCooldowns[key]
	if entry != nil && recovered {
		// A recovered or newly added account is usable even when the pool's
		// other accounts are still cooling down.
		a.clearUpstreamCooldownLocked(key)
		entry = nil
	}
	if entry == nil && allBlocked {
		// Start at the last actual refusal, not the next client's arrival.
		entry = &upstreamCooldown{until: until, failures: 1, inference: true, generation: a.advanceCooldownEpochLocked(key), failure: fault.Failure{Kind: "risk", Code: "account_pool_cooling", Message: "账号池风控冷却中"}}
		a.upstreamCooldowns[key] = entry
		a.persistUpstreamCooldownLocked(key)
	}
	return key, entry
}

func (a *App) releasePoolRecovery(lease *poolRecoveryLease) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.releasePoolRecoveryLocked(lease)
}

func (a *App) releasePoolRecoveryLocked(lease *poolRecoveryLease) {
	entry := a.upstreamCooldowns[lease.key]
	if entry != nil && entry.generation == lease.generation && entry.recovery != nil && entry.recovery.owner == lease {
		entry.recovery.owner, entry.probing = nil, false
		a.notifyAvailableLocked()
	}
	lease.key, lease.generation = "", 0
}

// Advance only after the complete recovery round was blocked. Unrelated
// failures retain the current step; cached refusals cannot advance it alone.
func (a *App) completePoolRecoveryLocked(key string, entry *upstreamCooldown) bool {
	round := entry.recovery
	for _, checked := range round.checked {
		if !checked {
			return false
		}
	}
	entry.probing = false
	if len(round.checked) > 0 && round.allBlocked && round.refused {
		refusal := entry.failure
		refusal.RetryAfter = max(0, time.Until(round.retryAt))
		a.recordUpstreamCooldownLocked(key, entry.generation, &refusal, time.Minute, true)
	} else {
		entry.recovery = nil
		entry.until = shared.MaxTime(time.Now().Add(time.Second), round.retryAt)
		a.persistUpstreamCooldownLocked(key)
	}
	return true
}

// Keep the round lease between attempts. Only successful inference establishes
// recovery; one blocked account must not postpone checking the rest of the pool.
func (a *App) finishPoolProbeLocked(account shared.M, failure *fault.Failure, completed bool) {
	key := shared.Str(account["_risk_pool"])
	entry := a.upstreamCooldowns[key]
	if entry == nil || entry.generation != uint64(shared.Integer(account["_risk_generation"])) || entry.recovery == nil {
		return
	}
	if completed && failure == nil {
		a.clearUpstreamCooldownLocked(key)
		return
	}
	if !completed || failure == nil || failure.Kind == "canceled" {
		return
	}
	round := entry.recovery
	round.checked[shared.Str(account["id"])] = true
	blocked := failure.Kind == "account_risk" && !failure.SharedRestriction
	round.allBlocked = round.allBlocked && blocked
	round.refused = round.refused || blocked && !failure.LocalOnly
	round.retryAt = shared.MaxTime(round.retryAt, time.Now().Add(failure.RetryAfter))
	if a.completePoolRecoveryLocked(key, entry) {
		failure.RetryAfter = max(failure.RetryAfter, time.Until(entry.until))
	}
}
