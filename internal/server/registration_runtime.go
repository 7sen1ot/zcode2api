package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	accountdata "zcode2api/internal/account"
	"zcode2api/internal/platform"
	routing "zcode2api/internal/proxy"
	"zcode2api/internal/shared"
)

// Worker protocol; keep in sync with python/zcode_app/exit_codes.py.
const (
	registrationResultWriteFailed        = 74
	registrationRuntimeDependencyMissing = 78
)

type registrationAttempt struct {
	Index     int    `json:"index"`
	ExitCode  int    `json:"exit_code"`
	Email     string `json:"email,omitempty"`
	AuthFile  string `json:"auth_file,omitempty"`
	Error     string `json:"error,omitempty"`
	StopScope string `json:"stop_scope,omitempty"`
	LogFile   string `json:"log_file"`
	Imported  int    `json:"imported"`
	Skipped   int    `json:"skipped"`
}

// Resolve through exactly the same browser settings and helper as the Settings
// page. Python supplies only the matching client; Node owns the browser server.
func (a *App) prepareRegistrationRuntime(ctx context.Context, o *registrationOptions) error {
	options := shared.Obj(a.configValue("http", "captcha"))
	status := a.captchaRuntimeStatus(ctx, options)
	if !shared.Truth(shared.Obj(status["node"])["available"]) {
		return fmt.Errorf("请先在设置页配置可用的 Node.js 运行时")
	}
	driver := shared.Obj(status["playwright"])
	if !shared.Truth(driver["available"]) {
		return fmt.Errorf("设置页的 Playwright 不可用，请在设置页修正依赖目录或安装浏览器运行时")
	}
	if !shared.Truth(status["browser_ready"]) {
		return fmt.Errorf("请在设置页检查浏览器路径或安装 Chromium 无头浏览器")
	}
	helper, err := a.browserHelper()
	if err != nil {
		return err
	}
	o.Node = shared.Str(shared.Obj(status["node"])["path"])
	o.Browser = a.browserParameters(options)
	// The probe resolves relative paths using the project root; pass the same
	// absolute paths to the Python process, whose working directory is different.
	o.Browser["root"], err = filepath.Abs(a.root)
	if err != nil {
		return err
	}
	o.Browser["browser_path"] = shared.Obj(status["browser"])["path"]
	o.Browser["playwright_path"] = driver["path"]
	o.Browser["browser_helper"], err = filepath.Abs(helper)
	if err != nil {
		return err
	}
	version := shared.Str(driver["version"])
	packages := filepath.Join(o.Data, "python-clients", shared.Hash(o.Python + ":" + version)[:16])
	if err := os.MkdirAll(filepath.Join(o.Data, "logs"), 0700); err != nil {
		return err
	}
	logPath := filepath.Join(o.Data, "logs", "runtime-prepare.log")
	log, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600)
	if err != nil {
		return err
	}
	defer log.Close()
	command, output := platform.NewJSONCommand(ctx, o.Python, shared.M{"packages": packages, "playwright_version": version}, "-B", "-u", filepath.Join(o.Runtime, "prepare.py"))
	platform.PrepareBrowserProcess(command)
	command.Cancel = func() error { platform.KillBrowserProcess(command); return nil }
	command.WaitDelay = 3 * time.Second
	command.Dir = o.Runtime
	command.Stderr = log
	command.Env = append(os.Environ(), "PYTHONIOENCODING=utf-8", "PYTHONUNBUFFERED=1", "PYTHONDONTWRITEBYTECODE=1", "PLAYWRIGHT_SKIP_BROWSER_DOWNLOAD=1", "PLAYWRIGHT_NODEJS_PATH="+o.Node, "ZCODE2API_REGISTRATION_BROWSER_CONFIG="+shared.JSON(o.Browser))
	if err := command.Run(); err != nil {
		return fmt.Errorf("无法准备注册用 Python 客户端，请检查所选 Python 的 pip 与网络；日志：%s", logPath)
	}
	result := shared.Obj(shared.ParseBytes(output.Value, nil))
	if !shared.Truth(result["ok"]) || strings.TrimSpace(shared.Str(result["packages"])) == "" {
		return fmt.Errorf("注册用 Python 客户端准备失败，请检查 pip 与依赖；%s；日志：%s", shared.Str(result["error"]), logPath)
	}
	o.PythonPackages = shared.Str(result["packages"])
	o.Browser["ocr_python"] = o.Python
	o.Browser["ocr_packages"] = o.PythonPackages
	return nil
}

func (a *App) runRegistrationAttempt(parent context.Context, id string, index int, o registrationOptions) registrationAttempt {
	result := registrationAttempt{Index: index, ExitCode: 1}
	workspace := filepath.Join(o.Data, ".tmp", id, fmt.Sprintf("%04d", index))
	result.LogFile = filepath.Join(o.Data, "logs", fmt.Sprintf("%s-%04d.log", id, index))
	if err := os.MkdirAll(workspace, 0700); err != nil {
		result.Error, result.StopScope = "无法创建注册工作目录", "batch"
		return result
	}
	// This directory is constructed internally, never taken from an API path.
	defer os.RemoveAll(workspace)
	if err := os.MkdirAll(filepath.Dir(result.LogFile), 0700); err != nil {
		result.Error, result.StopScope = "无法创建注册日志目录", "batch"
		return result
	}
	log, err := os.OpenFile(result.LogFile, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600)
	if err != nil {
		result.Error, result.StopScope = "无法写入注册日志", "batch"
		return result
	}
	defer log.Close()
	ctx, cancel := context.WithTimeout(parent, o.Timeout)
	defer cancel()
	environment := map[string]string{}
	for key, value := range o.Environment {
		environment[key] = value
	}
	if o.ProjectProxy {
		// Each subscription attempt selects a successive node without changing
		// the gateway's sticky exit; keep its runtime leased until the job ends.
		proxyCtx := context.WithValue(ctx, claimBatchProxyKey{}, index-1)
		proxyCtx, release, err := a.pinOutboundProxyMode(proxyCtx, nil, true)
		if err != nil {
			result.Error, result.StopScope = "无法分配本项目的出站代理，请检查代理设置", "batch"
			return result
		}
		defer release()
		environment["ZCODE2API_REGISTRATION_PROXY"] = routing.SelectedProxy(proxyCtx)
		proxyOptions := shared.Obj(a.configValue("outbound_proxy"))
		if proxyOptions["source"] == "manual" && len(shared.Arr(proxyOptions["urls"])) == 1 {
			environment["ZCODE2API_REGISTRATION_SHARED_EGRESS"] = "1"
		}
		if environment["ZCODE2API_REGISTRATION_PROXY"] == "" {
			result.Error, result.StopScope = "network=pool 需要先启用本项目的出站代理", "batch"
			return result
		}
	}
	command := exec.CommandContext(ctx, o.Python, "-B", "-u", filepath.Join(o.Runtime, "worker.py"))
	platform.PrepareBrowserProcess(command)
	command.Cancel = func() error { platform.KillBrowserProcess(command); return nil }
	command.WaitDelay = 3 * time.Second
	command.Dir = o.Runtime
	command.Env = append(os.Environ(), "PYTHONIOENCODING=utf-8", "PYTHONUNBUFFERED=1", "PYTHONDONTWRITEBYTECODE=1", "ZCODE2API_REGISTRATION_DATA_DIR="+o.Data, "PLAYWRIGHT_NODEJS_PATH="+o.Node, "ZCODE2API_REGISTRATION_BROWSER_CONFIG="+shared.JSON(o.Browser))
	command.Stdin = strings.NewReader(shared.JSON(shared.M{"workspace": workspace, "env_path": o.EnvPath, "environment": environment, "network": o.Network, "python_packages": o.PythonPackages}))
	command.Stdout, command.Stderr = log, log
	runErr := command.Run()
	// Playwright or an auxiliary proxy may outlive an abruptly failed worker.
	if command.Process != nil {
		platform.KillBrowserProcess(command)
	}
	data, readErr := accountdata.ReadClientCredentialFile(filepath.Join(workspace, "result.json"), 1<<20)
	if readErr != nil && !errors.Is(readErr, os.ErrNotExist) {
		fmt.Fprintf(log, "读取注册结果失败: %v\n", readErr)
		result.Error, result.StopScope = "无法读取注册结果，请检查存储状态及文件权限，详见日志", "batch"
		return result
	}
	var exitErr *exec.ExitError
	if errors.As(runErr, &exitErr) && exitErr.ExitCode() == registrationResultWriteFailed {
		result.Error, result.StopScope = "注册结果写入失败，请检查存储状态及文件权限，详见日志", "batch"
		return result
	}
	if readErr != nil {
		result.Error, result.StopScope = "注册进程未生成结果文件，请查看日志", "job"
		switch {
		case ctx.Err() != nil:
			result.Error = "注册已取消或超时"
		case errors.Is(runErr, exec.ErrNotFound), errors.Is(runErr, os.ErrNotExist), errors.Is(runErr, os.ErrPermission),
			exitErr != nil && exitErr.ExitCode() == registrationRuntimeDependencyMissing:
			result.Error, result.StopScope = "注册运行环境不可用，请查看日志及 Python/Playwright 依赖", "batch"
		case runErr != nil:
			result.Error = "注册进程异常退出且未生成结果文件，请查看日志"
		}
		return result
	}
	decoded := result
	if err := json.Unmarshal(data, &decoded); err != nil {
		fmt.Fprintf(log, "解析注册结果失败: %v\n", err)
		result.Error, result.StopScope = "注册结果 JSON 损坏或格式无效，请查看日志", "job"
		return result
	}
	result = decoded
	if result.ExitCode != 0 && result.Error == "" {
		result.Error = "注册未完成，请查看对应日志"
	}
	// A saved credential survives cancellation/timeouts and must still reach the
	// account repository; only the service shutdown cancels this final handoff.
	if result.ExitCode != 0 {
		if ctx.Err() != nil {
			result.Error = "注册已取消或超时"
		}
		return result
	}
	if result.AuthFile == "" {
		result.ExitCode, result.Error = 1, "注册未返回账号凭据文件"
		return result
	}
	if runErr != nil && ctx.Err() == nil {
		result.ExitCode, result.Error = 1, "注册进程异常退出，请查看日志"
		return result
	}
	relative, err := filepath.Rel(filepath.Join(o.Data, "accounts"), result.AuthFile)
	if err != nil || filepath.IsAbs(relative) || strings.HasPrefix(relative, "..") || filepath.Base(relative) != relative || !strings.HasPrefix(relative, "zcode2api-account-") {
		result.ExitCode, result.Error, result.StopScope = 1, "注册凭据输出路径无效", "batch"
		return result
	}
	credential, err := accountdata.ReadClientCredentialFile(result.AuthFile, 1<<20)
	if err != nil {
		result.ExitCode, result.Error, result.StopScope = 1, "无法读取注册凭据，已停止注册", "batch"
		return result
	}
	importCtx, importCancel := context.WithTimeout(a.ctx, 15*time.Second)
	defer importCancel()
	body, status, err := a.importAccountData(importCtx, credential, o.Group, "registration")
	if err != nil || status != 200 || !shared.Truth(shared.Obj(body)["ok"]) {
		result.ExitCode, result.Error, result.StopScope = 1, "注册成功但自动入库失败，凭据文件已保留，可重新导入", "batch"
		return result
	}
	result.Imported, result.Skipped = int(shared.Integer(shared.Obj(body)["imported"])), int(shared.Integer(shared.Obj(body)["skipped"]))
	return result
}
