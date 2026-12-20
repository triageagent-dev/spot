package fleet

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// A laptop proves each report is its own. A certificate alone proves
// nothing: it is public, and whoever can reach this server could show any
// laptop's. So a report carries the laptop's certificate and a signature,
// made with the certificate's private key, over the time of signing and the
// digest of the report. The server trusts neither the network the report
// came over nor a header something in front added.
const (
	// ProofCertHeader carries the laptop's leaf certificate, the base64 of
	// its DER between colons, and ProofHeader the signature: t=<unix
	// seconds>,s=<base64>. Both are gRPC metadata keys as well.
	ProofCertHeader = "x-laptop-certificate"
	ProofHeader     = "x-laptop-proof"
	// proofWindow is how far a report's time of signing may be from this
	// server's clock.
	proofWindow = 5 * time.Minute
	proofDomain = "triage-laptop-report-v1"
)

// proofBytes is what is signed: a fixed word, the time and the report's
// digest, so a signature made for anything else never passes here.
func proofBytes(at int64, digest [sha256.Size]byte) []byte {
	return []byte(proofDomain + "\n" + strconv.FormatInt(at, 10) + "\n" + hex.EncodeToString(digest[:]))
}

// Prove signs a report for sending and returns the two header values. The
// key is the laptop's: ECDSA or Ed25519.
func Prove(leafDER []byte, key crypto.Signer, body []byte, at time.Time) (cert, proof string, err error) {
	msg := proofBytes(at.Unix(), sha256.Sum256(body))
	var sig []byte
	switch key.Public().(type) {
	case *ecdsa.PublicKey:
		sum := sha256.Sum256(msg)
		sig, err = key.Sign(rand.Reader, sum[:], crypto.SHA256)
	case ed25519.PublicKey:
		sig, err = key.Sign(rand.Reader, msg, crypto.Hash(0))
	default:
		err = errors.New("the laptop's key is neither ECDSA nor Ed25519")
	}
	if err != nil {
		return "", "", err
	}
	return ":" + base64.StdEncoding.EncodeToString(leafDER) + ":",
		"t=" + strconv.FormatInt(at.Unix(), 10) + ",s=" + base64.StdEncoding.EncodeToString(sig), nil
}

// proven is a report's sender, once its certificate and signature held.
type proven struct {
	// Name is the laptop's name, from its certificate: the report's own
	// word for it is not believed.
	Name string
	At   int64
}

// checkProof verifies the certificate against the laptops' authority and
// the workspace, and the signature against the certificate and the report.
func checkProof(certs, proofs []string, body []byte, roots *x509.CertPool, workspace string, now time.Time) (proven, error) {
	if len(certs) != 1 || len(proofs) != 1 {
		return proven{}, errors.New("a laptop reports with its certificate and a signature of the report")
	}
	v := strings.TrimSpace(certs[0])
	if len(v) < 3 || v[0] != ':' || v[len(v)-1] != ':' {
		return proven{}, errors.New("the certificate does not read")
	}
	der, err := base64.StdEncoding.DecodeString(v[1 : len(v)-1])
	if err != nil {
		return proven{}, errors.New("the certificate does not read")
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		return proven{}, errors.New("the certificate does not read")
	}
	// The core signs a laptop's certificate as device:<name>.
	name := strings.TrimPrefix(leaf.Subject.CommonName, "device:")
	if _, err := leaf.Verify(x509.VerifyOptions{Roots: roots, CurrentTime: now, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}); err != nil {
		return proven{}, fmt.Errorf("certificate %q: %w", name, err)
	}
	ours := false
	for _, u := range leaf.URIs {
		// A certificate the core signed names the workspace as
		// triage:tenant/<id>; one of the earlier laptops' authority as a
		// spiffe address ending in tenant/<id>.
		if u.Scheme == "spiffe" && strings.Trim(u.Path, "/") == "tenant/"+workspace ||
			u.Scheme == "triage" && u.Opaque == "tenant/"+workspace {
			ours = true
		}
	}
	if !ours {
		return proven{}, fmt.Errorf("certificate %q is not of this workspace", name)
	}
	if name == "" {
		return proven{}, errors.New("the certificate names no laptop")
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
			return proven{}, errors.New("the signature does not read")
		}
	}
	if at == 0 || len(sig) == 0 {
		return proven{}, errors.New("the signature does not read")
	}
	if d := now.Sub(time.Unix(at, 0)); d > proofWindow || d < -proofWindow {
		return proven{}, fmt.Errorf("laptop %q signed its report at another time than now", name)
	}
	msg := proofBytes(at, sha256.Sum256(body))
	ok := false
	switch pub := leaf.PublicKey.(type) {
	case *ecdsa.PublicKey:
		sum := sha256.Sum256(msg)
		ok = ecdsa.VerifyASN1(pub, sum[:], sig)
	case ed25519.PublicKey:
		ok = ed25519.Verify(pub, msg, sig)
	}
	if !ok {
		return proven{}, fmt.Errorf("the signature is not of laptop %q's key, or not of this report", name)
	}
	return proven{Name: name, At: at}, nil
}
