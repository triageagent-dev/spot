package fleet

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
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
	proofWindow = 2 * time.Minute
	proofDomain = "triage-laptop-report-v1"
)

// proofBytes is what is signed: a fixed word, the time and the report's
// digest, so a signature made for anything else never passes here.
func proofBytes(at int64, digest [sha256.Size]byte) []byte {
	return []byte(proofDomain + "\n" + strconv.FormatInt(at, 10) + "\n" + hex.EncodeToString(digest[:]))
}

// Prove signs a report for sending and returns the two header values. The
// key is the laptop's: ECDSA on P-256, the only key a device's certificate
// holds and the only one the server takes.
func Prove(leafDER []byte, key crypto.Signer, body []byte, at time.Time) (cert, proof string, err error) {
	msg := proofBytes(at.Unix(), sha256.Sum256(body))
	pub, ok := key.Public().(*ecdsa.PublicKey)
	if !ok || pub.Curve != elliptic.P256() {
		return "", "", errors.New("the laptop's key is not ECDSA on P-256")
	}
	sum := sha256.Sum256(msg)
	sig, err := key.Sign(rand.Reader, sum[:], crypto.SHA256)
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
	// Once names this one request: the laptop, the time of signing and the
	// digest of what was signed. The same request is taken once.
	Once [sha256.Size]byte
}

// maxLaptopName bounds a laptop's name, as a host name is bounded.
const maxLaptopName = 253

// laptopName reports whether a certificate's name can be a laptop's: letters,
// digits, dot, dash and underscore, so it is safe wherever it is shown or kept.
func laptopName(name string) bool {
	if name == "" || len(name) > maxLaptopName {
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

// checkCert verifies the certificate a request shows: one the core signed for
// a device (device:<name>, a P-256 key) of this workspace, valid now. It
// reads nothing of the request's body, so it runs before the body is
// decompressed or decoded. An agent's or a spot's certificate of the same
// authority is not a device's and is refused.
func checkCert(certs []string, roots *x509.CertPool, workspace string, now time.Time) (pub *ecdsa.PublicKey, name, owner string, err error) {
	if len(certs) != 1 {
		return nil, "", "", errors.New("a laptop reports with its certificate and a signature of the report")
	}
	v := strings.TrimSpace(certs[0])
	if len(v) < 3 || v[0] != ':' || v[len(v)-1] != ':' {
		return nil, "", "", errors.New("the certificate does not read")
	}
	der, err := base64.StdEncoding.DecodeString(v[1 : len(v)-1])
	if err != nil {
		return nil, "", "", errors.New("the certificate does not read")
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, "", "", errors.New("the certificate does not read")
	}
	name, device := strings.CutPrefix(leaf.Subject.CommonName, "device:")
	if !device || !laptopName(name) {
		return nil, "", "", errors.New("the certificate is not a device's")
	}
	var ok bool
	pub, ok = leaf.PublicKey.(*ecdsa.PublicKey)
	if !ok || pub.Curve != elliptic.P256() {
		return nil, "", "", fmt.Errorf("certificate %q does not hold a device's key", name)
	}
	// A certificate that says what its key is for must say it signs.
	if leaf.KeyUsage != 0 && leaf.KeyUsage&x509.KeyUsageDigitalSignature == 0 {
		return nil, "", "", fmt.Errorf("certificate %q is not for signing", name)
	}
	if _, err := leaf.Verify(x509.VerifyOptions{Roots: roots, CurrentTime: now, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}); err != nil {
		return nil, "", "", fmt.Errorf("certificate %q: %w", name, err)
	}
	ours := false
	for _, u := range leaf.URIs {
		// The core names the workspace as triage:tenant/<id>.
		if u.Scheme == "triage" && u.Opaque == "tenant/"+workspace {
			ours = true
		}
		// And the person it belongs to, when there is one, as
		// triage:owner/<base64url of the subject>.
		if o, named := strings.CutPrefix(u.Opaque, "owner/"); named && u.Scheme == "triage" {
			raw, err := base64.RawURLEncoding.DecodeString(o)
			if err != nil || len(raw) == 0 || owner != "" {
				return nil, "", "", fmt.Errorf("certificate %q names no owner that reads", name)
			}
			owner = string(raw)
		}
	}
	if !ours {
		return nil, "", "", fmt.Errorf("certificate %q is not of this workspace", name)
	}
	return pub, name, owner, nil
}

// checkProof verifies the certificate (checkCert) and the signature against
// the certificate and the report.
func checkProof(certs, proofs []string, body []byte, roots *x509.CertPool, workspace string, now time.Time) (proven, error) {
	if len(certs) != 1 || len(proofs) != 1 {
		return proven{}, errors.New("a laptop reports with its certificate and a signature of the report")
	}
	pub, name, _, err := checkCert(certs, roots, workspace, now)
	if err != nil {
		return proven{}, err
	}
	return verifyProof(pub, name, proofs, body, now)
}

// verifyProof verifies the signature of a report against the key of a
// certificate that checkCert has taken.
func verifyProof(pub *ecdsa.PublicKey, name string, proofs []string, body []byte, now time.Time) (proven, error) {
	if len(proofs) != 1 {
		return proven{}, errors.New("a laptop reports with its certificate and a signature of the report")
	}
	var err error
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
	sum := sha256.Sum256(msg)
	if !ecdsa.VerifyASN1(pub, sum[:], sig) {
		return proven{}, fmt.Errorf("the signature is not of laptop %q's key, or not of this report", name)
	}
	// What was signed, with the name: a signature can be written in more than
	// one way, so the request is known by its content and not by its signature.
	return proven{Name: name, At: at, Once: sha256.Sum256(append([]byte(name+"\n"), msg...))}, nil
}
