// Copyright 2026 Denys Vasyliev.
// SPDX-License-Identifier: Apache-2.0

package fleet

import (
	"context"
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
	"regexp"
	"strconv"
	"strings"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/proto"
)

// A laptop proves each report is its own. The spot that takes the report
// believes neither the network nor a header something in front added: it
// takes a report that carries the laptop's certificate and a signature,
// made with the certificate's private key, over the time of signing and the
// digest of the report. Both go as gRPC metadata.
const (
	// ProofCertHeader carries the laptop's leaf certificate: the base64 of
	// its DER between colons.
	ProofCertHeader = "x-laptop-certificate"
	// ProofHeader carries the signature: t=<unix seconds>,s=<base64>.
	ProofHeader = "x-laptop-proof"
	// WorkspaceHeader names the workspace of the laptop's certificate, for the
	// gateway to find that workspace's spot by. Nothing believes it: the spot
	// goes by the certificate, and refuses that of another workspace.
	WorkspaceHeader = "x-laptop-workspace"
	// GroupHeader is one of sixteen groups, a hex digit, that stays the same for
	// the laptop's name. A workspace may have several spots for its laptops: the
	// gateway gives each a part of the groups, so a laptop always reports to the
	// same one. Like the workspace, nothing believes it.
	GroupHeader = "x-laptop-group"
	// proofDomain is the fixed word the signature is made over, so a
	// signature made for anything else never passes.
	proofDomain = "triage-laptop-report-v1"
)

// proofBytes is what is signed: the fixed word, the time and the report's
// digest. The server builds the same bytes and checks the signature of
// their SHA-256.
func proofBytes(at int64, digest [sha256.Size]byte) []byte {
	return []byte(proofDomain + "\n" + strconv.FormatInt(at, 10) + "\n" + hex.EncodeToString(digest[:]))
}

// Prove signs a report for sending and returns the two header values. body
// is the report as the server hashes it: the request message in its
// deterministic protobuf form (ReportBody). The key is the laptop's: ECDSA
// on P-256, the only key the server takes.
func Prove(leafDER []byte, key crypto.Signer, body []byte, at time.Time) (cert, proof string, err error) {
	pub, ok := key.Public().(*ecdsa.PublicKey)
	if !ok || pub.Curve != elliptic.P256() {
		return "", "", errors.New("the laptop's key is not ECDSA on P-256")
	}
	sum := sha256.Sum256(proofBytes(at.Unix(), sha256.Sum256(body)))
	sig, err := key.Sign(rand.Reader, sum[:], crypto.SHA256)
	if err != nil {
		return "", "", err
	}
	return ":" + base64.StdEncoding.EncodeToString(leafDER) + ":",
		"t=" + strconv.FormatInt(at.Unix(), 10) + ",s=" + base64.StdEncoding.EncodeToString(sig), nil
}

// certPlace is what a laptop's certificate says for the gateway: its workspace,
// empty when it names none, and the group of its name.
func certPlace(leafDER []byte) (workspace, group string) {
	leaf, err := x509.ParseCertificate(leafDER)
	if err != nil {
		return "", ""
	}
	sum := sha256.Sum256([]byte(strings.TrimPrefix(leaf.Subject.CommonName, "device:")))
	group = hex.EncodeToString(sum[:1])[:1]
	for _, u := range leaf.URIs {
		if ws, ok := strings.CutPrefix(u.Opaque, "tenant/"); ok && u.Scheme == "triage" && workspaceForm.MatchString(ws) {
			return ws, group
		}
	}
	return "", group
}

// workspaceForm keeps what goes into the header plain.
var workspaceForm = regexp.MustCompile(`^[A-Za-z0-9._-]{1,253}$`)

// ReportBody is the bytes of a request that the signature covers. The
// server decodes the request and encodes it again with deterministic map
// order, so that is the form signed here, before any compression.
func ReportBody(msg proto.Message) ([]byte, error) {
	return proto.MarshalOptions{Deterministic: true}.Marshal(msg)
}

// sign is the client interceptor of the export connection: it adds the
// laptop's certificate and the proof of the request to every call.
func (e *Exporter) sign(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
	if e.opts.CertFile == "" {
		return invoker(ctx, method, req, reply, cc, opts...)
	}
	msg, ok := req.(proto.Message)
	if !ok {
		return fmt.Errorf("the request of %s cannot be signed", method)
	}
	// Read at every call, like the connection's certificate: a renewed one
	// is used without a restart.
	pair, err := e.pair()
	if err != nil {
		return fmt.Errorf("the laptop's certificate for signing: %w", err)
	}
	key, ok := pair.PrivateKey.(crypto.Signer)
	if !ok || len(pair.Certificate) == 0 {
		return errors.New("the laptop's key cannot sign")
	}
	body, err := ReportBody(msg)
	if err != nil {
		return err
	}
	cert, proof, err := Prove(pair.Certificate[0], key, body, time.Now())
	if err != nil {
		return err
	}
	ctx = metadata.AppendToOutgoingContext(ctx, ProofCertHeader, cert, ProofHeader, proof)
	if ws, group := certPlace(pair.Certificate[0]); ws != "" {
		ctx = metadata.AppendToOutgoingContext(ctx, WorkspaceHeader, ws, GroupHeader, group)
	}
	return invoker(ctx, method, req, reply, cc, opts...)
}
