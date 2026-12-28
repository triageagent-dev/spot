// Copyright 2026 Denys Vasyliev.
// SPDX-License-Identifier: Apache-2.0

// Package lapspot_test runs the install scripts up to the point where they
// would change the computer.
package lapspot_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// run starts an install script as root would see it, on a computer named
// host. Every command that changes the computer only says it was reached.
func run(t *testing.T, script, host string, args ...string) string {
	t.Helper()
	stubs := t.TempDir()
	for name, body := range map[string]string{
		"id": "echo 0", "uname": "echo " + host,
		"install": "echo reached; exit 1", "systemctl": "echo reached; exit 1", "launchctl": "echo reached",
		"rm": "echo reached; exit 1", "mkdir": "echo reached; exit 1",
	} {
		if err := os.WriteFile(filepath.Join(stubs, name), []byte("#!/bin/sh\n"+body+"\n"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.Command("/bin/sh", append([]string{script}, args...)...)
	cmd.Env = []string{"PATH=" + stubs + ":/usr/bin:/bin"}
	out, _ := cmd.CombinedOutput()
	return string(out)
}

func TestInstallScriptsRefuseBeforeChangingAnything(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("sh scripts")
	}
	ca := "SHA256:" + strings.Repeat("0a", 32)
	enrol := []string{"--otlp", "r:4317", "--core", "core.example", "--token", "tak_a_devices"}
	// What the script says once everything it was given is taken.
	scripts := map[string][]string{
		"linux/install.sh": nil,
		"macos/install.sh": {"--binary", "/bin/echo"},
	}
	for script, extra := range scripts {
		taken := "reached"
		if script == "linux/install.sh" {
			taken = "the kit is not complete"
		}
		for _, c := range []struct {
			name, host string
			args       []string
			want       string
		}{
			{"short fingerprint", "lap", []string{"--ca", "SHA256:0a"}, "--ca must be"},
			{"long fingerprint", "lap", []string{"--ca", ca + "0"}, "--ca must be"},
			{"not hex", "lap", []string{"--ca", "SHA256:" + strings.Repeat("zz", 32)}, "--ca must be"},
			{"host name", "My_Box.example", nil, "pass --name"},
			{"given name", "lap", []string{"--name", "lap-"}, "pass --name"},
			{"owner is a sentence", "lap", []string{"--owner", "a b"}, "--owner is one"},
			{"owner is an option", "lap", []string{"--owner", "--x"}, "--owner is one"},
			{"owner", "lap", []string{"--owner", "ada.l@example.com"}, taken},
			{"no owner found", "lap", []string{"--owner", "auto"}, taken},
			{"capitals", "Lap-1.example", []string{"--ca", ca}, taken},
			{"name given for the host", "My_Box", []string{"--name", "Lap.1"}, taken},
		} {
			args := append(append(append([]string{}, enrol...), extra...), c.args...)
			if out := run(t, script, c.host, args...); !strings.Contains(out, c.want) {
				t.Errorf("%s, %s: %q, want %q", script, c.name, out, c.want)
			}
		}
	}
}
