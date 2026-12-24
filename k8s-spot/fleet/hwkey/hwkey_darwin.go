// Copyright (c) Triage Agent Authors.
// SPDX-License-Identifier: Apache-2.0

package hwkey

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// On a Mac the key is made by the Secure Enclave. The enclave is reached
// through a small program installed beside the spot (packaging/macos/enclave),
// since its interface is Swift's. The enclave hands back the key sealed to
// itself; that sealed form is kept in a file under Dir with the public key,
// and opens on no other Mac.
const helperName = "triage-spot-enclave"

type key struct {
	path string
	pub  *ecdsa.PublicKey
}

func sealedPath(name string) string { return filepath.Join(Dir, name+".enclave") }

func helper() (string, error) {
	self, err := os.Executable()
	if err == nil {
		p := filepath.Join(filepath.Dir(self), helperName)
		if _, err := os.Stat(p); err == nil {
			return p, nil
		}
	}
	return "", fmt.Errorf("%w: %s is not installed beside the spot", ErrUnavailable, helperName)
}

func run(args ...string) (string, error) {
	h, err := helper()
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	var out, errOut bytes.Buffer
	cmd := exec.CommandContext(ctx, h, args...)
	cmd.Stdout, cmd.Stderr = &out, &errOut
	if err := cmd.Run(); err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) && ee.ExitCode() == 3 {
			return "", fmt.Errorf("%w: this Mac has no Secure Enclave", ErrUnavailable)
		}
		return "", fmt.Errorf("%s: %s", helperName, strings.TrimSpace(errOut.String()))
	}
	return out.String(), nil
}

func publicFrom(b64 string) (*ecdsa.PublicKey, error) {
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(b64))
	if err != nil {
		return nil, errors.New("the public key does not read")
	}
	return ecdsa.ParseUncompressedPublicKey(elliptic.P256(), raw)
}

func create(name string) (Key, error) {
	out, err := run("create")
	if err != nil {
		return nil, err
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) != 2 {
		return nil, errors.New("the enclave's answer does not read")
	}
	pub, err := publicFrom(lines[1])
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(Dir, 0o700); err != nil {
		return nil, err
	}
	path := sealedPath(name)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(lines[0]+"\n"+lines[1]+"\n"), 0o600); err != nil {
		return nil, err
	}
	if err := os.Rename(tmp, path); err != nil {
		return nil, err
	}
	return &key{path: path, pub: pub}, nil
}

func open(name string) (Key, error) {
	path := sealedPath(name)
	body, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	lines := strings.Split(strings.TrimSpace(string(body)), "\n")
	if len(lines) != 2 {
		return nil, errors.New("the sealed key does not read")
	}
	pub, err := publicFrom(lines[1])
	if err != nil {
		return nil, err
	}
	k := &key{path: path, pub: pub}
	// A signature that verifies proves this Mac's enclave opens the key and
	// that the public key in the file is its own.
	digest := make([]byte, 32)
	sig, err := k.Sign(nil, digest, nil)
	if err != nil {
		return nil, err
	}
	if !ecdsa.VerifyASN1(pub, digest, sig) {
		return nil, errors.New("the sealed key is not the one the file names")
	}
	return k, nil
}

func remove(name string) error {
	err := os.Remove(sealedPath(name))
	if os.IsNotExist(err) {
		return ErrNotFound
	}
	return err
}

// exportable is false by construction: the enclave made the key and gives
// out only a form sealed to itself.
func exportable(name string) (bool, error) {
	if _, err := open(name); err != nil {
		return false, err
	}
	return false, nil
}

func (k *key) Public() crypto.PublicKey { return k.pub }

func (k *key) Sign(_ io.Reader, digest []byte, _ crypto.SignerOpts) ([]byte, error) {
	if len(digest) != 32 {
		return nil, errors.New("the enclave signs a 32-byte digest")
	}
	out, err := run("sign", k.path, hex.EncodeToString(digest))
	if err != nil {
		return nil, err
	}
	sig, err := base64.StdEncoding.DecodeString(strings.TrimSpace(out))
	if err != nil {
		return nil, errors.New("the enclave's signature does not read")
	}
	return sig, nil
}

func (k *key) Close() error { return nil }
