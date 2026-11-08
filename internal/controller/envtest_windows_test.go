//go:build windows

package controller

import (
	"os/exec"
	"path/filepath"
)

// stopLeftoverProcesses works around envtest on Windows: its Stop() sends SIGTERM, which
// Windows does not support, so it returns an error before killing etcd and kube-apiserver
// and they keep running after the tests. This stops any process started from the envtest
// assets directory. It only matches that directory, so nothing else on the machine is touched.
func stopLeftoverProcesses(assetsDir string) {
	dir, err := filepath.Abs(assetsDir)
	if err != nil {
		return
	}
	script := "Get-Process etcd, kube-apiserver -ErrorAction SilentlyContinue | " +
		"Where-Object { $_.Path -like '" + filepath.Join(dir, "*") + "' } | Stop-Process -Force"
	_ = exec.Command("powershell", "-NoProfile", "-NonInteractive", "-Command", script).Run()
}
