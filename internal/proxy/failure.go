package proxy

import (
	"context"
	"errors"
	"net"
	"net/url"
	"strings"
	"time"

	"zcode2api/internal/fault"
	"zcode2api/internal/shared"
)

func AsProxyFailure(err error) *fault.Failure {
	var failure *fault.Failure
	if errors.As(err, &failure) {
		return failure
	}
	return &fault.Failure{Kind: "server", Code: "proxy_unavailable", Message: "出站代理不可用，请检查代理设置或运行环境"}
}

func ProxyFailure(code, message string) error {
	return &fault.Failure{Kind: "server", Code: code, Message: message}
}

// Escalate repeated failures without shortening an existing cooldown or Retry-After.
func ProxyCooldownUntil(previous, now time.Time, minimum, maximum, retryAfter time.Duration) time.Time {
	delay := max(minimum, retryAfter)
	if previous.After(now) {
		delay = max(retryAfter, min(maximum, max(delay, previous.Sub(now)*2)))
	}
	return shared.MaxTime(previous, now.Add(delay))
}

// Account refusals, ticket and runtime failures do not identify a broken exit.
func ProxyExitFailure(failure *fault.Failure) bool {
	switch failure.Code {
	case "proxy_auth_failed", "proxy_connection_failed":
		return true
	}
	return false
}

// A failed request through a proxy does not by itself identify a failed proxy.
// Only connection errors naming the proxy hop can quarantine the route.
type ProxyDialError struct{ error }

func NewDialError(err error) error { return &ProxyDialError{err} }

func (e *ProxyDialError) Unwrap() error { return e.error }

func TransportFailure(ctx context.Context, err error) *fault.Failure {
	f := &fault.Failure{Kind: "network", Code: "network", Message: "上游连接失败", Retryable: true, Detail: shared.M{"message": fault.BoundedFailureText(err.Error())}}
	address := SelectedProxy(ctx)
	if address == "" || ctx.Err() != nil {
		return f
	}
	var dialError *ProxyDialError
	if errors.As(err, &dialError) {
		f.Code, f.Message = "proxy_connection_failed", "代理连接失败"
		return f
	}
	proxy, parseErr := url.Parse(address)
	if parseErr != nil {
		return f
	}
	for cause := err; cause != nil; cause = errors.Unwrap(cause) {
		if cause.Error() == "Proxy Authentication Required" {
			f.Code, f.Message = "proxy_auth_failed", "代理认证失败"
			return f
		}
	}
	var operation *net.OpError
	if errors.As(err, &operation) {
		port := proxy.Port()
		if port == "" {
			port = "80"
			if proxy.Scheme == "https" {
				port = "443"
			}
		}
		proxyHop := operation.Op == "proxyconnect"
		if operation.Op == "dial" && operation.Addr != nil {
			host, targetPort, splitErr := net.SplitHostPort(operation.Addr.String())
			proxyHop = splitErr == nil && strings.EqualFold(host, proxy.Hostname()) && targetPort == port
		}
		var dns *net.DNSError
		if operation.Op == "dial" && errors.As(operation, &dns) && strings.EqualFold(dns.Name, proxy.Hostname()) {
			proxyHop = true
		}
		if proxyHop {
			f.Code, f.Message = "proxy_connection_failed", "代理连接失败"
		}
	}
	return f
}
