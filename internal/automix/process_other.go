//go:build !linux

package automix

import (
	"errors"
	"os/exec"
)

const processSupported = false

func setProcessGroup(cmd *exec.Cmd) {}

func processIdentity(pid int) (processOwner, error) {
	return processOwner{}, errors.New("automix process ownership requires Linux")
}

func currentOwner() (processOwner, error) {
	return processIdentity(0)
}

func processAlive(owner processOwner) bool { return false }

func killOwnedGroup(owner processOwner) error { return nil }

func killProcessGroup(pid int) error { return nil }

func waitExited(owner processOwner) bool { return false }
