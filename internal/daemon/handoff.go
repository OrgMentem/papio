// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package daemon

import (
	"context"
	"fmt"
	"net"
	"time"

	"papio/internal/ipc"
)

// LockHandoff keeps all ordinary clients (including older native hosts) from
// autostarting a daemon between shutdown and service readiness.
func LockHandoff(ctx context.Context, socket string) (func(), error) {
	unlock := holdStartLock(ctx, startLockPath(socket))
	if unlock == nil {
		return nil, fmt.Errorf("cannot lock daemon startup at %s", socket)
	}
	return unlock, nil
}

// StopInstance sends shutdown on the very connection whose peer owns the
// selected directory. An absent claim never authorizes an RPC to a custom
// socket. Wait for the store lock, not just for the socket to disappear.
func StopInstance(ctx context.Context, dir, socket string, status Status) error {
	client := ipc.Client{Dial: func(ctx context.Context) (net.Conn, error) {
		conn, err := ipc.Dial(ctx, socket)
		if err != nil {
			return nil, err
		}
		pid, err := peerPID(conn)
		current, held := ReadInstance(dir)
		if err != nil || !held || pid != status.PID || current != status || status.Socket != socket || status.Phase != PhaseRunning {
			_ = conn.Close()
			return nil, fmt.Errorf("cannot verify that %s serves %s", socket, dir)
		}
		return conn, nil
	}}
	rpc, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	var result map[string]bool
	if err := client.Call(rpc, "service-stop", "daemon.shutdown", struct{}{}, &result); err != nil {
		return err
	}
	wait, cancelWait := context.WithTimeout(ctx, stopExitWait)
	defer cancelWait()
	for {
		current, held := ReadInstance(dir)
		if !held {
			return nil
		}
		if current.PID != status.PID {
			return fmt.Errorf("another daemon claimed %s", dir)
		}
		select {
		case <-wait.Done():
			return fmt.Errorf("waiting for daemon %d: %w", status.PID, wait.Err())
		case <-time.After(stopPoll):
		}
	}
}
