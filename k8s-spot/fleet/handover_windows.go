// Copyright 2026 Denys Vasyliev.
// SPDX-License-Identifier: Apache-2.0

package fleet

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
)

// HandoverSocket is where the installed program takes a pass: beside the
// program, in a folder only administrators and the system write in.
func HandoverSocket() string {
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	return filepath.Join(filepath.Dir(exe), "handover.sock")
}

// openToEveryone lets each person at the computer connect to the socket. The
// group is given as its SID, which is the same in every language.
func openToEveryone(path string) error {
	icacls := filepath.Join(os.Getenv("SystemRoot"), "System32", "icacls.exe")
	if out, err := exec.Command(icacls, path, "/grant", "*S-1-5-32-545:(R,W)").CombinedOutput(); err != nil {
		return fmt.Errorf("icacls: %w: %s", err, cut(string(out), MaxNote))
	}
	return nil
}
