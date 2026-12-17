package server

import (
	"context"
	"slices"
	"sync"
	"time"

	"zcode2api/internal/fault"
	routing "zcode2api/internal/proxy"
	"zcode2api/internal/shared"
)

type claimBatchProxyKey struct{}

// The page assigns an ordinal once per account and reuses it for all cards and human fallback.
func claimBatchProxyContext(ctx context.Context, verification shared.M) context.Context {
	if index, present := verification["batch_account_index"]; present && shared.Str(verification["batch_id"]) != "" {
		return claimBatchAccountProxyContext(ctx, int(shared.Integer(index)))
	}
	return ctx
}

// Keep an account's subscription group stable across cards and recovery attempts.
func claimBatchAccountProxyContext(ctx context.Context, index int) context.Context {
	return context.WithValue(ctx, claimBatchProxyKey{}, index/3)
}

type outboundProxyManager struct {
	mu          sync.Mutex
	generation  uint64
	selected    string
	claimCursor int
	endpoints   []routing.ProxyEndpoint
	options     shared.M // Immutable for the lifetime of this generation.
	configErr   error
	refreshing  chan struct{}
	current     *managedProxyRuntime
	runtimes    map[*managedProxyRuntime]bool
	closing     bool
	retryAt     map[string]time.Time
	blocked     map[string]time.Time
	probeCancel context.CancelFunc
}

func (a *App) setProxyEndpointsLocked(endpoints []routing.ProxyEndpoint, initial bool) {
	manager := &a.proxies
	manager.endpoints = endpoints
	if preferred := shared.Str(manager.options["preferred_node"]); initial && preferred != "" {
		for _, endpoint := range endpoints {
			if endpoint.SelectionID() == preferred {
				manager.selected = endpoint.Identity()
				break
			}
		}
	}
	// Membership changes only when a new configuration or subscription is installed.
	present := make(map[string]bool, len(endpoints))
	for i, endpoint := range endpoints {
		identity := endpoint.Identity()
		endpoints[i].ExitHash = shared.Hash("pool|" + identity)
		present[identity] = true
	}
	for _, deadlines := range []map[string]time.Time{manager.retryAt, manager.blocked} {
		for identity := range deadlines {
			if !present[identity] {
				delete(deadlines, identity)
				a.persistProxyStateLocked(identity)
			}
		}
	}
}

func (manager *outboundProxyManager) pruneStateLocked(now time.Time) {
	for _, deadlines := range []map[string]time.Time{manager.retryAt, manager.blocked} {
		for identity, until := range deadlines {
			if !now.Before(until) {
				delete(deadlines, identity)
			}
		}
	}
}

// Keep the selected exit for the lifetime of the upstream request.
func (a *App) pinOutboundProxy(parent context.Context, account shared.M) (context.Context, func(), error) {
	return a.pinOutboundProxyMode(parent, account, false)
}

// Rotate per claim, keeping scene lookup, SDK verification and submission on the same exit.
func (a *App) pinClaimOutboundProxy(parent context.Context, account shared.M) (context.Context, func(), error) {
	return a.pinOutboundProxyMode(parent, account, true)
}

func (a *App) pinOutboundProxyMode(parent context.Context, account shared.M, rotatePerClaim bool) (context.Context, func(), error) {
	if _, present := parent.Value(routing.ProxyContextKey{}).(routing.ProxyRoute); present {
		return parent, func() {}, nil
	}
	ctx, cleanup := a.operationContext(parent, 0)
	address := shared.Str(account["proxy_url"])
	if address != "" {
		if !routing.ValidProxy(address) {
			cleanup()
			return parent, func() {}, routing.ProxyFailure("proxy_config_invalid", "账号代理地址无效")
		}
		return routing.PinnedProxyContext(ctx, address), cleanup, nil
	}
	manager := &a.proxies
	manager.mu.Lock()
	if err := manager.configErr; err != nil {
		manager.mu.Unlock()
		cleanup()
		return parent, func() {}, routing.ProxyFailure("proxy_config_invalid", err.Error())
	}
	options, generation := manager.options, manager.generation
	if !shared.Truth(options["enabled"]) {
		manager.mu.Unlock()
		return routing.PinnedProxyContext(ctx, ""), cleanup, nil
	}
	var runtime *managedProxyRuntime
	if options["source"] == "subscription" {
		manager.mu.Unlock()
		var err error
		runtime, err = a.acquireManagedProxy(ctx, generation)
		if err != nil {
			cleanup()
			return parent, func() {}, err
		}
		manager.mu.Lock()
		if manager.current != runtime {
			manager.mu.Unlock()
			a.releaseManagedProxy(runtime)
			cleanup()
			return parent, func() {}, routing.ProxyFailure("proxy_canceled", "代理配置已变更")
		}
	}
	endpoints := manager.endpoints
	manager.pruneStateLocked(time.Now())
	var index int
	if group, batch := ctx.Value(claimBatchProxyKey{}).(int); batch && options["source"] == "subscription" {
		index = manager.selectBatchEndpointLocked(group)
	} else if rotatePerClaim && options["source"] == "manual" {
		index = manager.selectRotatingEndpointLocked()
	} else {
		index = manager.selectAvailableEndpointLocked()
	}
	blocked := len(manager.blocked) > 0 && len(manager.retryAt) == 0
	manager.mu.Unlock()
	var once sync.Once
	release := func() {
		once.Do(func() {
			if runtime != nil {
				a.releaseManagedProxy(runtime)
			}
			cleanup()
		})
	}
	if index < 0 {
		release()
		if blocked {
			return parent, func() {}, routing.ProxyFailure("proxy_upstream_blocked", "代理连接可达，但出口暂受上游拦截、风控或限流限制")
		}
		return parent, func() {}, routing.ProxyFailure("proxy_pool_exhausted", "无可用代理节点，请检查代理配置")
	}
	endpoint := endpoints[index]
	ctx = context.WithValue(ctx, routing.ProxySelectionKey{}, routing.ProxySelection{Generation: generation, Identity: endpoint.Identity(), ExitHash: endpoint.ExitHash})
	return routing.PinnedProxyContext(ctx, endpoint.URL), release, nil
}

// Groups of three accounts use successive healthy subscription nodes. Selection
// stays local to this batch and does not move the shared sticky exit.
func (manager *outboundProxyManager) selectBatchEndpointLocked(group int) int {
	endpoints := manager.endpoints
	start := 0
	for index, endpoint := range endpoints {
		if endpoint.SelectionID() == shared.Str(manager.options["preferred_node"]) {
			start = index
			break
		}
	}
	available := []int{}
	for offset := range len(endpoints) {
		index := (start + offset) % len(endpoints)
		identity := endpoints[index].Identity()
		if manager.retryAt[identity].IsZero() && manager.blocked[identity].IsZero() {
			available = append(available, index)
		}
	}
	if len(available) == 0 {
		return -1
	}
	return available[group%len(available)]
}

func (manager *outboundProxyManager) selectAvailableEndpointLocked() int {
	start := 0
	for index, endpoint := range manager.endpoints {
		if endpoint.Identity() == manager.selected {
			start = index
			break
		}
	}
	for offset := 0; offset < len(manager.endpoints); offset++ {
		index := (start + offset) % len(manager.endpoints)
		identity := manager.endpoints[index].Identity()
		if manager.retryAt[identity].IsZero() && manager.blocked[identity].IsZero() {
			manager.selected = identity
			return index
		}
	}
	return -1
}

// A route failure changes the shared selection, never an in-flight pinned exit.
func (a *App) prepareProxyFailover(ctx context.Context, failure *fault.Failure) {
	if failure == nil || failure.LocalOnly || ctx.Err() != nil {
		return
	}
	// Upstream restrictions rotate the exit without reclassifying account or
	// SDK cooldowns as connection failures. Their original scopes still apply.
	blocked := false
	switch failure.Code {
	case "upstream_waf_blocked", "F010", "captcha_ip_rate_limited", "F011", "captcha_device_rate_limited", "3012", "upstream_risk_blocked", "F001", "captcha_risk_blocked":
		blocked = true
	}
	switch failure.VerifyCode {
	case "F010", "F011", "F001":
		blocked = true
	}
	if !blocked && !routing.ProxyExitFailure(failure) {
		return
	}
	if _, pooled := ctx.Value(routing.ProxySelectionKey{}).(routing.ProxySelection); !pooled {
		return
	}
	failure.Retryable = a.markProxyRoute(ctx, blocked, failure)
	failure.ProxyFailover = failure.Retryable
}

// Claim selection advances its own cursor without moving inference's sticky exit.
func (manager *outboundProxyManager) selectRotatingEndpointLocked() int {
	endpoints := manager.endpoints
	if len(endpoints) == 0 {
		return -1
	}
	manager.claimCursor %= len(endpoints)
	for offset := 0; offset < len(endpoints); offset++ {
		index := (manager.claimCursor + offset) % len(endpoints)
		identity := endpoints[index].Identity()
		if manager.retryAt[identity].IsZero() && manager.blocked[identity].IsZero() {
			manager.claimCursor = (index + 1) % len(endpoints)
			return index
		}
	}
	return -1
}

// Only current pooled routes may retire nodes; canceled and override routes cannot.
func (a *App) markProxyRoute(ctx context.Context, blocked bool, failure *fault.Failure) bool {
	selection, ok := ctx.Value(routing.ProxySelectionKey{}).(routing.ProxySelection)
	if !ok || ctx.Err() != nil {
		return false
	}
	a.proxies.mu.Lock()
	if a.proxies.closing || ctx.Err() != nil || selection.Generation != a.proxies.generation {
		a.proxies.mu.Unlock()
		return false
	}
	now := time.Now()
	// A subscription refresh can retire a node without changing settings.
	// A late failure should not put that removed identity back into storage.
	if a.proxies.options["source"] == "subscription" && !slices.ContainsFunc(a.proxies.endpoints, func(e routing.ProxyEndpoint) bool {
		return e.Identity() == selection.Identity
	}) {
		a.proxies.pruneStateLocked(now)
		available := a.proxies.selectAvailableEndpointLocked() >= 0
		a.proxies.mu.Unlock()
		return available
	}
	retryAfter := failure.RetryAfter
	reason := fault.ConciseFailureMessage(failure)
	if blocked {
		// Keep restricted nodes out of the pool for at least a minute, even
		// when manual claims bypass shared account and SDK admission.
		a.proxies.blocked[selection.Identity] = shared.MaxTime(a.proxies.blocked[selection.Identity], now.Add(max(time.Minute, retryAfter)))
	} else {
		a.proxies.retryAt[selection.Identity] = routing.ProxyCooldownUntil(a.proxies.retryAt[selection.Identity], now, 30*time.Second, localCooldownLimit, retryAfter)
	}
	a.persistProxyStateLocked(selection.Identity)
	previous := a.proxies.selected
	a.proxies.pruneStateLocked(now)
	index := a.proxies.selectAvailableEndpointLocked()
	var previousName, nextName string
	if index >= 0 && previous != a.proxies.selected {
		nextName = a.proxies.endpoints[index].Name
		for _, endpoint := range a.proxies.endpoints {
			if endpoint.Identity() == previous {
				previousName = endpoint.Name
				break
			}
		}
	}
	a.proxies.mu.Unlock()
	if nextName != "" {
		a.log.Printf("代理节点切换（%s）: %q -> %q", reason, previousName, nextName)
	}
	return index >= 0
}

// Snapshot just the changed route under proxies.mu. Expired timestamps are
// ignored on restore, so normal selection never needs a database write.
func (a *App) persistProxyStateLocked(identity string) {
	now := time.Now()
	var blocked, retry int64
	if until := a.proxies.blocked[identity]; until.After(now) {
		blocked = until.UnixMilli()
	}
	if until := a.proxies.retryAt[identity]; until.After(now) {
		retry = until.UnixMilli()
	}
	key := "proxy|" + identity
	if blocked == 0 && retry == 0 {
		a.queueCooldownWrite(key, "DELETE FROM proxy_state WHERE identity=?", identity)
	} else {
		a.queueCooldownWrite(key, "INSERT OR REPLACE INTO proxy_state(identity,blocked_until,retry_at) VALUES(?,?,?)", identity, blocked, retry)
	}
}

func (a *App) restoreProxyState() error {
	now := time.Now()
	rows, err := a.queryRows(a.ctx, "SELECT identity,blocked_until,retry_at FROM proxy_state")
	if err != nil {
		return err
	}
	// Startup runs before the listeners.
	a.proxies.blocked = make(map[string]time.Time)
	a.proxies.retryAt = make(map[string]time.Time)
	expired := false
	for _, v := range rows {
		row := shared.Obj(v)
		identity := shared.Str(row["identity"])
		if identity == "" {
			continue
		}
		if blocked := time.UnixMilli(shared.Integer(row["blocked_until"])); blocked.After(now) {
			a.proxies.blocked[identity] = blocked
		}
		if retry := time.UnixMilli(shared.Integer(row["retry_at"])); retry.After(now) {
			a.proxies.retryAt[identity] = retry
		}
		if a.proxies.blocked[identity].IsZero() && a.proxies.retryAt[identity].IsZero() {
			expired = true
		}
	}
	if expired {
		_ = a.exec("DELETE FROM proxy_state WHERE COALESCE(blocked_until,0)<=? AND COALESCE(retry_at,0)<=?", now.UnixMilli(), now.UnixMilli())
	}
	options, configErr := routing.ResolveOutboundProxy(nil, a.cfg["outbound_proxy"])
	a.configureProxy(options, configErr)
	return nil
}

func (a *App) forgetProxyClients(addresses []routing.ProxyEndpoint) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for key, client := range a.clients {
		if addresses == nil || slices.ContainsFunc(addresses, func(endpoint routing.ProxyEndpoint) bool { return endpoint.URL == key.proxy }) {
			client.CloseIdleConnections()
			delete(a.clients, key)
		}
	}
}

// Publish the validated settings and manual endpoints together. A startup
// configuration error remains visible to callers until the settings are fixed.
func (a *App) configureProxy(options shared.M, configErr error) *managedProxyRuntime {
	manager := &a.proxies
	var endpoints []routing.ProxyEndpoint
	if configErr == nil && shared.Truth(options["enabled"]) && options["source"] == "manual" {
		endpoints = routing.ManualProxyEndpoints(shared.Arr(options["urls"]))
	}
	manager.mu.Lock()
	defer manager.mu.Unlock()
	if manager.probeCancel != nil {
		manager.probeCancel()
	}
	old := manager.current
	manager.current, manager.refreshing = nil, nil
	manager.options, manager.configErr = options, configErr
	manager.generation++
	manager.selected, manager.claimCursor, manager.endpoints = "", 0, nil
	if len(endpoints) > 0 {
		a.setProxyEndpointsLocked(endpoints, true)
	}
	return manager.retireLocked(old)
}

func (a *App) closeOutboundProxies() {
	a.proxies.mu.Lock()
	a.proxies.closing = true
	all := a.proxies.runtimes
	a.proxies.runtimes, a.proxies.current = nil, nil
	a.proxies.mu.Unlock()
	for runtime := range all {
		runtime.stop()
	}
}
