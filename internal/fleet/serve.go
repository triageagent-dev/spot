package fleet

import (
	"context"
	"crypto/ecdsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	collectorlogs "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	collectormetrics "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	metricspb "go.opentelemetry.io/proto/otlp/metrics/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	_ "google.golang.org/grpc/encoding/gzip" // a laptop may compress its report
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

// maxReport bounds one laptop's request.
const maxReport = 1 << 20

// Server takes the reports of laptops: OTLP over gRPC (what the spot kit
// sends) and OTLP over HTTP, on the port the core's requests come to. The
// laptop sends its certificate and a signature of the report made with its
// key (proof.go); the server verifies both, against the laptops' certificate
// authority and the workspace the certificate was issued for, and believes
// nothing something in front of it says about the sender.
type Server struct {
	Gate *Gate
	// Workspace is the one workspace this spot serves.
	Workspace string
	// Roots is the laptops' certificate authority.
	Roots *x509.CertPool
	Log   *slog.Logger
	// TakeOver gives a laptop to the person whose pass it showed and answers who
	// that is; ErrNoSpot is a pass that is not good. Nil: none is handed over.
	TakeOver func(ctx context.Context, name, pass string) (owner string, err error)
	// ListRevoked asks the core which laptops were revoked (Events.Revoked).
	ListRevoked func(ctx context.Context) ([]string, error)
	// OnRequest is called at every report, before it is read.
	OnRequest func()

	collectormetrics.UnimplementedMetricsServiceServer

	Refused atomic.Int64
	grpc    *grpc.Server
	// revoked is the laptops whose certificates no longer count. Until the
	// first list is set nothing is taken: a server that does not know who was
	// revoked does not guess.
	revoked atomic.Pointer[map[string]struct{}]
	// listed is closed when the first list is set: a request that comes
	// before it waits for it a short while (a spot is started by the request
	// that wakes it) and is not sent away.
	listed     chan struct{}
	listedOnce sync.Once
	listedInit sync.Once
	// readAt is when the list was last read and triedAt when it was last asked
	// for, by the wall clock: the spot sleeps between reports.
	readMu          sync.Mutex
	readAt, triedAt time.Time
	waiting         atomic.Int64 // requests waiting for the first list

	// File, when set, keeps each laptop's newest signing time across runs of
	// the spot, so a request taken by an earlier run is not taken again by
	// the next one.
	File  string
	floor map[string]int64 // from File: nothing signed at or before it is taken
	dirty bool

	mu    sync.Mutex
	last  map[string]int64              // a laptop's name -> when it signed its newest request
	seen  map[[sha256.Size]byte]seenReq // a request taken
	held  map[string]int                // a laptop's name -> how many of its requests are in seen
	swept time.Time

	// certChecks counts the checks of a certificate, for the tests: one is made
	// for a request.
	certChecks atomic.Int64
}

// seenReq is a request taken: when it was signed and by which laptop.
type seenReq struct {
	at   int64
	name string
}

// identity is a laptop whose certificate was checked for a request.
type identity struct {
	pub  *ecdsa.PublicKey
	name string
}

// identityKey is where Handler leaves the identity it checked for a gRPC call,
// so that the call's interceptor checks only the signature.
type identityKey struct{}

// maxSeen bounds the requests remembered inside the time a signature holds.
// Past it nothing more is taken until some are forgotten: the server refuses
// rather than take a request it could not tell from a repeat.
const maxSeen = 1 << 20

// maxSeenPerLaptop bounds the requests one laptop has remembered at once. A
// laptop sends a report and its warnings about once a minute, and what is
// remembered is what was signed inside the time a signature holds, so a few
// dozen is generous; one certificate cannot fill the table for the others.
const maxSeenPerLaptop = 64

// sweepEvery is the least time between two sweeps of the tables once they are
// full: a sweep goes through every entry.
const sweepEvery = time.Second

// ParseRoots reads the laptops' certificate authority from the base64 of
// its PEM, as a spot's argument carries it.
func ParseRoots(b64 string) (*x509.CertPool, error) {
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(b64))
	if err != nil {
		return nil, fmt.Errorf("the laptops' certificate authority is not base64: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(raw) {
		return nil, errors.New("the laptops' certificate authority holds no certificate")
	}
	return pool, nil
}

// SetRevoked replaces the list of revoked laptops, which the gate forgets; an
// empty list is a list.
func (s *Server) SetRevoked(names []string) {
	m := make(map[string]struct{}, len(names))
	for _, n := range names {
		m[n] = struct{}{}
	}
	s.revoked.Store(&m)
	if s.Gate != nil {
		s.Gate.Forget(names)
	}
	s.listedOnce.Do(func() { close(s.wait()) })
}

// How old the list of revoked laptops may be when a report comes, and how soon
// it is asked for again when it was not given.
const (
	revokedStands = time.Minute
	revokedRetry  = 5 * time.Second
	// revokedFresh is how old it may be when a laptop is told that it was revoked.
	revokedFresh = 2 * time.Second
)

// ReadRevoked reads the list of revoked laptops when the last one is older than
// that. When it cannot be read the last one stands.
func (s *Server) ReadRevoked(ctx context.Context, older time.Duration) error {
	if s.ListRevoked == nil {
		return nil
	}
	s.readMu.Lock()
	defer s.readMu.Unlock()
	now := time.Now().Round(0)
	if older > 0 && (now.Sub(s.readAt) < older || (s.readAt.Before(s.triedAt) && now.Sub(s.triedAt) < revokedRetry)) {
		return nil
	}
	s.triedAt = now
	names, err := s.ListRevoked(ctx)
	if err != nil && !errors.Is(err, ErrNoRevokedList) {
		return err
	}
	s.readAt = now
	s.SetRevoked(names)
	return err
}

// wait is the channel closed at the first list.
func (s *Server) wait() chan struct{} {
	s.listedInit.Do(func() { s.listed = make(chan struct{}) })
	return s.listed
}

// listWait is how long a request waits for the first list.
var listWait = 10 * time.Second

// errBusy is said to a laptop that has sent more reports than it may have
// remembered at once, and when the table of them is full: the laptop sends
// again a little later, and is not taken for one that is refused.
var errBusy = errors.New("too many reports at once, send again")

// errRevoked is the answer to a revoked laptop. A lap-spot knows these words
// (revokedAnswer of k8s-spot/fleet) and stops sending for hours.
var errRevoked = errors.New("this laptop was revoked")

// errNoList is said while the server has no list of revoked laptops yet.
var errNoList = errors.New("the server does not know yet which laptops were revoked, send again")

// maxListWaiters is how many requests may wait for the first list at once.
// One past it is sent away with "send again" at once: while the core is slow
// to give the list a fleet's requests would otherwise each hold a stream of
// the connection in front for the whole wait.
const maxListWaiters = 256

// allowed reports whether a laptop of a valid certificate may report now. A
// request that comes before the first list waits for it, as long as its
// sender does.
func (s *Server) allowed(ctx context.Context, name string) error {
	if s.revoked.Load() != nil {
		// The spot may have slept since it read the list.
		c, cancel := context.WithTimeout(ctx, revokedRetry)
		_ = s.ReadRevoked(c, revokedStands)
		cancel()
	}
	m := s.revoked.Load()
	if m == nil && s.waiting.Add(1) <= maxListWaiters {
		t := time.NewTimer(listWait)
		select {
		case <-s.wait():
			m = s.revoked.Load()
		case <-ctx.Done():
		case <-t.C:
		}
		t.Stop()
		s.waiting.Add(-1)
	} else if m == nil {
		s.waiting.Add(-1)
	}
	if m == nil {
		return errNoList
	}
	_, gone := (*m)[name]
	if gone {
		// It may have been let in again a moment ago, and a lap-spot that is told
		// it was revoked is silent for hours: that is said on a fresh list alone.
		c, cancel := context.WithTimeout(ctx, revokedRetry)
		_ = s.ReadRevoked(c, revokedFresh)
		cancel()
		_, gone = (*s.revoked.Load())[name]
	}
	if gone {
		return fmt.Errorf("laptop %q: %w", name, errRevoked)
	}
	return nil
}

// senderKey is where a checked request carries the name of the laptop that
// signed it.
type senderKey struct{}

// signedBy is the laptop a request was signed by: empty for a request that did
// not pass the check, which no handler is ever given.
func signedBy(ctx context.Context) string {
	name, _ := ctx.Value(senderKey{}).(string)
	return name
}

// Handler serves what laptops send and hands every other request to next.
//
// The signature is checked in one place for each protocol, before any
// handler: signedCall for every gRPC method the server has or is later
// given, signedPost for every plain POST in the table below. A handler takes
// the laptop's name from that check and has no other way to be reached, so a
// new one cannot be added open.
func (s *Server) Handler(next http.Handler) http.Handler {
	unsigned := status.Error(codes.Unauthenticated, "a laptop reports with its certificate and a signature of the report")
	s.grpc = grpc.NewServer(grpc.MaxRecvMsgSize(maxReport),
		grpc.UnaryInterceptor(s.signedCall),
		// A signature is of one whole request: a stream has none and is refused,
		// and so is a call of a method the server does not have.
		grpc.StreamInterceptor(func(any, grpc.ServerStream, *grpc.StreamServerInfo, grpc.StreamHandler) error { return unsigned }),
		grpc.UnknownServiceHandler(func(any, grpc.ServerStream) error { return unsigned }))
	collectormetrics.RegisterMetricsServiceServer(s.grpc, s)
	collectorlogs.RegisterLogsServiceServer(s.grpc, logs{s: s})
	posts := map[string]func(name string, raw []byte) error{
		"/v1/metrics": s.takeRaw,
		"/v1/logs":    s.takeRawLogs,
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		isGRPC := r.ProtoMajor == 2 && strings.HasPrefix(r.Header.Get("Content-Type"), "application/grpc")
		take, isPost := posts[r.URL.Path]
		isPost = isPost && r.Method == http.MethodPost
		if !isGRPC && !isPost {
			next.ServeHTTP(w, r)
			return
		}
		// Before a byte of the body is read, decompressed or decoded: the
		// request shows a device's certificate of this workspace, that was not
		// revoked, and carries a signature. Whether the signature holds is checked
		// once the body is read: it is of the report, and over gRPC of the report
		// as it reads, which only the decoded message gives.
		id, err := s.identify(r.Context(), r.Header.Values(ProofCertHeader), r.Header.Values(ProofHeader))
		if err != nil {
			s.refuse(err)
			if !isGRPC {
				if errors.Is(err, errNoList) {
					w.Header().Set("Retry-After", "30")
					http.Error(w, err.Error(), http.StatusServiceUnavailable)
					return
				}
				http.Error(w, err.Error(), http.StatusUnauthorized)
				return
			}
			code, said := codes.Unauthenticated, "a laptop reports with its certificate and a signature of the report"
			if errors.Is(err, errNoList) {
				code, said = codes.Unavailable, err.Error()
			} else if errors.Is(err, errRevoked) {
				code, said = codes.PermissionDenied, errRevoked.Error()
			}
			w.Header().Set("Content-Type", "application/grpc")
			w.Header().Set("Grpc-Status", strconv.Itoa(int(code)))
			w.Header().Set("Grpc-Message", said)
			return
		}
		if isGRPC {
			// The call's interceptor takes the identity from here and checks
			// the signature alone.
			s.grpc.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), identityKey{}, id)))
			return
		}
		s.signedPost(w, r, id, take)
	})
}

// signedCall stands before every gRPC method: the request's certificate and
// signature hold, or the method is not called.
func (s *Server) signedCall(ctx context.Context, req any, _ *grpc.UnaryServerInfo, call grpc.UnaryHandler) (any, error) {
	if s.OnRequest != nil {
		s.OnRequest()
	}
	msg, ok := req.(proto.Message)
	if !ok {
		return nil, status.Error(codes.InvalidArgument, "the request does not read")
	}
	// Over gRPC the signature is of the request in its deterministic form.
	body, err := proto.MarshalOptions{Deterministic: true}.Marshal(msg)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "the request does not read")
	}
	md, _ := metadata.FromIncomingContext(ctx)
	var name string
	if id, ok := ctx.Value(identityKey{}).(identity); ok {
		name, err = s.signed(ctx, id, md.Get(ProofHeader), body)
	} else {
		// Not through Handler: nothing was checked before.
		name, err = s.sender(ctx, md.Get(ProofCertHeader), md.Get(ProofHeader), body)
	}
	if err != nil {
		s.refuse(err)
		if errors.Is(err, errBusy) {
			return nil, status.Error(codes.ResourceExhausted, err.Error())
		}
		return nil, status.Error(codes.Unauthenticated, err.Error())
	}
	return call(context.WithValue(ctx, senderKey{}, name), req)
}

// signedPost stands before every plain POST a laptop may send: the body's
// certificate and signature hold, or take is not called.
func (s *Server) signedPost(w http.ResponseWriter, r *http.Request, id identity, take func(name string, raw []byte) error) {
	if s.OnRequest != nil {
		s.OnRequest()
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxReport+1))
	if err != nil || len(raw) > maxReport {
		http.Error(w, "the request is too large", http.StatusRequestEntityTooLarge)
		return
	}
	name, err := s.signed(r.Context(), id, r.Header.Values(ProofHeader), raw)
	if err != nil {
		s.refuse(err)
		if errors.Is(err, errBusy) {
			w.Header().Set("Retry-After", "30")
			http.Error(w, err.Error(), http.StatusTooManyRequests)
			return
		}
		if errors.Is(err, errNoList) {
			w.Header().Set("Retry-After", "30")
			http.Error(w, err.Error(), http.StatusServiceUnavailable)
			return
		}
		http.Error(w, err.Error(), http.StatusUnauthorized)
		return
	}
	if err := take(name, raw); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "application/x-protobuf")
}

// identify checks what a request shows before its body is read: a device's
// certificate of this workspace and one signature, from a laptop not revoked.
func (s *Server) identify(ctx context.Context, certs, proofs []string) (identity, error) {
	s.certChecks.Add(1)
	pub, name, err := checkCert(certs, s.Roots, s.Workspace, time.Now())
	if err != nil {
		return identity{}, err
	}
	if len(proofs) != 1 {
		return identity{}, errors.New("a laptop reports with its certificate and a signature of the report")
	}
	if err := s.allowed(ctx, name); err != nil {
		return identity{}, err
	}
	return identity{pub: pub, name: name}, nil
}

// sender is who a request is from when nothing was checked before: the
// certificate (identify), then the signature and the tables (signed).
func (s *Server) sender(ctx context.Context, certs, proofs []string, body []byte) (string, error) {
	id, err := s.identify(ctx, certs, proofs)
	if err != nil {
		return "", err
	}
	return s.signed(ctx, id, proofs, body)
}

// signed is who a request is from, once its certificate held (identify) and
// its signature holds, it is not older than the laptop's last one and it was
// not taken before. Both tables hold only what was signed inside the time a
// signature holds: an older request is refused by its time alone.
//
// A second request signed in the same second as the laptop's last is taken
// (a laptop sends its report and its warnings together and they differ); a
// repeat of one taken is refused by its digest, and a laptop has at most
// maxSeenPerLaptop of them at once. After a restart the digests are gone, so
// File's floor refuses what was signed at or before the last second kept.
func (s *Server) signed(ctx context.Context, id identity, proofs []string, body []byte) (string, error) {
	now := time.Now()
	who, err := verifyProof(id.pub, id.name, proofs, body, now)
	if err != nil {
		return "", err
	}
	// The list of revoked laptops may have changed since the certificate was
	// checked, ahead of the body.
	if err := s.allowed(ctx, who.Name); err != nil {
		return "", err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.last == nil {
		s.last, s.seen, s.held = map[string]int64{}, map[[sha256.Size]byte]seenReq{}, map[string]int{}
	}
	// A sweep goes through every entry: once in half the window, and when the
	// whole table is full no oftener than sweepEvery. A laptop that is at its own
	// bound does not make one: its entries age out with the next.
	full := len(s.seen) >= maxSeen
	if now.Sub(s.swept) > proofWindow/2 || (full && now.Sub(s.swept) >= sweepEvery) {
		s.sweep(now)
	}
	if at, ok := s.floor[who.Name]; ok && who.At <= at {
		return "", fmt.Errorf("laptop %q sent this report already", who.Name)
	}
	if who.At < s.last[who.Name] {
		return "", fmt.Errorf("laptop %q sent a newer report already", who.Name)
	}
	if _, again := s.seen[who.Once]; again {
		return "", fmt.Errorf("laptop %q sent this report already", who.Name)
	}
	if s.held[who.Name] >= maxSeenPerLaptop {
		return "", fmt.Errorf("laptop %q: %w", who.Name, errBusy)
	}
	if len(s.seen) >= maxSeen {
		return "", errBusy
	}
	s.seen[who.Once] = seenReq{at: who.At, name: who.Name}
	s.held[who.Name]++
	s.last[who.Name] = who.At
	s.dirty = true
	return who.Name, nil
}

// sweep forgets what was signed before the time a signature holds. The caller
// holds the lock.
func (s *Server) sweep(now time.Time) {
	s.swept = now
	gone := now.Add(-proofWindow).Unix() - 1
	for k, r := range s.seen {
		if r.at < gone {
			delete(s.seen, k)
			if s.held[r.name]--; s.held[r.name] <= 0 {
				delete(s.held, r.name)
			}
		}
	}
	for k, at := range s.last {
		if at < gone {
			delete(s.last, k)
		}
	}
}

// LoadLast reads what an earlier run kept in File.
func (s *Server) LoadLast() {
	if s.File == "" {
		return
	}
	raw, err := os.ReadFile(s.File)
	if err != nil {
		return
	}
	m := map[string]int64{}
	if json.Unmarshal(raw, &m) != nil {
		return
	}
	s.mu.Lock()
	s.floor = m
	s.mu.Unlock()
}

// SaveLast writes each laptop's newest signing time inside the time a
// signature holds to File, when something was taken since the last write.
func (s *Server) SaveLast() {
	if s.File == "" {
		return
	}
	s.mu.Lock()
	if !s.dirty {
		s.mu.Unlock()
		return
	}
	s.dirty = false
	gone := time.Now().Add(-proofWindow).Unix() - 1
	m := make(map[string]int64, len(s.last))
	for k, at := range s.last {
		if at >= gone {
			m[k] = at
		}
	}
	for k, at := range s.floor {
		if at >= gone && at > m[k] {
			m[k] = at
		}
	}
	s.mu.Unlock()
	raw, err := json.Marshal(m)
	if err != nil {
		return
	}
	tmp := s.File + ".tmp"
	if os.WriteFile(tmp, raw, 0o600) == nil {
		_ = os.Rename(tmp, s.File)
	}
}

// KeepLast loads File and writes it every second while something changed,
// until ctx ends.
func (s *Server) KeepLast(ctx context.Context) {
	s.LoadLast()
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			s.SaveLast()
			return
		case <-t.C:
			s.SaveLast()
		}
	}
}

// take hands the report on under the name its certificate gives the
// laptop: what the report calls itself is not believed.
func (s *Server) take(name string, rms []*metricspb.ResourceMetrics) {
	for _, rm := range rms {
		if r, ok := ReportOf(rm); ok {
			r.Host = name
			s.Gate.Observe(r)
		}
	}
}

func (s *Server) refuse(err error) {
	if s.Refused.Add(1)%100 == 1 && s.Log != nil {
		s.Log.Warn("laptops: a report was refused", "why", err.Error(), "refused", s.Refused.Load())
	}
}

// Export is the gRPC call of a laptop's report, reached through signedCall.
func (s *Server) Export(ctx context.Context, req *collectormetrics.ExportMetricsServiceRequest) (*collectormetrics.ExportMetricsServiceResponse, error) {
	name := signedBy(ctx)
	if name == "" {
		return nil, status.Error(codes.Unauthenticated, "the report was not checked")
	}
	s.take(name, req.GetResourceMetrics())
	return &collectormetrics.ExportMetricsServiceResponse{}, nil
}

// takeRaw is a laptop's report sent as a plain POST, reached through signedPost.
func (s *Server) takeRaw(name string, raw []byte) error {
	var req collectormetrics.ExportMetricsServiceRequest
	if err := proto.Unmarshal(raw, &req); err != nil {
		return errors.New("the report is not an OTLP export")
	}
	s.take(name, req.GetResourceMetrics())
	return nil
}

// logs takes a laptop's own warnings, reached through signedCall: what it
// says ahead of a part failing, which the state of its parts does not show.
type logs struct {
	collectorlogs.UnimplementedLogsServiceServer
	s *Server
}

func (l logs) Export(ctx context.Context, req *collectorlogs.ExportLogsServiceRequest) (*collectorlogs.ExportLogsServiceResponse, error) {
	name := signedBy(ctx)
	if name == "" {
		return nil, status.Error(codes.Unauthenticated, "the warnings were not checked")
	}
	if pass, ok := passOf(req); ok {
		if err := l.s.handover(ctx, name, pass); err != nil {
			return nil, err
		}
		return &collectorlogs.ExportLogsServiceResponse{}, nil
	}
	l.s.warn(name, req)
	return &collectorlogs.ExportLogsServiceResponse{}, nil
}

// warn hands the warnings on under the name the laptop's certificate gives it.
func (s *Server) warn(name string, req *collectorlogs.ExportLogsServiceRequest) {
	for _, rl := range req.GetResourceLogs() {
		for _, w := range WarningsOf(rl) {
			s.Gate.Warn(name, w)
		}
	}
}

func (s *Server) takeRawLogs(name string, raw []byte) error {
	var req collectorlogs.ExportLogsServiceRequest
	if err := proto.Unmarshal(raw, &req); err != nil {
		return errors.New("the warnings are not an OTLP export")
	}
	if _, ok := passOf(&req); ok {
		return errors.New("a laptop is handed over over gRPC")
	}
	s.warn(name, &req)
	return nil
}
