package server

import (
	"errors"
	"fmt"
	"maps"
	"net/http"
	"strconv"
	"strings"
	"time"

	accountdata "zcode2api/internal/account"
	captchasdk "zcode2api/internal/captcha"
	settings "zcode2api/internal/config"
	"zcode2api/internal/fault"
	routing "zcode2api/internal/proxy"
	"zcode2api/internal/shared"
)

func (a *App) AdminHandler() http.Handler {
	files := newWebHandler(a.web)
	return a.guard(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if a.health(w, r, "web") {
			return
		}
		if !strings.HasPrefix(r.URL.Path, "/api/") {
			files.ServeHTTP(w, r)
			return
		}
		keyAPI := r.URL.Path == "/api/keys" || strings.HasPrefix(r.URL.Path, "/api/keys/")
		if keyAPI || strings.HasPrefix(r.URL.Path, "/api/auth/") {
			w.Header().Set("Cache-Control", "no-store")
		}
		login := r.URL.Path == "/api/auth/login" && r.Method == "POST"
		if !login {
			var token string
			if r.Method == "POST" && (keyAPI || r.URL.Path == "/api/settings/update/install") {
				token = adminBearer(r)
			} else {
				token = adminSessionToken(r)
			}
			authorized, err := a.adminAuth(r.Context(), token)
			if err != nil {
				if r.Context().Err() != nil {
					return
				}
				a.log.Printf("check admin session: %v", err)
				writeJSON(w, http.StatusServiceUnavailable, shared.M{"ok": false, "error": "暂时无法验证登录状态，请重试"})
				return
			}
			if !authorized {
				writeJSON(w, 401, shared.M{"ok": false, "error": "未登录或会话过期"})
				return
			}
		}
		b := shared.M{}
		if r.Method == "POST" || r.Method == "PUT" || r.Method == "PATCH" {
			var e error
			if r.Method == "POST" && r.URL.Path == "/api/accounts/import" {
				b, e = readAccountImportBody(w, r)
			} else {
				b, e = readBody(w, r)
			}
			if e != nil {
				f := e.(*fault.Failure)
				writeJSON(w, f.Status, shared.M{"ok": false, "error": f.Message})
				return
			}
		}
		if login {
			if !a.password(b["password"]) {
				writeJSON(w, 401, shared.M{"ok": false, "error": "密码错误"})
				return
			}
			token, expiresAt, err := a.newAdminSession(r.Context())
			if err != nil {
				a.log.Printf("create admin session: %v", err)
				writeJSON(w, http.StatusServiceUnavailable, shared.M{"ok": false, "error": "暂时无法保存登录状态，请重试"})
				return
			}
			writeJSON(w, 200, shared.M{"ok": true, "token": token, "expires_at": expiresAt})
			return
		}
		if r.URL.Path == "/api/claims/discover" || r.URL.Path == "/api/claims/verification" || r.URL.Path == "/api/accounts/export" || r.URL.Path == "/api/accounts/import" || strings.HasPrefix(r.URL.Path, "/api/accounts/registration") || r.URL.Path == "/api/accounts/import-registration" || strings.HasPrefix(r.URL.Path, "/api/settings/update") {
			w.Header().Set("Cache-Control", "no-store")
		}
		result, status, e := a.adminRoute(r, b)
		if r.Context().Err() != nil {
			return
		}
		if e != nil {
			a.log.Printf("admin %s: %v", r.URL.Path, e)
			status, body := http.StatusBadGateway, shared.M{"ok": false, "error": e.Error()}
			var failure *fault.Failure
			if errors.As(e, &failure) {
				fault.Classify(failure)
				body["error"], body["code"], body["failure_kind"] = fault.ConciseFailureMessage(failure), failure.Code, failure.Kind
				body["error_reason"], body["error_detail"] = fault.FailureReason(failure), fault.FailureDetail(failure)
				if failure.Kind == "rate_limit" {
					status = http.StatusTooManyRequests
				} else if failure.LocalOnly && failure.Kind == "storage" {
					status = http.StatusServiceUnavailable
				}
				if failure.RetryAfter > 0 {
					body["retry_after_ms"] = failure.RetryAfter.Milliseconds()
					w.Header().Set("Retry-After", fmt.Sprint(fault.RetryAfterSeconds(failure.RetryAfter)))
				}
			}
			writeJSON(w, status, body)
			return
		}
		writeJSON(w, status, result)
	}))
}

func limitQuery(r *http.Request, d, maxN int) int {
	n := int(shared.Integer(r.URL.Query().Get("limit")))
	if n <= 0 {
		n = d
	}
	return min(maxN, n)
}

func adminError(status int, message string) (any, int, error) {
	return shared.M{"ok": false, "error": message}, status, nil
}

func adminWriteResult(value any, err error) (any, int, error) {
	var failure *fault.Failure
	if errors.As(err, &failure) {
		return adminError(failure.Status, failure.Message)
	}
	return value, http.StatusOK, err
}

func (a *App) adminRoute(r *http.Request, b shared.M) (any, int, error) {
	p, method := r.URL.Path, r.Method
	ctx := r.Context()
	ok := shared.M{"ok": true}
	wrap := func(v any, e error) (any, int, error) { return v, 200, e }
	switch method + " " + p {
	case "POST /api/auth/logout":
		_, err := a.db.ExecContext(ctx, "DELETE FROM admin_sessions WHERE token_hash=?", shared.Hash(adminSessionToken(r)))
		return wrap(ok, err)
	case "GET /api/runtime-info":
		cfg := a.config()
		return shared.M{"web_port": a.webPort, "gateway_port": a.gatewayPort, "host": cfg["host"], "app_version": cfg["zcode_app_version"], "version": a.version, "inference_driver": settings.InferenceDriver, "backend": "go", "poll_interval_sec": cfg["poll_interval_sec"], "account_operation_concurrency": settings.AccountOperationConcurrency}, 200, nil
	case "GET /api/accounts":
		query := r.URL.Query()
		switch query.Get("view") {
		case "claims":
			refresh := query.Get("refresh_names") == "1"
			rows, err := a.queryRows(ctx, "SELECT id,label,customer_id,family,proxy_url,enc_tokens,status,device_mid FROM accounts ORDER BY created_at,id")
			if err != nil {
				return wrap(nil, err)
			}
			if refresh {
				a.addPlatformNames(ctx, rows)
			}
			accounts := make([]any, 0, len(rows))
			for _, value := range rows {
				account := shared.Obj(value)
				if !refresh {
					account["platform_name"] = a.cachedPlatformName(account)
				}
				accounts = append(accounts, shared.M{"id": account["id"], "label": account["label"], "customer_id": account["customer_id"], "platform_name": account["platform_name"]})
			}
			return accounts, 200, nil
		case "groups":
			return wrap(a.queryRows(ctx, "SELECT id,label,customer_id,family,group_id,status FROM accounts ORDER BY created_at,id"))
		}
		summary, err := a.summary(ctx)
		return wrap(shared.Arr(summary["accounts"]), err)
	case "POST /api/accounts/import-local":
		return wrap(a.importLocal(ctx, b))
	case "POST /api/accounts/export":
		return a.exportAccounts(b)
	case "POST /api/accounts/import":
		return a.importAccountData(ctx, b["data"], b["group_id"], "file")
	case "POST /api/accounts/import-registration":
		return a.importRegistrationFiles(ctx, b)
	case "POST /api/accounts/registration":
		return a.startRegistration(b)
	case "GET /api/accounts/registration":
		query := r.URL.Query()
		offset, _ := strconv.Atoi(query.Get("after"))
		return a.registrationStatus(query.Get("task"), offset), 200, nil
	case "POST /api/accounts/registration/cancel":
		return a.cancelRegistration(), 200, nil
	case "POST /api/accounts/oauth/start":
		provider := shared.Str(shared.Fallback(b["provider"], "bigmodel"))
		if !accountdata.ValidLoginProvider(provider) {
			return adminError(400, "provider 须为 zai_cn、zai 或 bigmodel")
		}
		if shared.Truth(b["account_id"]) {
			target, err := a.readAccount(ctx, shared.Str(b["account_id"]))
			if err != nil {
				return wrap(nil, err)
			}
			if target == nil || a.accountLoginProvider(target) != provider {
				return adminError(400, "账号不存在或授权平台不匹配")
			}
		}
		return wrap(a.startOAuth(ctx, provider, shared.Str(b["account_id"]), true))
	case "GET /api/accounts/oauth/pending":
		return wrap(a.pendingFlows(ctx))
	case "GET /api/accounts/oauth/watch":
		notified, err := a.queryRows(ctx, "SELECT * FROM oauth_flows WHERE status IN ('done','failed','expired') AND noticed_at IS NULL AND updated_at>=? ORDER BY updated_at DESC LIMIT 20", shared.NowMS()-15*60000)
		if err != nil {
			return wrap(nil, err)
		}
		for i, v := range notified {
			notified[i] = publicFlow(shared.Obj(v))
		}
		if r.URL.Query().Get("view") == "notified" {
			a.mu.Lock()
			watching := len(a.flowLocks) != 0
			a.mu.Unlock()
			return shared.M{"notified": notified, "watching": watching}, 200, nil
		}
		pending, err := a.pendingFlows(ctx)
		return wrap(shared.M{"pending": pending, "notified": notified}, err)
	case "POST /api/accounts/oauth/ack":
		ids := shared.Arr(b["flow_ids"])
		args := []any{shared.NowMS()}
		for _, v := range ids {
			if len(args) > 50 {
				break
			}
			if id, ok := v.(string); ok && id != "" {
				args = append(args, id)
			}
		}
		if len(args) == 1 {
			return shared.M{"ok": true, "acked": 0}, 200, nil
		}
		placeholders := strings.TrimSuffix(strings.Repeat("?,", len(args)-1), ",")
		result, err := a.db.ExecContext(ctx, "UPDATE oauth_flows SET noticed_at=? WHERE noticed_at IS NULL AND flow_id IN ("+placeholders+")", args...)
		if err != nil {
			a.log.Printf("保存授权通知状态失败: %v", err)
			return adminError(503, "暂时无法确认授权通知")
		}
		n, err := result.RowsAffected()
		return wrap(shared.M{"ok": true, "acked": n}, err)
	case "GET /api/dashboard":
		return a.dashboard(r)
	case "GET /api/claims/discover":
		query := r.URL.Query()
		return wrap(a.discover(ctx, query.Get("account_id"), query.Get("scope") == "daily", query.Get("cached_only") == "1"))
	case "GET /api/claims/verification":
		query := r.URL.Query()
		batch := shared.M{"batch_id": query.Get("batch_id")}
		if _, present := query["batch_account_index"]; present {
			index, err := strconv.Atoi(query.Get("batch_account_index"))
			if err != nil {
				return adminError(400, "batch_account_index 无效")
			}
			batch["batch_account_index"] = index
		}
		if err := captchasdk.ValidateClaimVerification(batch); err != nil {
			return adminError(400, err.Error())
		}
		ctx = claimBatchProxyContext(ctx, batch)
		return wrap(a.claimVerification(ctx, query.Get("account_id"), query.Get("plan_id"), query.Get("config_only") == "1"))
	case "POST /api/claims/verification/cancel":
		session := a.cancelClaimVerification(shared.Str(b["verification_session"]))
		return ok, 200, a.logBrowserClaimVerification(session, b)
	case "GET /api/claims/schedule":
		if r.URL.Query().Get("view") == "settings" {
			return shared.M{"enabled": shared.Truth(a.configValue("daily_claim_enabled")), "time": a.dailyClaimTime()}, 200, nil
		}
		return wrap(a.dailyClaimSchedule())
	case "POST /api/claims/claim":
		if !shared.Truth(b["account_id"]) || !shared.Truth(b["plan_id"]) {
			return adminError(400, "缺少 account_id / plan_id")
		}
		if e := captchasdk.ValidateClaimVerification(b); e != nil {
			return adminError(400, e.Error())
		}
		v, e := a.claim(ctx, shared.Str(b["account_id"]), shared.Str(b["plan_id"]), "manual", b)
		// Preserve the claim result and its verification details on failure.
		if v != nil {
			return v, 200, nil
		}
		return wrap(v, e)
	case "POST /api/claims/auto-run":
		return wrap(a.runClaimBatch(ctx, shared.Truth(b["dry_run"]), time.Time{}))
	case "GET /api/claims/history":
		rows, err := a.queryRows(ctx, "SELECT c.*,a.label account_label FROM claim_log c LEFT JOIN accounts a ON a.id=c.account_id ORDER BY c.ts DESC LIMIT ?", limitQuery(r, 100, 500))
		if err != nil {
			return wrap(nil, err)
		}
		for _, value := range rows {
			row := shared.Obj(value)
			row["error_detail"] = shared.Parse(row["error_detail"], nil)
			if !shared.Truth(row["ok"]) {
				failure := fault.LoggedFailure(shared.Str(row["code"]), shared.Str(row["message"]), row["error_detail"])
				row["error_reason"] = fault.FailureReason(failure)
			}
		}
		return rows, 200, nil
	case "GET /api/usage/stats":
		return wrap(a.usageStats(r))
	case "GET /api/usage/logs":
		if r.URL.Query().Has("page") {
			return a.pagedUsageLogs(r)
		}
		var selection logSelection
		if err := selection.filterStatus(r.URL.Query().Get("status")); err != nil {
			return adminError(http.StatusBadRequest, err.Error())
		}
		rows, err := a.queryRows(ctx, "SELECT "+usageLogColumns+" FROM "+usageLogWithLabels+selection.where()+" ORDER BY u.ts DESC LIMIT ?", append(selection.args, limitQuery(r, 100, 500))...)
		return wrap(publicUsageLogs(rows), err)
	case "GET /api/performance":
		return wrap(a.performance(ctx, limitQuery(r, 100, 1000)))
	case "GET /api/keys":
		return wrap(a.listKeys())
	case "POST /api/keys":
		fields, err := apiKeyConfig(b, true)
		if err != nil {
			return adminError(http.StatusBadRequest, err.Error())
		}
		return adminWriteResult(a.createKey(ctx, fields))
	case "GET /api/groups":
		if r.URL.Query().Get("details") == "1" {
			return wrap(a.groupDetails(ctx))
		}
		return wrap(a.groups(ctx))
	case "POST /api/groups":
		fields, err := groupConfig(b, true)
		if err != nil {
			return adminError(http.StatusBadRequest, err.Error())
		}
		return wrap(a.createGroup(fields))
	case "GET /api/settings/update":
		return a.updateStatus(), 200, nil
	case "POST /api/settings/update/check":
		if err := a.checkUpdate(ctx); err != nil {
			return adminError(502, err.Error())
		}
		return a.updateStatus(), 200, nil
	case "POST /api/settings/update/install":
		if err := a.startUpdate(shared.Str(b["version"])); err != nil {
			return adminError(409, err.Error())
		}
		return a.updateStatus(), 202, nil
	case "GET /api/settings":
		return a.publicSettings()
	case "GET /api/settings/captcha/runtime", "POST /api/settings/captcha/browser/install":
		install := r.Method == "POST"
		downloadBrowser, valid := b["install_browser"].(bool)
		if install && !valid {
			return adminError(400, "须明确选择是否安装 Chromium 无头浏览器")
		}
		options := maps.Clone(shared.Obj(a.configValue("http", "captcha")))
		query := r.URL.Query()
		for _, key := range []string{"node_path", "playwright_path", "browser_path"} {
			value, present := b[key]
			if !install {
				value, present = query.Get(key), query.Has(key)
			}
			if present {
				if len(shared.Str(value)) > 4096 || captchasdk.ValidateCaptchaOptions(shared.M{key: value}) != nil {
					return adminError(400, "验证运行时设置无效")
				}
				options[key] = value
			}
		}
		if install {
			return wrap(a.installClaimBrowser(ctx, options, downloadBrowser))
		}
		return a.cachedCaptchaRuntimeStatus(ctx, options), 200, nil
	case "GET /api/settings/proxy/mihomo":
		query := r.URL.Query()
		path := query.Get("path")
		if !query.Has("path") {
			path = shared.Str(a.configValue("outbound_proxy", "mihomo_path"))
		} else if len(path) > 4096 || routing.ValidateOutboundProxyFields(shared.M{"mihomo_path": path}) != nil {
			return adminError(400, "Mihomo 可执行文件路径无效")
		}
		return a.mihomoStatusForPath(path), 200, nil
	case "POST /api/settings/proxy/nodes":
		options, e := routing.ResolveOutboundProxy(shared.Obj(a.configValue("outbound_proxy")), b["outbound_proxy"])
		if e != nil {
			return adminError(400, e.Error())
		}
		result, e := a.outboundProxyNodes(ctx, options)
		if e != nil {
			return adminError(400, routing.AsProxyFailure(e).Message)
		}
		return result, 200, nil
	case "POST /api/settings/proxy/mihomo/install":
		result, err := a.installMihomo(ctx)
		if err != nil {
			return adminError(400, err.Error())
		}
		return result, 200, nil
	case "POST /api/settings/proxy/test":
		options, e := routing.ResolveOutboundProxy(nil, b["outbound_proxy"])
		if e != nil {
			return adminError(400, e.Error())
		}
		result, e := a.testOutboundProxies(ctx, options)
		if e != nil {
			return adminError(502, routing.AsProxyFailure(e).Message)
		}
		return result, 200, nil
	case "PUT /api/settings":
		return a.saveSettings(b)
	}
	if strings.HasPrefix(p, "/api/accounts/oauth/status/") && method == "GET" {
		row, err := a.queryRow(ctx, "SELECT * FROM oauth_flows WHERE flow_id=?", strings.TrimPrefix(p, "/api/accounts/oauth/status/"))
		if err != nil {
			return wrap(nil, err)
		}
		if row == nil {
			return adminError(404, "授权流程不存在")
		}
		return publicFlow(row), 200, nil
	}
	if strings.HasPrefix(p, "/api/accounts/oauth/cancel/") && method == "POST" {
		id := strings.TrimPrefix(p, "/api/accounts/oauth/cancel/")
		res, e := a.db.Exec("UPDATE oauth_flows SET status='cancelled',poll_token_enc='',error='已取消',updated_at=? WHERE flow_id=? AND status='pending'", shared.NowMS(), id)
		if e != nil {
			return nil, 500, e
		}
		n, _ := res.RowsAffected()
		if n == 0 {
			row, err := a.queryRow(ctx, "SELECT status FROM oauth_flows WHERE flow_id=?", id)
			if err != nil {
				return wrap(nil, err)
			}
			if row["status"] == "exchanging" {
				return adminError(409, "正在处理授权结果，无法取消")
			}
		}
		return ok, 200, nil
	}
	if strings.HasPrefix(p, "/api/accounts/") {
		parts := strings.Split(strings.TrimPrefix(p, "/api/accounts/"), "/")
		id := parts[0]
		account, err := a.readAccount(ctx, id)
		if err != nil {
			return wrap(nil, err)
		}
		if account == nil {
			return adminError(404, "账号不存在")
		}
		if len(parts) == 1 {
			switch method {
			case "DELETE":
				if err := a.deleteAccount(ctx, id); err != nil {
					return nil, 500, err
				}
				return ok, 200, nil
			case "PATCH":
				fields := shared.M{}
				shared.CopyFields(fields, b, "label", "group_id", "proxy_url")
				if v, exists := fields["label"]; exists {
					s := []rune(shared.Str(v))
					fields["label"] = string(s[:min(len(s), 60)])
				}
				proxyChanged := false
				if v, exists := fields["proxy_url"]; exists {
					p := strings.TrimSpace(shared.Str(v))
					if p != "" && !routing.ValidProxy(p) {
						return adminError(400, "proxy_url 仅支持 http(s)://host:port")
					}
					proxyChanged = p != shared.Str(account["proxy_url"])
					if proxyChanged {
						fields["proxy_url"] = shared.Nullable(p)
					} else {
						delete(fields, "proxy_url")
					}
				}
				var err error
				if _, moves := fields["group_id"]; moves {
					err = a.updateAccountPlacement(ctx, id, fields, b)
				} else {
					err = a.updateAccount(id, fields)
				}
				return adminWriteResult(shared.M{"ok": err == nil, "proxy_updated": proxyChanged}, err)
			}
		}
		if len(parts) == 2 && method == "POST" {
			switch parts[1] {
			case "verify":
				return wrap(a.verify(ctx, account))
			case "reauth":
				return wrap(a.startOAuth(ctx, a.accountLoginProvider(account), id, true))
			}
		}
	}
	if strings.HasPrefix(p, "/api/keys/") {
		id, action, hasAction := strings.Cut(strings.TrimPrefix(p, "/api/keys/"), "/")
		if id == "" {
			return adminError(http.StatusNotFound, "密钥不存在")
		}
		if hasAction {
			if method == "POST" {
				switch action {
				case "secret":
					return a.revealKey(ctx, id)
				case "rotate":
					return a.rotateKey(ctx, id, shared.Str(b["key_tail"]))
				}
			}
			return adminError(http.StatusNotFound, "接口不存在")
		}
		switch method {
		case "DELETE":
			return ok, 200, a.exec("DELETE FROM keys WHERE id=?", id)
		case "PATCH":
			fields, err := apiKeyConfig(b, false)
			if err != nil {
				return adminError(http.StatusBadRequest, err.Error())
			}
			return adminWriteResult(ok, a.patchKey(ctx, id, fields))
		}
	}
	if strings.HasPrefix(p, "/api/groups/") {
		id := strings.TrimPrefix(p, "/api/groups/")
		switch method {
		case "DELETE":
			return a.deleteGroup(ctx, id)
		case "PATCH":
			fields, err := groupConfig(b, false)
			if err != nil {
				return adminError(http.StatusBadRequest, err.Error())
			}
			return a.updateGroup(ctx, id, fields)
		}
	}
	return adminError(404, "接口不存在")
}
