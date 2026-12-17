package account

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	"zcode2api/internal/shared"
)

const (
	TransferFormat  = "zcode2api-accounts"
	TransferVersion = 1
)

type TransferFile struct {
	Format     string          `json:"format"`
	Version    int             `json:"version"`
	ExportedAt string          `json:"exported_at"`
	Accounts   []TransferEntry `json:"accounts"`
}

// Only portable account data belongs here. Pools, proxies, runtime state and
// usage history are local to each installation.
type TransferEntry struct {
	Label                  string            `json:"label"`
	Family                 string            `json:"family"`
	CustomerID             string            `json:"customer_id,omitempty"`
	DeviceMid              string            `json:"device_mid"`
	Tokens                 map[string]string `json:"tokens"`
	WebCookieExpiresAt     *int64            `json:"web_cookie_expires_at,omitempty"`
	BusinessTokenExpiresAt *int64            `json:"business_token_expires_at,omitempty"`
	Disabled               bool              `json:"disabled,omitempty"`
}

func (entry *TransferEntry) Validate() error {
	if entry.Family != "bigmodel" && entry.Family != "zai" {
		return fmt.Errorf("账号平台无效")
	}
	provider := LoginProvider(entry.Family, entry.Tokens)
	if !ValidLoginProvider(provider) || LoginFamily(provider) != entry.Family {
		return fmt.Errorf("登录渠道与账号平台不匹配")
	}
	if len([]rune(entry.Label)) > 200 || len(entry.CustomerID) > 512 || len(entry.DeviceMid) > 512 || strings.ContainsAny(entry.DeviceMid, "\r\n\x00") {
		return fmt.Errorf("账号信息格式无效")
	}
	if len(entry.Tokens) == 0 || len(entry.Tokens) > 32 {
		return fmt.Errorf("账号凭据无效")
	}
	for key, value := range entry.Tokens {
		if key == "" || len(key) > 100 || len(value) > 128<<10 || strings.ContainsAny(value, "\r\n\x00") || strings.HasPrefix(value, "enc:") {
			return fmt.Errorf("账号凭据格式无效，请使用导出的 JSON 文件")
		}
	}
	if entry.Tokens["zcode_jwt"] == "" && entry.Tokens["web_jwt"] == "" {
		return fmt.Errorf("缺少客户端或网页凭据")
	}
	identity := ""
	if token := entry.Tokens["zcode_jwt"]; token != "" {
		identity = LoginIdentity(token)
		if entry.Tokens["active_provider"] != "" && (identity == "" || len(strings.Split(token, ".")) != 3) {
			return fmt.Errorf("缺少有效的 ZCode 登录身份")
		}
	} else {
		payload := JwtPayload(entry.Tokens["web_jwt"])
		identity = shared.Str(shared.First(payload["customer_id"], payload["user_id"]))
	}
	if identity != "" {
		if entry.CustomerID != "" && entry.CustomerID != identity {
			return fmt.Errorf("账号 ID 与凭据不一致")
		}
		entry.CustomerID = identity
	}
	if raw := entry.Tokens["provider_user_info"]; raw != "" {
		var profile shared.M
		if json.Unmarshal([]byte(raw), &profile) != nil || profile == nil || shared.Truth(profile["user_id"]) && shared.Str(profile["user_id"]) != identity {
			return fmt.Errorf("用户资料与登录身份不一致")
		}
		entry.Tokens["provider_user_info"] = shared.JSON(LoginProfile(profile))
	}
	if raw := entry.Tokens["linked_bigmodel"]; raw != "" {
		var linked shared.M
		if json.Unmarshal([]byte(raw), &linked) != nil || identity == "" || shared.Str(linked["userId"]) != identity || shared.Str(linked["customerId"]) == "" || shared.Str(linked["accessToken"]) == "" {
			return fmt.Errorf("BigModel 关联凭据与登录身份不一致")
		}
		if provider == "zai_cn" && (entry.Tokens["business_token"] != "" && entry.Tokens["business_token"] != shared.Str(linked["accessToken"]) || entry.Tokens["business_customer_id"] != "" && entry.Tokens["business_customer_id"] != shared.Str(linked["customerId"])) {
			return fmt.Errorf("BigModel 关联与业务凭据不一致")
		}
	}
	if kind := entry.Tokens["provider_access_kind"]; kind != "" && kind != "business" && kind != "oauth" {
		return fmt.Errorf("渠道凭据类型无效")
	}
	if provider == "zai" && entry.Tokens["provider_access_kind"] == "oauth" && entry.Tokens["oauth_access"] != "" && entry.Tokens["oauth_access"] != entry.Tokens["provider_access_token"] {
		return fmt.Errorf("Z.ai OAuth 凭据不一致")
	}
	for _, expiry := range []*int64{entry.WebCookieExpiresAt, entry.BusinessTokenExpiresAt} {
		if expiry != nil && (*expiry < 0 || *expiry > 9007199254740991) {
			return fmt.Errorf("凭据到期时间无效")
		}
	}
	return nil
}

func (entry TransferEntry) IdentityKeys() []string {
	keys := []string{}
	provider := LoginProvider(entry.Family, entry.Tokens)
	if entry.CustomerID != "" {
		keys = append(keys, provider+":id:"+entry.CustomerID)
	}
	for _, kind := range []string{"zcode_jwt", "web_jwt", "business_token"} {
		if token := entry.Tokens[kind]; token != "" {
			keys = append(keys, provider+":"+kind+":"+shared.Hash(token))
		}
	}
	return keys
}

// Normalize the registration module's Magpie export before using the ordinary
// transactional importer. An OAuth refresh envelope is metadata, not a token.
func DecodeImport(value any) (TransferFile, error) {
	var file TransferFile
	var data []byte
	switch raw := value.(type) {
	case json.RawMessage:
		data = raw
		if len(raw) > 0 && raw[0] == '"' {
			// Older clients send the entire file as a JSON string.
			var text string
			if json.Unmarshal(raw, &text) != nil {
				return file, fmt.Errorf("账号文件必须是有效的 JSON 对象")
			}
			data = []byte(text)
		}
	case []byte:
		data = raw
	case string:
		data = []byte(raw)
	default:
		data = shared.JSONBytes(raw)
	}
	data = shared.TrimJSONBOM(data)
	// TransferFile writes "format" first. Decode these exports directly.
	// For other field orders, distinguish the exact "format" key from
	// Magpie before Go's case-insensitive struct decoder runs.
	native := bytes.HasPrefix(bytes.TrimSpace(data), []byte(`{"format"`))
	var document map[string]json.RawMessage
	if !native {
		if json.Unmarshal(data, &document) != nil || document == nil {
			return file, fmt.Errorf("账号文件必须是有效的 JSON 对象")
		}
		_, native = document["format"]
	}
	if native {
		err := json.Unmarshal(data, &file)
		if _, invalid := err.(*json.SyntaxError); invalid {
			return file, fmt.Errorf("账号文件必须是有效的 JSON 对象")
		}
		if err != nil || file.Format != TransferFormat || file.Version != TransferVersion {
			return file, fmt.Errorf("账号文件格式或版本不支持")
		}
		return file, nil
	}
	var entries map[string]struct {
		Type      string          `json:"type"`
		Access    string          `json:"access"`
		Refresh   json.RawMessage `json:"refresh"`
		AccountID string          `json:"accountId"`
		UID       string          `json:"uid"`
	}
	if json.Unmarshal(document["zcode"], &entries) != nil || len(entries) == 0 || len(entries) > 10000 {
		return file, fmt.Errorf("请选择本程序的账号导出文件或 magpie-zcode-auth 账号文件")
	}
	file.Format, file.Version = TransferFormat, TransferVersion
	for i, key := range slices.Sorted(maps.Keys(entries)) {
		entry := entries[key]
		var refresh struct {
			Site   string `json:"site"`
			Device string `json:"device"`
			JWT    string `json:"jwt"`
		}
		raw := entry.Refresh
		var text string
		if json.Unmarshal(raw, &text) == nil {
			raw = []byte(text)
		}
		identity := LoginIdentity(entry.Access)
		if entry.Type != "oauth" || json.Unmarshal(raw, &refresh) != nil || refresh.Site != "zai" ||
			refresh.Device == "" || refresh.JWT != entry.Access || identity == "" || entry.UID != identity || strings.TrimSpace(entry.AccountID) == "" {
			return file, fmt.Errorf("第 %d 个注册账号缺少完整的 CLI OAuth 凭据，或身份、设备与凭据不一致", i+1)
		}
		tokens, _, err := NewLoginTokens("zai", entry.Access, shared.M{"email": entry.AccountID})
		if err != nil {
			return file, fmt.Errorf("第 %d 个注册账号：%w", i+1, err)
		}
		plain := map[string]string{}
		for key, value := range tokens {
			if value != nil {
				plain[key] = shared.Str(value)
			}
		}
		file.Accounts = append(file.Accounts, TransferEntry{Label: entry.AccountID, Family: "zai", CustomerID: identity, DeviceMid: refresh.Device, Tokens: plain})
	}
	return file, nil
}
