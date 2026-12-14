package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	captchasdk "zcode2api/internal/captcha"
	"zcode2api/internal/fault"
	routing "zcode2api/internal/proxy"
	"zcode2api/internal/shared"
)

type captchaScene struct {
	Value      shared.M
	Expires    time.Time
	Generation uint64
	Loading    chan struct{}
}

type captchaTicket struct {
	param     string
	region    string
	expiresAt time.Time
	session   *captchaRuntimeSession
}

type captchaManager struct {
	mu         sync.Mutex
	generation uint64
	scenes     map[string]captchaScene
	used       map[string]time.Time
	sessions   map[string]*captchaRuntimeSession
	browser    map[string]*claimCaptchaSession
	refreshing map[string]context.CancelFunc
}

// Scene configuration is shared by exit. Tickets have a separate, narrower scope.
func (a *App) captchaSceneKey(ctx context.Context) string {
	return a.origin + "|" + a.zcodeVersion() + "|" + routing.SelectedProxy(ctx)
}

// The claim has already pinned its exit. Recheck the scene after waiting for the browser.
func (a *App) claimCaptchaTicket(parent context.Context, account shared.M, purpose string) (captchaTicket, *fault.Failure) {
	options := shared.Obj(a.configValue("http", "captcha"))
	ctx, cancel := a.operationContext(parent, captchaOperationTimeout(options))
	defer cancel()
	releaseSlot, acquired := a.acquireClaimCaptchaSlot(ctx)
	if !acquired {
		return captchaTicket{}, &fault.Failure{Kind: "server", Code: "captcha_timeout", Message: "等待上游安全验证超时"}
	}
	defer releaseSlot()
	scene, failure := a.captchaScene(ctx, account)
	if failure != nil {
		return captchaTicket{}, failure
	}
	if !shared.Truth(scene["enabled"]) {
		return captchaTicket{}, &fault.Failure{Kind: "risk", Code: "captcha_scene_disabled", Message: "上游要求安全验证，但未提供可用的验证场景"}
	}
	scope, failure := a.captchaScope(ctx, account, purpose, scene)
	if failure != nil {
		return captchaTicket{}, failure
	}
	ticket, failure := a.mintCaptchaTicket(ctx, options, scene, scope)
	if failure != nil {
		return captchaTicket{}, failure
	}
	if failure := a.checkCaptchaScope(ctx, scope); failure != nil {
		return captchaTicket{}, failure
	}
	a.captcha.mu.Lock()
	valid := a.captcha.sessions[scope.key()] == ticket.session
	a.captcha.mu.Unlock()
	if !valid {
		return captchaTicket{}, captchasdk.CaptchaScopeChanged()
	}
	if !time.Now().Add(captchasdk.CaptchaTicketSafetyMargin).Before(ticket.expiresAt) {
		return captchaTicket{}, &fault.Failure{Kind: "risk", Code: "captcha_expired", Message: "验证票据已过期，请重新验证"}
	}
	if failure := a.reserveCaptchaTicket(ticket.param); failure != nil {
		return captchaTicket{}, failure
	}
	return ticket, nil
}

func (a *App) captchaRuntimeParameters(ctx context.Context, options, scene shared.M, scope captchaTicketScope) (shared.M, *captchaRuntimeSession) {
	session := a.captchaSession(scope)
	a.captcha.mu.Lock()
	state := shared.Clone(session.runtimeState)
	a.captcha.mu.Unlock()
	return shared.M{
		"origin": a.origin, "scene_id": scene["sceneId"], "region": scene["region"], "prefix": scene["prefix"],
		"timeout_ms": options["timeout_ms"], "proxy_url": routing.SelectedProxy(ctx),
		"session_key": scope.key(), "state": state, "cookies": a.jar(scope.accountID).header(),
	}, session
}

func (a *App) mintCaptchaTicket(ctx context.Context, options, scene shared.M, scope captchaTicketScope) (ticket captchaTicket, failure *fault.Failure) {
	diagnostic, _ := ctx.Value(claimCaptchaDiagnosticKey{}).(shared.M)
	if diagnostic != nil {
		diagnostic["sdk_stage"] = "admission"
	}
	ctx, finish, gateFailure := a.beginUpstreamRequest(ctx, scope.guard)
	if gateFailure != nil {
		return captchaTicket{}, gateFailure
	}
	defer func() {
		a.prepareProxyFailover(ctx, failure)
		finish(failure)
	}()
	parameters, session := a.captchaRuntimeParameters(ctx, options, scene, scope)
	started := time.Now()
	if diagnostic != nil {
		diagnostic["sdk_stage"] = "runtime"
		diagnostic["sdk_executed"], diagnostic["sdk_initialized"] = nil, nil
		diagnostic["runtime"] = "browser"
	}
	result, err := a.runBrowserCaptcha(ctx, options, parameters)
	defer func() {
		if failure == nil {
			return
		}
		failure.Detail = fault.FailureDetail(failure)
		for from, to := range map[string]string{"stage": "sdk_stage", "code": "sdk_code", "sdk_error_code": "sdk_error_code", "browser_launch_reason": "browser_launch_reason", "fallback_code": "fallback_code"} {
			if value := shared.Str(result[from]); value != "" {
				failure.Detail[to] = fault.BoundedFailureText(value)
			}
		}
		if status := shared.Integer(result["status"]); status >= 100 && status <= 599 {
			failure.Detail["sdk_http_status"] = status
		}
	}()
	// Discard late browser state if this session was invalidated during verification.
	if state := shared.Obj(result["state"]); ctx.Err() == nil && len(state) > 0 && shared.JSONSize(state) <= 16<<10 && a.captchaScopeCurrent(ctx, scope) {
		a.captcha.mu.Lock()
		if a.captcha.sessions[scope.key()] == session {
			session.runtimeState = shared.Clone(state)
		}
		a.captcha.mu.Unlock()
	}
	if diagnostic != nil {
		diagnostic["sdk_executed"] = result["sdk_executed"]
		diagnostic["sdk_initialized"] = result["sdk_initialized"]
		if stage := shared.Str(result["stage"]); stage != "" {
			diagnostic["sdk_stage"] = stage
		}
		if code := shared.Str(result["verify_code"]); code != "" {
			diagnostic["verify_code"] = code
		}
		if result["runtime"] == "native_browser" {
			diagnostic["runtime"] = "native_browser"
		}
		shared.CopyFields(diagnostic, result, "sdk_error_code", "sdk_load_ms", "sdk_init_ms", "sdk_ready_wait_ms", "sdk_prepared_age_ms", "sdk_verify_ms", "request_id", "browser_version", "browser_visibility", "session_reused", "browser_backend", "browser_headless", "browser_path", "browser_display", "browser_webdriver", "browser_origin", "browser_launch_reason", "fallback_code", "slider_attempts", "slider_distance")
	}
	if ctx.Err() != nil {
		return captchaTicket{}, &fault.Failure{Kind: "server", Code: "captcha_timeout", Message: "SDK 验证已取消或超时"}
	}
	if err != nil {
		return captchaTicket{}, &fault.Failure{Kind: "server", Code: "captcha_runtime_error", Message: "上游安全验证运行失败，请检查 Node、验证运行时和网络配置"}
	}
	if !shared.Truth(result["ok"]) {
		switch shared.Str(result["code"]) {
		case "captcha_playwright_missing", "captcha_browser_missing", "captcha_browser_launch_failed", "captcha_display_unavailable", "captcha_native_unsupported":
			return captchaTicket{}, &fault.Failure{Kind: "server", Code: shared.Str(result["code"]), Message: fault.ConciseFailureMessage(&fault.Failure{Code: shared.Str(result["code"])})}
		case "captcha_timeout":
			return captchaTicket{}, &fault.Failure{Kind: "server", Code: "captcha_timeout", Message: "上游安全验证超时或需要人工交互"}
		case "captcha_proxy_unsupported":
			return captchaTicket{}, &fault.Failure{Kind: "server", Code: "captcha_proxy_unsupported", Message: "SDK 验证需要有效的 HTTP/HTTPS 代理"}
		case "proxy_auth_failed":
			return captchaTicket{}, &fault.Failure{Kind: "network", Code: "proxy_auth_failed", Message: "代理认证失败", Retryable: true}
		case "proxy_connection_failed":
			return captchaTicket{}, &fault.Failure{Kind: "network", Code: "proxy_connection_failed", Message: "SDK 代理连接失败", Retryable: true}
		case "captcha_resource_http_error":
			if shared.Integer(result["status"]) == http.StatusTooManyRequests {
				return captchaTicket{}, &fault.Failure{Kind: "rate_limit", Code: "captcha_resource_http_error", Status: http.StatusTooManyRequests, Message: "验证码 SDK 资源请求受限", Retryable: true, RetryAfter: fault.RetryAfter(shared.Str(result["retry_after"]), time.Now())}
			}
			return captchaTicket{}, &fault.Failure{Kind: "server", Code: "captcha_resource_http_error", Status: int(shared.Integer(result["status"])), Message: "验证码 SDK 资源返回 HTTP 错误", Retryable: shared.Integer(result["status"]) >= 500}
		case "captcha_network_error":
			return captchaTicket{}, &fault.Failure{Kind: "network", Code: "captcha_network_error", Message: "验证码 SDK 资源连接失败", Retryable: true}
		case "captcha_interaction_required":
			return captchaTicket{}, &fault.Failure{Kind: "risk", Code: "captcha_interaction_required", Message: "上游要求人工安全验证，请先在官方客户端完成验证", VerifyCode: shared.Str(result["verify_code"])}
		case "captcha_runtime_error", "captcha_sdk_error", "captcha_origin_invalid", "captcha_canceled":
			return captchaTicket{}, &fault.Failure{Kind: "server", Code: "captcha_runtime_error", Message: "验证码运行环境、页面或网络配置不可用"}
		}
		code := shared.Str(result["verify_code"])
		message := "上游安全验证未通过，需要按官方验证流程处理"
		if len(code) == 4 && code[0] == 'F' && code[1] >= '0' && code[1] <= '9' && code[2] >= '0' && code[2] <= '9' && code[3] >= '0' && code[3] <= '9' {
			message += "（" + code + "）"
		}
		return captchaTicket{}, fault.Classify(&fault.Failure{Kind: "risk", Code: "captcha_verification_failed", Message: message, VerifyCode: code})
	}
	param := shared.Str(result["param"])
	if !captchasdk.ValidCaptchaParam(param) {
		return captchaTicket{}, &fault.Failure{Kind: "server", Code: "captcha_invalid_result", Message: "验证码运行时返回了无效票据"}
	}
	// Count from the SDK verification, never from the child process's exit.
	issued := started
	if timestamp := shared.Integer(result["issued_at_ms"]); timestamp >= started.UnixMilli() && timestamp <= time.Now().UnixMilli() {
		issued = started.Add(time.Duration(timestamp-started.UnixMilli()) * time.Millisecond)
	}
	return captchaTicket{param: param, region: shared.Str(scene["region"]), expiresAt: issued.Add(captchasdk.MaxTicketTTL), session: session}, nil
}

const (
	captchaSceneTTL         = 10 * time.Minute
	captchaSceneRefreshLead = 2 * time.Minute
)

func (a *App) captchaScene(ctx context.Context, account shared.M) (shared.M, *fault.Failure) {
	key := a.captchaSceneKey(ctx)
	for {
		a.captcha.mu.Lock()
		if a.captcha.scenes == nil {
			a.captcha.scenes = map[string]captchaScene{}
		}
		entry, cached := a.captcha.scenes[key]
		if entry.Loading != nil {
			a.captcha.mu.Unlock()
			select {
			case <-entry.Loading:
				continue
			case <-ctx.Done():
				return nil, &fault.Failure{Kind: "timeout", Code: "captcha_config_timeout", Message: "等待 SDK 配置已取消或超时", Retryable: true}
			}
		}
		if cached && time.Now().Before(entry.Expires) {
			a.captcha.mu.Unlock()
			if ctx.Value(manualClaimContextKey{}) != true && time.Until(entry.Expires) < captchaSceneRefreshLead {
				a.refreshCaptchaScene(key, routing.SelectedProxy(ctx))
			}
			return entry.Value, nil
		}
		// Bound the scene cache without flushing unrelated exits.
		if !cached && len(a.captcha.scenes) >= 32 {
			oldestKey := ""
			var oldest time.Time
			for candidate, value := range a.captcha.scenes {
				if value.Loading == nil && (oldestKey == "" || value.Expires.Before(oldest)) {
					oldestKey, oldest = candidate, value.Expires
				}
			}
			if oldestKey == "" {
				a.captcha.mu.Unlock()
				return nil, &fault.Failure{Kind: "server", Code: "captcha_capacity_exceeded", Message: "安全验证配置请求过多，请稍后重试"}
			}
			a.invalidateCaptchaSceneLocked(oldestKey)
		}
		if cached {
			a.invalidateCaptchaSceneLocked(key)
		}
		a.captcha.generation++
		entry = captchaScene{Generation: a.captcha.generation, Loading: make(chan struct{})}
		a.captcha.scenes[key] = entry
		a.dropCaptchaSceneSessionsLocked(key)
		a.captcha.mu.Unlock()
		scene, failure := a.fetchCaptchaScene(ctx, account)
		a.captcha.mu.Lock()
		current := a.captcha.scenes[key]
		if current.Generation != entry.Generation {
			failure = &fault.Failure{Kind: "server", Code: "captcha_config_changed", Message: "安全验证配置已更新，请重试", Retryable: true}
		} else if failure != nil {
			delete(a.captcha.scenes, key)
		} else {
			a.captcha.scenes[key] = captchaScene{Value: scene, Expires: time.Now().Add(captchaSceneTTL), Generation: entry.Generation}
		}
		close(entry.Loading)
		a.captcha.mu.Unlock()
		return scene, failure
	}
}

func (a *App) refreshCaptchaScene(key, proxyURL string) {
	a.captcha.mu.Lock()
	entry, exists := a.captcha.scenes[key]
	if a.captcha.refreshing[key] != nil || !exists || entry.Loading != nil || a.ctx.Err() != nil {
		a.captcha.mu.Unlock()
		return
	}
	if a.captcha.refreshing == nil {
		a.captcha.refreshing = map[string]context.CancelFunc{}
	}
	ctx, cancel := context.WithTimeout(routing.PinnedProxyContext(a.ctx, proxyURL), 10*time.Second)
	a.captcha.refreshing[key] = cancel
	a.captcha.mu.Unlock()
	release, retained := a.retainCaptchaProxy(proxyURL)
	a.background(func() {
		defer func() {
			cancel()
			release()
			a.captcha.mu.Lock()
			delete(a.captcha.refreshing, key)
			a.captcha.mu.Unlock()
		}()
		if !retained || ctx.Err() != nil || key != a.captchaSceneKey(ctx) {
			return
		}
		scene, failure := a.fetchCaptchaScene(ctx, nil)
		if failure != nil {
			return
		}
		a.captcha.mu.Lock()
		// Identity prevents a stale refresh from overwriting a replacement after invalidation.
		if current := a.captcha.scenes[key]; ctx.Err() == nil && current.Generation == entry.Generation {
			if shared.JSON(scene) != shared.JSON(current.Value) {
				a.captcha.generation++
				current.Generation = a.captcha.generation
				a.dropCaptchaSceneSessionsLocked(key)
			}
			current.Value, current.Expires = scene, time.Now().Add(captchaSceneTTL)
			a.captcha.scenes[key] = current
		}
		a.captcha.mu.Unlock()
	})
}

func (a *App) fetchCaptchaScene(ctx context.Context, account shared.M) (shared.M, *fault.Failure) {
	configCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	endpoint := "/api/v1/client/configs?app_version=" + a.zcodeVersion() + "&platform=" + url.QueryEscape(clientPlatformID())
	response, err := a.api(configCtx, account, "GET", endpoint, "", nil, nil, nil)
	if err != nil {
		var failure *fault.Failure
		if errors.As(err, &failure) {
			return nil, failure
		}
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, &fault.Failure{Kind: "timeout", Code: "captcha_config_timeout", Message: "SDK 配置获取超时", Retryable: true}
		}
		return nil, &fault.Failure{Kind: "network", Code: "captcha_config_unavailable", Message: "读取上游安全验证配置的网络请求失败", Retryable: true}
	}
	if !response.OK {
		failure := fault.ApiResponseFailure(response)
		// Anonymous config refusals cannot establish account risk, even with business error codes.
		if failure.Kind == "account_risk" {
			failure.Kind, failure.Code, failure.Message = "risk", "captcha_config_risk_blocked", "SDK 配置请求被风控拦截"
		}
		if failure.Kind == "risk" || failure.Kind == "account_risk" || failure.Kind == "rate_limit" || failure.Code == "proxy_auth_failed" {
			return nil, failure
		}
		return nil, &fault.Failure{Kind: "server", Code: "captcha_config_unavailable", Message: fmt.Sprintf("读取上游安全验证配置失败（HTTP %d）", response.Status), Retryable: response.Status >= 500}
	}
	configs := shared.Obj(shared.Obj(response.JSON["data"])["configs"])
	scene := shared.M{}
	shared.CopyFields(scene, shared.Obj(configs["captcha"]), "enabled", "region", "sceneId", "prefix")
	if _, ok := scene["enabled"].(bool); !ok {
		return nil, &fault.Failure{Kind: "server", Code: "captcha_config_invalid", Message: "上游没有返回有效的安全验证配置"}
	}
	if shared.Truth(scene["enabled"]) {
		region := shared.Str(scene["region"])
		if (region != "cn" && region != "sgp") || strings.TrimSpace(shared.Str(scene["sceneId"])) == "" || strings.TrimSpace(shared.Str(scene["prefix"])) == "" {
			return nil, &fault.Failure{Kind: "server", Code: "captcha_config_invalid", Message: "上游安全验证场景或地域配置不完整"}
		}
	}
	return scene, nil
}

// A claim without a ticket can invalidate a cached disabled scene.
func (a *App) prepareCaptchaChallenge(ctx context.Context) {
	key := a.captchaSceneKey(ctx)
	a.captcha.mu.Lock()
	defer a.captcha.mu.Unlock()
	if entry, exists := a.captcha.scenes[key]; exists && entry.Loading == nil && !shared.Truth(entry.Value["enabled"]) {
		a.invalidateCaptchaSceneLocked(key)
	}
}

func (a *App) invalidateCaptchaScene(key string) {
	a.captcha.mu.Lock()
	defer a.captcha.mu.Unlock()
	a.invalidateCaptchaSceneLocked(key)
}

func (a *App) invalidateCaptchaSceneLocked(key string) {
	delete(a.captcha.scenes, key)
	a.dropCaptchaSceneSessionsLocked(key)
	if cancel := a.captcha.refreshing[key]; cancel != nil {
		cancel()
	}
}

func (a *App) resetCaptchaCache() {
	a.closeClaimBrowser()
	a.captcha.mu.Lock()
	defer a.captcha.mu.Unlock()
	for _, cancel := range a.captcha.refreshing {
		cancel()
	}
	clear(a.captcha.sessions)
	clear(a.captcha.scenes)
}
