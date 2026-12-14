package fault

import (
	"net/http"
	"strings"
	"unicode/utf8"

	"zcode2api/internal/shared"
)

const FailureBodyLimit = 64 << 10

// LoggedFailure restores the stored classification and original message for
// both usage and claim logs. Older rows may only have the summary columns.
func LoggedFailure(code, message string, rawDetail any) *Failure {
	if text, ok := rawDetail.(string); ok {
		rawDetail = shared.Parse(text, nil)
	}
	detail := shared.Obj(rawDetail)
	if original := shared.Str(detail["message"]); original != "" {
		message = original
	}
	return &Failure{
		Code:       code,
		Message:    message,
		Kind:       shared.Str(detail["kind"]),
		Status:     int(shared.Integer(shared.First(detail["http_status"], detail["status"]))),
		VerifyCode: shared.Str(detail["verify_code"]),
		Detail:     detail,
	}
}

// Keep diagnostics separate from the short message returned by the gateway.
func FailureDetail(f *Failure) shared.M {
	detail := shared.Clone(f.Detail)
	if detail["message"] == nil {
		detail["message"] = BoundedFailureText(f.Message)
	}
	if detail["code"] == nil && f.Code != "" {
		detail["code"] = f.Code
	}
	if f.Kind != "" {
		detail["kind"] = f.Kind
	}
	if f.Status > 0 {
		detail["status"] = f.Status
	}
	if f.VerifyCode != "" {
		detail["verify_code"] = f.VerifyCode
	}
	return detail
}

func BoundedFailureText(value string) string {
	if len(value) <= FailureBodyLimit {
		return value
	}
	end := FailureBodyLimit
	for end > 0 && !utf8.RuneStart(value[end]) {
		end--
	}
	return value[:end] + "\n…（内容已截断）"
}

var failureKeySeparators = strings.NewReplacer("-", "", "_", "")

// RedactSecrets masks non-empty credentials echoed in diagnostic text.
func RedactSecrets(text string, secrets []string) string {
	for _, secret := range secrets {
		if secret != "" {
			text = strings.ReplaceAll(text, secret, "[REDACTED]")
		}
	}
	return text
}

func redactFailureValue(value any, secrets []string) any {
	switch v := value.(type) {
	case map[string]any:
		out := shared.M{}
		for key, item := range v {
			name := strings.ToLower(failureKeySeparators.Replace(key))
			key = RedactSecrets(key, secrets)
			if strings.Contains(name, "token") && !strings.Contains(name, "tokens") || strings.Contains(name, "password") || strings.Contains(name, "secret") || strings.Contains(name, "cookie") || strings.Contains(name, "authorization") || strings.Contains(name, "apikey") || strings.Contains(name, "verifyparam") {
				out[key] = "[REDACTED]"
			} else {
				out[key] = redactFailureValue(item, secrets)
			}
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = redactFailureValue(item, secrets)
		}
		return out
	case string:
		return RedactSecrets(v, secrets)
	default:
		return value
	}
}

// ParsedFailureBody redacts the same decoded value used to classify the error.
// Keep the raw text as a fallback for incomplete or non-JSON responses.
func ParsedFailureBody(raw string, value any, secrets ...string) string {
	if value != nil {
		return BoundedFailureText(shared.JSON(redactFailureValue(value, secrets)))
	}
	return BoundedFailureText(RedactSecrets(raw, secrets))
}

func FailureResponseHeaders(headers http.Header, secrets ...string) shared.M {
	out := shared.M{}
	// Never persist response cookies or authentication headers.
	for _, key := range []string{"Content-Type", "Retry-After", "X-Request-Id", "Request-Id", "X-Trace-Id", "Trace-Id", "X-Zcode-Trace-Id", "X-Query-Id", "Traceparent"} {
		if value := headers.Get(key); value != "" {
			out[key] = BoundedFailureText(RedactSecrets(value, secrets))
		}
	}
	return out
}
