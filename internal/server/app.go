// Package server runs the admin console and inference gateway. Both listeners
// share one App so account scheduling, settings and background jobs stay in sync.
package server

import (
	"context"
	"database/sql"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	accountdata "zcode2api/internal/account"
	settings "zcode2api/internal/config"
	"zcode2api/internal/shared"
	"zcode2api/internal/storage"
)

type App struct {
	db                    *sql.DB
	data                  string
	credentials, apiKeys  *accountdata.CredentialCipher
	adminSessionHash      string
	root                  string
	version               string
	log                   *log.Logger
	logfile               *os.File
	web                   fs.FS
	configMu              sync.RWMutex
	cfg, overrides        shared.M // Effective settings and persisted overrides are published together.
	balanceVersion        uint64
	mu                    sync.Mutex
	states                map[string]*accountState
	upstreamCooldowns     map[string]*upstreamCooldown
	cooldownEpochs        map[string]cooldownEpoch
	cooldownGeneration    uint64
	cooldownWrites        cooldownWrites
	available             chan struct{}
	scheduleMu            sync.Mutex
	waiters               []*accountWaiter
	sticky                stickyAccounts
	responses             responseStore
	clients               map[upstreamClientKey]*http.Client
	jarsMu                sync.Mutex
	jars                  map[string]*diskJar
	claimLocks            map[string]bool
	claimBatchMu          sync.Mutex
	claimCandidatesMu     sync.Mutex
	claimSlot             chan struct{}
	claimPreviewSlots     chan struct{}
	claimReschedule       chan struct{}
	claimScheduleCancel   context.CancelFunc
	flowLocks             map[string]bool
	localImportMu         sync.Mutex
	credentialMu          sync.Mutex
	businessRefreshes     map[businessRefreshKey]*businessTokenFlight
	reauth                map[string]int64
	pollDue               map[string]int64
	polling               map[string]bool
	pollWake              chan struct{}
	usageLogCleanupWake   chan struct{}
	balances              balanceManager
	profiles              map[string]*profileEntry
	ctx                   context.Context
	cancel                context.CancelFunc
	wg                    sync.WaitGroup
	webPort, gatewayPort  int
	webUpdateHost         string
	gatewayUpdateHost     string
	origin                string
	captcha               captchaManager
	claimBrowser          claimBrowserManager
	manualClaimBrowser    claimBrowserManager
	scheduledClaimBrowser claimBrowserManager
	proxies               outboundProxyManager
	proxyHealthOnce       sync.Once
	proxyHealthReschedule chan struct{}
	mihomoInstallMu       sync.Mutex
	captchaRuntimeCache   dependencyStatusCache
	updates               updateManager
	registration          registrationManager
}

func New(root, data string, web fs.FS, buildVersion string) (*App, error) {
	cfg, e := settings.Load(root, data)
	if e != nil {
		return nil, e
	}
	secret, e := accountdata.LoadSecret(data)
	if e != nil {
		return nil, e
	}
	credentials, e := accountdata.NewCredentialCipher(secret)
	if e != nil {
		return nil, e
	}
	var apiKeys *accountdata.CredentialCipher
	if secret != "" {
		apiKeys, e = accountdata.NewCredentialCipher(apiKeyEncryptionKey(secret))
		if e != nil {
			return nil, e
		}
	}
	d, e := storage.Open(data)
	if e != nil {
		return nil, e
	}
	_ = os.MkdirAll(filepath.Join(data, "logs"), 0700)
	lf, _ := os.OpenFile(filepath.Join(data, "logs", "app.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	var out io.Writer = os.Stdout
	if lf != nil {
		out = io.MultiWriter(os.Stdout, lf)
	}
	ctx, cancel := context.WithCancel(context.Background())
	a := &App{
		db:                    d,
		data:                  data,
		credentials:           credentials,
		apiKeys:               apiKeys,
		root:                  root,
		version:               buildVersion,
		log:                   log.New(out, "", log.LstdFlags),
		logfile:               lf,
		web:                   web,
		cfg:                   cfg,
		ctx:                   ctx,
		cancel:                cancel,
		origin:                "https://zcode.z.ai",
		states:                make(map[string]*accountState),
		available:             make(chan struct{}, 1),
		clients:               make(map[upstreamClientKey]*http.Client),
		jars:                  make(map[string]*diskJar),
		claimLocks:            make(map[string]bool),
		claimPreviewSlots:     make(chan struct{}, settings.AccountOperationConcurrency),
		claimReschedule:       make(chan struct{}, 1),
		flowLocks:             make(map[string]bool),
		reauth:                make(map[string]int64),
		pollDue:               make(map[string]int64),
		polling:               make(map[string]bool),
		pollWake:              make(chan struct{}, 1),
		usageLogCleanupWake:   make(chan struct{}, 1),
		proxyHealthReschedule: make(chan struct{}, 1),
		balances: balanceManager{
			slots:       make(chan struct{}, settings.AccountOperationConcurrency),
			flights:     make(map[balanceKey]*balanceFlight),
			generations: make(map[string]uint64),
			applied:     make(map[string]uint64),
			snapshots:   make(map[string]balanceSnapshotState),
		},
	}
	for _, initialize := range []func() error{a.loadConfigOverrides, a.ensureGroups, a.restoreProxyState, a.restoreUpstreamCooldowns} {
		if e = initialize(); e != nil {
			a.Close()
			return nil, e
		}
	}
	a.adminSessionHash = adminCredentialHash(secret, shared.Str(a.cfg["admin_password"]))
	a.background(a.runAccountQueue)
	return a, nil
}

func (a *App) Close() {
	a.cancel()
	a.closeClaimBrowser()
	a.closeOutboundProxies()
	a.wg.Wait()
	a.mu.Lock()
	for _, c := range a.clients {
		c.CloseIdleConnections()
	}
	a.mu.Unlock()
	_ = a.db.Close()
	if a.logfile != nil {
		a.logfile.Close()
	}
}

func (a *App) background(f func()) { a.wg.Go(f) }

func (a *App) Run(ctx context.Context) error {
	// Read recovery state before publishing the listening ports.
	accounts, err := a.queryRows(ctx, "SELECT id FROM accounts ORDER BY created_at")
	if err != nil {
		return err
	}
	flows, err := a.queryRows(ctx, "SELECT flow_id,status FROM oauth_flows WHERE status IN ('pending','exchanging')")
	if err != nil {
		return err
	}
	cfg := a.config()
	host := shared.Str(cfg["host"])
	gwHost, webHost := host, host
	if shared.Truth(cfg["bind_public"]) {
		gwHost = "0.0.0.0"
		if shared.Truth(cfg["admin_bind_public"]) {
			webHost = gwHost
		}
	}
	wl, e := net.Listen("tcp", net.JoinHostPort(webHost, shared.Str(cfg["web_port"])))
	if e != nil {
		return e
	}
	gl, e := net.Listen("tcp", net.JoinHostPort(gwHost, shared.Str(cfg["gateway_port"])))
	if e != nil {
		wl.Close()
		return e
	}
	webAddress, gatewayAddress := wl.Addr().(*net.TCPAddr), gl.Addr().(*net.TCPAddr)
	a.webPort, a.gatewayPort = webAddress.Port, gatewayAddress.Port
	a.webUpdateHost, a.gatewayUpdateHost = updateHealthHost(webAddress), updateHealthHost(gatewayAddress)
	w := &http.Server{Handler: a.AdminHandler(), ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 120 * time.Second, MaxHeaderBytes: 1 << 20}
	g := &http.Server{Handler: a.GatewayHandler(), ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 120 * time.Second, MaxHeaderBytes: 1 << 20}
	info := shared.M{"web_port": a.webPort, "gateway_port": a.gatewayPort, "pid": os.Getpid(), "backend": "go", "updated_at": time.Now().UTC().Format(time.RFC3339)}
	if e = os.WriteFile(filepath.Join(a.data, "ports.json"), shared.JSONBytes(info), 0600); e != nil {
		wl.Close()
		gl.Close()
		return e
	}
	a.log.Printf("Go HTTP 服务已启动 Web: http://%s:%d 网关: http://%s:%d/v1 管理密码文件: %s", host, a.webPort, host, a.gatewayPort, filepath.Join(a.data, "admin-password.txt"))
	a.startWorkers(accounts, flows)
	errs := make(chan error, 2)
	go func() { errs <- w.Serve(wl) }()
	go func() { errs <- g.Serve(gl) }()
	select {
	case <-ctx.Done():
	case <-a.ctx.Done():
	case e = <-errs:
		if e == http.ErrServerClosed {
			e = nil
		}
	}
	a.cancel()
	shutdown, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	_ = w.Shutdown(shutdown)
	_ = g.Shutdown(shutdown)
	_ = w.Close()
	_ = g.Close()
	return e
}

func updateHealthHost(address *net.TCPAddr) string {
	if address.IP.IsUnspecified() {
		if address.IP.To4() != nil {
			return "127.0.0.1"
		}
		return "::1"
	}
	if address.Zone != "" {
		return address.IP.String() + "%" + address.Zone
	}
	return address.IP.String()
}

func (a *App) startWorkers(accounts, flows []any) {
	for i, v := range accounts {
		a.scheduleNext(shared.Str(shared.Obj(v)["id"]), time.Duration(i)*300*time.Millisecond)
	}
	a.restoreOAuth(flows)
	a.startDailyClaims()
	a.startProxyHealthProbes()
	a.startBalanceSnapshotCleanup()
	a.startUsageLogCleanup()
	a.startUpdateBackupCleanup()
	a.background(a.runAccountPolling)
}

// Operations stop when either their caller or the service is canceled; zero disables the timeout.
func (a *App) operationContext(parent context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	var ctx context.Context
	var cancel context.CancelFunc
	if timeout > 0 {
		ctx, cancel = context.WithTimeout(parent, timeout)
	} else {
		ctx, cancel = context.WithCancel(parent)
	}
	stop := context.AfterFunc(a.ctx, cancel)
	return ctx, func() { stop(); cancel() }
}
