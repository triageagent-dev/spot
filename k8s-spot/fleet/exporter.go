// Copyright 2026 Denys Vasyliev.
// SPDX-License-Identifier: Apache-2.0

package fleet

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"github.com/go-logr/logr"
	collectorlogs "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	collectormetrics "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	"github.com/triageagent-dev/spot/k8s-spot/fleet/hwkey"
	"github.com/triageagent-dev/spot/k8s-spot/push"
)

const (
	// lookEvery is how often the exporter looks at the clock. It is the wall
	// clock: a computer that slept past its health check sends it on waking.
	lookEvery = 10 * time.Second
	// settle joins the parts that change in one reading into one report.
	settle = 2 * time.Second
	// exportTimeout bounds one export.
	exportTimeout = 15 * time.Second
	// retryAfter is the wait after a report that did not arrive.
	retryAfter = 30 * time.Second
	// sayAgain is how long the same failure is not logged again.
	sayAgain = time.Hour
	// revokedAnswer is how a spot tells a computer that it was revoked, with the
	// code PermissionDenied (errRevoked of internal/fleet, on the spot's side).
	revokedAnswer = "this laptop was revoked"
)

// errRevoked: the computer was revoked, and nothing is sent for refusedWait.
// Then it asks once: it may have been let in again.
var errRevoked = errors.New(revokedAnswer)

// ExporterOptions configures an Exporter.
type ExporterOptions struct {
	// Endpoint is the OTLP/gRPC receiver, host:port.
	Endpoint string
	// CertFile and KeyFile are the client certificate the receiver knows the
	// sender by; CAFile the CA its serving certificate is checked against
	// (the system's when empty); ServerName the name on that certificate
	// when it is not the endpoint's host.
	CertFile, KeyFile, CAFile, ServerName string
	// Core is the core that signs the computer's certificate: host,
	// host:port or https://host[:port] (enroll.go). Empty, it is
	// Endpoint: the core and the reports share one public address.
	Core string
	// CoreCAFingerprint, when given, is the core's CA ("SHA256:<hex>"): the
	// certificate of an enrolment is kept only when that CA signed it.
	CoreCAFingerprint string
	// TokenFile holds the devices key of the computer's workspace. A
	// computer with no certificate in CertFile yet sends it to Core once
	// and is given one.
	TokenFile string
	// Socket is where the person at the computer hands it over to their own
	// spot (handover.go). Empty: they cannot.
	Socket string
	// Insecure sends without TLS, to a receiver that authenticates nobody.
	Insecure bool
	// Host is the computer's name; SpotVersion the spot's version.
	Host, SpotVersion string
	// Interval is how long nothing is sent before the health check: the
	// same report, so whoever takes it knows the computer is well and on.
	Interval time.Duration
	Log      logr.Logger
}

// Exporter reports one computer over OTLP: its parts as a metric, its
// findings as log records. No connection is held between two reports.
type Exporter struct {
	opts  ExporterOptions
	creds credentials.TransportCredentials

	// sending holds one value while an export runs: one at a time. The server
	// takes a laptop's requests in the order they were signed, so one signed
	// later and sent first would make the earlier one stale. It is a channel
	// so that a waiting export keeps its deadline.
	sending chan struct{}

	mu      sync.Mutex
	parts   map[string]push.AppEvent
	up      bool
	changed chan struct{}
	// now asks for a report although nothing changed.
	now chan struct{}
	// revoked is when a computer that was revoked may send next, used only while
	// sending is held.
	revoked backoff
	// renewWait is when the certificate may be renewed next.
	renewWait backoff
	// The state of an enrolment, used only while sending is held: the key
	// and request of every try, the devices key they were sent with and when
	// the next try may be made.
	pending    *pendingEnrolment
	enrolToken [32]byte
	enrolWait  backoff
	// hw is the computer's key in its hardware, once opened (enroll.go).
	hw hwkey.Key
	// core is the base address of the core's routes, empty without a core.
	core string
}

// NewExporter returns an exporter for the computer.
func NewExporter(o ExporterOptions) (*Exporter, error) {
	if o.Endpoint == "" || o.Host == "" {
		return nil, errors.New("fleet: the exporter needs an endpoint and the computer's name")
	}
	if o.Interval <= 0 {
		o.Interval = DefaultInterval
	}
	// The core and the reports share one public address unless told apart. A
	// service installed with that address alone enrols and renews there.
	if o.Core == "" {
		o.Core = o.Endpoint
	}
	if o.CoreCAFingerprint != "" && !fingerprintForm.MatchString(o.CoreCAFingerprint) {
		return nil, errors.New("fleet: the core's CA fingerprint is SHA256:<64 hex digits>")
	}
	e := &Exporter{opts: o, parts: map[string]push.AppEvent{}, changed: make(chan struct{}, 1), now: make(chan struct{}, 1), sending: make(chan struct{}, 1), creds: insecure.NewCredentials()}
	if o.TokenFile != "" && (o.CertFile == "" || o.KeyFile == "") {
		return nil, errors.New("fleet: enrolment needs the certificate and key files")
	}
	base, err := coreURL(o.Core, o.Insecure)
	if err != nil {
		return nil, err
	}
	e.core = base
	if o.CertFile != "" {
		// A key the chip seals to itself is kept beside the certificate.
		hwkey.Dir = filepath.Join(filepath.Dir(o.CertFile), "hwkey")
	}
	if o.Insecure {
		return e, nil
	}
	cfg := &tls.Config{MinVersion: tls.VersionTLS12, ServerName: o.ServerName}
	if o.CAFile != "" {
		pem, err := os.ReadFile(o.CAFile)
		if err != nil {
			return nil, err
		}
		cfg.RootCAs = x509.NewCertPool()
		if !cfg.RootCAs.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("%s holds no certificate", o.CAFile)
		}
	}
	if o.CertFile != "" {
		// Read at every connection: a renewed certificate is used without a
		// restart.
		cfg.GetClientCertificate = func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
			c, err := e.pair()
			return &c, err
		}
		if _, err := e.pair(); err != nil && o.TokenFile == "" {
			return nil, err
		}
	}
	e.creds = credentials.NewTLS(cfg)
	return e, nil
}

// Link implements what the health monitor asks of a transport: there is one
// "connection", and it is up when the last export arrived.
func (e *Exporter) Link() (connection uint64, up bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return 1, e.up
}

// Tap returns src with every event also kept for the reports.
func (e *Exporter) Tap(src push.AppSource) push.AppSource { return tap{e, src} }

type tap struct {
	e   *Exporter
	src push.AppSource
}

func (t tap) Watch(ctx context.Context, emit func(push.AppEvent)) error {
	return t.src.Watch(ctx, func(ev push.AppEvent) {
		t.e.mu.Lock()
		key := ev.Kind + "/" + ev.Name
		if ev.Deleted {
			delete(t.e.parts, key)
		} else {
			t.e.parts[key] = ev
		}
		t.e.mu.Unlock()
		select {
		case t.e.changed <- struct{}{}:
		default:
		}
		emit(ev)
	})
}

func (e *Exporter) report() Report {
	e.mu.Lock()
	defer e.mu.Unlock()
	r := Report{Host: e.opts.Host, SpotVersion: e.opts.SpotVersion}
	for _, ev := range e.parts {
		r.Parts = append(r.Parts, Part{Name: ev.Name, Kind: ev.Kind, Ready: ev.Ready, Note: ev.Note})
		if ev.Description != "" {
			r.Description, r.Build = ev.Description, ev.Version
		}
	}
	sort.Slice(r.Parts, func(i, j int) bool { return r.Parts[i].Name < r.Parts[j].Name })
	return r
}

// export opens a connection, runs call on it and closes it.
func (e *Exporter) export(ctx context.Context, call func(context.Context, *grpc.ClientConn) error) error {
	select {
	case e.sending <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-e.sending }()
	if !e.revoked.ready(time.Now()) {
		return errRevoked
	}
	var err error
	if e.opts.TokenFile != "" {
		now := time.Now()
		if e.needsEnrolment(now) {
			err = e.enroll(ctx)
			// Until the enrolment succeeds, a certificate that is still good
			// goes on serving.
			if c, ok := e.heldCert(); err != nil && ok && now.Before(c.NotAfter) {
				err = nil
			}
		} else if c, ok := e.heldCert(); ok && now.Before(c.NotAfter) {
			// The certificate is the credential: a token left behind, as after
			// a crash in the middle of an enrolment, is not kept.
			e.dropPending()
			_ = os.Remove(e.opts.TokenFile)
		}
	}
	// A certificate that is due, or ran out while the computer was shut, is
	// renewed before the report is signed with it.
	if err == nil {
		e.renew(ctx)
		if c, ok := e.heldCert(); ok && !e.opts.Insecure && !time.Now().Before(c.NotAfter) {
			err = errors.New("the certificate ran out and was not renewed")
		}
	}
	ctx, cancel := context.WithTimeout(ctx, exportTimeout)
	defer cancel()
	if err == nil {
		var conn *grpc.ClientConn
		if conn, err = grpc.NewClient(e.opts.Endpoint, grpc.WithTransportCredentials(e.creds),
			grpc.WithUnaryInterceptor(e.sign)); err == nil {
			defer conn.Close()
			err = call(ctx, conn)
		}
	}
	if s := status.Convert(err); s.Code() == codes.PermissionDenied && s.Message() == revokedAnswer {
		err = errRevoked
		e.revoked.set(time.Now(), refusedWait+rand.N(refusedWait/5))
		e.opts.Log.Info("this computer was revoked: nothing is sent", "nextTry", e.revoked.next.Format(time.RFC3339))
	} else if err == nil {
		e.revoked = backoff{}
	}
	e.mu.Lock()
	e.up = err == nil
	e.mu.Unlock()
	return err
}

// Report sends the computer's state now.
func (e *Exporter) Report(ctx context.Context) error {
	r := e.report()
	if len(r.Parts) == 0 {
		return nil // nothing was read yet
	}
	return e.export(ctx, func(ctx context.Context, conn *grpc.ClientConn) error {
		resp, err := collectormetrics.NewMetricsServiceClient(conn).Export(ctx, r.Metrics(time.Now()))
		if err == nil && resp.GetPartialSuccess().GetRejectedDataPoints() > 0 {
			err = fmt.Errorf("the receiver refused %d points: %s", resp.GetPartialSuccess().GetRejectedDataPoints(),
				resp.GetPartialSuccess().GetErrorMessage())
		}
		return err
	})
}

// Send exports one finding as a log record and reports whether it arrived.
func (e *Exporter) Send(ev push.HostEvent) bool {
	part := ev.Name
	if part == e.opts.Host {
		part = "" // the computer itself: the message names the part
	}
	err := e.export(context.Background(), func(ctx context.Context, conn *grpc.ClientConn) error {
		_, err := collectorlogs.NewLogsServiceClient(conn).Export(ctx, Logs(time.Now(), e.opts.Host,
			[]Warning{{Part: part, Kind: ev.Kind, Reason: ev.Reason, Message: ev.Message}}))
		return err
	})
	if err != nil {
		e.opts.Log.V(1).Info("a finding did not arrive", "error", err.Error())
	}
	return err == nil
}

// Run sends a report when the computer's state changed, and a health check
// when nothing was sent for an interval, until ctx ends.
func (e *Exporter) Run(ctx context.Context) error {
	p := pace{every: e.opts.Interval, shift: rand.Float64()}
	if e.opts.Socket != "" {
		go e.serveHandover(ctx)
	}
	look := time.NewTicker(lookEvery)
	defer look.Stop()
	var due <-chan time.Time
	var said string // the last failure that was logged, and when
	var saidAt time.Time
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-e.changed:
			if due == nil {
				due = time.After(settle)
			}
			continue
		case <-due:
			due = nil
		case <-e.now:
			p.heard = false
		case <-look.C:
		}
		r, now := e.report(), time.Now()
		if len(r.Parts) == 0 || !p.due(r.state(), now) {
			continue
		}
		if err := e.Report(ctx); err != nil && ctx.Err() == nil {
			if why := err.Error(); !errors.Is(err, errRevoked) && (why != said || now.Sub(saidAt) >= sayAgain) {
				e.opts.Log.Info("the report did not arrive; trying again", "error", why, "every", retryAfter.String())
				said, saidAt = why, now
			}
			p.missed(now)
			continue
		}
		said = ""
		p.sent(r.state(), now)
	}
}
