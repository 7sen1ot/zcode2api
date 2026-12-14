//go:build !windows

package platform

import (
	"os"
	"os/exec"
	"strings"
	"syscall"
)

func OSVersion() string {
	if b, e := os.ReadFile("/proc/sys/kernel/osrelease"); e == nil {
		return strings.TrimSpace(string(b))
	}
	return "unknown"
}

func HideChildWindow(command *exec.Cmd) {}

func PrepareBrowserProcess(command *exec.Cmd) {
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

func KillBrowserProcess(command *exec.Cmd) { _ = syscall.Kill(-command.Process.Pid, syscall.SIGKILL) }
