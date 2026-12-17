package config

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	captchasdk "zcode2api/internal/captcha"
	wire "zcode2api/internal/protocol"
	routing "zcode2api/internal/proxy"
	"zcode2api/internal/shared"
)

const (
	InferenceDriver              = "http"
	AccountOperationConcurrency  = 3
	DefaultBalancePollInterval   = 30
	DefaultUsageLogRetentionDays = 7
	DefaultZCodeAppVersion       = "4.2.0"
)

const EditableSettings = "poll_interval_sec poll_jitter_sec poll_concurrency daily_claim_enabled daily_claim_time conversation_affinity_minutes usage_log_retention_days default_reasoning_level aliases retry http outbound_proxy github_update_mirror zcode_app_version zcode_template_mode zcode_subagent_template zcode_subagent_insert_enabled zcode_subagent_harness_enabled zcode_subagent_files_enabled zcode_subagent_comments_enabled zcode_subagent_finishing_work_enabled zcode_subagent_memory_notes_enabled"

// Release model names always resolve to themselves. Discard retired defaults
// from older settings while retaining explicit aliases with supported targets.
func modelAliases(saved shared.M) shared.M {
	out := shared.M{"glm-flash": wire.ModelGLM53Flash}
	for _, id := range wire.SupportedModels() {
		out[strings.ToLower(id)] = id
	}
	for name, value := range saved {
		name = strings.TrimSpace(name)
		target := wire.CanonicalModel(shared.Str(value))
		if name == "" || target == "" || wire.CanonicalModel(name) != "" {
			continue
		}
		out[name] = target
	}
	return out
}

func defaults() shared.M {
	return shared.M{
		"zcode_template_mode": "main", "zcode_subagent_template": "",
		"zcode_subagent_insert_enabled": false, "zcode_subagent_harness_enabled": false,
		"zcode_subagent_files_enabled": false, "zcode_subagent_comments_enabled": false,
		"zcode_subagent_finishing_work_enabled": false, "zcode_subagent_memory_notes_enabled": false,
		"http": shared.M{
			"first_token_timeout_ms": 60000, "idle_timeout_ms": 120000, "total_timeout_ms": 0,
			"captcha": shared.M{
				"playwright_path": "", "browser_path": "", "node_path": "node", "timeout_ms": 30000,
			},
		},
		"web_port": 6789, "gateway_port": 6780, "host": "127.0.0.1", "admin_password": "", "poll_interval_sec": DefaultBalancePollInterval, "poll_jitter_sec": 0, "poll_concurrency": AccountOperationConcurrency, "web_only_ping_min": 30, "conversation_affinity_minutes": 10, "default_reasoning_level": "low",
		"daily_claim_enabled":      true,
		"zcode_app_version":        DefaultZCodeAppVersion,
		"daily_claim_time":         DefaultDailyClaimTime,
		"usage_log_retention_days": DefaultUsageLogRetentionDays,
		"github_update_mirror":     "",
		"retry":                    shared.M{"rate_limit_retry_interval_ms": 1000, "max_attempts": 10, "base_delay_ms": 2000, "backoff_factor": 2, "max_delay_ms": 60000, "jitter": true, "busy_wait_sec": 60, "total_budget_ms": 120000, "min_request_window_sec": 60},
		"aliases":                  modelAliases(nil), "bind_public": false, "proxy_url": "", "outbound_proxy": routing.ProxyDefaults(), "trust_proxy": false, "admin_bind_public": false,
	}
}

// Preserve the former custom mode as subagent with its four sections enabled.
func migrateTemplateSettings(cfg shared.M) {
	if shared.Str(cfg["zcode_template_mode"]) != "subagent_custom" {
		return
	}
	cfg["zcode_template_mode"] = "subagent"
	for _, key := range []string{"zcode_subagent_insert_enabled", "zcode_subagent_harness_enabled", "zcode_subagent_files_enabled", "zcode_subagent_comments_enabled"} {
		if _, present := cfg[key]; !present {
			cfg[key] = true
		}
	}
}

func mergeConfig(base, over shared.M) shared.M {
	return mergeKnownFields(base, base, over)
}

// The override map can be sparse. Resolve known keys against the effective
// configuration without persisting inherited values alongside the edits.
func mergeKnownFields(base, schema, over shared.M) shared.M {
	out := maps.Clone(base)
	for k, v := range over {
		current, known := schema[k]
		if !known {
			continue
		}
		if nested, ok := current.(shared.M); ok && k != "aliases" {
			if fields, ok := v.(shared.M); ok {
				v = mergeKnownFields(shared.Obj(base[k]), nested, fields)
			}
		}
		out[k] = v
	}
	return out
}

// Migrate legacy values before using the console's validation rules. Drop only
// the invalid field so its lower-priority value survives the merge.
func normalizeStartupSettings(values shared.M) {
	migrateTemplateSettings(values)
	if value, ok := values["daily_claim_enabled"]; ok {
		if enabled, err := strconv.ParseBool(strings.TrimSpace(shared.Str(value))); err == nil {
			values["daily_claim_enabled"] = enabled
		}
	}
	if h, m, ok := parseDailyClaimTime(shared.Str(values["daily_claim_time"])); ok {
		values["daily_claim_time"] = fmt.Sprintf("%02d:%02d", h, m)
	}
	if n, ok := shared.ExactInteger(values["poll_concurrency"]); ok && n > AccountOperationConcurrency {
		values["poll_concurrency"] = AccountOperationConcurrency
	}
	for key, value := range values {
		switch key {
		case "aliases":
			values[key] = modelAliases(shared.Obj(value))
		case "outbound_proxy":
			// A malformed section leaves the enable switch unknown. Keep the
			// inherited fields and require an explicit switch to repair the route.
			if _, ok := value.(shared.M); !ok {
				values[key] = shared.M{"enabled": nil}
			}
		case "http":
			if fields, ok := value.(shared.M); ok {
				normalizeHTTP(fields)
			} else {
				delete(values, key)
			}
		case "retry":
			if fields, ok := value.(shared.M); ok {
				normalizeRetry(fields)
			} else {
				delete(values, key)
			}
		default:
			if validateSetting(key, value) != nil {
				delete(values, key)
			}
		}
	}
}

func normalizeHTTP(fields shared.M) {
	for name, value := range fields {
		if options, ok := value.(shared.M); name == "captcha" && ok {
			maps.DeleteFunc(options, func(k string, v any) bool {
				return captchasdk.ValidateCaptchaOptions(shared.M{k: v}) != nil
			})
		} else if validateHTTPField(name, value) != nil {
			delete(fields, name)
		}
	}
}

func normalizeRetry(retry shared.M) {
	for key, value := range retry {
		if !validRetryField(key, value) {
			delete(retry, key)
		}
	}
}

// ResolveStartupConfig returns the effective settings and the sparse overrides
// to persist, so future changes to file defaults still take effect.
func ResolveStartupConfig(base, saved, legacyRetry shared.M) (shared.M, shared.M) {
	clean := mergeKnownFields(shared.M{}, base, saved)
	normalizeStartupSettings(clean)
	// The legacy retry row takes precedence only for fields it supplied.
	retry := mergeKnownFields(shared.M{}, shared.Obj(base["retry"]), legacyRetry)
	normalizeRetry(retry)
	if len(retry) > 0 {
		clean["retry"] = shared.Merge(shared.Obj(clean["retry"]), retry)
	}
	return mergeConfig(base, clean), clean
}

// MergeSettingsUpdate applies validated console edits and checks the resulting
// configuration. Alias edits replace the mapping as a whole.
func MergeSettingsUpdate(current, overrides, changes shared.M) (shared.M, shared.M, error) {
	// Published settings are immutable. Copy only the edited branches.
	next, saved := maps.Clone(current), maps.Clone(overrides)
	for key := range strings.FieldsSeq(EditableSettings) {
		value, present := changes[key]
		if !present {
			continue
		}
		switch key {
		case "outbound_proxy":
			options, err := routing.ResolveOutboundProxy(shared.Obj(current[key]), value)
			if err != nil {
				return nil, nil, err
			}
			next[key] = options
			saved[key] = mergeKnownFields(shared.Obj(saved[key]), options, shared.Obj(value))
		case "http", "retry":
			next[key] = mergeConfig(shared.Obj(current[key]), shared.Obj(value))
			saved[key] = mergeKnownFields(shared.Obj(saved[key]), shared.Obj(current[key]), shared.Obj(value))
		case "aliases":
			next[key] = modelAliases(shared.Obj(value))
			saved[key] = next[key]
		default:
			next[key], saved[key] = value, value
		}
	}
	return next, saved, nil
}

func Load(root, data string) (shared.M, error) {
	cfg := defaults()
	b, e := os.ReadFile(filepath.Join(root, "config.json"))
	if e == nil {
		var c shared.M
		if e = json.Unmarshal(shared.TrimJSONBOM(b), &c); e != nil {
			return nil, fmt.Errorf("config.json 解析失败: %w", e)
		}
		normalizeStartupSettings(c)
		cfg = mergeConfig(cfg, c)
		// Preserve proxy_url deployments without overriding the new enable switch.
		if _, present := c["outbound_proxy"]; !present && shared.Str(cfg["proxy_url"]) != "" {
			cfg["outbound_proxy"] = shared.Merge(routing.ProxyDefaults(), shared.M{"enabled": true, "urls": []any{cfg["proxy_url"]}})
		}
	} else if !os.IsNotExist(e) {
		return nil, e
	}
	if e = os.MkdirAll(data, 0700); e != nil {
		return nil, e
	}
	for env, k := range map[string]string{"ZCODE2API_WEB_PORT": "web_port", "ZCODE2API_GATEWAY_PORT": "gateway_port"} {
		if v, ok := os.LookupEnv(env); ok && v != "" {
			n, e := strconv.Atoi(v)
			if e != nil || n < 0 || n > 65535 {
				return nil, fmt.Errorf("%s 端口无效", env)
			}
			cfg[k] = n
		}
	}
	for env, k := range map[string]string{"ZCODE2API_HOST": "host", "ZCODE2API_ADMIN_PASSWORD": "admin_password"} {
		if v := os.Getenv(env); v != "" {
			cfg[k] = v
		}
	}
	if !shared.Truth(cfg["admin_password"]) {
		p := filepath.Join(data, "admin-password.txt")
		b, e := os.ReadFile(p)
		if e == nil {
			cfg["admin_password"] = strings.TrimSpace(string(b))
		} else if os.IsNotExist(e) {
			cfg["admin_password"] = shared.Random(9)
			if e = os.WriteFile(p, []byte(shared.Str(cfg["admin_password"])), 0600); e != nil {
				return nil, e
			}
		} else {
			return nil, e
		}
	}
	return cfg, nil
}
