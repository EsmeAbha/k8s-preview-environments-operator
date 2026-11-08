//go:build !windows

package controller

// stopLeftoverProcesses is only needed on Windows; see envtest_windows_test.go.
func stopLeftoverProcesses(string) {}
