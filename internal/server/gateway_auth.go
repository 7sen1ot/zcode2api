package server

import (
	"context"
	"database/sql"
	"net"
	"net/http"
	"strings"
	"time"

	settings "zcode2api/internal/config"
	"zcode2api/internal/fault"
	wire "zcode2api/internal/protocol"
	"zcode2api/internal/shared"
	"zcode2api/internal/storage"
)

const apiKeyLastUsedInterval = 30 * time.Second

func ipAllowed(ip string, patterns []any) bool {
	for _, v := range patterns {
		p := strings.TrimSpace(shared.Str(v))
		if p == "" {
			continue
		}
		if ip == p {
			return true
		}
		if strings.HasSuffix(p, ".*") && strings.HasPrefix(ip, strings.TrimSuffix(p, "*")) {
			return true
		}
		if _, n, e := net.ParseCIDR(p); e == nil && n.Contains(net.ParseIP(ip)) {
			return true
		}
	}
	return false
}

func (a *App) gatewayKey(ctx context.Context, hash, accountID string, chain []any) (shared.M, error) {
	query := "SELECT " + apiKeyColumns
	var args []any
	if accountID != "" {
		// Read the key and the selected account's live group membership in one snapshot.
		query += ", EXISTS (SELECT 1 FROM accounts a JOIN groups g ON " + schedulingAccountMember +
			" WHERE a.id=? AND g.enabled=1 AND " + schedulingGroupFilter(chain) + ") AS account_in_scope"
		args = append(args, accountID)
		args = append(args, chain...)
	}
	rows, err := storage.QueryContext(ctx, a.db, query+" FROM keys WHERE key_hash=?", append(args, hash)...)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, sql.ErrNoRows
	}
	return shared.Obj(rows[0]), nil
}

type gatewayIdentity struct {
	Key         shared.M
	KeyHash, IP string
}

func (a *App) authenticate(r *http.Request) (gatewayIdentity, *fault.Failure) {
	secret := bearer(r)
	if secret == "" {
		return gatewayIdentity{}, keyDenied(401, "invalid_api_key", "缺少 API 密钥")
	}
	identity := gatewayIdentity{KeyHash: shared.Hash(secret), IP: a.ip(r)}
	k, failure := a.authorizedKey(r.Context(), identity.KeyHash, identity.IP, "", nil)
	if failure != nil {
		return gatewayIdentity{}, failure
	}
	now := shared.NowMS()
	cutoff := now - apiKeyLastUsedInterval.Milliseconds()
	if k["last_used_at"] == nil || shared.Integer(k["last_used_at"]) <= cutoff {
		_ = a.exec("UPDATE keys SET last_used_at=? WHERE id=? AND (last_used_at IS NULL OR last_used_at<=?)", now, k["id"], cutoff)
	}
	identity.Key = k
	return identity, nil
}

func keyDenied(status int, code, message string) *fault.Failure {
	return &fault.Failure{Kind: "key_denied", LocalOnly: true, Status: status, Code: code, Message: message}
}

func (a *App) authorizedKey(ctx context.Context, hash, ip, accountID string, chain []any) (shared.M, *fault.Failure) {
	k, err := a.gatewayKey(ctx, hash, accountID, chain)
	if err != nil {
		switch {
		case err == sql.ErrNoRows:
			return nil, keyDenied(401, "invalid_api_key", "无效密钥")
		case ctx.Err() != nil:
			return nil, &fault.Failure{Kind: "canceled", Code: "canceled", Message: "请求已取消", LocalOnly: true}
		default:
			a.log.Printf("read gateway API key: %v", err)
			return nil, gatewayStorageUnavailable("暂时无法读取 API 密钥")
		}
	}
	if !shared.Truth(k["enabled"]) {
		return nil, keyDenied(403, "invalid_api_key", "密钥已禁用")
	}
	if shared.Truth(k["expires_at"]) && shared.Integer(k["expires_at"]) <= shared.NowMS() {
		return nil, keyDenied(403, "invalid_api_key", "密钥已过期")
	}
	ips := shared.Arr(shared.Parse(k["ip_whitelist"], nil))
	if len(ips) > 0 && !ipAllowed(ip, ips) {
		return nil, keyDenied(403, "ip_not_allowed", "IP 不在白名单")
	}
	return k, nil
}

func keyQuotaFailure(k shared.M) *fault.Failure {
	if k["quota_limit"] != nil && shared.Integer(k["used_units"]) >= shared.Integer(k["quota_limit"]) {
		return keyDenied(429, "quota_exceeded", "密钥配额已用尽")
	}
	return nil
}

func (a *App) authorizeDispatch(ctx context.Context, o inferOptions, accountID string) *fault.Failure {
	chain := parseKeyGroupOrder(o.Key["group_order"])
	k, failure := a.authorizedKey(ctx, o.KeyHash, o.IP, accountID, chain)
	if failure != nil {
		return failure
	}
	if k["id"] != o.Key["id"] || k["group_order"] != o.Key["group_order"] {
		return keyDenied(403, "key_scope_changed", "密钥授权范围已变更，请重新发起请求")
	}
	if !modelAllowed(k, o.Model, shared.Obj(a.configValue("aliases"))) {
		return keyDenied(403, "model_not_allowed", "模型不在该密钥白名单")
	}
	if failure := keyQuotaFailure(k); failure != nil {
		return failure
	}
	if !shared.Truth(k["account_in_scope"]) {
		return &fault.Failure{Kind: "account_unavailable", Code: "account_scope_changed", Message: "已选账号已不在当前授权分组内", LocalOnly: true}
	}
	return nil
}

func modelAllowed(k shared.M, model string, aliases shared.M) bool {
	if wire.CanonicalModel(model) == "" {
		return false
	}
	list := shared.Arr(shared.Parse(k["model_whitelist"], nil))
	if len(list) == 0 {
		return true
	}
	for _, v := range list {
		if strings.EqualFold(resolveModel(shared.Str(v), aliases), model) {
			return true
		}
	}
	return false
}

func resolveModel(s string, aliases shared.M) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return wire.ModelGLM53Flash
	}
	s = wire.ModelSuffix.ReplaceAllString(s, "")
	if id := wire.CanonicalModel(s); id != "" {
		return id
	}
	if target, ok := aliases[s]; ok {
		return wire.CanonicalModel(shared.Str(target))
	}
	// Keep case-insensitive lookups deterministic when an old configuration
	// contains multiple spellings. An exact spelling above always takes priority.
	var match string
	for alias := range aliases {
		if strings.EqualFold(alias, s) && (match == "" || alias < match) {
			match = alias
		}
	}
	if match != "" {
		return wire.CanonicalModel(shared.Str(aliases[match]))
	}
	return ""
}

func (a *App) effectiveEffort(b, k shared.M) (string, error) {
	if v, err := settings.Effort(b); v != "" || err != nil {
		return v, err
	}
	if v := shared.Str(k["default_level"]); settings.ValidLevel(v) {
		return v, nil
	}
	v := shared.Str(a.configValue("default_reasoning_level"))
	if settings.ValidLevel(v) {
		return v, nil
	}
	return "low", nil
}
