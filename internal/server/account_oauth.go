package server

import (
	"context"
	"fmt"
	"math"
	"net/url"
	"time"

	accountdata "zcode2api/internal/account"
	"zcode2api/internal/fault"
	"zcode2api/internal/shared"
)

// Keep the local flow ID and requested provider stable across both recovery steps.
func oauthStep(r shared.M) string {
	if shared.Str(r["upstream_flow_id"]) == "" {
		return "login"
	}
	if shared.Str(r["link_subject_hash"]) == "" {
		return "link_cn"
	}
	return "retry_bigmodel"
}

func publicFlow(r shared.M) shared.M {
	return shared.M{
		"ok": true, "flow_id": r["flow_id"], "status": r["status"], "error": r["error"],
		"account_id": r["account_id"], "result": shared.Parse(r["result_json"], nil),
		"authorize_url": r["authorize_url"], "expires_at": r["expires_at"],
		"provider": r["provider"], "target_id": r["account_rowid"], "step": oauthStep(r),
	}
}

func oauthRedirectKey(provider string) string {
	if provider == "bigmodel" {
		return "redirect"
	}
	return "redirect_uri"
}

func (a *App) startOAuth(ctx context.Context, provider, target string, force bool) (shared.M, error) {
	if !accountdata.ValidLoginProvider(provider) {
		return nil, fmt.Errorf("provider 须为 zai_cn、zai 或 bigmodel")
	}
	if target != "" {
		r, err := a.readAccount(ctx, target)
		if err != nil {
			return nil, err
		}
		if r == nil || a.accountLoginProvider(r) != provider {
			return nil, fmt.Errorf("账号不存在或授权平台不匹配")
		}
		a.mu.Lock()
		if a.flowLocks["start:"+target] {
			a.mu.Unlock()
			return shared.M{"ok": false, "error": "正在准备授权流程"}, nil
		}
		a.flowLocks["start:"+target] = true
		last := a.reauth[target]
		a.mu.Unlock()
		defer func() { a.mu.Lock(); delete(a.flowLocks, "start:"+target); a.mu.Unlock() }()
		pending, err := a.queryRow(ctx, "SELECT * FROM oauth_flows WHERE account_rowid=? AND status='pending' AND expires_at>?", target, shared.NowMS())
		if err != nil {
			return nil, err
		}
		if pending != nil {
			return shared.Merge(publicFlow(pending), shared.M{"reused": true}), nil
		}
		if !force && last > 0 && shared.NowMS()-last < 30*60000 {
			return nil, nil
		}
		a.mu.Lock()
		a.reauth[target] = shared.NowMS()
		a.mu.Unlock()
	}
	init, err := a.initOAuth(ctx, provider)
	if err != nil {
		return nil, err
	}
	now := shared.NowMS()
	err = a.exec("INSERT INTO oauth_flows(flow_id,account_rowid,provider,poll_token_enc,authorize_url,status,created_at,expires_at,poll_interval_sec,updated_at) VALUES(?,?,?,?,?,'pending',?,?,?,?)", init.id, shared.Nullable(target), provider, init.encryptedToken, init.authorizeURL, now, init.expires, init.interval, now)
	if err != nil {
		return nil, err
	}
	a.watchOAuth(init.id)
	return shared.M{"ok": true, "reused": false, "flow_id": init.id, "authorize_url": init.authorizeURL, "expires_at": init.expires, "provider": provider, "step": "login"}, nil
}

type oauthInit struct {
	id, encryptedToken, authorizeURL string
	expires                         int64
	interval                        float64
}

func (a *App) initOAuth(ctx context.Context, provider string) (*oauthInit, error) {
	token := shared.Random(32)
	res, e := a.api(ctx, nil, "POST", "/api/v1/oauth/cli/init", token, shared.M{"provider": provider}, nil, nil)
	if e != nil {
		return nil, e
	}
	if !res.OK || !shared.CodeIs(res.JSON["code"], 0) {
		return nil, fault.ApiFailure(res, "授权初始化失败")
	}
	d := shared.Obj(res.JSON["data"])
	id := shared.Str(d["flow_id"])
	authorizeURL := shared.Str(d["authorize_url"])
	u, e := url.Parse(authorizeURL)
	if id == "" || e != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.Query().Get("state") == "" {
		return nil, fmt.Errorf("授权初始化响应无效")
	}
	expires := shared.Integer(d["expires_at"]) * 1000
	interval := shared.Num(d["poll_interval_sec"])
	if !shared.IntegerInRange(d["expires_at"], 1, 9007199254740) || math.IsNaN(interval) || math.IsInf(interval, 0) || expires <= shared.NowMS() || interval < 1 || interval*1000 >= float64(expires-shared.NowMS()) {
		return nil, fmt.Errorf("授权初始化响应的有效期或轮询间隔无效")
	}
	if provider == "bigmodel" || provider == "zai_cn" {
		// Match ZCode's desktop polling bridge. Only Z.ai CN needs an explicit
		// provider on the bridge; the authorization site and state come from init.
		bridge := a.origin + "/app/oauth/login?redirect=" + url.QueryEscape("zcode://oauth/callback") + "&app_version=" + url.QueryEscape(a.zcodeVersion())
		if provider == "zai_cn" {
			bridge += "&provider=zai_cn"
		}
		query := u.Query()
		query.Set(oauthRedirectKey(provider), bridge)
		u.RawQuery = query.Encode()
		authorizeURL = u.String()
	}
	enc, e := accountdata.Encrypt(token, a.secret)
	if e != nil {
		return nil, e
	}
	return &oauthInit{id: id, encryptedToken: enc, authorizeURL: authorizeURL, expires: expires, interval: interval}, nil
}

func (a *App) advanceBigModelOAuth(ctx context.Context, id, subject string) error {
	provider, status := "zai_cn", "pending"
	var subjectHash any
	if subject != "" {
		provider, status = "bigmodel", "exchanging"
		subjectHash = shared.Hash(subject)
	}
	next, err := a.initOAuth(ctx, provider)
	if err != nil {
		return err
	}
	// Replace the spent poll token and URL together. A concurrent cancellation wins.
	return a.exec(`UPDATE oauth_flows SET upstream_flow_id=?,link_subject_hash=?,poll_token_enc=?,
		authorize_url=?,expires_at=?,poll_interval_sec=?,status='pending',error=NULL,updated_at=?
		WHERE flow_id=? AND provider='bigmodel' AND status=?`,
		next.id, subjectHash, next.encryptedToken, next.authorizeURL, next.expires, next.interval, shared.NowMS(), id, status)
}

func (a *App) restoreOAuth(flows []any) {
	for _, v := range flows {
		r := shared.Obj(v)
		id := shared.Str(r["flow_id"])
		if shared.Str(r["status"]) == "exchanging" {
			_ = a.exec("UPDATE oauth_flows SET status='failed',poll_token_enc='',error=?,updated_at=? WHERE flow_id=?", "服务在令牌处理中断，请重新授权", shared.NowMS(), id)
		} else {
			a.watchOAuth(id)
		}
	}
}

func (a *App) watchOAuth(id string) {
	a.mu.Lock()
	if a.flowLocks[id] {
		a.mu.Unlock()
		return
	}
	a.flowLocks[id] = true
	a.mu.Unlock()
	a.background(func() {
		defer func() { a.mu.Lock(); delete(a.flowLocks, id); a.mu.Unlock() }()
		for {
			r, err := a.queryRow(a.ctx, "SELECT * FROM oauth_flows WHERE flow_id=?", id)
			if err != nil {
				// Only a successful read can tell us the flow has ended.
				if shared.Pause(a.ctx, 3*time.Second) != nil {
					return
				}
				continue
			}
			if r == nil || shared.Str(r["status"]) != "pending" {
				return
			}
			if shared.Integer(r["expires_at"]) <= shared.NowMS() {
				_ = a.exec("UPDATE oauth_flows SET status='expired',poll_token_enc='',error=?,updated_at=? WHERE flow_id=? AND status='pending'", "授权流程已过期", shared.NowMS(), id)
				return
			}
			if shared.Pause(a.ctx, time.Duration(max(1, shared.Num(r["poll_interval_sec"]))*float64(time.Second))) != nil {
				return
			}
			if shared.Integer(r["expires_at"]) <= shared.NowMS() {
				continue
			}
			token, e := accountdata.Decrypt(shared.Str(r["poll_token_enc"]), a.secret)
			if e != nil {
				_ = a.exec("UPDATE oauth_flows SET status='failed',poll_token_enc='',error=?,updated_at=? WHERE flow_id=? AND status='pending'", "无法恢复授权流程", shared.NowMS(), id)
				return
			}
			upstreamID := shared.Str(shared.First(r["upstream_flow_id"], id))
			res, e := a.api(a.ctx, nil, "GET", "/api/v1/oauth/cli/poll/"+url.PathEscape(upstreamID), token, nil, nil, nil)
			// Expiry while waiting for the network is still an expired flow,
			// not an unexplained HTTP 400 or a late credential update.
			if shared.Integer(r["expires_at"]) <= shared.NowMS() {
				continue
			}
			if e != nil {
				_ = a.exec("UPDATE oauth_flows SET error=?,updated_at=? WHERE flow_id=? AND status='pending'", "轮询暂时失败: "+e.Error(), shared.NowMS(), id)
				continue
			}
			if res.Status >= 400 && res.Status < 500 && res.Status != 408 && res.Status != 429 {
				message := fmt.Sprintf("授权失败 HTTP %d", res.Status)
				if shared.Str(r["provider"]) == "bigmodel" && res.Status == 400 && shared.CodeIs(res.JSON["code"], 3004) {
					if oauthStep(r) == "login" && a.advanceBigModelOAuth(a.ctx, id, "") == nil {
						continue
					}
					message = "授权流程已失效（HTTP 400，3004）。请用同一手机号在 https://zcode.z.ai/cn 完成登录和授权，再重新发起旧版授权。"
				}
				_ = a.exec("UPDATE oauth_flows SET status='failed',poll_token_enc='',error=?,updated_at=? WHERE flow_id=? AND status='pending'", message, shared.NowMS(), id)
				return
			}
			if !res.OK {
				continue
			}
			if !shared.CodeIs(res.JSON["code"], 0) {
				_ = a.exec("UPDATE oauth_flows SET status='failed',poll_token_enc='',error=?,updated_at=? WHERE flow_id=? AND status='pending'", "授权状态查询被上游拒绝，请重新授权", shared.NowMS(), id)
				return
			}
			d := shared.Obj(res.JSON["data"])
			state := shared.Str(d["status"])
			if state == "failed" || state == "expired" {
				_ = a.exec("UPDATE oauth_flows SET status=?,poll_token_enc='',error=?,updated_at=? WHERE flow_id=? AND status='pending'", state, "授权失败", shared.NowMS(), id)
				return
			}
			if state == "pending" {
				continue
			}
			if state != "ready" {
				_ = a.exec("UPDATE oauth_flows SET status='failed',poll_token_enc='',error=?,updated_at=? WHERE flow_id=? AND status='pending'", "授权状态响应无效，请重新授权", shared.NowMS(), id)
				return
			}
			result, e := a.db.Exec("UPDATE oauth_flows SET status='exchanging',updated_at=? WHERE flow_id=? AND status='pending'", shared.NowMS(), id)
			if e != nil {
				return
			}
			n, _ := result.RowsAffected()
			if n == 0 {
				return
			}
			completed, e := a.completeOAuth(a.ctx, r, d)
			if e != nil {
				_ = a.exec("UPDATE oauth_flows SET status='failed',poll_token_enc='',error=?,updated_at=? WHERE flow_id=?", e.Error(), shared.NowMS(), id)
			} else if oauthStep(r) == "link_cn" {
				continue
			} else {
				_ = a.exec("UPDATE oauth_flows SET status='done',poll_token_enc='',error=NULL,account_id=?,result_json=?,updated_at=? WHERE flow_id=?", completed["id"], shared.JSON(completed), shared.NowMS(), id)
			}
			return
		}
	})
}

func (a *App) completeOAuth(ctx context.Context, flow, data shared.M) (shared.M, error) {
	provider := shared.Str(flow["provider"])
	if oauthStep(flow) == "link_cn" {
		provider = "zai_cn"
	}
	if !accountdata.ValidLoginProvider(provider) {
		return nil, fmt.Errorf("授权登录渠道无效")
	}
	if !shared.Truth(data["token"]) {
		if !shared.Truth(data["code"]) || !shared.Truth(data["state"]) {
			return nil, fmt.Errorf("授权响应缺少 ZCode token 或有效的授权码")
		}
		u, err := url.Parse(shared.Str(flow["authorize_url"]))
		if err != nil || u.Query().Get("state") != shared.Str(data["state"]) {
			return nil, fmt.Errorf("授权响应与当前流程不匹配，请重新授权")
		}
		redirect := u.Query().Get(oauthRedirectKey(provider))
		if redirect == "" {
			return nil, fmt.Errorf("授权流程缺少回调地址，请重新授权")
		}
		res, e := a.api(ctx, nil, "POST", "/api/v1/oauth/token", "", shared.M{"provider": provider, "code": data["code"], "redirect_uri": redirect, "state": data["state"]}, nil, nil)
		if e != nil {
			return nil, e
		}
		if !res.OK || !shared.CodeIs(res.JSON["code"], 0) {
			return nil, fault.ApiFailure(res, "令牌交换失败")
		}
		data = shared.Obj(res.JSON["data"])
	}
	profile := shared.Obj(data["user"])
	if provider != "bigmodel" && !shared.Truth(profile["user_id"]) {
		return nil, fmt.Errorf("授权响应缺少 ZCode 用户身份")
	}
	tokens, identity, err := accountdata.NewLoginTokens(provider, shared.Str(data["token"]), profile)
	if err != nil {
		return nil, err
	}
	switch oauthStep(flow) {
	case "link_cn":
		// ZCode performs the link during CN sign-in. Never save this intermediate session.
		if target := shared.Str(flow["account_rowid"]); target != "" {
			account, err := a.readAccount(ctx, target)
			if err != nil {
				return nil, err
			}
			if account == nil || shared.Str(account["customer_id"]) != identity || a.accountLoginProvider(account) != "bigmodel" {
				return nil, fmt.Errorf("国内授权身份与原 BigModel 账号不一致，未更新凭据")
			}
		}
		if err := a.advanceBigModelOAuth(ctx, shared.Str(flow["flow_id"]), identity); err != nil {
			return nil, fmt.Errorf("国内授权已完成，无法发起旧版登录，请重新授权：%w", err)
		}
		return nil, nil
	case "retry_bigmodel":
		if shared.Hash(identity) != shared.Str(flow["link_subject_hash"]) {
			return nil, fmt.Errorf("BigModel 与国内授权返回的 ZCode 身份不同，未保存账号。请确认两次使用同一手机号")
		}
	}
	var expiry any
	if provider == "bigmodel" {
		d := shared.Obj(data["bigmodel"])
		access := shared.First(shared.Nullable(d["access_token"]), shared.Nullable(d["accessToken"]), shared.Nullable(data["access_token"]), shared.Nullable(data["accessToken"]))
		if !shared.Truth(access) {
			return nil, fmt.Errorf("授权响应缺少 BigModel 业务令牌")
		}
		tokens["provider_access_token"], tokens["provider_access_kind"], tokens["business_token"] = access, "business", access
		tokens["refresh_token"] = shared.First(shared.Nullable(d["refresh_token"]), shared.Nullable(d["refreshToken"]))
		tokens["business_customer_id"] = shared.Nullable(d["customer_id"])
		expiry = accountdata.OptionalExpiry(accountdata.JwtExpiresAt(shared.Str(access)))
	} else {
		d := shared.Obj(data["zai"])
		access := shared.First(shared.Nullable(d["access_token"]), shared.Nullable(d["accessToken"]))
		if !shared.Truth(access) {
			return nil, fmt.Errorf("授权响应缺少当前渠道的 OAuth 令牌")
		}
		tokens["provider_access_token"], tokens["provider_access_kind"] = access, "oauth"
		tokens["refresh_token"] = shared.First(shared.Nullable(d["refresh_token"]), shared.Nullable(d["refreshToken"]))
		accountdata.AttachLinkedBigModel(tokens, identity, shared.Obj(data["bigmodel"]))
		if provider == "zai" {
			// Start Plan needs only the main JWT. Retain the raw OAuth token and
			// exchange lazily when a business endpoint is actually requested.
			tokens["oauth_access"] = access
		} else {
			// CN access tokens must never be submitted to the global Z.ai login API.
			expiry = accountdata.OptionalExpiry(accountdata.JwtExpiresAt(shared.Str(tokens["business_token"])))
		}
	}
	account, updated, err := a.saveLoginAccount(shared.Str(flow["account_rowid"]), identity, shared.M{"label": "OAuth-" + provider + "-" + identity[max(0, len(identity)-4):], "source": "oauth", "business_token_expires_at": expiry}, tokens)
	if err != nil {
		return nil, err
	}
	verified := a.verifyImportedAccount(ctx, account)
	a.mu.Lock()
	delete(a.reauth, shared.Str(account["id"]))
	a.mu.Unlock()
	return shared.M{"id": account["id"], "updated": updated, "verified": verified["ok"], "status": verified["status"], "reason": verified["reason"]}, nil
}

func (a *App) pendingFlows(ctx context.Context) ([]any, error) {
	rows, err := a.queryRows(ctx, "SELECT * FROM oauth_flows WHERE status='pending' AND expires_at>? ORDER BY created_at DESC", shared.NowMS())
	for i, v := range rows {
		rows[i] = publicFlow(shared.Obj(v))
	}
	return rows, err
}
