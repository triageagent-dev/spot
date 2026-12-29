// Copyright 2026 Denys Vasyliev.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestALogFileIsSetAsideWhileTheProgramRuns(t *testing.T) {
	path := filepath.Join(t.TempDir(), "log", "spot.log")
	l, err := openLogFile(path)
	if err != nil {
		t.Fatal(err)
	}
	l.limit = 10
	for _, line := range []string{"first\n", "second\n", "third\n"} {
		if _, err := l.Write([]byte(line)); err != nil {
			t.Fatal(err)
		}
	}
	now, _ := os.ReadFile(path)
	old, _ := os.ReadFile(path + ".old")
	if string(now) != "third\n" || string(old) != "second\n" {
		t.Fatalf("the log is %q and the one set aside %q", now, old)
	}
	_ = l.f.Close()
}
