package main

import (
	"context"
	"testing"
)

// TestTaskOrNone_ZeroStartsNoTaskActor: --fleet-tasks-per-day=0 gives the
// gate no way to start a task actor; the gate would read 0 as its default.
func TestTaskOrNone_ZeroStartsNoTaskActor(t *testing.T) {
	task := func(context.Context, string, string) error { return nil }
	if taskOrNone(0, task) != nil || taskOrNone(-1, task) != nil {
		t.Fatal("0 or less must give no task")
	}
	if taskOrNone(3, task) == nil {
		t.Fatal("a positive number keeps the task")
	}
}
