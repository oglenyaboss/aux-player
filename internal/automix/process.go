package automix

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"time"
)

type processOwner struct {
	PID   int    `json:"pid"`
	Start uint64 `json:"start"`
	State string `json:"-"`
}

const workerSupported = processSupported

func runOwned(ctx context.Context, py string, args []string, dir string, input []byte) (*boundedBuffer, *boundedBuffer, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	cmd := exec.Command(py, args...) //nolint:gosec // explicit worker interpreter and script
	cmd.Dir = dir
	cmd.Env = workerEnv()
	cmd.Stdin = bytes.NewReader(input)
	setProcessGroup(cmd)

	stdoutR, stdoutW, err := os.Pipe()
	if err != nil {
		return nil, nil, err
	}
	stderrR, stderrW, err := os.Pipe()
	if err != nil {
		_ = stdoutR.Close()
		_ = stdoutW.Close()
		return nil, nil, err
	}
	cmd.Stdout = stdoutW
	cmd.Stderr = stderrW
	if err := cmd.Start(); err != nil {
		_ = stdoutR.Close()
		_ = stdoutW.Close()
		_ = stderrR.Close()
		_ = stderrW.Close()
		return nil, nil, err
	}
	_ = stdoutW.Close()
	_ = stderrW.Close()
	owner, ownerErr := processIdentity(cmd.Process.Pid)
	if ownerErr != nil {
		_ = killProcessGroup(cmd.Process.Pid)
		_ = cmd.Wait()
		_ = stdoutR.Close()
		_ = stderrR.Close()
		return nil, nil, fmt.Errorf("automix: cannot identify owned process: %w", ownerErr)
	}
	stdout, stderr := &boundedBuffer{}, &boundedBuffer{}
	readDone := make(chan struct{}, 2)
	go func() {
		_, _ = io.Copy(stdout, stdoutR)
		_ = stdoutR.Close()
		readDone <- struct{}{}
	}()
	go func() {
		_, _ = io.Copy(stderr, stderrR)
		_ = stderrR.Close()
		readDone <- struct{}{}
	}()

	done := make(chan error, 1)
	go func() {
		ticker := time.NewTicker(5 * time.Millisecond)
		defer ticker.Stop()
		for {
			if ctx.Err() != nil {
				_ = killOwnedGroup(owner)
				waitErr := cmd.Wait()
				if ctxErr := ctx.Err(); ctxErr != nil {
					done <- ctxErr
				} else {
					done <- waitErr
				}
				return
			}
			if waitExited(owner) {
				_ = killOwnedGroup(owner)
				done <- cmd.Wait()
				return
			}
			select {
			case <-ctx.Done():
			case <-ticker.C:
			}
		}
	}()

	waitErr := <-done
	<-readDone
	<-readDone
	if ctxErr := ctx.Err(); ctxErr != nil {
		return stdout, stderr, ctxErr
	}
	if waitErr != nil {
		return stdout, stderr, waitErr
	}
	return stdout, stderr, nil
}
