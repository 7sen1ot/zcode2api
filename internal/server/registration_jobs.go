package server

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"zcode2api/internal/platform"
	"zcode2api/internal/registration"
	"zcode2api/internal/shared"
)

type registrationManager struct {
	mu     sync.Mutex
	cancel context.CancelFunc
	state  shared.M
}

type registrationOptions struct {
	Count, Workers, Maximum int
	Timeout, Deadline       time.Duration
	Stagger                 time.Duration
	Python, Runtime, Data   string
	EnvPath, Group          string
	Network                 string
	Environment             map[string]string
	ProjectProxy            bool
	Node, PythonPackages    string
	Browser                 shared.M
}

func (a *App) registrationStatus(task string, after int) shared.M {
	a.registration.mu.Lock()
	defer a.registration.mu.Unlock()
	if a.registration.state == nil {
		return shared.M{"ok": true, "status": "idle"}
	}
	// Results are immutable and appended in completion order. A new task
	// resets the cursor, even if it has already completed more attempts.
	out := maps.Clone(a.registration.state)
	results := out["results"].([]registrationAttempt)
	if task == out["id"] && after > 0 && after <= len(results) {
		out["results"] = results[after:len(results):len(results)]
		out["results_offset"] = after
	}
	return out
}

func (a *App) cancelRegistration() shared.M {
	a.registration.mu.Lock()
	defer a.registration.mu.Unlock()
	if a.registration.cancel != nil {
		a.registration.state["status"] = "stopping"
		a.registration.cancel()
	}
	return shared.M{"ok": true}
}

func (a *App) registrationOptions(b shared.M) (registrationOptions, error) {
	o := registrationOptions{Environment: map[string]string{}}
	for _, field := range []struct {
		name string
		dflt int
		min  int64
		max  int64
		out  *int
	}{
		{"count", 5, 1, 1000, &o.Count}, {"workers", 5, 1, 20, &o.Workers},
		{"max_attempts", 0, 1, 3000, &o.Maximum},
	} {
		*field.out = field.dflt
		if value, present := b[field.name]; present {
			if !shared.IntegerInRange(value, field.min, field.max) {
				return o, fmt.Errorf("%s 须为 %d–%d 的整数", field.name, field.min, field.max)
			}
			*field.out = int(shared.Integer(value))
		}
	}
	if o.Maximum == 0 {
		o.Maximum = max(o.Count*3, o.Count+3)
	}
	if o.Maximum < o.Count {
		return o, fmt.Errorf("max_attempts 不能小于 count")
	}
	for _, field := range []struct {
		name string
		dflt int64
		min  int64
		max  int64
		out  *time.Duration
	}{
		{"timeout_sec", 300, 30, 900, &o.Timeout},
		{"deadline_sec", 900, 30, 86400, &o.Deadline},
		{"stagger_sec", 3, 0, 60, &o.Stagger},
	} {
		seconds := field.dflt
		if value, present := b[field.name]; present {
			if !shared.IntegerInRange(value, field.min, field.max) {
				return o, fmt.Errorf("%s 须为 %d–%d 的整数", field.name, field.min, field.max)
			}
			seconds = shared.Integer(value)
		}
		*field.out = time.Duration(seconds) * time.Second
	}
	for _, field := range []struct {
		name, variable string
		choices        []string
	}{
		{"mail", "MAIL_PROVIDER", []string{"auto", "cf", "buzz", "mailtm"}},
		{"proxy_provider", "PROXY_PROVIDER", []string{"nov", "kdl"}},
		{"network", "", []string{"direct", "provider", "pool", "url"}},
	} {
		if value, present := b[field.name]; present {
			valid := false
			for _, choice := range field.choices {
				valid = valid || value == choice
			}
			if !valid {
				return o, fmt.Errorf("%s 须为 %s", field.name, strings.Join(field.choices, "/"))
			}
			if field.variable != "" {
				o.Environment[field.variable] = shared.Str(value)
			}
		}
	}
	if value, present := b["allow_burned"]; present {
		allowBurned, valid := value.(bool)
		if !valid {
			return o, fmt.Errorf("allow_burned 须为布尔值")
		}
		o.Environment["ZAI_ALLOW_BURNED"] = "0"
		if allowBurned {
			o.Environment["ZAI_ALLOW_BURNED"] = "1"
		}
	}
	for _, key := range []string{"python_path", "env_path", "group_id", "proxy_url"} {
		if value, present := b[key]; present && value != nil {
			text, valid := value.(string)
			if !valid || len(text) > 4096 || strings.ContainsAny(text, "\r\n\x00") {
				return o, fmt.Errorf("%s 无效", key)
			}
		}
	}
	if network := shared.Str(b["network"]); network != "" {
		o.Network = network
		o.ProjectProxy = network == "pool"
		o.Environment["ZAI_USE_PROXY"] = map[string]string{"direct": "0", "provider": "1", "pool": "pool", "url": "1"}[network]
		if network != "url" {
			if shared.Truth(b["proxy_url"]) {
				return o, fmt.Errorf("proxy_url 只能与 network=url 同时使用")
			}
			o.Environment["ZAI_PROXY_URL"] = ""
		}
	}
	if url := shared.Str(b["proxy_url"]); url != "" {
		o.Environment["ZAI_PROXY_URL"] = url
	}
	o.Group = shared.Str(b["group_id"])
	if o.Group != "" {
		filter, exists, err := targetAccountGroup(context.Background(), a.db, o.Group)
		if err != nil || !exists || !filter.accepts("zai") {
			return o, fmt.Errorf("目标分组不存在或不接受 Z.ai 账号")
		}
	}
	var err error
	o.Data, err = filepath.Abs(filepath.Join(a.data, "registration"))
	if err != nil {
		return o, err
	}
	o.EnvPath = shared.Str(b["env_path"])
	if o.EnvPath == "" {
		o.EnvPath = filepath.Join(o.Data, ".env")
	} else {
		if !filepath.IsAbs(o.EnvPath) {
			o.EnvPath = filepath.Join(a.root, o.EnvPath)
		}
		if info, err := os.Stat(o.EnvPath); err != nil || !info.Mode().IsRegular() {
			return o, fmt.Errorf("注册配置文件不存在或不是普通文件")
		}
	}
	python := shared.Str(shared.Fallback(b["python_path"], os.Getenv("ZCODE2API_REGISTRATION_PYTHON")))
	if python == "" {
		o.Python, err = platform.DefaultPython(a.root, "registration_python")
	} else {
		o.Python, err = platform.ResolveExecutable(a.root, python)
	}
	if err != nil {
		return o, fmt.Errorf("未找到注册模块的 Python，请配置 python_path 或 ZCODE2API_REGISTRATION_PYTHON")
	}
	o.Runtime, err = registration.Prepare(a.data)
	return o, err
}

func (a *App) startRegistration(b shared.M) (any, int, error) {
	a.registration.mu.Lock()
	defer a.registration.mu.Unlock()
	if a.registration.cancel != nil {
		return adminError(409, "已有注册任务正在运行或停止中")
	}
	o, err := a.registrationOptions(b)
	if err != nil {
		return adminError(400, err.Error())
	}
	if a.ctx.Err() != nil {
		return adminError(503, "服务正在停止")
	}
	id := "register_" + shared.Random(8)
	ctx, cancel := context.WithTimeout(a.ctx, o.Deadline)
	a.registration.cancel = cancel
	a.registration.state = shared.M{"ok": true, "id": id, "status": "preparing", "target": o.Count, "workers": o.Workers, "attempted": 0, "completed": 0, "imported": 0, "skipped": 0, "failed": 0, "started_at": shared.NowMS(), "results": []registrationAttempt{}}
	a.background(func() { a.runRegistration(ctx, cancel, id, o) })
	return maps.Clone(a.registration.state), 202, nil
}

func (a *App) runRegistration(ctx context.Context, cancel context.CancelFunc, id string, o registrationOptions) {
	defer cancel()
	if err := a.prepareRegistrationRuntime(ctx, &o); err != nil {
		a.registration.mu.Lock()
		defer a.registration.mu.Unlock()
		status, reason := "failed", err.Error()
		if ctx.Err() != nil {
			status, reason = "cancelled", "运行环境准备已取消"
			if ctx.Err() == context.DeadlineExceeded {
				status, reason = "failed", "运行环境准备超时"
			}
		}
		a.registration.state["status"], a.registration.state["reason"], a.registration.state["finished_at"] = status, reason, shared.NowMS()
		a.registration.cancel = nil
		return
	}
	a.registration.mu.Lock()
	if ctx.Err() == nil {
		a.registration.state["status"] = "running"
	}
	a.registration.mu.Unlock()
	results := make(chan registrationAttempt, o.Workers)
	inflight, launched, successful := 0, 0, 0
	reason := "尝试次数已达上限"
	stopping := false
	next := time.Now()
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	consume := func(result registrationAttempt) {
		inflight--
		if result.ExitCode == 0 {
			successful++
		}
		if result.StopScope == "batch" && !stopping {
			reason, stopping = "注册任务请求停止，请查看对应日志", true
			if result.Error != "" {
				reason = "已停止注册：" + result.Error
			}
			cancel()
		}
		a.registration.mu.Lock()
		state := a.registration.state
		state["completed"] = int(shared.Integer(state["completed"])) + 1
		state["imported"] = int(shared.Integer(state["imported"])) + result.Imported
		state["skipped"] = int(shared.Integer(state["skipped"])) + result.Skipped
		if result.ExitCode != 0 {
			state["failed"] = int(shared.Integer(state["failed"])) + 1
		}
		state["results"] = append(state["results"].([]registrationAttempt), result)
		a.registration.mu.Unlock()
	}
	for {
		// Apply completed results before launching replacements, especially a
		// shared-egress stop signal from a registration worker.
		for len(results) > 0 {
			consume(<-results)
		}
		if ctx.Err() != nil && !stopping {
			stopping = true
			reason = "任务已取消"
			if ctx.Err() == context.DeadlineExceeded {
				reason = "运行期限已到"
			}
		}
		if successful >= o.Count {
			reason, stopping = "目标已完成", true
		}
		if inflight == 0 && (stopping || launched >= o.Maximum) {
			break
		}
		if !stopping && launched < o.Maximum && inflight < o.Workers && successful+inflight < o.Count && !time.Now().Before(next) {
			launched++
			inflight++
			index := launched
			a.registration.mu.Lock()
			a.registration.state["attempted"] = launched
			a.registration.mu.Unlock()
			go func() { results <- a.runRegistrationAttempt(ctx, id, index, o) }()
			next = time.Now().Add(o.Stagger)
		}
		select {
		case result := <-results:
			consume(result)
		case <-ticker.C:
		}
	}
	a.registration.mu.Lock()
	defer a.registration.mu.Unlock()
	status := "failed"
	if successful >= o.Count {
		status = "done"
	} else if ctx.Err() == context.Canceled && reason == "任务已取消" {
		status = "cancelled"
	}
	a.registration.state["status"], a.registration.state["reason"], a.registration.state["finished_at"] = status, reason, shared.NowMS()
	a.registration.cancel = nil
}
