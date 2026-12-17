package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"

	settings "zcode2api/internal/config"
	"zcode2api/internal/fault"
	"zcode2api/internal/shared"
)

func writeJSON(w http.ResponseWriter, status int, v any) {
	if data, ok := v.(json.RawMessage); ok {
		writeJSONBytes(w, status, data)
		return
	}
	writeJSONBytes(w, status, shared.JSONBytes(v))
}

func writeJSONBytes(w http.ResponseWriter, status int, data []byte) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(data)
}

func readBodyBytes(w http.ResponseWriter, r *http.Request) ([]byte, error) {
	defer r.Body.Close()
	b, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 32<<20))
	if err != nil {
		var tooLarge *http.MaxBytesError
		var networkError net.Error
		transportError := errors.As(err, &networkError) || errors.Is(err, io.ErrUnexpectedEOF)
		switch {
		case errors.As(err, &tooLarge):
			return nil, &fault.Failure{Status: http.StatusRequestEntityTooLarge, Kind: "invalid", Code: "body_too_large", Message: "请求体超过限制", LocalOnly: true}
		case networkError != nil && networkError.Timeout() || r.Context().Err() == context.DeadlineExceeded:
			return nil, &fault.Failure{Status: http.StatusRequestTimeout, Kind: "invalid", Code: "request_body_timeout", Message: "读取请求体超时", LocalOnly: true}
		// net/http also cancels the context on a connection read error.
		case errors.Is(err, context.Canceled) || r.Context().Err() == context.Canceled && !transportError:
			return nil, &fault.Failure{Status: 499, Kind: "canceled", Code: "canceled", Message: "请求已取消", LocalOnly: true}
		default:
			return nil, &fault.Failure{Status: http.StatusBadRequest, Kind: "invalid", Code: "request_body_read_error", Message: "未能完整读取请求体", LocalOnly: true}
		}
	}
	if len(bytes.TrimSpace(b)) == 0 {
		return []byte("{}"), nil
	}
	return b, nil
}

func readBody(w http.ResponseWriter, r *http.Request) (shared.M, error) {
	b, err := readBodyBytes(w, r)
	if err != nil {
		return nil, err
	}
	v := shared.ParseBytes(b, nil)
	m, ok := v.(map[string]any)
	if !ok {
		return nil, fault.Invalid("请求体必须为 JSON 对象")
	}
	return m, nil
}

func (a *App) ip(r *http.Request) string {
	ip, _, e := net.SplitHostPort(r.RemoteAddr)
	if e != nil {
		ip = r.RemoteAddr
	}
	if shared.Truth(a.configValue("trust_proxy")) {
		if f := r.Header.Get("X-Forwarded-For"); f != "" {
			return strings.TrimSpace(strings.Split(f, ",")[0])
		}
	}
	return ip
}

func (a *App) health(w http.ResponseWriter, r *http.Request, scope string) bool {
	if r.Method != "GET" {
		return false
	}
	switch r.URL.Path {
	case "/healthz":
		writeJSON(w, 200, shared.M{"ok": true, "scope": scope, "version": a.version, "inference_driver": settings.InferenceDriver, "backend": "go", "ts": shared.NowMS()})
		return true
	case "/readyz":
		row, err := a.queryRow(r.Context(), "SELECT COUNT(*) n FROM accounts WHERE status='active'")
		if err != nil {
			writeJSON(w, http.StatusServiceUnavailable, shared.M{"ok": false, "scope": scope, "error": "暂时无法读取账号状态"})
			return true
		}
		n := shared.Integer(row["n"])
		status := 200
		if n == 0 {
			status = 503
		}
		writeJSON(w, status, shared.M{"ok": n > 0, "scope": scope, "active_accounts": n, "inference_driver": settings.InferenceDriver})
		return true
	}
	return false
}

func (a *App) guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if v := recover(); v != nil {
				a.log.Printf("request panic: %v", v)
				writeJSON(w, 500, shared.M{"ok": false, "error": "内部服务错误"})
			}
		}()
		next.ServeHTTP(w, r)
	})
}

func bearer(r *http.Request) string {
	s := r.Header.Get("Authorization")
	if strings.HasPrefix(s, "Bearer ") {
		return strings.TrimSpace(s[7:])
	}
	return strings.TrimSpace(r.Header.Get("X-Api-Key"))
}
