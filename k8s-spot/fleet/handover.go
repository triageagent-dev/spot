// Copyright 2026 Denys Vasyliev.
// SPDX-License-Identifier: Apache-2.0

package fleet

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"regexp"
	"strings"
	"time"

	collectorlogs "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

// A company's computer reports to the spot that looks after all of them. The
// person who works at it may hand it over to a spot of their own: signed in to
// the app they get a pass, good for ten minutes, and give it to this program
// over a socket on the computer, without being its administrator. The program
// sends it to the shared spot signed with the computer's key. A web page
// cannot reach the socket, and the program does nothing else over it.
const (
	handoverScope  = "triage.laptop.handover"
	handoverHeader = "x-laptop-handover"
	// handoverTimeout bounds one request over the socket, both ways.
	handoverTimeout = 45 * time.Second
	handoverTaken   = "taken"
)

// passForm is a pass as the core makes it.
var passForm = regexp.MustCompile(`^tdp_[A-Za-z0-9_-]{20,190}$`)

// ErrTryAgain ends an answer that may be another one in a moment. Its words are
// how the program that runs tells the command so.
var ErrTryAgain = errors.New("try again")

var errBadPass = errors.New("this is no pass: copy it from the app")

// Handover sends the pass to the shared spot. The error is in words for the
// person.
func (e *Exporter) Handover(ctx context.Context, pass string) error {
	if !passForm.MatchString(pass) {
		return errBadPass
	}
	var answer error
	var header metadata.MD
	err := e.export(ctx, func(ctx context.Context, conn *grpc.ClientConn) error {
		_, err := collectorlogs.NewLogsServiceClient(conn).Export(ctx, e.passRecord(pass), grpc.Header(&header))
		switch status.Code(err) {
		case codes.FailedPrecondition, codes.Unimplemented:
			answer = errors.New(cut(status.Convert(err).Message(), MaxNote))
			return nil // the spot answered: the way to it is well
		}
		return err
	})
	switch {
	case errors.Is(err, errRevoked):
		return err
	case err != nil:
		e.opts.Log.Info("the computer was not handed over", "error", err.Error())
		return fmt.Errorf("the spot that looks after this computer was not reached: %w", ErrTryAgain)
	case answer != nil:
		return answer
	case len(header.Get(handoverHeader)) == 0:
		return errors.New("the spot that looks after this computer does not hand it over yet")
	}
	e.opts.Log.Info("the computer was handed over to the spot of the person at it")
	select {
	case e.now <- struct{}{}: // their spot hears of the computer now, not in an hour
	default:
	}
	return nil
}

func (e *Exporter) passRecord(pass string) *collectorlogs.ExportLogsServiceRequest {
	return &collectorlogs.ExportLogsServiceRequest{ResourceLogs: []*logspb.ResourceLogs{{
		Resource: Report{Host: e.opts.Host}.resource(),
		ScopeLogs: []*logspb.ScopeLogs{{Scope: &commonpb.InstrumentationScope{Name: handoverScope}, LogRecords: []*logspb.LogRecord{{
			TimeUnixNano: uint64(time.Now().UnixNano()),
			Body:         &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: pass}},
		}}}},
	}}}
}

// serveHandover takes passes at the socket until ctx ends: one line in, one
// line back.
func (e *Exporter) serveHandover(ctx context.Context) {
	l, err := listenHandover(e.opts.Socket)
	if err != nil {
		e.opts.Log.Info("the computer cannot be handed over from here", "error", err.Error())
		return
	}
	stop := context.AfterFunc(ctx, func() { _ = l.Close() })
	defer stop()
	for {
		c, err := l.Accept()
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return
			}
			time.Sleep(time.Second)
			continue
		}
		// One at a time: a person hands a computer over once.
		e.answerHandover(ctx, c)
	}
}

func (e *Exporter) answerHandover(ctx context.Context, c net.Conn) {
	defer func() { _ = c.Close() }()
	// Whoever connects and says nothing does not keep the others out for long.
	_ = c.SetDeadline(time.Now().Add(2 * time.Second))
	line, err := bufio.NewReader(io.LimitReader(c, 256)).ReadString('\n')
	if err != nil {
		return
	}
	_ = c.SetDeadline(time.Now().Add(handoverTimeout))
	ctx, cancel := context.WithTimeout(ctx, handoverTimeout-5*time.Second)
	defer cancel()
	said := handoverTaken
	if err := e.Handover(ctx, strings.TrimSpace(line)); err != nil {
		said = "error " + err.Error()
	}
	_, _ = fmt.Fprintln(c, said)
}

func listenHandover(path string) (net.Listener, error) {
	// What an earlier run left would keep the address taken. Only the service
	// may write in the folder.
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	l, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	if err := openToEveryone(path); err != nil {
		_ = l.Close()
		return nil, err
	}
	return l, nil
}

// AskHandover gives the pass to the program that runs on this computer and
// waits for what came of it.
func AskHandover(ctx context.Context, socket, pass string) error {
	if !passForm.MatchString(pass) {
		return errBadPass
	}
	c, err := (&net.Dialer{}).DialContext(ctx, "unix", socket)
	if err != nil {
		return fmt.Errorf("the spot does not run on this computer, or is an older one (%v): %w", err, ErrTryAgain)
	}
	defer func() { _ = c.Close() }()
	_ = c.SetDeadline(time.Now().Add(handoverTimeout + 5*time.Second))
	if _, err := fmt.Fprintln(c, pass); err != nil {
		return err
	}
	raw, err := io.ReadAll(io.LimitReader(c, 4096))
	if err != nil {
		return err
	}
	said := strings.TrimSpace(string(raw))
	if said == handoverTaken {
		return nil
	}
	why, ok := strings.CutPrefix(said, "error ")
	if !ok {
		why = "the spot did not answer: " + ErrTryAgain.Error()
	}
	if why, again := strings.CutSuffix(why, ErrTryAgain.Error()); again {
		return fmt.Errorf("%s%w", why, ErrTryAgain)
	}
	return errors.New(why)
}
