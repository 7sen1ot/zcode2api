package server

import (
	"context"
	"time"

	captchasdk "zcode2api/internal/captcha"
	"zcode2api/internal/fault"
	routing "zcode2api/internal/proxy"
	"zcode2api/internal/shared"
)

// Retain the current runtime so subscription refreshes cannot stop a proxy still in use.
func (a *App) retainCaptchaProxy(proxyURL string) (func(), bool) {
	a.proxies.mu.Lock()
	defer a.proxies.mu.Unlock()
	if a.proxies.closing {
		return func() {}, false
	}
	for runtime := range a.proxies.runtimes {
		for _, endpoint := range runtime.endpoints {
			if endpoint.URL == proxyURL {
				if !runtime.alive() {
					return func() {}, false
				}
				runtime.references++
				return func() { a.releaseManagedProxy(runtime) }, true
			}
		}
	}
	return func() {}, true
}

type captchaTicketScope struct {
	sceneKey, accountID, accountVersion, purpose string
	accountDevice                                string
	generation                                   uint64
	guard                                        upstreamRequestScope
	route                                        routing.ProxySelection
	pooled                                       bool
}

func (s captchaTicketScope) key() string {
	return shared.JSONHash([]any{s.sceneKey, s.accountID, s.accountVersion, s.purpose, s.generation, s.pooled, s.route.Generation, s.route.Identity})
}

func (s captchaTicketScope) matchesCooldown(key string) bool {
	return key != "" && (key == s.guard.account || key == s.guard.exit || key == s.guard.device || key == s.guard.verification || key == s.accountDevice)
}

// Only browser session data is cached. Each claim obtains its own ticket.
type captchaRuntimeSession struct {
	key          string
	scope        captchaTicketScope
	runtimeState shared.M
	lastUsed     time.Time
}

func validateCaptchaRequestToken(ticket captchaTicket, account shared.M, token string) *fault.Failure {
	if ticket.session != nil && ticket.session.scope.accountVersion != captchasdk.CaptchaCredentialVersion(account, token) {
		return captchasdk.CaptchaScopeChanged()
	}
	return nil
}

func (a *App) captchaScope(ctx context.Context, account shared.M, purpose string, scene shared.M) (captchaTicketScope, *fault.Failure) {
	switch purpose {
	case captchasdk.CaptchaPurposeClaim, captchasdk.CaptchaPurposeBatchClaim, captchasdk.CaptchaPurposeScheduledClaim:
	default:
		return captchaTicketScope{}, captchasdk.CaptchaScopeChanged()
	}
	if shared.Str(account["id"]) == "" {
		return captchaTicketScope{}, captchasdk.CaptchaScopeChanged()
	}
	token, failure := a.decodeInferenceJWT(shared.Str(account["enc_tokens"]))
	if failure != nil {
		return captchaTicketScope{}, failure
	}
	base := a.upstreamScope(ctx, account, a.origin, true)
	scope := captchaTicketScope{
		sceneKey: a.captchaSceneKey(ctx), accountID: shared.Str(account["id"]), purpose: purpose,
		accountVersion: captchasdk.CaptchaCredentialVersion(account, token),
		guard:          a.captchaRequestScope(base, scene), accountDevice: base.device,
	}
	scope.route, scope.pooled = ctx.Value(routing.ProxySelectionKey{}).(routing.ProxySelection)
	a.captcha.mu.Lock()
	current := a.captcha.scenes[scope.sceneKey]
	scope.generation = current.Generation
	valid := current.Generation != 0 && current.Loading == nil && sameOptions(current.Value, scene)
	a.captcha.mu.Unlock()
	if !valid {
		return captchaTicketScope{}, captchasdk.CaptchaScopeChanged()
	}
	return scope, a.checkCaptchaScope(ctx, scope)
}

func (a *App) captchaScopeCurrent(ctx context.Context, scope captchaTicketScope) bool {
	return a.checkCaptchaScope(ctx, scope) == nil
}

func (a *App) checkCaptchaScope(ctx context.Context, scope captchaTicketScope) *fault.Failure {
	account, token, failure := a.currentAccountCredential(ctx, scope.accountID, false)
	if failure != nil {
		return failure
	}
	route, pooled := ctx.Value(routing.ProxySelectionKey{}).(routing.ProxySelection)
	if pooled != scope.pooled || route != scope.route || scope.sceneKey != a.captchaSceneKey(ctx) || scope.accountVersion != captchasdk.CaptchaCredentialVersion(account, token) {
		return captchasdk.CaptchaScopeChanged()
	}
	a.captcha.mu.Lock()
	scene := a.captcha.scenes[scope.sceneKey]
	valid := scene.Generation == scope.generation && scene.Loading == nil && shared.Truth(scene.Value["enabled"]) && time.Now().Before(scene.Expires)
	a.captcha.mu.Unlock()
	if !valid {
		return captchasdk.CaptchaScopeChanged()
	}
	return nil
}

func (a *App) captchaSession(scope captchaTicketScope) *captchaRuntimeSession {
	key := scope.key()
	a.captcha.mu.Lock()
	defer a.captcha.mu.Unlock()
	if a.captcha.sessions == nil {
		a.captcha.sessions = map[string]*captchaRuntimeSession{}
	}
	sessions := a.captcha.sessions
	if session := sessions[key]; session != nil {
		session.lastUsed = time.Now()
		return session
	}
	for candidate, session := range sessions {
		if session.scope.accountID == scope.accountID && session.scope.accountVersion != scope.accountVersion {
			delete(sessions, candidate)
		}
	}
	if len(sessions) >= captchasdk.MaxCaptchaSessions {
		oldest := ""
		for candidate, session := range sessions {
			if oldest == "" || session.lastUsed.Before(sessions[oldest].lastUsed) {
				oldest = candidate
			}
		}
		delete(sessions, oldest)
	}
	session := &captchaRuntimeSession{key: key, scope: scope, lastUsed: time.Now()}
	sessions[key] = session
	return session
}

func (a *App) dropCaptchaSceneSessionsLocked(sceneKey string) {
	for key, session := range a.captcha.sessions {
		if session.scope.sceneKey == sceneKey {
			delete(a.captcha.sessions, key)
		}
	}
}

func (a *App) rejectCaptchaTicket(ticket captchaTicket) {
	if ticket.session == nil {
		return
	}
	a.captcha.mu.Lock()
	defer a.captcha.mu.Unlock()
	key := ticket.session.key
	if a.captcha.sessions[key] == ticket.session {
		delete(a.captcha.sessions, key)
	}
}

func (a *App) invalidateCaptchaSessions(cooldownKey string) {
	a.captcha.mu.Lock()
	defer a.captcha.mu.Unlock()
	for key, session := range a.captcha.sessions {
		if session.scope.matchesCooldown(cooldownKey) {
			delete(a.captcha.sessions, key)
		}
	}
}

func (a *App) captchaScopeCooling(scope captchaTicketScope) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, key := range []string{scope.guard.account, scope.guard.exit, scope.guard.device, scope.guard.verification, scope.accountDevice} {
		if key != "" && a.upstreamCooldowns[key] != nil {
			return true
		}
	}
	return false
}
