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
	"os"
	"path/filepath"
	"sync"

	"github.com/google/go-tpm/tpm2"
	"github.com/google/go-tpm/tpm2/transport"
	"github.com/google/go-tpm/tpm2/transport/linuxtpm"
)

// On Linux the key is made by the TPM 2.0 chip under its storage root key.
// The chip hands back the key sealed to itself; that sealed form is kept in a
// file under Dir and loaded into the chip for each signature. The private
// part exists in clear only inside the chip (fixedTPM, fixedParent), so the
// file opens on no other computer.
const tpmDevice = "/dev/tpmrm0"

type key struct {
	mu   sync.Mutex
	path string
	pub  *ecdsa.PublicKey
	// sealed public and private parts, as the chip gave them.
	public  tpm2.TPM2BPublic
	private tpm2.TPM2BPrivate
}

func sealedPath(name string) string { return filepath.Join(Dir, name+".tpm") }

func openTPM() (transport.TPMCloser, error) {
	t, err := linuxtpm.Open(tpmDevice)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	return t, nil
}

// parent makes the storage root key, the same on every call, that the
// computer's key hangs under.
func parent(t transport.TPM) (*tpm2.CreatePrimaryResponse, error) {
	return tpm2.CreatePrimary{PrimaryHandle: tpm2.TPMRHOwner, InPublic: tpm2.New2B(tpm2.ECCSRKTemplate)}.Execute(t)
}

func flush(t transport.TPM, h tpm2.TPMHandle) {
	_, _ = tpm2.FlushContext{FlushHandle: h}.Execute(t)
}

var keyTemplate = tpm2.TPMTPublic{
	Type:    tpm2.TPMAlgECC,
	NameAlg: tpm2.TPMAlgSHA256,
	ObjectAttributes: tpm2.TPMAObject{
		FixedTPM: true, FixedParent: true, SensitiveDataOrigin: true, UserWithAuth: true, SignEncrypt: true,
		// The key has no password, so there is none to guess. Without this the chip
		// counts every power cut as a guess and locks the key after some.
		NoDA: true,
	},
	Parameters: tpm2.NewTPMUPublicParms(tpm2.TPMAlgECC, &tpm2.TPMSECCParms{
		Scheme: tpm2.TPMTECCScheme{Scheme: tpm2.TPMAlgECDSA,
			Details: tpm2.NewTPMUAsymScheme(tpm2.TPMAlgECDSA, &tpm2.TPMSSigSchemeECDSA{HashAlg: tpm2.TPMAlgSHA256})},
		CurveID: tpm2.TPMECCNistP256,
	}),
}

func create(name string) (Key, error) {
	t, err := openTPM()
	if err != nil {
		return nil, err
	}
	defer func() { _ = t.Close() }()
	srk, err := parent(t)
	if err != nil {
		return nil, fmt.Errorf("%w: the chip's storage root key: %v", ErrUnavailable, err)
	}
	defer flush(t, srk.ObjectHandle)
	made, err := tpm2.Create{
		ParentHandle: tpm2.AuthHandle{Handle: srk.ObjectHandle, Name: srk.Name, Auth: tpm2.PasswordAuth(nil)},
		InPublic:     tpm2.New2B(keyTemplate),
	}.Execute(t)
	if err != nil {
		return nil, fmt.Errorf("making the key: %w", err)
	}
	k := &key{path: sealedPath(name), public: made.OutPublic, private: made.OutPrivate}
	if k.pub, err = publicOf(made.OutPublic); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(Dir, 0o700); err != nil {
		return nil, err
	}
	pubB, privB := tpm2.Marshal(made.OutPublic), tpm2.Marshal(made.OutPrivate)
	body := binary.BigEndian.AppendUint32(nil, uint32(len(pubB)))
	body = append(append(body, pubB...), privB...)
	tmp := k.path + ".tmp"
	if err := os.WriteFile(tmp, body, 0o600); err != nil {
		return nil, err
	}
	if err := os.Rename(tmp, k.path); err != nil {
		return nil, err
	}
	return k, nil
}

func open(name string) (Key, error) {
	body, err := os.ReadFile(sealedPath(name))
	if os.IsNotExist(err) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if len(body) < 4 || int(binary.BigEndian.Uint32(body)) > len(body)-4 {
		return nil, errors.New("the sealed key does not read")
	}
	n := int(binary.BigEndian.Uint32(body))
	public, err := tpm2.Unmarshal[tpm2.TPM2BPublic](body[4 : 4+n])
	if err != nil {
		return nil, errors.New("the sealed key does not read")
	}
	private, err := tpm2.Unmarshal[tpm2.TPM2BPrivate](body[4+n:])
	if err != nil {
		return nil, errors.New("the sealed key does not read")
	}
	k := &key{path: sealedPath(name), public: *public, private: *private}
	if k.pub, err = publicOf(*public); err != nil {
		return nil, err
	}
	// Loading it once proves this chip is the one it was made by.
	if _, _, err := k.signRaw(make([]byte, 32)); err != nil {
		return nil, err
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

// exportable is false by construction: the template fixes the key to its
// chip and parent, and the chip made the private part itself.
func exportable(name string) (bool, error) {
	k, err := open(name)
	if err != nil {
		return false, err
	}
	pub, err := k.(*key).public.Contents()
	if err != nil {
		return false, err
	}
	a := pub.ObjectAttributes
	return !a.FixedTPM || !a.FixedParent || !a.SensitiveDataOrigin, nil
}

func publicOf(p tpm2.TPM2BPublic) (*ecdsa.PublicKey, error) {
	pub, err := p.Contents()
	if err != nil {
		return nil, err
	}
	point, err := pub.Unique.ECC()
	if err != nil {
		return nil, errors.New("the key is not an ECC key")
	}
	return publicP256(new(big.Int).SetBytes(point.X.Buffer), new(big.Int).SetBytes(point.Y.Buffer))
}

func (k *key) Public() crypto.PublicKey { return k.pub }

func (k *key) Sign(_ io.Reader, digest []byte, _ crypto.SignerOpts) ([]byte, error) {
	r, s, err := k.signRaw(digest)
	if err != nil {
		return nil, err
	}
	return asn1.Marshal(struct{ R, S *big.Int }{r, s})
}

func (k *key) signRaw(digest []byte) (r, s *big.Int, err error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	t, err := openTPM()
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = t.Close() }()
	srk, err := parent(t)
	if err != nil {
		return nil, nil, fmt.Errorf("the chip's storage root key: %w", err)
	}
	defer flush(t, srk.ObjectHandle)
	loaded, err := tpm2.Load{
		ParentHandle: tpm2.AuthHandle{Handle: srk.ObjectHandle, Name: srk.Name, Auth: tpm2.PasswordAuth(nil)},
		InPrivate:    k.private, InPublic: k.public,
	}.Execute(t)
	if err != nil {
		return nil, nil, fmt.Errorf("this chip does not open the key: %w", err)
	}
	defer flush(t, loaded.ObjectHandle)
	out, err := tpm2.Sign{
		KeyHandle:  tpm2.AuthHandle{Handle: loaded.ObjectHandle, Name: loaded.Name, Auth: tpm2.PasswordAuth(nil)},
		Digest:     tpm2.TPM2BDigest{Buffer: digest},
		Validation: tpm2.TPMTTKHashCheck{Tag: tpm2.TPMSTHashCheck},
	}.Execute(t)
	if err != nil {
		return nil, nil, fmt.Errorf("signing: %w", err)
	}
	sig, err := out.Signature.Signature.ECDSA()
	if err != nil {
		return nil, nil, err
	}
	return new(big.Int).SetBytes(sig.SignatureR.Buffer), new(big.Int).SetBytes(sig.SignatureS.Buffer), nil
}

func (k *key) Close() error { return nil }
