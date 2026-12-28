// Copyright 2026 Denys Vasyliev.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"strings"
	"testing"
)

func TestAWordTheProgramDoesNotKnowIsRefused(t *testing.T) {
	if err := noWords(nil); err != nil {
		t.Fatalf("flags alone are refused: %v", err)
	}
	if err := noWords([]string{"hand-over", "--mode=host"}); err == nil || !strings.Contains(err.Error(), "hand-over") {
		t.Fatalf("an unknown word: got %v", err)
	}
}
