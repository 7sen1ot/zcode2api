package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"zcode2api/internal/fault"
	"zcode2api/internal/shared"
	"zcode2api/internal/storage"
)

const accountFields = "label family customer_id group_id status enc_tokens device_mid app_version card_started_at card_expires_at web_cookie_expires_at business_token_expires_at zcode_jwt_last_ok_at fail_streak cooldown_until capabilities last_balance last_error proxy_url last_ok_at last_used_at"
const automaticAccountGroup = "SELECT id FROM groups WHERE enabled=1 AND role='primary' AND (family_filter IS NULL OR family_filter='' OR family_filter=?) ORDER BY created_at LIMIT 1"

type accountGroupQuery interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func defaultAccountGroup(ctx context.Context, db accountGroupQuery, family string) (string, error) {
	var id string
	err := db.QueryRowContext(ctx, automaticAccountGroup, family).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return id, err
}

type groupFamilyFilter string

func (filter groupFamilyFilter) accepts(family string) bool {
	return filter == "" || string(filter) == family
}

// Explicit targets may be disabled or backup groups. Only automatic placement
// requires an enabled primary group.
func targetAccountGroup(ctx context.Context, db accountGroupQuery, id string) (groupFamilyFilter, bool, error) {
	var filter sql.NullString
	err := db.QueryRowContext(ctx, "SELECT family_filter FROM groups WHERE id=?", id).Scan(&filter)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return groupFamilyFilter(filter.String), err == nil, err
}

func (a *App) readAccount(ctx context.Context, id string) (shared.M, error) {
	return a.queryRow(ctx, "SELECT * FROM accounts WHERE id=?", id)
}

func (a *App) accountExists(id string) (bool, error) {
	var exists bool
	err := a.db.QueryRowContext(a.ctx, "SELECT EXISTS(SELECT 1 FROM accounts WHERE id=?)", id).Scan(&exists)
	if err != nil && a.ctx.Err() == nil {
		a.log.Printf("check account existence: %v", err)
	}
	return exists, err
}

func (a *App) deleteAccount(ctx context.Context, id string) error {
	// Serialize with credential replacement, candidate merges and balance writes
	// before opening a transaction on the single SQLite connection.
	a.credentialMu.Lock()
	defer a.credentialMu.Unlock()
	a.claimCandidatesMu.Lock()
	defer a.claimCandidatesMu.Unlock()
	a.balances.applyMu.Lock()
	defer a.balances.applyMu.Unlock()

	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, "DELETE FROM accounts WHERE id=?", id); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM quota_snapshots WHERE account_id=?", id); err != nil {
		return err
	}
	// instr matches a literal prefix, including underscores in account IDs.
	if _, err := tx.ExecContext(ctx, "DELETE FROM settings WHERE k IN (?,?) OR instr(k,?)=1", dailyClaimCandidatesKey(id), cookieNoticeKey(id), pendingClaimPrefix(id)); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}

	a.balances.forgetAccountLocked(id)
	// Let a dispatch using a pre-deletion snapshot finish before eviction.
	a.scheduleMu.Lock()
	a.mu.Lock()
	delete(a.pollDue, id)
	if a.polling[id] {
		// Keep the worker's concurrency slot until it exits, but stop rescheduling.
		a.polling[id] = false
	}
	delete(a.states, id)
	a.sticky.forgetAccount(id)
	delete(a.profiles, id)
	delete(a.reauth, id)
	a.notifyAvailable()
	a.mu.Unlock()
	a.scheduleMu.Unlock()

	a.jarsMu.Lock()
	jar := a.jars[id]
	delete(a.jars, id)
	a.jarsMu.Unlock()
	if jar != nil {
		jar.mu.Lock()
		jar.path, jar.cookies = "", nil
		jar.mu.Unlock()
	}
	if err := os.Remove(filepath.Join(a.data, "cookies", id+".json")); err != nil && !os.IsNotExist(err) {
		a.log.Printf("remove account cookies: %v", err)
	}
	return nil
}

func (a *App) persistAccountFields(id string, fields shared.M) error {
	result, err := storage.UpdateFields(a.db, "accounts", id, fields, accountFields)
	if err == nil && result != nil {
		var n int64
		n, err = result.RowsAffected()
		if err == nil && n == 0 {
			return &fault.Failure{Status: http.StatusNotFound, Kind: "account_unavailable", Code: "account_removed", Message: "账号不存在", LocalOnly: true}
		}
	}
	if err != nil {
		a.log.Printf("database write: %v", err)
		return &fault.Failure{Status: http.StatusServiceUnavailable, Kind: "storage", Code: "database_write_failed", Message: "暂时无法保存账号信息，请稍后重试", LocalOnly: true, Retryable: true}
	}
	// A remark, timestamp or diagnostic does not change scheduling eligibility.
	if result != nil && affectsScheduling(fields) {
		a.notifyAvailable()
	}
	return nil
}

func affectsScheduling(fields shared.M) bool {
	for _, key := range []string{"status", "group_id", "enc_tokens", "device_mid", "proxy_url", "capabilities", "last_balance", "card_expires_at"} {
		if _, ok := fields[key]; ok {
			return true
		}
	}
	return false
}

func (a *App) updateAccount(id string, m shared.M) error {
	return a.writeAccountUpdate(id, m, func() error { return a.persistAccountFields(id, m) })
}

func (a *App) writeAccountUpdate(id string, m shared.M, write func() error) error {
	invalidate := m["status"] == "disabled" || m["status"] == "needs_relogin" || m["status"] == "web_only"
	for _, key := range []string{"enc_tokens", "device_mid", "proxy_url"} {
		if _, changed := m[key]; changed {
			invalidate = true
		}
	}
	if invalidate {
		a.balances.applyMu.Lock()
		defer a.balances.applyMu.Unlock()
	}
	err := write()
	if err == nil && invalidate {
		a.invalidateBalanceLocked(id)
	}
	return err
}

func (a *App) updateAccountPlacement(ctx context.Context, id string, fields, body shared.M) error {
	group, valid := fields["group_id"].(string)
	if fields["group_id"] != nil && !valid {
		return fault.Invalid("目标分组无效")
	}
	expectedValue, compare := body["expected_group_id"]
	expected, valid := expectedValue.(string)
	if compare && expectedValue != nil && !valid {
		return fault.Invalid("原分组无效")
	}
	return a.writeAccountUpdate(id, fields, func() error {
		tx, err := a.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		var current sql.NullString
		var family string
		err = tx.QueryRowContext(ctx, "SELECT group_id,family FROM accounts WHERE id=?", id).Scan(&current, &family)
		if errors.Is(err, sql.ErrNoRows) {
			return &fault.Failure{Status: http.StatusNotFound, Message: "账号不存在"}
		}
		if err != nil {
			return err
		}
		if compare && current.String != expected {
			return &fault.Failure{Status: http.StatusConflict, Message: "账号归属已变更，请刷新后重试"}
		}
		if group != "" && group != current.String {
			filter, exists, err := targetAccountGroup(ctx, tx, group)
			if err != nil {
				return err
			}
			if !exists {
				return fault.Invalid("目标分组不存在")
			}
			if !filter.accepts(family) {
				return fault.Invalid("账号类型与目标分组不匹配")
			}
		}
		fields["group_id"] = shared.Nullable(group)
		if _, err := storage.UpdateFields(tx, "accounts", id, fields, accountFields); err != nil {
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		a.notifyAvailable()
		return nil
	})
}

func (a *App) currentLoginJWT(ctx context.Context, id string) (string, error) {
	account, err := a.readAccount(ctx, id)
	if err != nil {
		return "", err
	}
	if account == nil {
		return "", errAccountRemoved
	}
	token := a.loginJWT(account)
	if token == "" {
		return "", fault.Invalid("该账号无 zcode_jwt，无法领取")
	}
	return token, nil
}

func (a *App) currentAccountCredential(ctx context.Context, id string, requireActive bool) (shared.M, string, *fault.Failure) {
	rows, err := storage.QueryContext(ctx, a.db, "SELECT id,status,enc_tokens,device_mid,proxy_url FROM accounts WHERE id=?", id)
	account := firstRow(rows)
	switch {
	case err != nil:
		if ctx.Err() != nil {
			return nil, "", &fault.Failure{Kind: "canceled", Code: "canceled", Message: "请求已取消", LocalOnly: true}
		}
		a.log.Printf("read account credential for %s: %v", id, err)
		return nil, "", gatewayStorageUnavailable("暂时无法读取账号凭据")
	case account == nil:
		return nil, "", &fault.Failure{Kind: "account_unavailable", Code: "account_removed", Message: "已选账号已删除", LocalOnly: true}
	case account["status"] == "disabled" || account["status"] == "needs_relogin" || requireActive && account["status"] != "active":
		return nil, "", &fault.Failure{Kind: "account_unavailable", Code: "account_inactive", Message: "已选账号当前不可用", LocalOnly: true}
	}
	token, failure := a.decodeInferenceJWT(shared.Str(account["enc_tokens"]))
	return account, token, failure
}

func (a *App) decodeInferenceJWT(stored string) (string, *fault.Failure) {
	value, failure := storedInferenceJWT(stored)
	if failure != nil {
		return "", failure
	}
	return a.decryptInferenceJWT(value)
}

func storedInferenceJWT(stored string) (string, *fault.Failure) {
	var credentials struct {
		JWT string `json:"zcode_jwt"`
	}
	if err := json.Unmarshal([]byte(stored), &credentials); err != nil {
		return "", &fault.Failure{Kind: "account_unavailable", Code: "account_credential_invalid", Message: "本地推理凭据格式无效", LocalOnly: true}
	}
	return credentials.JWT, nil
}

func (a *App) decryptInferenceJWT(value string) (string, *fault.Failure) {
	token, err := a.credentials.Decrypt(value)
	if err != nil {
		return "", &fault.Failure{Kind: "account_unavailable", Code: "account_credential_invalid", Message: "无法解密本地推理凭据", LocalOnly: true}
	}
	if strings.TrimSpace(token) == "" {
		return "", &fault.Failure{Kind: "account_unavailable", Code: "account_credential_missing", Message: "账号缺少推理凭据", LocalOnly: true}
	}
	return token, nil
}

func encryptedAccountTokens(r shared.M) shared.M {
	return shared.Obj(shared.Parse(r["enc_tokens"], nil))
}

func (a *App) loginJWT(r shared.M) string {
	return a.accountTokens(r, "zcode_jwt")["zcode_jwt"]
}

func (a *App) accountTokens(r shared.M, keys ...string) map[string]string {
	return a.decryptAccountTokens(encryptedAccountTokens(r), keys...)
}

// With no keys, read all available credentials.
func (a *App) decryptAccountTokens(encrypted shared.M, keys ...string) map[string]string {
	out := map[string]string{}
	for k, v := range encrypted {
		if len(keys) > 0 && !slices.Contains(keys, k) {
			continue
		}
		s, e := a.credentials.Decrypt(shared.Str(v))
		if e == nil {
			out[k] = s
		}
	}
	return out
}

func (a *App) insertAccount(fields, tokens shared.M) (shared.M, error) {
	plain := map[string]string{}
	for k, v := range tokens {
		if shared.Truth(v) {
			plain[k] = shared.Str(v)
		}
	}
	// Read settings before opening the transaction to preserve lock order.
	version := a.zcodeVersion()
	tx, err := a.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	id, err := a.insertAccountRow(tx, version, fields, plain)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return a.readAccount(a.ctx, id)
}

func (a *App) insertAccountRow(db *sql.Tx, version string, fields shared.M, tokens map[string]string) (string, error) {
	enc := map[string]string{}
	for key, value := range tokens {
		ciphertext, err := a.credentials.Encrypt(value)
		if err != nil {
			return "", err
		}
		enc[key] = ciphertext
	}
	family := shared.Str(shared.Fallback(fields["family"], "bigmodel"))
	group, explicit := fields["group_id"]
	if !explicit {
		id, err := defaultAccountGroup(context.Background(), db, family)
		if err != nil {
			return "", err
		}
		group = shared.Nullable(id)
	}
	device := shared.Str(fields["device_mid"])
	if device == "" {
		device = shared.UUID()
	}
	id := "acc_" + shared.Random(8)
	_, err := db.Exec("INSERT INTO accounts(id,label,family,customer_id,group_id,status,enc_tokens,device_mid,app_version,web_cookie_expires_at,business_token_expires_at,source,created_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)",
		id, shared.Fallback(fields["label"], "账号"), family, fields["customer_id"], group,
		shared.Fallback(fields["status"], "unverified"), shared.JSON(enc), device, version,
		fields["web_cookie_expires_at"], fields["business_token_expires_at"], shared.Fallback(fields["source"], "local"), shared.NowMS())
	return id, err
}
