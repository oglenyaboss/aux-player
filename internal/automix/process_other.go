//go:build !linux

package automix

import "os/exec"

const workerSupported = false

func setProcessGroup(cmd *exec.Cmd) {}

func killProcessGroup(pid int) error { return nil }

func processAlive(pid int) bool { return false }
