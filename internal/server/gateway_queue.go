package server

import (
	"context"
	rand "math/rand/v2"
	"time"

	"zcode2api/internal/fault"
	"zcode2api/internal/shared"
)

const maxQueuedRequests = 1024

type accountAssignment struct {
	account shared.M
	binding stickyReservation
	busy    bool
	failure *fault.Failure
}

type accountWaiter struct {
	ctx      context.Context
	o        inferOptions
	skip     map[string]bool
	deadline time.Time
	wakeAt   time.Time
	result   chan accountAssignment
}

func (a *App) availability() <-chan struct{} {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.available == nil {
		a.available = make(chan struct{}, 1)
	}
	return a.available
}

func (a *App) notifyAvailableLocked() {
	if a.available == nil {
		a.available = make(chan struct{}, 1)
	}
	// The queue has one dispatcher; a pending notification covers every
	// state change published before its next dispatch pass.
	shared.Wake(a.available)
}

func (a *App) notifyAvailable() { a.mu.Lock(); a.notifyAvailableLocked(); a.mu.Unlock() }

func (a *App) acquire(ctx context.Context, o inferOptions, skip map[string]bool, limit time.Duration) (accountAssignment, error) {
	if err := ctx.Err(); err != nil {
		return accountAssignment{}, err
	}
	w := &accountWaiter{ctx: ctx, o: o, skip: skip, result: make(chan accountAssignment, 1)}
	if limit >= 0 {
		w.deadline = time.Now().Add(limit)
	}
	a.scheduleMu.Lock()
	if len(a.waiters) >= maxQueuedRequests {
		a.scheduleMu.Unlock()
		return accountAssignment{}, &fault.Failure{Kind: "busy", Code: "queue_full", Message: "请求等待队列已满", RetryAfter: time.Second}
	}
	a.waiters = append(a.waiters, w)
	a.scheduleMu.Unlock()
	a.notifyAvailable()
	defer func() {
		a.scheduleMu.Lock()
		for i, pending := range a.waiters {
			if pending == w {
				copy(a.waiters[i:], a.waiters[i+1:])
				a.waiters[len(a.waiters)-1] = nil
				a.waiters = a.waiters[:len(a.waiters)-1]
				break
			}
		}
		// Cancellation can race with a dispatch that already reserved a slot.
		select {
		case assigned := <-w.result:
			if assigned.account != nil {
				a.finishAccountAttempt(assigned, nil, false, nil)
			}
		default:
		}
		a.scheduleMu.Unlock()
		a.notifyAvailable()
	}()
	select {
	case <-ctx.Done():
		return accountAssignment{}, ctx.Err()
	case <-a.ctx.Done():
		return accountAssignment{}, a.ctx.Err()
	case assigned := <-w.result:
		if assigned.failure != nil {
			return assigned, assigned.failure
		}
		return assigned, nil
	}
}

// One dispatcher owns wakeups and cooldown timers for the entire queue.
func (a *App) runAccountQueue() {
	changed := a.availability()
	for a.ctx.Err() == nil {
		// Consume changes before reading state. Changes during or after the
		// pass remain queued, including those racing with the timer setup.
		select {
		case <-changed:
		default:
		}
		dispatchAt := shared.NowMS()
		a.dispatchAccounts()
		a.scheduleMu.Lock()
		var wakeAt time.Time
		for _, w := range a.waiters {
			if wakeAt.IsZero() || w.wakeAt.Before(wakeAt) {
				wakeAt = w.wakeAt
			}
		}
		if !wakeAt.IsZero() {
			wakeAt = a.nextBusyWake(wakeAt, dispatchAt)
		}
		a.scheduleMu.Unlock()
		var timer *time.Timer
		var tick <-chan time.Time
		if !wakeAt.IsZero() {
			timer = time.NewTimer(max(0, time.Until(wakeAt)))
			tick = timer.C
		}
		select {
		case <-a.ctx.Done():
		case <-changed:
		case <-tick:
		}
		if timer != nil {
			timer.Stop()
		}
	}
}

// Serve older compatible waiters first; a blocked key must not block other pools.
func (a *App) dispatchAccounts() {
	a.scheduleMu.Lock()
	defer a.scheduleMu.Unlock()
	if len(a.waiters) == 0 {
		return
	}
	// Share database state within this pass only. Each assignment checks live
	// occupancy and cooldowns when reserving a slot.
	type snapshot struct {
		pools        []schedulingPool
		err          error
		expiryAt     int64
		expiryLoaded bool
	}
	snapshots := make(map[string]snapshot)
	lastByGroupOrder := make(map[string]*accountWaiter)
	for _, w := range a.waiters {
		lastByGroupOrder[shared.Str(w.o.Key["group_order"])] = w
	}
	minWindow := int64(shared.Num(shared.Fallback(a.configValue("retry", "min_request_window_sec"), 60)) * 1000)
	// A boundary crossed during this pass must cause an immediate recheck.
	snapshotAt := shared.NowMS()
	pending := a.waiters[:0]
	for _, w := range a.waiters {
		groupOrder := shared.Str(w.o.Key["group_order"])
		last := lastByGroupOrder[groupOrder] == w
		candidates, loaded := snapshots[groupOrder]
		if last {
			delete(snapshots, groupOrder)
		}
		if w.ctx.Err() != nil {
			continue
		}
		if !loaded {
			candidates.pools, candidates.err = a.schedulingPools(groupOrder)
			if candidates.err != nil && a.ctx.Err() == nil {
				a.log.Printf("read scheduling accounts: %v", candidates.err)
			}
			if !last {
				snapshots[groupOrder] = candidates
			}
		}
		if candidates.err != nil {
			w.result <- accountAssignment{failure: gatewayStorageUnavailable("暂时无法读取调度账号")}
			continue
		}
		assigned, upstreamBusy := a.selectAccount(w.o, w.skip, candidates.pools, minWindow)
		account, busy, failure := assigned.account, assigned.busy, assigned.failure
		now := time.Now()
		window := w.o.Throttle
		// A provider busy response may use the full retry budget. Keep the
		// original slot deadline for later passes that see only local contention.
		waitBusy := busy && (upstreamBusy || w.deadline.IsZero() || now.Before(w.deadline))
		if account == nil && waitBusy {
			// A healthy account can still free a slot under the ordinary queue budget.
			window.until, window.last = time.Time{}, nil
		}
		if account == nil && isThrottle(failure) {
			window.ready = now.Add(failure.RetryAfter)
			if !waitBusy {
				if window.until.IsZero() {
					window.until = now.Add(10 * time.Second)
				}
				window.last = failure
			}
		}
		w.wakeAt = window.deadline(w.o.BudgetDeadline)
		waitThrottle := isThrottle(failure) && window.ready.Before(w.wakeAt)
		if account == nil && now.Before(w.wakeAt) && (waitBusy || waitThrottle) {
			if waitThrottle {
				w.wakeAt = window.ready
			}
			if waitBusy && !upstreamBusy && !w.deadline.IsZero() && w.deadline.Before(w.wakeAt) {
				w.wakeAt = w.deadline
			}
			if !candidates.expiryLoaded {
				candidates.expiryAt = nextSchedulingExpiry(candidates.pools, snapshotAt, minWindow)
				candidates.expiryLoaded = true
				if !last {
					snapshots[groupOrder] = candidates
				}
			}
			if candidates.expiryAt > 0 {
				if expiry := time.UnixMilli(candidates.expiryAt); expiry.Before(w.wakeAt) {
					w.wakeAt = expiry
				}
			}
			pending = append(pending, w)
		} else {
			w.result <- assigned
		}
	}
	clear(a.waiters[len(pending):])
	a.waiters = pending
}

func (a *App) nextBusyWake(wakeAt time.Time, dispatchAt int64) time.Time {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, s := range a.states {
		// Also recheck deadlines crossed while dispatch was reading state.
		if s.BusyUntil > dispatchAt {
			if ready := time.UnixMilli(s.BusyUntil); ready.Before(wakeAt) {
				wakeAt = ready
			}
		}
	}
	return wakeAt
}

func (a *App) admitAccount(account shared.M) {
	a.mu.Lock()
	defer a.mu.Unlock()
	s := a.states[shared.Str(account["id"])]
	if s != nil && s.BusyGeneration == shared.Integer(account["_busy_generation"]) {
		s.BusyUntil, s.BusyProbe, s.BusyBackoffStep = 0, false, 0
		a.notifyAvailableLocked()
	}
}

// Publish upstream busy state before waking other requests on slot release.
func (a *App) finishAccountAttempt(assigned accountAssignment, failure *fault.Failure, completed bool, params shared.M) {
	a.mu.Lock()
	defer a.mu.Unlock()
	account := assigned.account
	a.finishPoolProbeLocked(account, failure, completed)
	s := a.states[shared.Str(account["id"])]
	if s == nil {
		a.notifyAvailableLocked()
		return // Do not recreate state for an account deleted during inference.
	}
	s.Inflight = max(0, s.Inflight-1)
	s.LastUsed = shared.NowMS()
	a.sticky.finish(assigned.binding, completed && failure == nil, s.LastUsed)
	if failure != nil && failure.Kind == "busy" {
		// Only the single current recovery probe advances the backoff. Replies
		// from the same earlier batch may extend a deadline, never compound it.
		if shared.Truth(account["_busy_probe"]) && s.BusyGeneration == shared.Integer(account["_busy_generation"]) {
			s.BusyBackoffStep = min(7, s.BusyBackoffStep+1)
		}
		delay := accountBusyDelay(params, s.BusyBackoffStep, failure.RetryAfter)
		s.BusyGeneration++
		s.BusyUntil = max(s.BusyUntil, shared.NowMS()+max(50*time.Millisecond, delay).Milliseconds())
		s.BusyProbe = false
	} else if s.BusyGeneration == shared.Integer(account["_busy_generation"]) {
		s.BusyProbe = false
		if completed && failure == nil {
			s.BusyUntil, s.BusyBackoffStep = 0, 0
		}
	}
	a.notifyAvailableLocked()
}

func accountBusyDelay(params shared.M, step int, retryAfter time.Duration) time.Duration {
	if retryAfter >= localCooldownLimit {
		return retryAfter
	}
	delay := max(50*time.Millisecond, localRateLimitInterval(params["rate_limit_retry_interval_ms"]))
	limit := max(5*time.Second, delay)
	for i := 0; i < step && delay < limit; i++ {
		delay = min(limit, delay*2)
	}
	var jitter time.Duration
	if shared.Truth(params["jitter"]) {
		jitter = time.Duration(rand.Float64() * float64(min(250*time.Millisecond, delay/5)))
	}
	return min(localCooldownLimit, max(delay, retryAfter)+jitter)
}
