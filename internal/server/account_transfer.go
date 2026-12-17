package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	accountdata "zcode2api/internal/account"
	"zcode2api/internal/fault"
	"zcode2api/internal/shared"
	"zcode2api/internal/storage"
)

func (a *App) exportAccounts(b shared.M) (any, int, error) {
	selected := map[string]bool{}
	if raw, present := b["account_ids"]; present {
		ids, valid := raw.([]any)
		if !valid || len(ids) == 0 || len(ids) > 10000 {
			return adminError(400, "请选择 1–10000 个账号")
		}
		for _, value := range ids {
			id, valid := value.(string)
			if !valid || id == "" {
				return adminError(400, "账号 ID 无效")
			}
			selected[id] = true
		}
	}
	rows, err := storage.Query(a.db, "SELECT * FROM accounts ORDER BY created_at,id")
	if err != nil {
		return nil, 500, err
	}
	file := accountdata.TransferFile{Format: accountdata.TransferFormat, Version: accountdata.TransferVersion, ExportedAt: time.Now().UTC().Format(time.RFC3339), Accounts: []accountdata.TransferEntry{}}
	for _, value := range rows {
		r := shared.Obj(value)
		if len(selected) > 0 && !selected[shared.Str(r["id"])] {
			continue
		}
		entry := accountdata.TransferEntry{Label: shared.Str(r["label"]), Family: shared.Str(r["family"]), CustomerID: shared.Str(r["customer_id"]), DeviceMid: shared.Str(r["device_mid"]), Tokens: map[string]string{}, Disabled: r["status"] == "disabled"}
		var encrypted map[string]string
		if err := json.Unmarshal([]byte(shared.Str(r["enc_tokens"])), &encrypted); err != nil {
			return adminError(409, "账号 "+shared.Str(r["id"])+" 的凭据损坏，未导出")
		}
		for key, value := range encrypted {
			plain, err := a.credentials.Decrypt(value)
			if err != nil {
				return adminError(409, "账号 "+shared.Str(r["id"])+" 的凭据无法解密，未导出")
			}
			entry.Tokens[key] = plain
		}
		if r["web_cookie_expires_at"] != nil {
			v := shared.Integer(r["web_cookie_expires_at"])
			entry.WebCookieExpiresAt = &v
		}
		if r["business_token_expires_at"] != nil {
			v := shared.Integer(r["business_token_expires_at"])
			entry.BusinessTokenExpiresAt = &v
		}
		if err := entry.Validate(); err != nil {
			return adminError(409, "账号 "+shared.Str(r["id"])+" 无法导出："+err.Error())
		}
		file.Accounts = append(file.Accounts, entry)
	}
	if len(selected) > 0 && len(file.Accounts) != len(selected) {
		return adminError(409, "部分账号已删除，请刷新后重新导出")
	}
	if len(file.Accounts) == 0 || len(file.Accounts) > 10000 {
		return adminError(400, "每次可导出 1–10000 个账号，请调整筛选范围")
	}
	// Leave room for the import request envelope under readBody's 32 MiB limit.
	encoded, err := json.Marshal(file)
	if err != nil {
		return nil, 500, err
	}
	if len(encoded) > 30<<20 {
		return adminError(400, "导出文件过大，请缩小筛选范围后分批导出")
	}
	return json.RawMessage(encoded), 200, nil
}

// Leave the account file encoded until the importer decodes its typed entries.
func readAccountImportBody(w http.ResponseWriter, r *http.Request) (shared.M, error) {
	body, err := readBodyBytes(w, r)
	if err != nil {
		return nil, err
	}
	var envelope map[string]json.RawMessage
	if json.Unmarshal(shared.TrimJSONBOM(body), &envelope) != nil || envelope == nil {
		return nil, fault.Invalid("请求体必须为 JSON 对象")
	}
	return shared.M{"data": envelope["data"], "group_id": shared.ParseBytes(envelope["group_id"], nil)}, nil
}

func (a *App) importAccountData(ctx context.Context, data, groupID any, source string) (any, int, error) {
	file, err := accountdata.DecodeImport(data)
	if err != nil {
		return adminError(400, err.Error())
	}
	return a.importAccountEntries(ctx, file.Accounts, groupID, source)
}

func (a *App) importAccountEntries(ctx context.Context, entries []accountdata.TransferEntry, groupID any, source string) (any, int, error) {
	if len(entries) == 0 || len(entries) > 10000 {
		return adminError(400, "每次可导入 1–10000 个账号")
	}
	for i := range entries {
		if err := entries[i].Validate(); err != nil {
			return adminError(400, fmt.Sprintf("第 %d 个账号：%s；未导入任何账号", i+1, err))
		}
	}
	group, validGroup := groupID.(string)
	if groupID != nil && !validGroup {
		return adminError(400, "目标分组无效")
	}
	a.credentialMu.Lock()
	defer a.credentialMu.Unlock()
	version := a.zcodeVersion()
	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, 500, err
	}
	defer tx.Rollback()
	if group != "" {
		filter, exists, err := targetAccountGroup(ctx, tx, group)
		if err != nil {
			return nil, 500, err
		}
		if !exists {
			return adminError(400, "目标分组不存在")
		}
		for _, entry := range entries {
			if !filter.accepts(entry.Family) {
				return adminError(400, "文件中的账号平台与目标分组不匹配")
			}
		}
	}
	seen := map[string]string{}
	rows, err := storage.Query(tx, "SELECT id,family,customer_id,enc_tokens FROM accounts")
	if err != nil {
		return nil, 500, err
	}
	for _, value := range rows {
		r := shared.Obj(value)
		entry := accountdata.TransferEntry{
			Family: shared.Str(r["family"]), CustomerID: shared.Str(r["customer_id"]),
			Tokens: a.accountTokens(r, "active_provider", "zcode_jwt", "web_jwt", "business_token"),
		}
		for _, key := range entry.IdentityKeys() {
			seen[key] = shared.Str(r["id"])
		}
	}
	defaultGroups := map[string]string{}
	pollIDs := []string{}
	accountIDs := []string{}
	imported, skipped := 0, 0
	for _, entry := range entries {
		keys := entry.IdentityKeys()
		duplicate := ""
		for _, key := range keys {
			if seen[key] != "" {
				duplicate = seen[key]
				break
			}
		}
		if duplicate != "" {
			skipped++
			accountIDs = append(accountIDs, duplicate)
			continue
		}
		targetGroup := group
		if targetGroup == "" {
			var loaded bool
			if targetGroup, loaded = defaultGroups[entry.Family]; !loaded {
				targetGroup, err = defaultAccountGroup(ctx, tx, entry.Family)
				if err != nil {
					return nil, 500, err
				}
				defaultGroups[entry.Family] = targetGroup
			}
		}
		status := "unverified"
		if entry.Tokens["zcode_jwt"] == "" {
			status = "web_only"
		}
		if entry.Disabled {
			status = "disabled"
		}
		id, err := a.insertAccountRow(tx, version, shared.M{"label": shared.Fallback(entry.Label, "导入账号"), "family": entry.Family, "customer_id": shared.Nullable(entry.CustomerID), "group_id": shared.Nullable(targetGroup), "status": status, "device_mid": entry.DeviceMid, "web_cookie_expires_at": entry.WebCookieExpiresAt, "business_token_expires_at": entry.BusinessTokenExpiresAt, "source": source}, entry.Tokens)
		if err != nil {
			return nil, 500, err
		}
		imported++
		accountIDs = append(accountIDs, id)
		if !entry.Disabled {
			pollIDs = append(pollIDs, id)
		}
		for _, key := range keys {
			seen[key] = id
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, 500, err
	}
	for i, id := range pollIDs {
		a.scheduleNext(id, time.Second+time.Duration(i)*300*time.Millisecond)
	}
	a.notifyAvailable()
	return shared.M{"ok": true, "imported": imported, "skipped": skipped, "total": len(entries), "account_ids": accountIDs}, 200, nil
}

func (a *App) importLocal(ctx context.Context, b shared.M) (shared.M, error) {
	if !a.localImportMu.TryLock() {
		return shared.M{"ok": false, "error": "正在导入客户端账号，请稍候"}, nil
	}
	defer a.localImportMu.Unlock()
	if result, handled, err := a.importRegistrationLocal(ctx, b); handled {
		return result, err
	}
	path, err := accountdata.ClientCredentialsPath(shared.Str(b["credentials_path"]))
	if err != nil {
		return shared.M{"ok": false, "error": err.Error()}, nil
	}
	clientType := shared.Str(shared.Fallback(b["client_type"], "desktop"))
	if clientType != "desktop" && clientType != "cli" {
		return shared.M{"ok": false, "error": "客户端类型须为 desktop 或 cli"}, nil
	}
	tokens, identity, err := accountdata.LoadClientAccount(ctx, path, clientType)
	if err != nil {
		return shared.M{"ok": false, "error": err.Error()}, nil
	}
	device := ""
	if data, err := accountdata.ReadClientCredentialFile(filepath.Join(filepath.Dir(path), "telemetry-state.json"), 1<<20); err == nil {
		if mid := shared.Str(shared.Obj(shared.ParseBytes(data, nil))["deviceMid"]); mid != "" && len(mid) <= 512 && !strings.ContainsAny(mid, "\r\n\x00") {
			device = mid
		}
	}
	account, updated, err := a.saveLoginAccount("", identity, shared.M{"label": shared.Fallback(b["label"], "客户端-"+shared.Str(tokens["active_provider"])), "source": "local", "device_mid": device}, tokens)
	if err != nil {
		return nil, err
	}
	id := shared.Str(account["id"])
	result := a.verifyImportedAccount(ctx, account)
	imported := 1
	if updated {
		imported = 0
	}
	// Import success means credentials were saved; upstream verification is separate.
	return shared.M{"ok": true, "id": id, "login_provider": tokens["active_provider"], "imported": imported, "updated": updated, "verified": shared.Truth(result["ok"]), "status": result["status"], "reason": result["reason"], "results": []any{result}}, nil
}

func (a *App) importRegistrationFiles(ctx context.Context, b shared.M) (any, int, error) {
	path := shared.Str(b["path"])
	if !filepath.IsAbs(path) {
		return adminError(400, "请填写运行服务的机器上的账号文件或目录的绝对路径")
	}
	info, err := os.Stat(path)
	if err != nil {
		return adminError(400, "账号文件或目录无法读取")
	}
	files := []string{path}
	if info.IsDir() {
		files, err = registrationCredentialFiles(path)
		if err != nil || len(files) == 0 || len(files) > 10000 {
			return adminError(400, "目录内须包含 1–10000 个注册账号文件")
		}
	}
	var entries []accountdata.TransferEntry
	var size int
	for i, path := range files {
		data, err := accountdata.ReadClientCredentialFile(path, 1<<20)
		if err != nil {
			return adminError(400, fmt.Sprintf("第 %d 个账号文件无法读取或过大；未导入任何账号", i+1))
		}
		size += len(data)
		if size > 30<<20 {
			return adminError(400, "账号文件总计超过 30 MiB，请分批导入")
		}
		file, err := accountdata.DecodeImport(data)
		if err != nil {
			return adminError(400, fmt.Sprintf("第 %d 个账号文件：%s；未导入任何账号", i+1, err))
		}
		if len(entries)+len(file.Accounts) > 10000 {
			return adminError(400, "每次可导入 1–10000 个账号")
		}
		entries = append(entries, file.Accounts...)
	}
	return a.importAccountEntries(ctx, entries, b["group_id"], "file")
}

func registrationCredentialFiles(directory string) ([]string, error) {
	files := []string{}
	for _, pattern := range []string{"magpie-zcode-auth-*.json", "zcode2api-account-*.json"} {
		matches, err := filepath.Glob(filepath.Join(directory, pattern))
		if err != nil {
			return nil, err
		}
		files = append(files, matches...)
	}
	slices.Sort(files)
	return files, nil
}

// Recognize account exports even after a user renames the file.
// Desktop credentials.json still follows the original decrypt/import flow.
func (a *App) importRegistrationLocal(ctx context.Context, b shared.M) (shared.M, bool, error) {
	path := strings.TrimSpace(shared.Str(b["credentials_path"]))
	if strings.HasPrefix(path, "~/") || strings.HasPrefix(path, `~\`) {
		if home, err := os.UserHomeDir(); err == nil {
			path = filepath.Join(home, path[2:])
		}
	}
	if !filepath.IsAbs(path) {
		return nil, false, nil
	}
	info, err := os.Stat(path)
	if err != nil {
		return nil, false, nil
	}
	matched := false
	if info.IsDir() {
		files, _ := registrationCredentialFiles(path)
		matched = len(files) > 0
	} else if strings.HasPrefix(filepath.Base(path), "magpie-zcode-auth-") || strings.HasPrefix(filepath.Base(path), "zcode2api-account-") {
		matched = true
	} else if data, err := accountdata.ReadClientCredentialFile(path, 1<<20); err == nil {
		var document map[string]json.RawMessage
		matched = json.Unmarshal(shared.TrimJSONBOM(data), &document) == nil &&
			(document["zcode"] != nil || shared.ParseBytes(document["format"], nil) == accountdata.TransferFormat)
	}
	if !matched {
		return nil, false, nil
	}
	body, status, err := a.importRegistrationFiles(ctx, shared.M{"path": path, "group_id": b["group_id"]})
	if err != nil {
		return nil, true, err
	}
	result := shared.Obj(body)
	if status == 200 {
		result["verified"], result["status"] = false, "unverified"
		result["reason"] = fmt.Sprintf("已导入 %d 个账号，跳过 %d 个重复账号；新增账号将自动刷新额度", shared.Integer(result["imported"]), shared.Integer(result["skipped"]))
		if ids, ok := result["account_ids"].([]string); ok && len(ids) > 0 {
			result["id"] = ids[0]
			if account, err := a.readAccount(ctx, ids[0]); err != nil {
				result["status"] = nil
				result["reason"] = shared.Str(result["reason"]) + "，暂时无法读取账号状态"
			} else if account != nil {
				result["login_provider"] = a.accountLoginProvider(account)
				result["status"] = account["status"]
				result["verified"] = account["status"] == "active"
			}
		}
	}
	return result, true, nil
}
