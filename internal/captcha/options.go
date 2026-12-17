package captcha

import (
	"fmt"
	"strings"

	"zcode2api/internal/shared"
)

func ValidateCaptchaOptions(value any) error {
	options, ok := value.(map[string]any)
	if !ok {
		return fmt.Errorf("http.captcha 必须为配置对象")
	}
	for key, value := range options {
		switch key {
		case "mode", "claim_runtime", "jsdom_path", "simulate_canvas_webgl", "ticket_ttl_ms",
			"browser_backend", "browser_headless", "browser_display":
			// Older consoles still submit these fields. Config merging drops retired keys.
			continue
		case "node_path", "playwright_path", "browser_path":
			text, ok := value.(string)
			if !ok || strings.ContainsAny(text, "\r\n\x00") || (key == "node_path" && strings.TrimSpace(text) == "") {
				return fmt.Errorf("http.captcha.%s 路径无效", key)
			}
		case "timeout_ms":
			if !shared.IntegerInRange(value, 5000, 120000) {
				return fmt.Errorf("http.captcha.timeout_ms 须为 5000 到 120000 的整数")
			}
		default:
			return fmt.Errorf("未知安全验证设置 http.captcha.%s", key)
		}
	}
	return nil
}
