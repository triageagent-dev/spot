// Copyright (c) Triage Agent Authors.
// SPDX-License-Identifier: Apache-2.0

//go:build !windows && !linux && !darwin

package hwkey

func create(string) (Key, error)      { return nil, ErrUnavailable }
func open(string) (Key, error)        { return nil, ErrUnavailable }
func remove(string) error             { return ErrUnavailable }
func exportable(string) (bool, error) { return false, ErrUnavailable }
