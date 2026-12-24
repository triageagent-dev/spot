// Copyright (c) Triage Agent Authors.
// SPDX-License-Identifier: Apache-2.0

package hwkey

import (
	"crypto"
	"crypto/ecdsa"
	"encoding/asn1"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math/big"
	"unsafe"

	"golang.org/x/sys/windows"
)

// The key lives in the TPM through Windows' key storage: provider
// "Microsoft Platform Crypto Provider", a machine key, so the service that
// runs as SYSTEM reaches it and no user profile holds it.
const (
	platformProvider = "Microsoft Platform Crypto Provider"
	algECDSAP256     = "ECDSA_P256"
	blobECCPublic    = "ECCPUBLICBLOB"
	blobECCPrivate   = "ECCPRIVATEBLOB"

	flagMachineKey   = 0x00000020 // NCRYPT_MACHINE_KEY_FLAG
	flagOverwriteKey = 0x00000080 // NCRYPT_OVERWRITE_KEY_FLAG
	flagSilent       = 0x00000040 // NCRYPT_SILENT_FLAG

	magicECDSAPublicP256 = 0x31534345 // BCRYPT_ECDSA_PUBLIC_P256_MAGIC

	errBadKeyset = 0x80090016 // NTE_BAD_KEYSET: no such key
)

var (
	ncrypt                 = windows.NewLazySystemDLL("ncrypt.dll")
	procOpenProvider       = ncrypt.NewProc("NCryptOpenStorageProvider")
	procCreatePersistedKey = ncrypt.NewProc("NCryptCreatePersistedKey")
	procFinalizeKey        = ncrypt.NewProc("NCryptFinalizeKey")
	procOpenKey            = ncrypt.NewProc("NCryptOpenKey")
	procExportKey          = ncrypt.NewProc("NCryptExportKey")
	procSignHash           = ncrypt.NewProc("NCryptSignHash")
	procDeleteKey          = ncrypt.NewProc("NCryptDeleteKey")
	procFreeObject         = ncrypt.NewProc("NCryptFreeObject")
)

type key struct {
	h   uintptr
	pub *ecdsa.PublicKey
}

// free releases a handle of the key store.
func free(h uintptr) { _, _, _ = procFreeObject.Call(h) }

func status(r uintptr, what string) error {
	if r == 0 {
		return nil
	}
	return fmt.Errorf("%s: status 0x%08x", what, uint32(r))
}

func provider() (uintptr, error) {
	if err := ncrypt.Load(); err != nil {
		return 0, ErrUnavailable
	}
	name, _ := windows.UTF16PtrFromString(platformProvider)
	var h uintptr
	if r, _, _ := procOpenProvider.Call(uintptr(unsafe.Pointer(&h)), uintptr(unsafe.Pointer(name)), 0); r != 0 {
		return 0, fmt.Errorf("%w: the platform provider did not open (status 0x%08x)", ErrUnavailable, uint32(r))
	}
	return h, nil
}

func create(name string) (Key, error) {
	prov, err := provider()
	if err != nil {
		return nil, err
	}
	defer free(prov)
	alg, _ := windows.UTF16PtrFromString(algECDSAP256)
	kn, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return nil, err
	}
	var h uintptr
	r, _, _ := procCreatePersistedKey.Call(prov, uintptr(unsafe.Pointer(&h)), uintptr(unsafe.Pointer(alg)),
		uintptr(unsafe.Pointer(kn)), 0, flagMachineKey|flagOverwriteKey)
	if err := status(r, "making the key"); err != nil {
		return nil, err
	}
	// No export policy is set, so the provider's own holds: the private part
	// is not exportable.
	if r, _, _ := procFinalizeKey.Call(h, flagSilent); r != 0 {
		free(h)
		return nil, status(r, "finishing the key")
	}
	// The key is read through a handle of its own: the one it was made with
	// does not give the public part on every chip.
	free(h)
	return open(name)
}

func open(name string) (Key, error) {
	prov, err := provider()
	if err != nil {
		return nil, err
	}
	defer free(prov)
	kn, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return nil, err
	}
	var h uintptr
	r, _, _ := procOpenKey.Call(prov, uintptr(unsafe.Pointer(&h)), uintptr(unsafe.Pointer(kn)), 0, flagMachineKey|flagSilent)
	if uint32(r) == errBadKeyset {
		return nil, ErrNotFound
	}
	if err := status(r, "opening the key"); err != nil {
		return nil, err
	}
	return wrap(h)
}

func remove(name string) error {
	k, err := open(name)
	if err != nil {
		return err
	}
	// NCryptDeleteKey frees the handle on success.
	if r, _, _ := procDeleteKey.Call(k.(*key).h, 0); r != 0 {
		_ = k.Close()
		return status(r, "removing the key")
	}
	return nil
}

func exportable(name string) (bool, error) {
	k, err := open(name)
	if err != nil {
		return false, err
	}
	defer func() { _ = k.Close() }()
	h := k.(*key).h
	// Trying is the test: the provider refuses to hand the private part out.
	blob, _ := windows.UTF16PtrFromString(blobECCPrivate)
	var n uint32
	r, _, _ := procExportKey.Call(h, 0, uintptr(unsafe.Pointer(blob)), 0, 0, 0, uintptr(unsafe.Pointer(&n)), flagSilent)
	return r == 0, nil
}

func wrap(h uintptr) (Key, error) {
	k := &key{h: h}
	pub, err := exportPublic(h)
	if err != nil {
		// Some chips' key store does not hand the public part of an ECC key
		// out. The key's own signatures give it.
		var rerr error
		if pub, rerr = recoverP256(k.signRaw); rerr != nil {
			free(h)
			return nil, fmt.Errorf("%w; %v", err, rerr)
		}
	}
	k.pub = pub
	return k, nil
}

func exportPublic(h uintptr) (*ecdsa.PublicKey, error) {
	blob, _ := windows.UTF16PtrFromString(blobECCPublic)
	var n uint32
	if r, _, _ := procExportKey.Call(h, 0, uintptr(unsafe.Pointer(blob)), 0, 0, 0, uintptr(unsafe.Pointer(&n)), 0); r != 0 {
		return nil, status(r, "reading the public key's size")
	}
	buf := make([]byte, n)
	if r, _, _ := procExportKey.Call(h, 0, uintptr(unsafe.Pointer(blob)), 0, uintptr(unsafe.Pointer(&buf[0])), uintptr(n), uintptr(unsafe.Pointer(&n)), 0); r != 0 {
		return nil, status(r, "reading the public key")
	}
	// BCRYPT_ECCKEY_BLOB: magic, length of one coordinate, then X and Y.
	if len(buf) < 8 || binary.LittleEndian.Uint32(buf[0:4]) != magicECDSAPublicP256 {
		return nil, errors.New("the key is not an ECDSA P-256 key")
	}
	size := int(binary.LittleEndian.Uint32(buf[4:8]))
	if size != 32 || len(buf) < 8+2*size {
		return nil, errors.New("the public key has an unexpected size")
	}
	return publicP256(new(big.Int).SetBytes(buf[8:8+size]), new(big.Int).SetBytes(buf[8+size:8+2*size]))
}

func (k *key) Public() crypto.PublicKey { return k.pub }

// Sign signs digest, which the caller has already hashed, and returns the
// signature in ASN.1 as crypto.Signer asks of an ECDSA key.
func (k *key) Sign(_ io.Reader, digest []byte, _ crypto.SignerOpts) ([]byte, error) {
	r, s, err := k.signRaw(digest)
	if err != nil {
		return nil, err
	}
	return asn1.Marshal(struct{ R, S *big.Int }{r, s})
}

func (k *key) signRaw(digest []byte) (r, s *big.Int, err error) {
	if len(digest) == 0 {
		return nil, nil, errors.New("nothing to sign")
	}
	sig := make([]byte, 64)
	var n uint32
	st, _, _ := procSignHash.Call(k.h, 0, uintptr(unsafe.Pointer(&digest[0])), uintptr(len(digest)),
		uintptr(unsafe.Pointer(&sig[0])), uintptr(len(sig)), uintptr(unsafe.Pointer(&n)), flagSilent)
	if err := status(st, "signing"); err != nil {
		return nil, nil, err
	}
	if n != 64 {
		return nil, nil, errors.New("the signature has an unexpected size")
	}
	return new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:]), nil
}

func (k *key) Close() error {
	if k.h != 0 {
		free(k.h)
		k.h = 0
	}
	return nil
}
