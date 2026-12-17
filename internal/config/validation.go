package config

import (
	"encoding/json"
	"fmt"
	"math"
	"net/url"
	"regexp"
	"strings"
	"time"

	captchasdk "zcode2api/internal/captcha"
	wire "zcode2api/internal/protocol"
	"zcode2api/internal/shared"
)

const MaxUsageLogRetentionDays = (1<<63 - 1) / int64(24*time.Hour)

var zcodeAppVersionPattern = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+$`)

func ValidZCodeAppVersion(value any) bool {
	version, ok := value.(string)
	return ok && len(version) <= 32 && zcodeAppVersionPattern.MatchString(version)
}

func ValidUsageLogRetentionDays(value any) bool {
	return shared.IntegerInRange(value, 1, MaxUsageLogRetentionDays)
}

// Files, the admin API and compiled defaults use different Go number types.
func settingNumber(value any, minimum, maximum float64) bool {
	switch value.(type) {
	case int, int64, float64, json.Number:
		n := shared.Num(value)
		return n >= minimum && n <= maximum
	}
	return false
}

const (
	maxSeconds      = math.MaxInt64 / int64(time.Second)
	maxMilliseconds = math.MaxInt64 / int64(time.Millisecond)
)

func validRetryField(key string, value any) bool {
	switch key {
	case "jitter":
		_, ok := value.(bool)
		return ok
	case "max_attempts":
		return shared.IntegerInRange(value, 1, math.MaxInt)
	case "backoff_factor":
		return settingNumber(value, 0, math.MaxFloat64)
	case "base_delay_ms", "max_delay_ms", "rate_limit_retry_interval_ms", "total_budget_ms":
		return settingNumber(value, 0, float64(maxMilliseconds))
	case "busy_wait_sec", "min_request_window_sec":
		return settingNumber(value, 0, float64(maxSeconds))
	}
	return true // Retired keys are discarded when merging.
}

func GitHubUpdateMirror(value any) (string, error) {
	base, ok := value.(string)
	if ok {
		base = strings.TrimSpace(base)
		if base == "" {
			return "", nil
		}
		u, err := url.Parse(base)
		if err == nil && len(base) <= 2048 && u.Scheme == "https" && u.Hostname() != "" &&
			u.User == nil && !u.ForceQuery && !strings.ContainsAny(base, "?#") {
			return strings.TrimRight(u.String(), "/"), nil
		}
	}
	return "", fmt.Errorf("GitHub 镜像基址须为 HTTPS URL，可留空，基址中请勿填写凭据、查询参数或片段")
}

func validateHTTPField(key string, value any) error {
	switch key {
	case "captcha":
		return captchasdk.ValidateCaptchaOptions(value)
	case "first_token_timeout_ms", "idle_timeout_ms", "total_timeout_ms":
		minimum := float64(1)
		if key == "total_timeout_ms" {
			minimum = 0
		}
		if !settingNumber(value, minimum, float64(maxMilliseconds)) {
			return fmt.Errorf("%s 超时设置无效", key)
		}
	}
	return nil
}

// Proxy validation needs the merged route. MergeSettingsUpdate handles it once.
func ValidateSettings(changes shared.M) error {
	for key, value := range changes {
		if err := validateSetting(key, value); err != nil {
			return err
		}
	}
	return nil
}

func validateSetting(key string, value any) error {
	switch key {
	case "zcode_app_version":
		if !ValidZCodeAppVersion(value) {
			return fmt.Errorf("ZCode 上游版本须为三段数字，例如 4.2.0")
		}
	case "github_update_mirror":
		_, err := GitHubUpdateMirror(value)
		return err
	case "usage_log_retention_days":
		if !ValidUsageLogRetentionDays(value) {
			return fmt.Errorf("调用记录保留天数须为 1 到 %d 之间的整数", MaxUsageLogRetentionDays)
		}
	case "zcode_template_mode":
		if value != wire.TemplateMain && value != wire.TemplateSubagent {
			return fmt.Errorf("模板模式仅支持 main 或 subagent")
		}
	case "daily_claim_enabled", "zcode_subagent_insert_enabled", "zcode_subagent_harness_enabled",
		"zcode_subagent_files_enabled", "zcode_subagent_comments_enabled", "zcode_subagent_finishing_work_enabled", "zcode_subagent_memory_notes_enabled":
		if _, ok := value.(bool); !ok {
			return fmt.Errorf("%s 必须为布尔值", key)
		}
	case "zcode_subagent_template":
		custom, ok := value.(string)
		if !ok || len(custom) > wire.MaxCustomTemplateBytes {
			return fmt.Errorf("自定义模板必须为不超过 256 KiB 的文本")
		}
	case "inference_driver":
		// Older settings clients still submit this fixed field.
		if shared.Str(value) != InferenceDriver {
			return fmt.Errorf("网关仅支持 HTTP 直连")
		}
	case "poll_interval_sec":
		if !settingNumber(value, 1, float64(maxSeconds)) {
			return fmt.Errorf("poll_interval_sec 必须大于等于 1")
		}
	case "poll_jitter_sec":
		if !settingNumber(value, 0, float64(maxSeconds)) {
			return fmt.Errorf("poll_jitter_sec 必须是非负秒数")
		}
	case "poll_concurrency":
		if !shared.IntegerInRange(value, 1, AccountOperationConcurrency) {
			return fmt.Errorf("poll_concurrency 必须是 1 到 %d 的整数", AccountOperationConcurrency)
		}
	case "daily_claim_time":
		if !validDailyClaimTime(shared.Str(value)) {
			return fmt.Errorf("daily_claim_time 须为 00:00–23:59 的 HH:MM 时间")
		}
	case "conversation_affinity_minutes":
		if !settingNumber(value, 0, 10080) {
			return fmt.Errorf("conversation_affinity_minutes 须为 0 到 10080 的分钟数")
		}
	case "default_reasoning_level":
		if !ValidLevel(shared.Str(value)) {
			return fmt.Errorf("思考档位须为 low/high/max")
		}
	case "http", "retry", "aliases":
		fields, ok := value.(shared.M)
		if !ok {
			return fmt.Errorf("%s 必须为配置对象", key)
		}
		for name, v := range fields {
			switch key {
			case "http":
				if err := validateHTTPField(name, v); err != nil {
					return err
				}
			case "retry":
				if !validRetryField(name, v) {
					return fmt.Errorf("retry.%s 设置无效", name)
				}
			case "aliases":
				id := wire.CanonicalModel(shared.Str(v))
				if id == "" {
					return fmt.Errorf("别名 %q 的目标模型不受支持", name)
				}
				if model := wire.CanonicalModel(name); model != "" && model != id {
					return fmt.Errorf("%s 只能映射到同名上游模型", name)
				}
			}
		}
	}
	return nil
}

func ValidLevel(s string) bool { return s == "low" || s == "high" || s == "max" }

func thinkingOff(value any) bool {
	switch v := value.(type) {
	case bool:
		return !v
	case string:
		switch strings.ToLower(strings.TrimSpace(v)) {
		case "none", "disabled", "off", "false":
			return true
		}
	}
	return false
}

func Effort(b shared.M) (string, error) {
	reasoningOptions := shared.Obj(b["reasoning"])
	reasoning := reasoningOptions["effort"]
	if s, ok := b["reasoning"].(string); ok {
		reasoning = s
	}
	thinking := shared.Obj(b["thinking"])
	for _, value := range []any{thinking["type"], thinking["enabled"], b["thinking"], b["enable_thinking"], b["reasoning"], reasoningOptions["enabled"]} {
		if thinkingOff(value) {
			return "none", nil
		}
	}
	shorthand, _ := b["thinking"].(string)
	levels := []any{shared.Obj(b["output_config"])["effort"], b["reasoning_effort"], b["thinking_level"], b["reasoningLevel"], reasoning}
	if shorthand != "" {
		levels = append(levels, shorthand)
	}
	// A second spelling of effort must not mask an explicit request to turn thinking off.
	for _, value := range levels {
		if thinkingOff(value) {
			return "none", nil
		}
	}
	raw := shared.First(levels...)
	if raw == nil {
		switch shared.Str(thinking["type"]) {
		case "enabled", "adaptive":
			n := shared.Num(thinking["budget_tokens"])
			if n >= 24000 {
				return "max", nil
			}
			if n >= 8000 || n == 0 {
				return "high", nil
			}
			return "low", nil
		}
		return "", nil
	}
	switch strings.TrimSpace(shared.Lower(raw)) {
	case "low", "minimal":
		return "low", nil
	case "max", "xhigh":
		return "max", nil
	case "high", "medium", "default", "enabled":
		return "high", nil
	}
	return "", fmt.Errorf("无法识别请求的思考档位，可使用 low、high、max 或 none")
}
