// Copyright (c) Triage Agent Authors.
// SPDX-License-Identifier: Apache-2.0

package hwkey

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"errors"
	"math/big"
	"testing"
)

// The public key derived from a key's signatures is that key's, for many keys.
func TestRecoverP256FindsTheSigningKeysPublicKey(t *testing.T) {
	for i := 0; i < 50; i++ {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		pub, err := recoverP256(func(d []byte) (*big.Int, *big.Int, error) { return ecdsa.Sign(rand.Reader, key, d) })
		if err != nil {
			t.Fatal(err)
		}
		if !pub.Equal(&key.PublicKey) {
			t.Fatalf("key %d: another public key was derived", i)
		}
	}
}

// A signer that fails, or that signs with a different key each time, gives no key.
func TestRecoverP256RefusesASignerThatIsNotOneKey(t *testing.T) {
	if _, err := recoverP256(func([]byte) (*big.Int, *big.Int, error) { return nil, nil, errors.New("no") }); err == nil {
		t.Fatal("a failing signer gave a key")
	}
	_, err := recoverP256(func(d []byte) (*big.Int, *big.Int, error) {
		key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		return ecdsa.Sign(rand.Reader, key, d)
	})
	if err == nil {
		t.Fatal("signatures of different keys gave a key")
	}
}
