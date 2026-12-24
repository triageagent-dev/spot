// Copyright 2026 Denys Vasyliev.
// SPDX-License-Identifier: Apache-2.0

package fleet

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"

	"github.com/triageagent-dev/spot/k8s-spot/fleet/hwkey"
	"github.com/triageagent-dev/spot/k8s-spot/push"
)

// No test reaches the hardware of the computer it runs on: a key made there
// would replace the one an installed spot holds.
func TestMain(m *testing.M) {
	noHardware()
	os.Exit(m.Run())
}

func noHardware() {
	hwCreate = func(string) (hwkey.Key, error) { return nil, hwkey.ErrUnavailable }
	hwOpen = func(string) (hwkey.Key, error) { return nil, hwkey.ErrUnavailable }
}

// standInCore serves the core's two device routes as the core does: a
// devices key lets a computer in once for each use, a held certificate and
// its key's signature get the next one, also some days after its end.
type standInCore struct {
	t      *testing.T
	ca     *x509.Certificate
	caKey  ed25519.PrivateKey
	server *httptest.Server

	mu sync.Mutex
	// uses is what is left of each devices key.
	uses map[string]int
	// age is how old the next certificate is when it is issued; each is
	// good for 24 hours.
	age           time.Duration
	refuseRenewal bool
	// failWith, when set, answers every request with this status.
	failWith   int
	retryAfter string
	enrolled   int
	renewed    int
	asked      int
	bodies     []string
}

func newStandInCore(t *testing.T) *standInCore {
	t.Helper()
	pub, key, _ := ed25519.GenerateKey(rand.Reader)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "agents"}, NotBefore: time.Now().AddDate(-1, 0, 0),
		NotAfter: time.Now().AddDate(1, 0, 0), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, pub, key)
	if err != nil {
		t.Fatal(err)
	}
	ca, _ := x509.ParseCertificate(der)
	c := &standInCore{t: t, ca: ca, caKey: key, uses: map[string]int{"tak_a_devices": 2}}
	mux := http.NewServeMux()
	mux.HandleFunc("/events/devices/enroll", c.enroll)
	mux.HandleFunc("/events/devices/renew", c.renew)
	c.server = httptest.NewServer(mux)
	t.Cleanup(c.server.Close)
	return c
}

type coreRequest struct {
	Request, Certificate, Signature []byte
}

func (c *standInCore) read(w http.ResponseWriter, r *http.Request) (coreRequest, *x509.CertificateRequest, bool) {
	var req coreRequest
	body, _ := io.ReadAll(r.Body)
	c.asked++
	c.bodies = append(c.bodies, string(body))
	if c.failWith != 0 {
		w.Header().Set("Retry-After", c.retryAfter)
		refuse(w, c.failWith, "not now")
		return req, nil, false
	}
	if r.Method != http.MethodPost || json.Unmarshal(body, &req) != nil {
		refuse(w, http.StatusBadRequest, "want JSON with the certificate request")
		return req, nil, false
	}
	csr, err := x509.ParseCertificateRequest(req.Request)
	if err != nil || csr.CheckSignature() != nil {
		refuse(w, http.StatusForbidden, "the certificate request does not parse")
		return req, nil, false
	}
	if pub, ok := csr.PublicKey.(*ecdsa.PublicKey); !ok || pub.Curve != elliptic.P256() {
		refuse(w, http.StatusForbidden, "a device's key is ECDSA P-256")
		return req, nil, false
	}
	return req, csr, true
}

func refuse(w http.ResponseWriter, code int, why string) {
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": why})
}

func (c *standInCore) enroll(w http.ResponseWriter, r *http.Request) {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, csr, ok := c.read(w, r)
	if !ok {
		return
	}
	token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	if c.uses[token] == 0 {
		refuse(w, http.StatusForbidden, "device refused: the key is not a valid devices key")
		return
	}
	c.uses[token]--
	c.enrolled++
	c.answer(w, csr)
}

func (c *standInCore) renew(w http.ResponseWriter, r *http.Request) {
	c.mu.Lock()
	defer c.mu.Unlock()
	req, csr, ok := c.read(w, r)
	if !ok {
		return
	}
	held, err := x509.ParseCertificate(req.Certificate)
	if err != nil || c.refuseRenewal {
		refuse(w, http.StatusForbidden, "device refused: revoked")
		return
	}
	at := time.Now()
	if at.After(held.NotAfter) && at.Before(held.NotAfter.Add(30*24*time.Hour)) {
		at = held.NotAfter.Add(-time.Second)
	}
	roots := x509.NewCertPool()
	roots.AddCert(c.ca)
	if _, err := held.Verify(x509.VerifyOptions{Roots: roots, CurrentTime: at, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}); err != nil {
		refuse(w, http.StatusForbidden, "device refused: "+err.Error())
		return
	}
	sum := sha256.Sum256(append([]byte("triage-device-renew-v1\n"), req.Request...))
	if !ecdsa.VerifyASN1(held.PublicKey.(*ecdsa.PublicKey), sum[:], req.Signature) {
		refuse(w, http.StatusForbidden, "device refused: not signed by the held certificate's key")
		return
	}
	if "device:"+csr.Subject.CommonName != held.Subject.CommonName {
		refuse(w, http.StatusForbidden, "device refused: another name")
		return
	}
	c.renewed++
	c.answer(w, csr)
}

func (c *standInCore) sign(name string, pub any) []byte {
	from := time.Now().Add(-c.age - time.Minute)
	der, err := x509.CreateCertificate(rand.Reader, &x509.Certificate{SerialNumber: big.NewInt(time.Now().UnixNano()),
		Subject:   pkix.Name{CommonName: "device:" + name},
		URIs:      []*url.URL{{Scheme: "triage", Opaque: "device/" + name}, {Scheme: "triage", Opaque: "tenant/ws-1"}},
		NotBefore: from, NotAfter: from.Add(24 * time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}, c.ca, pub, c.caKey)
	if err != nil {
		c.t.Fatal(err)
	}
	return der
}

func (c *standInCore) answer(w http.ResponseWriter, csr *x509.CertificateRequest) {
	_ = json.NewEncoder(w).Encode(map[string][]byte{"certificate": c.sign(csr.Subject.CommonName, csr.PublicKey), "authority": c.ca.Raw})
}

func (c *standInCore) roots() *x509.CertPool {
	p := x509.NewCertPool()
	p.AddCert(c.ca)
	return p
}

func (c *standInCore) set(f func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	f()
}

func (c *standInCore) counts() (enrolled, renewed, asked int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.enrolled, c.renewed, c.asked
}

// computer is an exporter as the installer sets it up: it enrols with the
// devices key in the token file, and its reports go to a receiver that
// checks them as the spot does.
type computer struct {
	*Exporter
	dir, cert, key, token string
	receiver              *signedServer
}

func newComputer(t *testing.T, core *standInCore, dir, token string) *computer {
	t.Helper()
	c := &computer{dir: dir, cert: filepath.Join(dir, "tls.crt"), key: filepath.Join(dir, "tls.key"), token: filepath.Join(dir, "fleet.token")}
	if token != "" {
		if err := os.WriteFile(c.token, []byte(token+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	addr, receiver := startSignedServer(t, core.roots())
	c.receiver = receiver
	e, err := NewExporter(ExporterOptions{Endpoint: addr, Core: core.server.URL, Host: "lap-1", Insecure: true,
		CertFile: c.cert, KeyFile: c.key, TokenFile: c.token, Log: logr.Discard()})
	if err != nil {
		t.Fatal(err)
	}
	e.parts["Volume/c"] = push.AppEvent{Name: "c", Kind: "Volume", Ready: true}
	c.Exporter = e
	return c
}

func (c *computer) leaf(t *testing.T) *x509.Certificate {
	t.Helper()
	l, ok := c.heldCert()
	if !ok {
		t.Fatal("no certificate is held")
	}
	return l
}

func (c *computer) report(t *testing.T) {
	t.Helper()
	if err := c.Report(context.Background()); err != nil {
		t.Fatalf("report: %v", err)
	}
}

func gone(path string) bool {
	_, err := os.Stat(path)
	return os.IsNotExist(err)
}

// The first report enrols the computer at the core with its devices key,
// removes the key file and is signed with the certificate the core issued.
func TestAComputerEnrolsAtTheCore(t *testing.T) {
	core := newStandInCore(t)
	c := newComputer(t, core, t.TempDir(), "tak_a_devices")
	c.report(t)
	c.report(t)
	if e, r, _ := core.counts(); e != 1 || r != 0 {
		t.Fatalf("enrolled %d, renewed %d", e, r)
	}
	if !gone(c.token) {
		t.Error("the devices key file stays after enrolment")
	}
	if c.leaf(t).Subject.CommonName != "device:lap-1" {
		t.Errorf("certificate for %q", c.leaf(t).Subject.CommonName)
	}
	if c.receiver.names["lap-1"] != 2 {
		t.Errorf("signed reports taken: %v", c.receiver.names)
	}
	for _, b := range core.bodies {
		if strings.Contains(b, "PRIVATE KEY") {
			t.Error("a private key was sent")
		}
	}
}

// A certificate past half its life is renewed with the held one and its
// key's signature; the key stays.
func TestAComputerRenewsWithTheHeldCertificate(t *testing.T) {
	core := newStandInCore(t)
	core.age = 13 * time.Hour
	c := newComputer(t, core, t.TempDir(), "tak_a_devices")
	if err := c.enroll(context.Background()); err != nil {
		t.Fatal(err)
	}
	first := c.leaf(t)
	keyBefore, _ := os.ReadFile(c.key)
	core.set(func() { core.age = 0 })
	c.report(t)
	if _, r, _ := core.counts(); r != 1 {
		t.Fatalf("renewed %d times", r)
	}
	next := c.leaf(t)
	if next.Equal(first) || !next.PublicKey.(*ecdsa.PublicKey).Equal(first.PublicKey) {
		t.Fatal("not a new certificate for the same key")
	}
	if keyAfter, _ := os.ReadFile(c.key); string(keyAfter) != string(keyBefore) {
		t.Error("the key file changed")
	}
	if c.receiver.names["lap-1"] != 1 {
		t.Errorf("signed reports taken: %v", c.receiver.names)
	}
}

// A computer that was shut past its certificate's end renews before it
// reports, within the core's grace.
func TestAnExpiredCertificateWithinTheGraceIsRenewed(t *testing.T) {
	core := newStandInCore(t)
	core.age = 10 * 24 * time.Hour
	c := newComputer(t, core, t.TempDir(), "tak_a_devices")
	if err := c.enroll(context.Background()); err != nil {
		t.Fatal(err)
	}
	core.set(func() { core.age = 0 })
	c.report(t)
	if e, r, _ := core.counts(); e != 1 || r != 1 {
		t.Fatalf("enrolled %d, renewed %d", e, r)
	}
	if !c.leaf(t).NotAfter.After(time.Now()) {
		t.Fatal("the held certificate is still the expired one")
	}
}

// Past the grace only a new devices key lets the computer in again.
func TestPastTheGraceANewDevicesKeyEnrolsAgain(t *testing.T) {
	core := newStandInCore(t)
	core.age = 40 * 24 * time.Hour
	dir := t.TempDir()
	if err := newComputer(t, core, dir, "tak_a_devices").enroll(context.Background()); err != nil {
		t.Fatal(err)
	}
	core.set(func() { core.age = 0 })
	newComputer(t, core, dir, "tak_a_devices").report(t)
	if e, r, _ := core.counts(); e != 2 || r != 0 {
		t.Fatalf("enrolled %d, renewed %d", e, r)
	}
}

// A refused devices key keeps nothing but the key file, and says why.
func TestARefusedDevicesKeyKeepsNothing(t *testing.T) {
	core := newStandInCore(t)
	c := newComputer(t, core, t.TempDir(), "tak_b_wrong")
	err := c.Report(context.Background())
	if err == nil || !strings.Contains(err.Error(), "not a valid devices key") {
		t.Fatalf("report with a wrong devices key: %v", err)
	}
	if !gone(c.cert) || !gone(c.key) {
		t.Error("something was kept")
	}
	if gone(c.token) {
		t.Error("the devices key file was removed though nothing was enrolled")
	}
	if len(c.receiver.names) != 0 {
		t.Error("an unenrolled computer reported")
	}
}

// A refused renewal leaves the certificate in use, and reports and findings
// sent at once take one try between them.
func TestARefusedRenewalIsTriedOnceAndTheHeldCertificateStays(t *testing.T) {
	core := newStandInCore(t)
	core.age = 13 * time.Hour
	core.refuseRenewal = true
	c := newComputer(t, core, t.TempDir(), "tak_a_devices")
	if err := c.enroll(context.Background()); err != nil {
		t.Fatal(err)
	}
	first := c.leaf(t)
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(2)
		go func() { defer wg.Done(); c.renew(context.Background()) }()
		go func() {
			defer wg.Done()
			c.Send(push.HostEvent{Kind: "Computer", Name: "lap-1", Reason: "r", Message: "m"})
		}()
	}
	wg.Wait()
	c.report(t)
	if _, _, asked := core.counts(); asked != 2 {
		t.Fatalf("the core was asked %d times, want an enrolment and one renewal", asked)
	}
	if !c.leaf(t).Equal(first) {
		t.Fatal("the held certificate changed")
	}
}

// softKey stands in for a key in a security chip.
type softKey struct{ *ecdsa.PrivateKey }

func (softKey) Close() error { return nil }

func withHardware(t *testing.T) {
	t.Helper()
	var held hwkey.Key
	hwCreate = func(string) (hwkey.Key, error) {
		k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		held = softKey{k}
		return held, err
	}
	hwOpen = func(string) (hwkey.Key, error) {
		if held == nil {
			return nil, hwkey.ErrNotFound
		}
		return held, nil
	}
	t.Cleanup(noHardware)
}

var _ crypto.Signer = softKey{}

// With a key in hardware no key file is written, and the certificate is
// renewed and signed with through that key, also by a restarted program.
func TestAKeyInHardwareLeavesNoKeyFile(t *testing.T) {
	withHardware(t)
	core := newStandInCore(t)
	core.age = 13 * time.Hour
	dir := t.TempDir()
	c := newComputer(t, core, dir, "tak_a_devices")
	if err := c.enroll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !gone(c.key) {
		t.Fatal("a key file was written")
	}
	core.set(func() { core.age = 0 })
	again := newComputer(t, core, dir, "")
	again.report(t)
	if _, r, _ := core.counts(); r != 1 || !gone(c.key) || again.receiver.names["lap-1"] != 1 {
		t.Fatalf("renewed %d, taken %v", r, again.receiver.names)
	}
}

// A new certificate written and not yet renamed over a certificate of
// another key is put in place.
func TestAHardwareEnrolmentCutShortIsFinished(t *testing.T) {
	withHardware(t)
	core := newStandInCore(t)
	c := newComputer(t, core, t.TempDir(), "tak_a_devices")
	now := time.Now()
	pairFiles(t, c.dir, now.Add(-time.Hour), now.Add(time.Hour))
	renameFile = func(string, string) error { return errors.New("cut short") }
	t.Cleanup(func() { renameFile = os.Rename })
	old, _ := os.ReadFile(c.cert)
	k, _ := hwCreate(hwKeyName)
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: core.sign("lap-1", k.Public())})
	if err := c.keepWithHardwareKey(certPEM); err == nil {
		t.Fatal("not cut short")
	}
	_ = os.Remove(c.key)
	renameFile = os.Rename
	if !c.enrolled() {
		t.Fatal("the certificate for the key in hardware was not found")
	}
	if b, _ := os.ReadFile(c.cert); string(b) == string(old) || string(b) != string(certPEM) {
		t.Fatal("the new certificate was not put in place")
	}
}

// The core is reached over TLS, its routes are not followed elsewhere, and
// enrolment needs its address.
func TestTheCoreAddress(t *testing.T) {
	for in, want := range map[string]string{"core.example": "https://core.example", "core.example:8443": "https://core.example:8443",
		"https://core.example/": "https://core.example"} {
		if got, err := coreURL(in, false); err != nil || got != want {
			t.Errorf("coreURL(%q) = %q, %v", in, got, err)
		}
	}
	for _, bad := range []string{"http://core.example", "wss://core.example", "https://u:p@core.example", "https://core.example/events", ""} {
		if _, err := coreURL(bad, false); err == nil {
			t.Errorf("coreURL(%q) was taken", bad)
		}
	}
	if _, err := NewExporter(ExporterOptions{Endpoint: "r:4317", Host: "lap-1", Core: "core.example", TokenFile: "t"}); err == nil {
		t.Error("enrolment with no certificate files was taken")
	}
}

func TestTheDevicesKeyFollowsNoRedirect(t *testing.T) {
	var got []string
	other := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { got = append(got, r.URL.Path) }))
	defer other.Close()
	core := httptest.NewServer(http.RedirectHandler(other.URL, http.StatusTemporaryRedirect))
	defer core.Close()
	e := &Exporter{core: core.URL}
	if _, err := e.ask(context.Background(), time.Second, enrollPath, "tak_a_devices", deviceRequest{Request: []byte("x")}); err == nil {
		t.Fatal("a redirect was taken for an answer")
	}
	if len(got) != 0 {
		t.Fatalf("the request went on to %v", got)
	}
}

// With no core address the computer enrols and renews where it reports: a
// service installed with that one address keeps its short certificate alive
// after an upgrade. One that holds an earlier certificate reports with it,
// with a token file or without.
func TestTheReportAddressIsTheCoreWhenNoneIsGiven(t *testing.T) {
	e, err := NewExporter(ExporterOptions{Endpoint: "reports.example.com:443", Host: "lap", CertFile: "none.crt", KeyFile: "none.key", TokenFile: "none", Log: logr.Discard()})
	if err != nil {
		t.Fatal(err)
	}
	if e.core != "https://reports.example.com:443" {
		t.Fatalf("the core is %q", e.core)
	}
	now := time.Now()
	certFile, keyFile := oldFormPair(t, now.Add(-time.Hour), now.AddDate(1, 0, 0))
	token := filepath.Join(t.TempDir(), "fleet.token")
	for _, held := range []bool{false, true} {
		if held {
			_ = os.WriteFile(token, []byte("tak_a_b\n"), 0o600)
		}
		e, err := NewExporter(ExporterOptions{Endpoint: startReportServer(t), Host: "lap", Insecure: true,
			CertFile: certFile, KeyFile: keyFile, TokenFile: token, Log: logr.Discard()})
		if err != nil {
			t.Fatal(err)
		}
		e.parts["Volume/c"] = push.AppEvent{Name: "c", Kind: "Volume", Ready: true}
		if err := e.Report(context.Background()); err != nil {
			t.Fatalf("token file %v: %v", held, err)
		}
	}
}

// With a core given, a certificate of an earlier form goes on serving while
// there is no token file, or its key is refused; the core is not asked to
// renew it.
func TestAnEarlierCertificateServesUntilEnrolmentSucceeds(t *testing.T) {
	for _, token := range []string{"", "tak_b_wrong"} {
		core := newStandInCore(t)
		c := newComputer(t, core, t.TempDir(), token)
		now := time.Now()
		certFile, keyFile := oldFormPair(t, now.Add(-time.Hour), now.Add(time.Hour))
		for from, to := range map[string]string{certFile: c.cert, keyFile: c.key} {
			b, _ := os.ReadFile(from)
			_ = os.WriteFile(to, b, 0o600)
		}
		addr := startReportServer(t)
		c.opts.Endpoint = addr
		c.report(t)
		c.report(t)
		want := 0
		if token != "" {
			want = 1
		}
		if _, _, asked := core.counts(); asked != want {
			t.Errorf("token %q: the core was asked %d times, want %d", token, asked, want)
		}
	}
}

// Every try of one enrolment is the same request, with the same key.
func TestARetriedEnrolmentIsTheSameRequest(t *testing.T) {
	core := newStandInCore(t)
	core.failWith = http.StatusServiceUnavailable
	c := newComputer(t, core, t.TempDir(), "tak_a_devices")
	if err := c.enroll(context.Background()); err == nil {
		t.Fatal("no failure")
	}
	core.set(func() { core.failWith = 0 })
	c.enrolWait.next = time.Time{} // the wait is over
	c.report(t)
	if len(core.bodies) != 2 || core.bodies[0] != core.bodies[1] {
		t.Fatalf("%d requests, not the same one twice", len(core.bodies))
	}
}

// A refusal waits hours, and only another devices key is tried before that.
func TestARefusedDevicesKeyIsNotAskedAgainForHours(t *testing.T) {
	core := newStandInCore(t)
	c := newComputer(t, core, t.TempDir(), "tak_b_wrong")
	for range 3 {
		if err := c.Report(context.Background()); err == nil {
			t.Fatal("no failure")
		}
	}
	if _, _, asked := core.counts(); asked != 1 {
		t.Fatalf("the core was asked %d times", asked)
	}
	if wait := time.Until(c.enrolWait.next); wait < refusedWait-time.Minute {
		t.Errorf("the wait is %v", wait)
	}
	_ = os.WriteFile(c.token, []byte("tak_a_devices\n"), 0o600)
	c.report(t)
}

// Other failures wait longer each time, and at least what the core asks.
func TestTheWaitGrowsAndHonoursRetryAfter(t *testing.T) {
	now := time.Now()
	var b backoff
	var last time.Duration
	for range 4 {
		b.failed(now, errors.New("no route"))
		wait := b.next.Sub(now)
		if wait <= last || wait > longestWait {
			t.Fatalf("waits %v after %v", wait, last)
		}
		last = wait
	}
	b = backoff{}
	b.failed(now, &coreError{status: http.StatusTooManyRequests, retryAfter: retryAfterOf("3600", now)})
	if b.next.Sub(now) < time.Hour {
		t.Errorf("Retry-After of an hour waited %v", b.next.Sub(now))
	}
	b = backoff{}
	b.failed(now, &coreError{status: http.StatusUnauthorized})
	if b.next.Sub(now) < refusedWait {
		t.Errorf("a 401 waited %v", b.next.Sub(now))
	}

	core := newStandInCore(t)
	core.failWith, core.retryAfter = http.StatusServiceUnavailable, "7200"
	c := newComputer(t, core, t.TempDir(), "tak_a_devices")
	_ = c.Report(context.Background())
	if time.Until(c.enrolWait.next) < 2*time.Hour-time.Minute {
		t.Errorf("the core's Retry-After was not honoured: %v", time.Until(c.enrolWait.next))
	}
}

// A name the core would refuse is not sent to it.
func TestANameTheCoreRefusesIsNotAsked(t *testing.T) {
	core := newStandInCore(t)
	c := newComputer(t, core, t.TempDir(), "tak_a_devices")
	for _, name := range []string{"Lap", "lap_1", "-lap", "lap."} {
		c.opts.Host = name
		if err := c.enroll(context.Background()); err == nil || !strings.Contains(err.Error(), "cannot be enrolled") {
			t.Errorf("%q: %v", name, err)
		}
	}
	if _, _, asked := core.counts(); asked != 0 {
		t.Fatalf("the core was asked %d times", asked)
	}
}

// A key the hardware holds is used again, not replaced, also after a restart.
func TestAHardwareKeyIsNotReplaced(t *testing.T) {
	withHardware(t)
	made := 0
	create := hwCreate
	hwCreate = func(n string) (hwkey.Key, error) { made++; return create(n) }
	core := newStandInCore(t)
	dir := t.TempDir()
	for range 3 {
		if err := newComputer(t, core, dir, "tak_b_wrong").enroll(context.Background()); err == nil {
			t.Fatal("no failure")
		}
	}
	if made != 1 {
		t.Fatalf("the hardware key was made %d times", made)
	}
}

// With the core's CA given, only a certificate that CA signed is kept.
func TestEnrolmentTakesOnlyTheGivenCA(t *testing.T) {
	core := newStandInCore(t)
	other := newStandInCore(t)
	for fp, ok := range map[string]bool{caFingerprint(core.ca): true, caFingerprint(other.ca): false} {
		c := newComputer(t, core, t.TempDir(), "tak_a_devices")
		c.opts.CoreCAFingerprint = fp
		err := c.enroll(context.Background())
		if (err == nil) != ok || gone(c.cert) == ok {
			t.Errorf("fingerprint of the signer %v: %v", ok, err)
		}
	}
	if _, err := NewExporter(ExporterOptions{Endpoint: "r:4317", Host: "lap", Core: "core.example", CoreCAFingerprint: "SHA256:12"}); err == nil {
		t.Error("a short fingerprint was taken")
	}
}

// Waits go by the wall clock, which goes on while a laptop sleeps, and one
// that ends further ahead than it was set is over: the clock was set back.
func TestAWaitGoesByTheWallClock(t *testing.T) {
	now := time.Now()
	var b backoff
	b.failed(now, &coreError{status: http.StatusForbidden})
	if b.next != b.next.Round(0) {
		t.Error("the wait keeps the monotonic reading")
	}
	if b.ready(now) || !b.ready(b.next) {
		t.Error("the wait is not the one set")
	}
	if !b.ready(now.Add(-48 * time.Hour)) {
		t.Error("a clock set two days back waits two days more")
	}
}

// A renewal refused near the certificate's end is tried again before it.
func TestARefusedRenewalNearTheEndIsTriedSooner(t *testing.T) {
	for _, c := range []struct {
		age       time.Duration
		low, high time.Duration
	}{
		{13 * time.Hour, 2*time.Hour + 30*time.Minute, 2*time.Hour + 45*time.Minute},
		{23*time.Hour + 40*time.Minute, renewRetry, renewRetry},
		{48 * time.Hour, refusedWait, refusedWait * 6 / 5},
	} {
		core := newStandInCore(t)
		core.age, core.refuseRenewal = c.age, true
		comp := newComputer(t, core, t.TempDir(), "tak_a_devices")
		if err := comp.enroll(context.Background()); err != nil {
			t.Fatal(err)
		}
		comp.renew(context.Background())
		if wait := comp.renewWait.wait; wait < c.low || wait > c.high {
			t.Errorf("certificate %v old: waits %v", c.age, wait)
		}
	}
}

// A certificate received and not saved is saved on a later try; the core is
// not asked again.
func TestAFailedSaveDoesNotAskTheCoreAgain(t *testing.T) {
	for _, hardware := range []bool{false, true} {
		if hardware {
			withHardware(t)
		}
		core := newStandInCore(t)
		c := newComputer(t, core, t.TempDir(), "tak_a_devices")
		renameFile = func(string, string) error { return errors.New("disk full") }
		t.Cleanup(func() { renameFile = os.Rename })
		for range 3 {
			if err := c.enroll(context.Background()); err == nil {
				t.Fatal("no failure")
			}
		}
		renameFile = os.Rename
		c.report(t)
		if _, _, asked := core.counts(); asked != 1 {
			t.Fatalf("hardware %v: the core was asked %d times", hardware, asked)
		}
		if !gone(c.token) || !gone(c.key+pendingSuffix) {
			t.Error("something of the enrolment stays")
		}
	}
}

// An answer from another CA than the one given is final until the token file
// changes or the program starts again.
func TestAnAnswerOfAnotherCAIsNotAskedAgain(t *testing.T) {
	core, other := newStandInCore(t), newStandInCore(t)
	c := newComputer(t, core, t.TempDir(), "tak_a_devices")
	c.opts.CoreCAFingerprint = caFingerprint(other.ca)
	_ = c.enroll(context.Background())
	c.enrolWait.next = time.Time{} // however long it is
	if err := c.enroll(context.Background()); err == nil || !strings.Contains(err.Error(), "stopped") {
		t.Fatalf("second try: %v", err)
	}
	if _, _, asked := core.counts(); asked != 1 {
		t.Fatalf("the core was asked %d times", asked)
	}
	core.set(func() { core.uses["tak_c_next"] = 1 })
	_ = os.WriteFile(c.token, []byte("tak_c_next\n"), 0o600)
	_ = c.enroll(context.Background())
	if _, _, asked := core.counts(); asked != 2 {
		t.Fatalf("another devices key: asked %d times", asked)
	}
}

func csrKey(t *testing.T, body string) *ecdsa.PublicKey {
	t.Helper()
	var req coreRequest
	if err := json.Unmarshal([]byte(body), &req); err != nil {
		t.Fatal(err)
	}
	csr, err := x509.ParseCertificateRequest(req.Request)
	if err != nil {
		t.Fatal(err)
	}
	return csr.PublicKey.(*ecdsa.PublicKey)
}

// A restarted program retries an enrolment with the key pair of the first
// try, kept for the owner only until it succeeds; another devices key gets
// another pair.
func TestARestartedEnrolmentUsesTheSameKey(t *testing.T) {
	core := newStandInCore(t)
	core.failWith = http.StatusServiceUnavailable
	dir := t.TempDir()
	first := newComputer(t, core, dir, "tak_a_devices")
	_ = first.enroll(context.Background())
	st, err := os.Stat(first.key + pendingSuffix)
	if err != nil {
		t.Fatal("the key of the enrolment is not kept:", err)
	}
	if runtime.GOOS != "windows" && st.Mode().Perm() != 0o600 {
		t.Errorf("mode %v", st.Mode())
	}
	_ = newComputer(t, core, dir, "tak_b_other").enroll(context.Background())
	_ = newComputer(t, core, dir, "tak_b_other").enroll(context.Background())
	core.set(func() { core.failWith, core.uses["tak_b_other"] = 0, 1 })
	last := newComputer(t, core, dir, "tak_b_other")
	last.report(t)
	a, b, c, d := csrKey(t, core.bodies[0]), csrKey(t, core.bodies[1]), csrKey(t, core.bodies[2]), csrKey(t, core.bodies[3])
	if a.Equal(b) {
		t.Error("another devices key was sent the same key pair")
	}
	if !b.Equal(c) || !c.Equal(d) || !d.Equal(last.leaf(t).PublicKey) {
		t.Error("a restart made a new key pair")
	}
	if !gone(last.key + pendingSuffix) {
		t.Error("the key of the enrolment stays after it")
	}
}
