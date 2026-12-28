package fleet

import (
	"context"
	"errors"

	collectorlogs "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

// A person takes their laptop over from here to their own spot. Signed in, they
// get a pass from the core; on the laptop they give it to the program, which
// sends it here as a log record, signed as everything it sends. So the pass
// says who, and the signature which laptop. It goes the way of the laptop's
// warnings, and nothing in front of this server has to know of it.
const (
	// handoverScope names the records that carry a pass, in their body.
	handoverScope = "triage.laptop.handover"
	// handoverHeader answers that the laptop was taken over. A server that knows
	// nothing of it takes the record for a warning and answers without.
	handoverHeader = "x-laptop-handover"
	maxPass        = 200
)

// passOf is the pass req carries, and whether it is a handover at all.
func passOf(req *collectorlogs.ExportLogsServiceRequest) (string, bool) {
	for _, rl := range req.GetResourceLogs() {
		for _, sl := range rl.GetScopeLogs() {
			if sl.GetScope().GetName() != handoverScope {
				continue
			}
			for _, r := range sl.GetLogRecords() {
				return r.GetBody().GetStringValue(), true
			}
			return "", true
		}
	}
	return "", false
}

// handover gives the laptop to the person whose pass it sent.
func (s *Server) handover(ctx context.Context, name, pass string) error {
	refused := status.Error(codes.FailedPrecondition, "not taken over: the pass is not good any more, your spot is off, or the laptop is another person's")
	if s.TakeOver == nil {
		return status.Error(codes.Unimplemented, "laptops are not handed over here")
	}
	if pass == "" || len(pass) > maxPass {
		return refused
	}
	owner, err := s.TakeOver(ctx, name, pass)
	if errors.Is(err, ErrNoSpot) {
		return refused
	}
	if err != nil {
		if s.Log != nil {
			s.Log.Warn("laptops: a laptop was not handed over", "computer", name, "err", err)
		}
		return status.Error(codes.Unavailable, "try again")
	}
	s.Gate.setOwner(name, owner)
	return grpc.SetHeader(ctx, metadata.Pairs(handoverHeader, "taken"))
}
