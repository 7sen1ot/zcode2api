package captcha

import (
	"time"

	"zcode2api/internal/fault"
	"zcode2api/internal/shared"
)

// Aliyun rejects V3 tickets over 90 seconds old (F019).
const (
	MaxTicketTTL = 90 * time.Second
	// Leave time for the business request to reach the verifier.
	CaptchaTicketSafetyMargin = 5 * time.Second
)

const (
	CaptchaPurposeClaim          = "claim"
	CaptchaPurposeBatchClaim     = "batch_claim"
	CaptchaPurposeScheduledClaim = "scheduled_claim"
	MaxCaptchaSessions           = 128
)

func CaptchaScopeChanged() *fault.Failure {
	return &fault.Failure{Kind: "server", Code: "captcha_config_changed", Message: "验证账号、用途或场景已更新，请重新验证", Retryable: true}
}

func CaptchaCredentialVersion(account shared.M, token string) string {
	if token == "" {
		return ""
	}
	return shared.JSONHash([]any{account["id"], account["device_mid"], account["proxy_url"], token})
}
