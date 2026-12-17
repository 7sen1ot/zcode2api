package server

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"zcode2api/internal/fault"
	wire "zcode2api/internal/protocol"
	routing "zcode2api/internal/proxy"
	"zcode2api/internal/shared"
)

const upstreamJSONBodyLimit = 32 << 20

// A native message may omit code. Management endpoints require it. Neither
// should accept an explicit error just because the envelope also says "0".
func upstreamRefused(payload shared.M) bool {
	message, _ := payload["error"].(string)
	if payload["success"] == false || payload["type"] == "error" || strings.TrimSpace(message) != "" || len(shared.Obj(payload["error"])) > 0 {
		return true
	}
	code := payload["code"]
	return code != nil && !shared.CodeIs(code, 0) && !shared.CodeIs(code, 200)
}

type diskJar struct {
	mu      sync.Mutex
	path    string
	cookies map[string]string
	dirty   bool
}

func (a *App) jar(id string) *diskJar {
	// On a cache miss SQLite and disk I/O must not block gateway dispatch.
	a.jarsMu.Lock()
	defer a.jarsMu.Unlock()
	if j := a.jars[id]; j != nil {
		return j
	}
	// A request started before deletion may still ask for the account's jar.
	if exists, err := a.accountExists(id); err != nil || !exists {
		return &diskJar{}
	}
	j := &diskJar{path: filepath.Join(a.data, "cookies", id+".json"), cookies: map[string]string{}}
	if b, e := os.ReadFile(j.path); e == nil {
		for k, v := range shared.Obj(shared.ParseBytes(b, nil)) {
			j.cookies[k] = shared.Str(v)
		}
	}
	a.jars[id] = j
	return j
}

func (j *diskJar) header() string {
	j.mu.Lock()
	defer j.mu.Unlock()
	out := []string{}
	for k, v := range j.cookies {
		out = append(out, k+"="+v)
	}
	return strings.Join(out, "; ")
}

func (j *diskJar) capture(res *http.Response) {
	cookies := res.Cookies()
	if len(cookies) == 0 {
		return
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.path == "" {
		return // Detached by account deletion while the response was in flight.
	}
	now := time.Now()
	for _, c := range cookies {
		old, exists := j.cookies[c.Name]
		if c.MaxAge < 0 || (!c.Expires.IsZero() && c.Expires.Before(now)) {
			j.dirty = j.dirty || exists
			delete(j.cookies, c.Name)
		} else {
			j.dirty = j.dirty || !exists || old != c.Value
			j.cookies[c.Name] = c.Value
		}
	}
	if j.dirty && os.MkdirAll(filepath.Dir(j.path), 0700) == nil {
		j.dirty = os.WriteFile(j.path, shared.JSONBytes(j.cookies), 0600) != nil
	}
}

func clientPlatformID() string {
	p := runtime.GOOS
	if p == "windows" {
		p = "win32"
	}
	arch := runtime.GOARCH
	if arch == "amd64" {
		arch = "x64"
	}
	return p + "-" + arch
}

type upstreamClientKey struct {
	proxy     string
	inference bool
}

func (a *App) client(ctx context.Context) (*http.Client, error) {
	return a.upstreamClient(upstreamClientKey{proxy: routing.SelectedProxy(ctx)})
}

func (a *App) upstreamClient(key upstreamClientKey) (*http.Client, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if c := a.clients[key]; c != nil {
		return c, nil
	}
	if len(a.clients) >= 128 {
		for key, cached := range a.clients {
			cached.CloseIdleConnections()
			delete(a.clients, key)
			break
		}
	}
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.Proxy = nil
	// Suppress automatic Accept-Encoding for inference without changing other API requests.
	if key.inference {
		t.DisableCompression = true
	}
	t.MaxIdleConns = 200
	t.MaxIdleConnsPerHost = 100
	t.IdleConnTimeout = 90 * time.Second
	t.DialContext = (&net.Dialer{Timeout: 20 * time.Second, KeepAlive: 30 * time.Second}).DialContext
	t.ForceAttemptHTTP2 = true
	if proxy := key.proxy; proxy != "" {
		u, e := url.Parse(proxy)
		if e != nil || !routing.ValidProxy(proxy) {
			return nil, fault.Invalid("proxy_url 仅支持 http(s)://host:port")
		}
		t.Proxy = http.ProxyURL(u)
		// Record failures at the proxy dial itself, before DNS resolution loses
		// the configured hostname. Later TLS/target/stream errors remain upstream.
		dial := t.DialContext
		t.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
			connection, err := dial(ctx, network, address)
			if err != nil {
				return nil, routing.NewDialError(err)
			}
			return connection, nil
		}
	}
	c := &http.Client{Transport: t, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	a.clients[key] = c
	return c, nil
}

func (a *App) api(ctx context.Context, account shared.M, method, path, token string, body any, headers shared.M, jar *diskJar) (result fault.ApiResult, err error) {
	if !strings.HasPrefix(path, "https://") && !strings.HasPrefix(path, "http://") {
		path = a.origin + path
	}
	ctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	ctx, release, err := a.pinOutboundProxy(ctx, account)
	if err != nil {
		return fault.ApiResult{}, err
	}
	defer release()
	ctx, finish, failure := a.beginUpstreamRequest(ctx, a.upstreamScope(ctx, account, path, token != "" || shared.Str(headers["Authorization"]) != ""))
	if failure != nil {
		return fault.ApiResult{}, failure
	}
	defer func() {
		if err != nil {
			failure := upstreamRequestFailure(ctx, err)
			finish(failure)
			a.prepareProxyFailover(ctx, failure)
			if routing.ProxyExitFailure(failure) {
				err = failure
			}
		} else {
			finish(result.Failure)
			a.prepareProxyFailover(ctx, result.Failure)
		}
	}()
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(shared.JSONBytes(body))
	}
	req, e := http.NewRequestWithContext(ctx, method, path, reader)
	if e != nil {
		return fault.ApiResult{}, e
	}
	// Keep the header in sync with a versioned URL even if settings changed in flight.
	version := req.URL.Query().Get("app_version")
	if version == "" {
		version = a.zcodeVersion()
	}
	req.Header.Set("User-Agent", "ZCode/"+version)
	req.Header.Set("X-ZCode-App-Version", version)
	req.Header.Set("X-Platform", clientPlatformID())
	req.Header.Set("X-Client-Language", "zh-CN")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, shared.Str(v))
	}
	if jar != nil {
		if s := jar.header(); s != "" {
			req.Header.Set("Cookie", s)
		}
	}
	c, e := a.client(ctx)
	if e != nil {
		return fault.ApiResult{}, e
	}
	res, e := c.Do(req)
	if e != nil {
		return fault.ApiResult{}, e
	}
	defer res.Body.Close()
	if jar != nil {
		jar.capture(res)
	}
	b, e := io.ReadAll(io.LimitReader(res.Body, upstreamJSONBodyLimit+1))
	if e != nil {
		if res.StatusCode == http.StatusTooManyRequests {
			return fault.ApiResult{}, &fault.Failure{Kind: "rate_limit", Code: "rate_limit_error", Status: res.StatusCode, Message: "请求频率受限", Retryable: true, RetryAfter: fault.RetryAfter(res.Header.Get("Retry-After"), time.Now())}
		}
		return fault.ApiResult{}, e
	}
	if len(b) > upstreamJSONBodyLimit {
		return fault.ApiResult{}, fault.Invalid("上游响应超过 32MB")
	}
	decoded := shared.ParseBytes(b, nil)
	j := shared.Obj(decoded)
	result = fault.ApiResult{Status: res.StatusCode, JSON: j, Header: res.Header, OK: res.StatusCode == http.StatusOK && j["code"] != nil && !upstreamRefused(j)}
	if !result.OK {
		// Classification historically uses only the bounded diagnostic prefix.
		if len(b) > fault.FailureBodyLimit {
			b = b[:fault.FailureBodyLimit]
			decoded = shared.ParseBytes(b, nil)
		}
		result.Failure = fault.Classify(fault.ParsedHTTPFailure(res, b, decoded))
	}
	return result, nil
}

func (a *App) customer(ctx context.Context, account shared.M, token string) (fault.ApiResult, error) {
	host := "https://bigmodel.cn"
	if shared.Str(account["family"]) == "zai" {
		host = "https://api.z.ai"
	}
	return a.api(ctx, account, "GET", host+"/api/biz/customer/getCustomerInfo", "", nil, shared.M{"Authorization": token}, nil)
}

func requestMetadataUserID(deviceMid, session string) string {
	return shared.JSON(shared.M{
		"device_id":    deviceMid,
		"account_uuid": "",
		"session_id":   session,
	})
}

func anthropicBetaHeader(values []string, webSearch bool) string {
	seen := map[string]bool{}
	var flags []string
	for _, value := range values {
		for flag := range strings.SplitSeq(value, ",") {
			flag = strings.TrimSpace(flag)
			if flag != "" && !seen[flag] {
				seen[flag] = true
				flags = append(flags, flag)
			}
		}
	}
	if webSearch && !seen[wire.NativeWebSearchBeta] {
		flags = append(flags, wire.NativeWebSearchBeta)
	}
	return strings.Join(flags, ",")
}
