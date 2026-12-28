// Copyright 2026 Denys Vasyliev.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/triageagent-dev/spot/k8s-spot/fleet"
)

// handoverCommand is `triage-spot handover`: the person at the computer hands
// it over to a spot of their own with a pass from the app. The pass is read
// from the input and not taken as an argument, which others on the computer
// can see. It returns the process exit code.
func handoverCommand(in io.Reader, out, errs io.Writer, socket string) int {
	_, _ = fmt.Fprint(out, "The pass from the app: ")
	line, err := bufio.NewReader(io.LimitReader(in, 256)).ReadString('\n')
	if err != nil && line == "" {
		_, _ = fmt.Fprintln(errs, "handover: no pass was given")
		return 2
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := fleet.AskHandover(ctx, socket, strings.TrimSpace(line)); err != nil {
		_, _ = fmt.Fprintln(errs, "handover:", err)
		return 1
	}
	_, _ = fmt.Fprintln(out, "Done: your spot looks after this computer now.")
	return 0
}
