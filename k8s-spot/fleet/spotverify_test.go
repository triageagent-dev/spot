// Copyright 2026 Denys Vasyliev.
// SPDX-License-Identifier: Apache-2.0

package fleet

// What the spot checks, copied from the spot's internal/fleet/proof.go
// (checkCert and checkProof, at 11d89fa) so the kit's headers are verified
// by the server's own rules. The spot is another module and its package is
// internal, so it cannot be imported.

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

const spotProofWindow = 2 * time.Minute

func spotLaptopName(name string) bool {
	if name == "" || len(name) > 253 {
		return false
	}
	for _, c := range name {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '.', c == '-', c == '_':
		default:
			return false
		}
	}
	return true
}

func spotCheckCert(certs []string, roots *x509.CertPool, workspace string, now time.Time) (*ecdsa.PublicKey, string, error) {
	if len(certs) != 1 {
		return nil, "", errors.New("a laptop reports with its certificate and a signature of the report")
	}
	v := strings.TrimSpace(certs[0])
	if len(v) < 3 || v[0] != ':' || v[len(v)-1] != ':' {
		return nil, "", errors.New("the certificate does not read")
	}
	der, err := base64.StdEncoding.DecodeString(v[1 : len(v)-1])
	if err != nil {
		return nil, "", errors.New("the certificate does not read")
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, "", errors.New("the certificate does not read")
	}
	name, device := strings.CutPrefix(leaf.Subject.CommonName, "device:")
	if !device || !spotLaptopName(name) {
		return nil, "", errors.New("the certificate is not a device's")
	}
	pub, ok := leaf.PublicKey.(*ecdsa.PublicKey)
	if !ok || pub.Curve != elliptic.P256() {
		return nil, "", fmt.Errorf("certificate %q does not hold a device's key", name)
	}
	if leaf.KeyUsage != 0 && leaf.KeyUsage&x509.KeyUsageDigitalSignature == 0 {
		return nil, "", fmt.Errorf("certificate %q is not for signing", name)
	}
	if _, err := leaf.Verify(x509.VerifyOptions{Roots: roots, CurrentTime: now, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}); err != nil {
		return nil, "", fmt.Errorf("certificate %q: %w", name, err)
	}
	ours := false
	for _, u := range leaf.URIs {
		if u.Scheme == "triage" && u.Opaque == "tenant/"+workspace {
			ours = true
		}
	}
	if !ours {
		return nil, "", fmt.Errorf("certificate %q is not of this workspace", name)
	}
	return pub, name, nil
}

// spotCheckProof returns the laptop's name when the certificate and the
// signature of body hold.
func spotCheckProof(certs, proofs []string, body []byte, roots *x509.CertPool, workspace string, now time.Time) (string, error) {
	if len(certs) != 1 || len(proofs) != 1 {
		return "", errors.New("a laptop reports with its certificate and a signature of the report")
	}
	pub, name, err := spotCheckCert(certs, roots, workspace, now)
	if err != nil {
		return "", err
	}
	var at int64
	var sig []byte
	for _, part := range strings.Split(strings.TrimSpace(proofs[0]), ",") {
		k, val, _ := strings.Cut(part, "=")
		switch k {
		case "t":
			at, err = strconv.ParseInt(val, 10, 64)
		case "s":
			sig, err = base64.StdEncoding.DecodeString(val)
		}
		if err != nil {
			return "", errors.New("the signature does not read")
		}
	}
	if at == 0 || len(sig) == 0 {
		return "", errors.New("the signature does not read")
	}
	if d := now.Sub(time.Unix(at, 0)); d > spotProofWindow || d < -spotProofWindow {
		return "", fmt.Errorf("laptop %q signed its report at another time than now", name)
	}
	// The spot's proofBytes, written out as the spot writes it.
	msg := fmt.Sprintf("triage-laptop-report-v1\n%d\n%x", at, sha256.Sum256(body))
	sum := sha256.Sum256([]byte(msg))
	if !ecdsa.VerifyASN1(pub, sum[:], sig) {
		return "", fmt.Errorf("the signature is not of laptop %q's key, or not of this report", name)
	}
	return name, nil
}
