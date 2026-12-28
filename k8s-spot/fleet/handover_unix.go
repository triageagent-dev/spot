// Copyright 2026 Denys Vasyliev.
// SPDX-License-Identifier: Apache-2.0

//go:build !windows

package fleet

import (
	"os"
	"runtime"
)

// HandoverSocket is where the installed program takes a pass: a folder only
// root writes in.
func HandoverSocket() string {
	if runtime.GOOS == "darwin" {
		return "/var/run/triage-spot.sock"
	}
	return "/run/triage-agent/handover.sock"
}

// openToEveryone lets each person at the computer connect to the socket.
func openToEveryone(path string) error { return os.Chmod(path, 0o666) } //nolint:gosec // for whoever is at the computer
