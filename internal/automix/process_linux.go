//go:build linux

package automix

import (
	"bufio"
	"errors"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
)

const processSupported = true

func setProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

func processIdentity(pid int) (processOwner, error) {
	if pid <= 0 {
		return processOwner{}, os.ErrInvalid
	}
	path := "/proc/" + strconv.Itoa(pid) + "/stat"
	f, err := os.Open(path) //nolint:gosec // kernel-owned process identity file
	if err != nil {
		return processOwner{}, err
	}
	defer func() { _ = f.Close() }()
	raw, err := bufio.NewReaderSize(f, 512).ReadBytes('\n')
	if err != nil {
		return processOwner{}, err
	}
	end := strings.LastIndexByte(string(raw), ')')
	if end < 0 || end+2 > len(raw) {
		return processOwner{}, os.ErrInvalid
	}
	fields := strings.Fields(string(raw[end+2:]))
	if len(fields) < 20 {
		return processOwner{}, os.ErrInvalid
	}
	start, err := strconv.ParseUint(fields[19], 10, 64)
	if err != nil {
		return processOwner{}, err
	}
	return processOwner{PID: pid, Start: start, State: fields[0]}, nil
}

func currentOwner() (processOwner, error) {
	return processIdentity(os.Getpid())
}

func sameProcess(owner processOwner) bool {
	if owner.PID <= 0 || owner.Start == 0 {
		return false
	}
	current, err := processIdentity(owner.PID)
	return err == nil && current.Start == owner.Start
}

func processAlive(owner processOwner) bool {
	if owner.PID <= 0 || owner.Start == 0 {
		return false
	}
	current, err := processIdentity(owner.PID)
	if err != nil {
		return !errors.Is(err, os.ErrNotExist)
	}
	return current.Start == owner.Start && current.State != "Z" && current.State != "X"
}

func killOwnedGroup(owner processOwner) error {
	if !sameProcess(owner) {
		return nil
	}
	return syscall.Kill(-owner.PID, syscall.SIGKILL)
}

func killProcessGroup(pid int) error {
	if pid <= 0 {
		return nil
	}
	return syscall.Kill(-pid, syscall.SIGKILL)
}

func waitExited(owner processOwner) bool {
	current, err := processIdentity(owner.PID)
	if err != nil || current.Start != owner.Start {
		return true
	}
	return current.State == "Z" || current.State == "X"
}
