package shellapp

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/duxlabs-dev/dux-go/ipc"
)

const (
	launchDeadline     = 15 * time.Second
	readyFDEnv         = "DUX_SHELLAPP_READY_FD"
	readyPipeReadLimit = 4096
)

type rpcError struct {
	msg string
}

func (e *rpcError) Error() string { return e.msg }

func isRPCError(err error) bool {
	var re *rpcError
	return errors.As(err, &re)
}

func (a *App) callSocket(socketPath, method string, params map[string]any) error {
	client, err := ipc.Dial(socketPath)
	if err != nil {
		return err
	}
	defer client.Close()

	resp, err := client.Call(ipc.Request{ID: 1, Method: method, Params: params})
	if err != nil {
		return err
	}
	if resp.Error != "" {
		return &rpcError{msg: resp.Error}
	}
	return nil
}

func (a *App) CallUI(method string, params map[string]any) error {
	socketPath, err := ipc.FindRunningSocketAny(append([]string{a.cfg.ID}, a.cfg.LegacyIDs...)...)
	if err != nil {
		return err
	}
	return a.callSocket(socketPath, method, params)
}

func waitReadyPipe(r *os.File, deadline time.Time) (socketPath string, timedOut bool, err error) {
	defer r.Close()
	if time.Until(deadline) <= 0 {
		return "", true, nil
	}
	if err := r.SetReadDeadline(deadline); err != nil {
		return "", false, err
	}
	line, readErr := bufio.NewReader(io.LimitReader(r, readyPipeReadLimit)).ReadString('\n')
	if readErr != nil && !errors.Is(readErr, io.EOF) {
		if errors.Is(readErr, os.ErrDeadlineExceeded) {
			return "", true, nil
		}
		return "", false, readErr
	}
	// Require a newline delimiter so truncated/oversized payloads are rejected instead of dialed.
	if line != "" && !strings.HasSuffix(line, "\n") {
		if len(line) >= readyPipeReadLimit {
			return "", false, errors.New("ready pipe payload exceeded limit")
		}
		return "", false, errors.New("incomplete ready pipe payload")
	}
	return strings.TrimSpace(line), false, nil
}

// CallOrLaunch sends method to a running instance, cold-starting the
// daemon when none answers. With params it waits on a ready pipe until
// the fresh instance's socket is listening, then dials it directly.
// Server-returned RPC errors are propagated immediately without spawning.
func (a *App) CallOrLaunch(method string, params map[string]any) error {
	if err := a.CallUI(method, params); err == nil || isRPCError(err) {
		return err
	}
	if len(params) == 0 {
		return a.RunDaemon(false)
	}

	a.sessionManaged = false
	a.printBanner()
	readyR, err := a.spawnDaemonChild(true)
	if err != nil {
		return err
	}

	socketPath, timedOut, readErr := waitReadyPipe(readyR, time.Now().Add(launchDeadline))
	if timedOut {
		return errors.New("timed out waiting for " + binaryName() + " to start")
	}
	if readErr != nil {
		return fmt.Errorf("waiting for %s to become ready: %w", binaryName(), readErr)
	}
	if socketPath == "" {
		// Clean EOF before signaling: handle a concurrent winner already listening, otherwise fail fast.
		if err := a.CallUI(method, params); err == nil || isRPCError(err) {
			return err
		}
		return errors.New(binaryName() + " exited before becoming ready")
	}
	return a.callSocket(socketPath, method, params)
}
