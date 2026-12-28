// Copyright 2026 Denys Vasyliev.
// SPDX-License-Identifier: Apache-2.0

package fleet

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/triageagent-dev/spot/k8s-spot/fleet/hwkey"
)

// A computer's identity is a signing key it makes itself and a certificate
// for that key, signed by the core. The key is made in the computer's
// hardware where it has a security chip (hwkey), so it cannot be copied off
// the machine; elsewhere it is a file for the owner only. The private key
// never travels: the computer sends a certificate request with the devices
// key of its workspace and gets the certificate back (the core's
// /events/devices/enroll). The certificate is short-lived, and the computer
// gets the next one with the one it holds (/events/devices/renew).
const (
	enrollPath = "/events/devices/enroll"
	renewPath  = "/events/devices/renew"
	// hwKeyName is the name of the computer's key in its hardware.
	hwKeyName = "triage-spot"
	// deviceRenewDomain is the fixed word a renewal is signed over.
	deviceRenewDomain = "triage-device-renew-v1\n"
	// renewRetry is the least time between a renewal and the next one.
	renewRetry = 10 * time.Minute
	// enrollTimeout bounds one enrolment. The core spends a use of the
	// devices key also when nobody waits for the answer any more, so it is
	// given far longer than a report.
	enrollTimeout = time.Minute
	// renewGrace is how long after its end the core still renews a
	// certificate. Past it only a devices key lets the computer in again.
	renewGrace = 30 * 24 * time.Hour
)

// The hardware key store; a test replaces it.
var (
	hwCreate = hwkey.Create
	hwOpen   = hwkey.Open
)

// pair returns the computer's certificate with its key: the key file when
// there is one that belongs to it, else the key in the hardware.
func (e *Exporter) pair() (tls.Certificate, error) {
	pair, err := loadPair(e.opts.CertFile, e.opts.KeyFile)
	if err == nil {
		return pair, nil
	}
	if hp, herr := e.hardwarePair(); herr == nil {
		return hp, nil
	}
	return pair, err
}

// hardwarePair is the certificate with the key in the hardware. A
// certificate written and not yet renamed over the held one (keepCert cut
// short) is put in place.
func (e *Exporter) hardwarePair() (tls.Certificate, error) {
	var none tls.Certificate
	err := errors.New("no certificate for the key in the hardware")
	for _, path := range []string{e.opts.CertFile, e.opts.CertFile + nextSuffix} {
		body, rerr := os.ReadFile(path)
		if rerr != nil {
			continue
		}
		block, _ := pem.Decode(body)
		if block == nil {
			continue
		}
		leaf, perr := x509.ParseCertificate(block.Bytes)
		if perr != nil {
			continue
		}
		key, kerr := e.hardwareKey()
		if kerr != nil {
			return none, fmt.Errorf("no key in the hardware: %w", kerr)
		}
		if !samePublicKey(key, leaf) {
			continue
		}
		if path != e.opts.CertFile {
			pairMu.Lock()
			rerr = renameFile(path, e.opts.CertFile)
			pairMu.Unlock()
			if rerr != nil {
				return none, rerr
			}
			syncDir(filepath.Dir(e.opts.CertFile))
		}
		return tls.Certificate{Certificate: [][]byte{block.Bytes}, PrivateKey: key, Leaf: leaf}, nil
	}
	return none, err
}

func samePublicKey(key crypto.Signer, leaf *x509.Certificate) bool {
	pub, ok := key.Public().(*ecdsa.PublicKey)
	return ok && pub.Equal(leaf.PublicKey)
}

// hardwareKey opens the computer's key in its hardware, once.
func (e *Exporter) hardwareKey() (crypto.Signer, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.hw != nil {
		return e.hw, nil
	}
	k, err := hwOpen(hwKeyName)
	if err != nil {
		return nil, err
	}
	e.hw = k
	return k, nil
}

// enrolled says whether the computer holds its certificate and the key for it.
func (e *Exporter) enrolled() bool {
	_, err := e.pair()
	return err == nil
}

// needsEnrolment says whether only a devices key gets the computer a
// certificate the core will renew: it holds none, one of another form, or
// one that ran out too long ago.
func (e *Exporter) needsEnrolment(now time.Time) bool {
	c, ok := e.heldCert()
	return !ok || !deviceForm(c) || now.After(c.NotAfter.Add(renewGrace))
}

// newKey gives the key to enrol with: the one the hardware holds already,
// else one made there, else one in memory, to be written beside the
// certificate. keyPEM is empty for a hardware key. A key in the hardware is
// never replaced while it opens.
func (e *Exporter) newKey() (key crypto.Signer, keyPEM []byte, err error) {
	held, herr := e.hardwareKey()
	if herr == nil {
		return held, nil, nil
	}
	if !errors.Is(herr, hwkey.ErrUnavailable) {
		made, cerr := hwCreate(hwKeyName)
		if cerr == nil {
			e.mu.Lock()
			e.hw = made
			e.mu.Unlock()
			e.opts.Log.Info("the computer's key is made in its hardware and cannot be copied")
			return made, nil, nil
		}
		if !errors.Is(cerr, hwkey.ErrUnavailable) {
			e.opts.Log.Info("the hardware did not make a key; the key is kept in a file", "error", cerr.Error())
		}
	}
	sk, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	der, err := x509.MarshalECPrivateKey(sk)
	if err != nil {
		return nil, nil, err
	}
	return sk, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der}), nil
}

func (e *Exporter) csr(key crypto.Signer) ([]byte, error) {
	return x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{Subject: pkix.Name{CommonName: e.opts.Host}}, key)
}

// coreURL is the base address of the core's routes: host, host:port or
// https://host[:port]. Plain http is taken only by an exporter that sends
// without TLS.
func coreURL(address string, insecure bool) (string, error) {
	if !strings.Contains(address, "://") {
		address = "https://" + address
	}
	u, err := url.Parse(address)
	if err != nil || u.Host == "" || strings.Trim(u.Path, "/") != "" || u.RawQuery != "" || u.User != nil {
		return "", fmt.Errorf("fleet: %q is no core address (host or host:port)", address)
	}
	if u.Scheme != "https" && (u.Scheme != "http" || !insecure) {
		return "", fmt.Errorf("fleet: the core is reached over https, not %q", u.Scheme)
	}
	return u.Scheme + "://" + u.Host, nil
}

// deviceRequest and deviceResponse are the bodies of the core's device
// routes; the byte fields are DER, base64 in JSON. Authority is the CA that
// signed the certificate.
type deviceRequest struct {
	Request     []byte `json:"request"`
	Certificate []byte `json:"certificate,omitempty"`
	Signature   []byte `json:"signature,omitempty"`
	// Owner is ExporterOptions.Owner, with an enrolment only.
	Owner string `json:"owner,omitempty"`
}

type deviceResponse struct {
	Certificate []byte `json:"certificate"`
	Authority   []byte `json:"authority"`
}

// ask posts a device request to the core and returns its answer.
func (e *Exporter) ask(ctx context.Context, timeout time.Duration, path, bearer string, req deviceRequest) (deviceResponse, error) {
	var out deviceResponse
	body, err := json.Marshal(req)
	if err != nil {
		return out, err
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	hr, err := http.NewRequestWithContext(ctx, http.MethodPost, e.core+path, bytes.NewReader(body))
	if err != nil {
		return out, err
	}
	hr.Header.Set("Content-Type", "application/json")
	if bearer != "" {
		hr.Header.Set("Authorization", "Bearer "+bearer)
	}
	transport := &http.Transport{Proxy: http.ProxyFromEnvironment, TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12}}
	defer transport.CloseIdleConnections()
	// The devices key and the certificate go to the address given, nowhere else.
	client := &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(hr)
	if err != nil {
		return out, err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if err != nil {
		return out, err
	}
	if resp.StatusCode != http.StatusOK {
		var refusal struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(raw, &refusal)
		return out, &coreError{status: resp.StatusCode, why: cut(refusal.Error, MaxNote),
			retryAfter: retryAfterOf(resp.Header.Get("Retry-After"), time.Now())}
	}
	if err := json.Unmarshal(raw, &out); err != nil || len(out.Certificate) == 0 {
		return out, errors.New("the answer holds no certificate")
	}
	return out, nil
}

// trusted checks, when the core's CA fingerprint was given, that the CA of
// the answer is that one and that it signed the certificate.
func (e *Exporter) trusted(answer deviceResponse) error {
	if e.opts.CoreCAFingerprint == "" {
		return nil
	}
	ca, err := x509.ParseCertificate(answer.Authority)
	if err != nil {
		return fmt.Errorf("%w: the answer holds no CA", errUntrustedCore)
	}
	if got := caFingerprint(ca); !strings.EqualFold(got, e.opts.CoreCAFingerprint) {
		return fmt.Errorf("%w: its CA is %s", errUntrustedCore, got)
	}
	leaf, err := x509.ParseCertificate(answer.Certificate)
	if err != nil {
		return fmt.Errorf("%w: the certificate does not read", errUntrustedCore)
	}
	if err := leaf.CheckSignatureFrom(ca); err != nil {
		return fmt.Errorf("%w: its CA did not sign the certificate", errUntrustedCore)
	}
	return nil
}

// certPEMFor checks that certDER is a certificate for key and returns it in
// PEM.
func certPEMFor(certDER []byte, key crypto.Signer) ([]byte, error) {
	leaf, err := x509.ParseCertificate(certDER)
	if err != nil {
		return nil, fmt.Errorf("no usable certificate: %w", err)
	}
	if !samePublicKey(key, leaf) {
		return nil, errors.New("the certificate is for another key")
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certDER}), nil
}

// pendingEnrolment is an enrolment not yet finished. Every try sends the
// same key and request, and the core answers the same ones again for a while
// without spending another use of the devices key.
type pendingEnrolment struct {
	key         crypto.Signer
	keyPEM, csr []byte
	// certPEM is the certificate received and not yet saved.
	certPEM []byte
}

const (
	// pendingSuffix names the file beside the key file that holds the key of
	// an enrolment not yet finished, so that a restarted program sends the
	// same one. A key in hardware needs none.
	pendingSuffix = ".pending"
	// pendingFor is the header of that file that says for which devices key
	// it was made.
	pendingFor = "Devices-Key-Digest"
)

// newPending is the enrolment for the devices key with the digest sum: with
// the key kept for it, else with a new one.
func (e *Exporter) newPending(sum [32]byte) (*pendingEnrolment, error) {
	path, digest := e.opts.KeyFile+pendingSuffix, hex.EncodeToString(sum[:])
	p := &pendingEnrolment{}
	if body, err := os.ReadFile(path); err == nil {
		if block, _ := pem.Decode(body); block != nil && block.Headers[pendingFor] == digest {
			if sk, err := x509.ParseECPrivateKey(block.Bytes); err == nil {
				p.key, p.keyPEM = sk, pem.EncodeToMemory(&pem.Block{Type: block.Type, Bytes: block.Bytes})
			}
		}
	}
	if p.key == nil {
		e.dropPending()
		key, keyPEM, err := e.newKey()
		if err != nil {
			return nil, err
		}
		p.key, p.keyPEM = key, keyPEM
		if keyPEM != nil {
			block, _ := pem.Decode(keyPEM)
			block.Headers = map[string]string{pendingFor: digest}
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				return nil, err
			}
			if err := writeSynced(path, pem.EncodeToMemory(block)); err != nil {
				return nil, fmt.Errorf("keep the key of the enrolment: %w", err)
			}
			syncDir(filepath.Dir(path))
		}
	}
	csr, err := e.csr(p.key)
	if err != nil {
		return nil, err
	}
	p.csr = csr
	return p, nil
}

func (e *Exporter) dropPending() { _ = os.Remove(e.opts.KeyFile + pendingSuffix) }

// unexpired says whether the certificate in certPEM still holds.
func unexpired(certPEM []byte, now time.Time) bool {
	block, _ := pem.Decode(certPEM)
	if block == nil {
		return false
	}
	c, err := x509.ParseCertificate(block.Bytes)
	return err == nil && now.Before(c.NotAfter)
}

// enroll gets the computer its first certificate for the devices key of its
// workspace and keeps it beside its key, for the owner only. The token file
// is removed once the certificate is held: the certificate is the credential
// from then on. After a failure it asks again only when the wait is over, or
// with another devices key; a certificate that was received and not saved is
// saved again without asking.
func (e *Exporter) enroll(ctx context.Context) error {
	raw, err := os.ReadFile(e.opts.TokenFile)
	if err != nil {
		return fmt.Errorf("no certificate and no token to get one with: %w", err)
	}
	token := strings.TrimSpace(string(raw))
	if token == "" {
		return errors.New("the token file is empty")
	}
	if !validDeviceName(e.opts.Host) {
		return fmt.Errorf("the computer's name %q cannot be enrolled: it holds lowercase letters, digits, dots and dashes, "+
			"begins and ends with a letter or a digit and has at most 253; set --cluster-name", e.opts.Host)
	}
	sum := sha256.Sum256([]byte(token))
	if sum != e.enrolToken {
		e.enrolToken, e.enrolWait, e.pending = sum, backoff{}, nil
	}
	if p := e.pending; p != nil && unexpired(p.certPEM, time.Now()) {
		return e.save(p)
	}
	if !e.enrolWait.ready(time.Now()) {
		if e.enrolWait.stopped {
			return fmt.Errorf("enrolment stopped until the service restarts or the token file changes: %w", e.enrolWait.why)
		}
		return fmt.Errorf("enrolment: not tried again before %s: %w", e.enrolWait.next.Format(time.RFC3339), e.enrolWait.why)
	}
	if e.pending == nil {
		if e.pending, err = e.newPending(sum); err != nil {
			return err
		}
	}
	p := e.pending
	certPEM, err := e.firstCertificate(ctx, token, p)
	if errors.Is(err, errUntrustedCore) {
		// The use of the devices key is spent, and asking again would spend
		// more for the same answer.
		e.enrolWait = backoff{stopped: true, why: err}
		e.opts.Log.Error(err, "enrolment stopped: check the core's address and CA fingerprint; "+
			"it is not tried again until the service restarts or the token file changes")
		return fmt.Errorf("enrolment: %w", err)
	}
	if err != nil {
		e.enrolWait.failed(time.Now(), err)
		e.opts.Log.Info("enrolment failed", "error", err.Error(), "nextTry", e.enrolWait.next.Format(time.RFC3339))
		return fmt.Errorf("enrolment: %w", err)
	}
	p.certPEM = certPEM
	return e.save(p)
}

// save keeps the certificate of an enrolment with its key.
func (e *Exporter) save(p *pendingEnrolment) error {
	var err error
	if p.keyPEM != nil {
		err = e.keep(string(p.certPEM), string(p.keyPEM))
	} else {
		err = e.keepWithHardwareKey(p.certPEM)
	}
	if err != nil {
		return fmt.Errorf("enrolment: the certificate was received and not saved; saving it again: %w", err)
	}
	e.pending, e.enrolWait = nil, backoff{}
	e.dropPending()
	_ = os.Remove(e.opts.TokenFile)
	e.opts.Log.Info("enrolled: the computer holds its certificate", "name", e.opts.Host, "keyInHardware", p.keyPEM == nil)
	return nil
}

func (e *Exporter) firstCertificate(ctx context.Context, token string, p *pendingEnrolment) ([]byte, error) {
	answer, err := e.ask(ctx, enrollTimeout, enrollPath, token, deviceRequest{Request: p.csr, Owner: e.opts.Owner})
	if err != nil {
		return nil, err
	}
	if err := e.trusted(answer); err != nil {
		return nil, err
	}
	return certPEMFor(answer.Certificate, p.key)
}

// keepWithHardwareKey keeps the certificate of a key held in hardware; no
// key file is left.
func (e *Exporter) keepWithHardwareKey(certPEM []byte) error {
	if err := e.keepCert(certPEM); err != nil {
		return err
	}
	for _, path := range []string{e.opts.KeyFile, e.opts.KeyFile + nextSuffix} {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}

// keepCert replaces the certificate alone, its key staying as it is: written
// and synced beside the old one, then renamed over it.
func (e *Exporter) keepCert(certPEM []byte) error {
	pairMu.Lock()
	defer pairMu.Unlock()
	dir := filepath.Dir(e.opts.CertFile)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if err := writeSynced(e.opts.CertFile+nextSuffix, certPEM); err != nil {
		return err
	}
	if err := renameFile(e.opts.CertFile+nextSuffix, e.opts.CertFile); err != nil {
		return err
	}
	syncDir(dir)
	return nil
}

// pairMu serializes the writes of a certificate and its key, and the repair
// of a pair a crash cut in two.
var pairMu sync.Mutex

// renameFile is os.Rename; a test replaces it to cut keep short.
var renameFile = os.Rename

// nextSuffix names the files a new pair is written to before it replaces
// the held one.
const nextSuffix = ".next"

// keep replaces the held certificate and key with a new pair, for the owner
// only. Both are written whole and synced beside the old ones first, and only
// then renamed over them, the key first. A crash between the two renames
// leaves the new key beside the old certificate; loadPair finishes the
// replacement from the files written beside them, so a computer never
// finds itself with a certificate and a key that do not belong together.
func (e *Exporter) keep(cert, key string) error {
	if _, err := tls.X509KeyPair([]byte(cert), []byte(key)); err != nil {
		return fmt.Errorf("no usable certificate: %w", err)
	}
	pairMu.Lock()
	defer pairMu.Unlock()
	files := []struct{ path, body string }{{e.opts.KeyFile, key}, {e.opts.CertFile, cert}}
	for _, f := range files {
		if err := os.MkdirAll(filepath.Dir(f.path), 0o700); err != nil {
			return err
		}
		if err := writeSynced(f.path+nextSuffix, []byte(f.body)); err != nil {
			return err
		}
	}
	for _, f := range files {
		if err := renameFile(f.path+nextSuffix, f.path); err != nil {
			return err
		}
		// The key's rename is on disk before the certificate's is made.
		syncDir(filepath.Dir(f.path))
	}
	return nil
}

// writeSynced writes a file for the owner only and syncs it to disk.
func writeSynced(path string, b []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(b); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

// syncDir makes renames in dir durable where the system allows it.
func syncDir(dir string) {
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
}

// loadPair reads the computer's certificate and key. When they do not belong
// together because a replacement (keep) was cut short, it finishes the
// replacement from the files that were written beside them.
func loadPair(certFile, keyFile string) (tls.Certificate, error) {
	pair, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err == nil {
		return pair, nil
	}
	pairMu.Lock()
	defer pairMu.Unlock()
	if pair, err2 := tls.LoadX509KeyPair(certFile, keyFile); err2 == nil {
		return pair, nil // another reader finished it
	}
	if _, err := tls.LoadX509KeyPair(certFile+nextSuffix, keyFile); err == nil {
		// The key was replaced, the certificate was not yet.
		if err := renameFile(certFile+nextSuffix, certFile); err == nil {
			syncDir(filepath.Dir(certFile))
		}
	} else if _, err := tls.LoadX509KeyPair(certFile, keyFile+nextSuffix); err == nil {
		// The certificate was replaced, the key was not yet.
		if err := renameFile(keyFile+nextSuffix, keyFile); err == nil {
			syncDir(filepath.Dir(keyFile))
		}
	} else if _, err := tls.LoadX509KeyPair(certFile+nextSuffix, keyFile+nextSuffix); err == nil {
		// Neither was replaced: the held pair is not usable, the new one is.
		if err := renameFile(keyFile+nextSuffix, keyFile); err == nil {
			if err := renameFile(certFile+nextSuffix, certFile); err == nil {
				syncDir(filepath.Dir(certFile))
			}
		}
	}
	return tls.LoadX509KeyPair(certFile, keyFile)
}

// deviceForm says whether the certificate is in the form the server that
// takes the reports requires: the common name device:<name> and the URI
// triage:tenant/<workspace>.
func deviceForm(c *x509.Certificate) bool {
	if !strings.HasPrefix(c.Subject.CommonName, "device:") {
		return false
	}
	for _, u := range c.URIs {
		if u.Scheme == "triage" && strings.HasPrefix(u.Opaque, "tenant/") {
			return true
		}
	}
	return false
}

// heldCert is the computer's certificate, if it holds it with its key.
func (e *Exporter) heldCert() (*x509.Certificate, bool) {
	pair, err := e.pair()
	if err != nil || len(pair.Certificate) == 0 {
		return nil, false
	}
	c, err := x509.ParseCertificate(pair.Certificate[0])
	return c, err == nil
}

// renewDue says whether the certificate is past half its life: a day's
// certificate renews twice a day while the computer is on, and one that ran
// out while it was shut renews at the first report. A certificate that is
// not in a device's form is not the core's to renew.
func renewDue(c *x509.Certificate, now time.Time) bool {
	return deviceForm(c) && c.NotAfter.Sub(now) < c.NotAfter.Sub(c.NotBefore)/2
}

// renewMessage is what the held key signs to get the next certificate.
func renewMessage(csrDER []byte) []byte {
	sum := sha256.Sum256(append([]byte(deviceRenewDomain), csrDER...))
	return sum[:]
}

// renew gets the computer its next certificate from the core with the one it
// holds, when that one is due and the last try was not just now. The key
// stays the same, so a key in the hardware never leaves it. A failure leaves
// the held certificate in use and is tried again later: much later when the
// core refused.
func (e *Exporter) renew(ctx context.Context) {
	now := time.Now()
	held, err := e.pair()
	if err != nil {
		return
	}
	leaf, err := x509.ParseCertificate(held.Certificate[0])
	if err != nil || !renewDue(leaf, now) {
		return
	}
	// Reports and findings are sent from different goroutines: one of them
	// takes the try.
	e.mu.Lock()
	if !e.renewWait.ready(now) {
		e.mu.Unlock()
		return
	}
	e.renewWait.set(now, renewRetry)
	e.mu.Unlock()
	err = e.renewWith(ctx, held)
	e.mu.Lock()
	if err != nil {
		failed := time.Now()
		e.renewWait.failed(failed, err)
		if limit, ok := renewLimit(leaf.NotAfter, failed); ok && e.renewWait.wait > limit {
			e.renewWait.set(failed, limit)
		}
	} else {
		e.renewWait = backoff{}
		e.renewWait.set(time.Now(), renewRetry)
	}
	next := e.renewWait.next
	e.mu.Unlock()
	if err != nil {
		e.opts.Log.Info("the certificate is due and was not renewed", "error", err.Error(), "nextTry", next.Format(time.RFC3339))
		return
	}
	e.opts.Log.Info("renewed: the computer holds its next certificate", "name", e.opts.Host)
}

func (e *Exporter) renewWith(ctx context.Context, held tls.Certificate) error {
	key, ok := held.PrivateKey.(crypto.Signer)
	if !ok {
		return errors.New("the computer's key cannot sign")
	}
	csr, err := e.csr(key)
	if err != nil {
		return err
	}
	sig, err := key.Sign(rand.Reader, renewMessage(csr), crypto.SHA256)
	if err != nil {
		return err
	}
	answer, err := e.ask(ctx, exportTimeout, renewPath, "", deviceRequest{Request: csr, Certificate: held.Certificate[0], Signature: sig})
	if err != nil {
		return err
	}
	certPEM, err := certPEMFor(answer.Certificate, key)
	if err != nil {
		return err
	}
	return e.keepCert(certPEM)
}
