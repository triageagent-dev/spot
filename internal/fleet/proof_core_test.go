package fleet

import (
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"math/big"
	"net/url"
	"strings"
	"testing"
	"time"
)

// coreSigned makes a laptop's certificate as the core signs one: an Ed25519
// authority, the common name device:<name>, the workspace as
// triage:tenant/<id>, a P-256 key.
func coreSigned(t *testing.T, name, workspace string, life time.Duration) (*x509.CertPool, []byte, *ecdsa.PrivateKey) {
	t.Helper()
	return signedAs(t, "device:"+name, workspace, life)
}

// signedAs is coreSigned for any common name of the authority.
func signedAs(t *testing.T, cn, workspace string, life time.Duration, more ...*url.URL) (*x509.CertPool, []byte, *ecdsa.PrivateKey) {
	t.Helper()
	name := cn
	caPub, caKey, _ := ed25519.GenerateKey(rand.Reader)
	caT := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "agents"}, NotBefore: time.Now().Add(-48 * time.Hour),
		NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	caDER, err := x509.CreateCertificate(rand.Reader, caT, caT, caPub, caKey)
	if err != nil {
		t.Fatal(err)
	}
	ca, _ := x509.ParseCertificate(caDER)
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	leafT := &x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: cn}, NotBefore: time.Now().Add(-25 * time.Hour),
		NotAfter: time.Now().Add(life), KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
		URIs: []*url.URL{{Scheme: "triage", Opaque: "device/" + name}, {Scheme: "triage", Opaque: "tenant/" + workspace}}}
	leafT.URIs = append(leafT.URIs, more...)
	leafDER, err := x509.CreateCertificate(rand.Reader, leafT, ca, &key.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(ca)
	return pool, leafDER, key
}

// A laptop with a certificate the core signed is taken under its name, for
// its own workspace only, and not once the certificate has run out.
func TestACoreSignedLaptopIsTakenForItsWorkspaceUntilItsCertificateEnds(t *testing.T) {
	body := []byte("report")
	now := time.Now()
	roots, leaf, key := coreSigned(t, "lap-7", "ws-1", time.Hour)
	cert, proof, err := Prove(leaf, key, body, now)
	if err != nil {
		t.Fatal(err)
	}
	who, err := checkProof([]string{cert}, []string{proof}, body, roots, "ws-1", now)
	if err != nil {
		t.Fatal(err)
	}
	if who.Name != "lap-7" {
		t.Fatalf("name %q, want lap-7", who.Name)
	}
	if _, err := checkProof([]string{cert}, []string{proof}, body, roots, "ws-2", now); err == nil || !strings.Contains(err.Error(), "workspace") {
		t.Fatalf("another workspace took it: %v", err)
	}
	roots, leaf, key = coreSigned(t, "lap-7", "ws-1", -time.Minute)
	cert, proof, _ = Prove(leaf, key, body, now)
	if _, err := checkProof([]string{cert}, []string{proof}, body, roots, "ws-1", now); err == nil {
		t.Fatal("a certificate that ran out was taken: a revoked laptop would report for ever")
	}
}

// The authority that signs devices signs agents and spots too. Only a
// certificate named device:<name>, with a name that is safe to keep, is a
// laptop's: an agent or a spot of the same workspace cannot report as one.
func TestOnlyADevicesCertificateIsALaptops(t *testing.T) {
	body := []byte("report")
	now := time.Now()
	for _, cn := range []string{"agent:cluster-1", "spot:helper", "lap-7", "device:", "device:lap 7", "device:lap/../7"} {
		roots, leaf, key := signedAs(t, cn, "ws-1", time.Hour)
		cert, proof, err := Prove(leaf, key, body, now)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := checkProof([]string{cert}, []string{proof}, body, roots, "ws-1", now); err == nil {
			t.Fatalf("a certificate named %q was taken as a laptop's", cn)
		}
	}
}

// The owner a certificate names is read from it; one that does not read, or a
// second one, spoils the certificate.
func TestACertificateNamesItsLaptopsOwner(t *testing.T) {
	uri := func(o string) *url.URL { return &url.URL{Scheme: "triage", Opaque: "owner/" + o} }
	const ann = "Z2l0aHViOmFubg" // github:ann
	for _, c := range []struct {
		uris  []*url.URL
		owner string
		taken bool
	}{{nil, "", true}, {[]*url.URL{uri(ann)}, "github:ann", true}, {[]*url.URL{uri("%")}, "", false}, {[]*url.URL{uri("")}, "", false}, {[]*url.URL{uri(ann), uri(ann)}, "", false}} {
		roots, leaf, _ := signedAs(t, "device:lap", "ws-1", time.Hour, c.uris...)
		_, name, owner, err := checkCert([]string{":" + base64.StdEncoding.EncodeToString(leaf) + ":"}, roots, "ws-1", time.Now())
		if (err == nil) != c.taken || owner != c.owner || c.taken && name != "lap" {
			t.Errorf("%v: %q %q %v", c.uris, name, owner, err)
		}
	}
}
