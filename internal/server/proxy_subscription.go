package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"zcode2api/internal/fault"
	"zcode2api/internal/platform"
	routing "zcode2api/internal/proxy"
	"zcode2api/internal/shared"
)

type managedProxyRuntime struct {
	fingerprint string
	endpoints   []routing.ProxyEndpoint
	expires     time.Time
	references  int
	retired     bool
	done        chan struct{}
	stopOnce    sync.Once
	stopFn      func()
}

func subscriptionRefreshInterval(options shared.M) time.Duration {
	return time.Duration(max(60, shared.Num(options["refresh_interval_sec"]))) * time.Second
}

func (runtime *managedProxyRuntime) stop() { runtime.stopOnce.Do(runtime.stopFn) }

func (runtime *managedProxyRuntime) alive() bool {
	select {
	case <-runtime.done:
		return false
	default:
		return true
	}
}

func (a *App) acquireManagedProxy(ctx context.Context, generation uint64) (*managedProxyRuntime, error) {
	manager := &a.proxies
	for {
		manager.mu.Lock()
		if manager.closing || ctx.Err() != nil || generation != manager.generation {
			manager.mu.Unlock()
			return nil, routing.ProxyFailure("proxy_canceled", "代理准备已取消")
		}
		if current := manager.current; current != nil && current.alive() && time.Now().Before(current.expires) {
			current.references++
			manager.mu.Unlock()
			return current, nil
		}
		if manager.refreshing == nil {
			break
		}
		ready := manager.refreshing
		manager.mu.Unlock()
		select {
		case <-ready:
		case <-ctx.Done():
			return nil, routing.ProxyFailure("proxy_canceled", "代理准备已取消")
		}
	}
	// Fetch and launch outside the selection lock. Settings can retire this
	// generation while a refresh is in progress.
	options := manager.options
	previous := manager.current
	ready := make(chan struct{})
	manager.refreshing = ready
	manager.mu.Unlock()
	nodes, err := a.subscriptionNodes(ctx, options)
	var next *managedProxyRuntime
	if err == nil {
		fp := routing.SubscriptionFingerprint(nodes)
		if previous != nil && previous.alive() && previous.fingerprint == fp {
			manager.mu.Lock()
			if manager.closing || generation != manager.generation {
				close(ready)
				manager.mu.Unlock()
				return nil, routing.ProxyFailure("proxy_canceled", "代理配置已变更或服务已停止")
			}
			if manager.current == previous && previous.alive() {
				previous.expires = time.Now().Add(subscriptionRefreshInterval(options))
				previous.references++
				manager.refreshing = nil
				close(ready)
				manager.mu.Unlock()
				return previous, nil
			}
			manager.mu.Unlock()
		}
		next, err = a.startManagedProxyWithNodes(ctx, options, nodes, fp)
	}
	manager.mu.Lock()
	close(ready)
	if manager.closing || generation != manager.generation {
		manager.mu.Unlock()
		if next != nil {
			next.stop()
		}
		return nil, routing.ProxyFailure("proxy_canceled", "代理配置已变更或服务已停止")
	}
	manager.refreshing = nil
	current := manager.current
	if err != nil {
		// A transient refresh failure must not discard a working configuration.
		// Changing the URL/filter/path never silently falls back to an old source.
		if current != nil && current.alive() && ctx.Err() == nil {
			current.expires = time.Now().Add(time.Minute)
			current.references++
			manager.mu.Unlock()
			return current, nil
		}
		manager.mu.Unlock()
		return nil, err
	}
	next.references = 1
	manager.current = next
	a.setProxyEndpointsLocked(next.endpoints, current == nil)
	if manager.runtimes == nil {
		manager.runtimes = map[*managedProxyRuntime]bool{}
	}
	manager.runtimes[next] = true
	retired := manager.retireLocked(current)
	manager.mu.Unlock()
	if retired != nil {
		retired.stop()
	}
	return next, nil
}

// Return only runtimes the caller can stop immediately after unlocking.
func (manager *outboundProxyManager) retireLocked(runtime *managedProxyRuntime) *managedProxyRuntime {
	if runtime == nil {
		return nil
	}
	runtime.retired = true
	if runtime.references > 0 {
		return nil
	}
	delete(manager.runtimes, runtime)
	return runtime
}

func (a *App) releaseManagedProxy(runtime *managedProxyRuntime) {
	a.proxies.mu.Lock()
	runtime.references--
	stop := runtime.retired && runtime.references == 0
	if stop {
		delete(a.proxies.runtimes, runtime)
	}
	a.proxies.mu.Unlock()
	if stop {
		runtime.stop()
	}
}

func (a *App) subscriptionNodes(ctx context.Context, options shared.M) ([]routing.SubscriptionNode, error) {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil // Subscription bootstrap never recursively uses this pool.
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: 15 * time.Second, CheckRedirect: func(request *http.Request, via []*http.Request) error {
		if len(via) >= 3 || request.URL.Scheme != "https" || request.URL.User != nil {
			return fmt.Errorf("subscription redirect rejected")
		}
		return nil
	}}
	rawURL, filter := shared.Str(options["subscription_url"]), shared.Str(options["subscription_filter"])
	var lastErr error
	for _, userAgent := range []string{"clash.meta", ""} {
		request, err := http.NewRequestWithContext(ctx, "GET", rawURL, nil)
		if err != nil {
			return nil, routing.ProxyFailure("proxy_subscription_invalid", "订阅地址无效")
		}
		if userAgent != "" {
			request.Header.Set("User-Agent", userAgent)
		}
		response, err := client.Do(request)
		if err != nil {
			return nil, routing.ProxyFailure("proxy_subscription_unavailable", "拉取订阅失败，请检查服务器网络及订阅地址")
		}
		body, readErr := io.ReadAll(io.LimitReader(response.Body, (2<<20)+1))
		response.Body.Close()
		if response.StatusCode != http.StatusOK {
			failure := &fault.Failure{Kind: "server", Code: "proxy_subscription_unavailable", Status: response.StatusCode,
				Message: fmt.Sprintf("代理订阅获取失败（HTTP %d）", response.StatusCode)}
			// Recognize only known authentication errors; never expose response bodies
			// or request errors, which can contain the private subscription URL.
			text := strings.ToLower(string(body))
			if response.StatusCode == http.StatusUnauthorized || (response.StatusCode == http.StatusForbidden &&
				(strings.Contains(text, "token is error") || strings.Contains(text, "invalid token") || strings.Contains(text, "token expired"))) {
				failure.Code = "proxy_subscription_auth_failed"
				failure.Message = fmt.Sprintf("订阅令牌错误或已失效（HTTP %d），请重新复制有效订阅链接", response.StatusCode)
			}
			return nil, failure
		}
		if readErr != nil {
			return nil, routing.ProxyFailure("proxy_subscription_unavailable", "读取代理订阅响应失败，请稍后重试")
		}
		if len(body) > 2<<20 {
			lastErr = routing.ProxyFailure("proxy_subscription_response_too_large", "代理订阅响应超过 2 MB")
			continue
		}
		nodes, err := routing.DecodeSubscription(body, filter)
		if err == nil {
			return nodes, nil
		}
		lastErr = err
		code := routing.AsProxyFailure(err).Code
		if userAgent == "" || (code != "proxy_subscription_invalid" && code != "proxy_subscription_empty") {
			return nil, err
		}
	}
	return nil, lastErr
}

func (a *App) startManagedProxy(ctx context.Context, options shared.M) (*managedProxyRuntime, error) {
	nodes, err := a.subscriptionNodes(ctx, options)
	if err != nil {
		return nil, err
	}
	return a.startManagedProxyWithNodes(ctx, options, nodes, routing.SubscriptionFingerprint(nodes))
}

func (a *App) startManagedProxyWithNodes(ctx context.Context, options shared.M, nodes []routing.SubscriptionNode, fingerprint string) (*managedProxyRuntime, error) {
	binary, err := a.resolveMihomo(shared.Str(options["mihomo_path"]))
	if err != nil {
		return nil, routing.ProxyFailure("proxy_runtime_missing", "未找到 Mihomo；可在设置中点击安装，或填写已有可执行文件路径")
	}
	parent := filepath.Join(a.data, "runtime")
	if err = os.MkdirAll(parent, 0700); err != nil {
		return nil, routing.ProxyFailure("proxy_runtime_error", "无法创建代理运行目录")
	}
	directory, err := os.MkdirTemp(parent, "proxy-")
	if err != nil {
		return nil, routing.ProxyFailure("proxy_runtime_error", "无法创建代理运行目录")
	}
	defer func() {
		if err != nil {
			os.RemoveAll(directory)
		}
	}()
	proxies, listeners := []any{}, []any{}
	endpoints := []routing.ProxyEndpoint{}
	reserved := []net.Listener{}
	for i, node := range nodes {
		listener, listenErr := net.Listen("tcp4", "127.0.0.1:0")
		if listenErr != nil {
			for _, open := range reserved {
				open.Close()
			}
			err = routing.ProxyFailure("proxy_runtime_error", "无法分配本机代理端口")
			return nil, err
		}
		reserved = append(reserved, listener)
		address := listener.Addr().(*net.TCPAddr)
		proxies = append(proxies, node.Config)
		// Each listener has one fixed outbound. A global load-balance listener
		// would let the SDK and Go's separate CONNECTs pick different exits.
		listeners = append(listeners, shared.M{"name": fmt.Sprintf("in-%d", i), "type": "http", "listen": "127.0.0.1", "port": address.Port, "proxy": node.Config["name"]})
		// Local ports change on refresh; node identity must survive that change.
		endpoints = append(endpoints, routing.ProxyEndpoint{URL: fmt.Sprintf("http://127.0.0.1:%d", address.Port), Name: node.Name, ID: node.ID})
	}
	config := shared.M{"allow-lan": false, "mode": "rule", "log-level": "silent", "ipv6": false, "listeners": listeners, "proxies": proxies, "rules": []any{"MATCH,REJECT"}}
	filename := filepath.Join(directory, "config.json")
	encoded, _ := json.Marshal(config)
	if err = os.WriteFile(filename, encoded, 0600); err != nil {
		for _, open := range reserved {
			open.Close()
		}
		err = routing.ProxyFailure("proxy_runtime_error", "无法写入代理运行配置")
		return nil, err
	}
	for _, open := range reserved {
		open.Close()
	}
	processCtx, cancel := context.WithCancel(a.ctx)
	command := exec.CommandContext(processCtx, binary, "-d", directory, "-f", filename)
	platform.HideChildWindow(command)
	command.Stdout, command.Stderr = io.Discard, io.Discard
	command.WaitDelay = 2 * time.Second
	if err = command.Start(); err != nil {
		cancel()
		err = routing.ProxyFailure("proxy_runtime_error", "无法启动 Mihomo，请检查可执行文件及平台架构")
		return nil, err
	}
	runtime := &managedProxyRuntime{
		fingerprint: fingerprint,
		endpoints:   endpoints,
		expires:     time.Now().Add(subscriptionRefreshInterval(options)),
		done:        make(chan struct{}),
	}
	go func() { command.Wait(); close(runtime.done) }()
	runtime.stopFn = func() {
		cancel()
		select {
		case <-runtime.done:
		case <-time.After(3 * time.Second):
			command.Process.Kill()
			<-runtime.done
		}
		a.forgetProxyClients(endpoints)
		os.RemoveAll(directory)
	}
	readyCtx, readyCancel := context.WithTimeout(ctx, 10*time.Second)
	defer readyCancel()
	for {
		if !runtime.alive() {
			runtime.stop()
			return nil, routing.ProxyFailure("proxy_runtime_error", "Mihomo 启动失败，请检查订阅节点是否受当前内核支持")
		}
		ready := true
		for _, endpoint := range endpoints {
			u, _ := url.Parse(endpoint.URL)
			connection, dialErr := (&net.Dialer{Timeout: 100 * time.Millisecond}).DialContext(readyCtx, "tcp4", u.Host)
			if dialErr != nil {
				ready = false
				break
			}
			connection.Close()
		}
		if ready {
			return runtime, nil
		}
		select {
		case <-readyCtx.Done():
			runtime.stop()
			return nil, routing.ProxyFailure("proxy_runtime_error", "Mihomo 代理端口未能就绪")
		case <-time.After(50 * time.Millisecond):
		}
	}
}

func (a *App) managedMihomoPath() string {
	name := "mihomo"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	binary := filepath.Join(a.data, "tools", "mihomo", routing.MihomoVersion, runtime.GOOS+"-"+runtime.GOARCH, name)
	if absolute, err := filepath.Abs(binary); err == nil {
		return absolute
	}
	return binary
}

func (a *App) resolveMihomo(configured string) (string, error) {
	if configured == "" || configured == "mihomo" {
		// Portable deployments may place Mihomo beside config.json.
		return platform.ResolveExecutable(a.root, "mihomo", a.managedMihomoPath(), filepath.Join(a.root, "mihomo"))
	}
	return platform.ResolveExecutable(a.root, configured)
}

// This lookup only checks the filesystem. Reflect manual installs immediately.
func (a *App) mihomoStatusForPath(configured string) shared.M {
	target := runtime.GOOS + "/" + runtime.GOARCH
	_, supported := routing.LookupMihomoAsset(target)
	binary, err := a.resolveMihomo(configured)
	return shared.M{"installed": err == nil, "path": binary, "managed": binary == a.managedMihomoPath(), "version": routing.MihomoVersion, "platform": target, "supported": supported}
}

func (a *App) installMihomo(parent context.Context) (shared.M, error) {
	asset, supported := routing.LookupMihomoAsset(runtime.GOOS + "/" + runtime.GOARCH)
	if !supported {
		return nil, fmt.Errorf("当前平台暂不支持在线安装，请手动安装 Mihomo")
	}
	if !a.mihomoInstallMu.TryLock() {
		return nil, fmt.Errorf("Mihomo 正在安装，请稍后检查安装状态")
	}
	defer a.mihomoInstallMu.Unlock()
	ctx, cancel := a.operationContext(parent, 3*time.Minute)
	defer cancel()
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: 3 * time.Minute, CheckRedirect: routing.MihomoRedirect}
	binary := a.managedMihomoPath()
	if _, err := exec.LookPath(binary); err != nil {
		if err = routing.InstallMihomoAsset(ctx, client, asset, binary); err != nil {
			return nil, err
		}
	}
	return shared.M{"ok": true, "installed": true, "path": binary, "version": routing.MihomoVersion}, nil
}
