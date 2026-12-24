// Copyright (c) Triage Agent Authors.
// SPDX-License-Identifier: Apache-2.0

// Command hwkeycheck proves on a computer that its hardware keeps a signing
// key: it makes one, signs a report proof and a certificate request with it,
// verifies both with the public part, opens the key again as a restarted
// program would, shows that the private part cannot be read out, and
// removes the key.
package main

import (
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"fmt"
	"os"

	"github.com/triageagent-dev/spot/k8s-spot/fleet/hwkey"
)

func main() {
	const name = "triage-spot-hwkeycheck"
	if len(os.Args) > 1 {
		hwkey.Dir = os.Args[1] // where a sealed key is kept, on a system that keeps one in a file
	}
	fail := func(what string, err error) {
		fmt.Printf("FAIL %s: %v\n", what, err)
		_ = hwkey.Delete(name)
		os.Exit(1)
	}
	k, err := hwkey.Create(name)
	if err != nil {
		fail("make the key in hardware", err)
	}
	pub, ok := k.Public().(*ecdsa.PublicKey)
	if !ok {
		fail("public key", fmt.Errorf("not ECDSA"))
	}
	fmt.Println("ok   key made in hardware: ECDSA", pub.Curve.Params().Name)
	digest := sha256.Sum256([]byte("triage-laptop-report-v1\n0\nabc"))
	sig, err := k.Sign(rand.Reader, digest[:], nil)
	if err != nil {
		fail("sign", err)
	}
	if !ecdsa.VerifyASN1(pub, digest[:], sig) {
		fail("verify", fmt.Errorf("the signature does not verify"))
	}
	fmt.Println("ok   signature made in hardware verifies with the public key")
	csr, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{Subject: pkix.Name{CommonName: "hwkeycheck"}}, k)
	if err != nil {
		fail("certificate request", err)
	}
	parsed, err := x509.ParseCertificateRequest(csr)
	if err != nil || parsed.CheckSignature() != nil {
		fail("certificate request signature", fmt.Errorf("%v", err))
	}
	fmt.Println("ok   certificate request signed by the hardware key verifies")
	_ = k.Close()
	again, err := hwkey.Open(name)
	if err != nil {
		fail("open the key again", err)
	}
	if !again.Public().(*ecdsa.PublicKey).Equal(pub) {
		fail("open the key again", fmt.Errorf("another key came back"))
	}
	_ = again.Close()
	fmt.Println("ok   the same key opens again after a restart of the program")
	exp, err := hwkey.Exportable(name)
	if err != nil {
		fail("export check", err)
	}
	if exp {
		fail("export check", fmt.Errorf("the private part can be read out"))
	}
	fmt.Println("ok   the private part cannot be read out")
	if err := hwkey.Delete(name); err != nil {
		fail("remove the key", err)
	}
	if _, err := hwkey.Open(name); err != hwkey.ErrNotFound {
		fail("removed key", fmt.Errorf("still there: %v", err))
	}
	fmt.Println("ok   key removed")
}
