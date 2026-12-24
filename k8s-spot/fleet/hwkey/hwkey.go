// Copyright (c) Triage Agent Authors.
// SPDX-License-Identifier: Apache-2.0

// Package hwkey keeps a computer's signing key in its hardware: the key is
// made inside the security chip (the TPM on Windows and Linux, the Secure Enclave on a Mac), never leaves it and
// cannot be exported, so copying the computer's files copies no identity.
// The key is an ECDSA P-256 key and is used through crypto.Signer.
package hwkey

import (
	"crypto"
	"errors"
)

// ErrUnavailable says the computer has no usable security chip, or the
// system is one this package has no support for yet.
var ErrUnavailable = errors.New("no hardware key store on this computer")

// Dir is where a system that has no key store of its own keeps the key's
// sealed form (Linux): a file the chip alone can open, useless on another
// computer. The program sets it beside the certificate.
var Dir = "/var/lib/triage-spot/hwkey"

// ErrNotFound says no key of that name is held.
var ErrNotFound = errors.New("no hardware key of that name")

// Key is a signing key held in hardware.
type Key interface {
	crypto.Signer
	// Close releases the handle; the key stays in the hardware.
	Close() error
}

// Create makes a new key under name, replacing one of the same name.
func Create(name string) (Key, error) { return create(name) }

// Open returns the key held under name.
func Open(name string) (Key, error) { return open(name) }

// Delete removes the key held under name.
func Delete(name string) error { return remove(name) }

// Exportable reports whether the private part of the key under name can be
// read out. It is false for every key this package makes; the check is for
// tests and for a key someone else made.
func Exportable(name string) (bool, error) { return exportable(name) }
