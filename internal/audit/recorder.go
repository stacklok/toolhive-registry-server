package audit

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"

	"github.com/stacklok/toolhive-core/audit"
	"go.opentelemetry.io/otel/metric"
)

// targetTypeEndpoint is the target type of a request to a route that names
// no resource type.
const targetTypeEndpoint = "endpoint"

// Recorder builds the server's audit events with one toolhive-core event
// builder and writes them to the audit logger through one refusal limiter,
// which bounds refusals. Every event's subjects come from the audit.Actor
// the authentication middleware stored in the request context. Build one per
// process and Close it once the server has drained.
type Recorder struct {
	builder *audit.EventBuilder
	limiter *audit.RefusalLimiter
	logger  *slog.Logger
}

// NewRecorder returns a Recorder that writes to logger. Events the builder
// refuses and refusals are counted on mp.
func NewRecorder(logger *Logger, mp metric.MeterProvider) *Recorder {
	return &Recorder{
		builder: audit.NewEventBuilder(ComponentRegistryAPI,
			audit.WithBuilderMeterProvider(mp), audit.WithSubjectEnricher(requestSubjects)),
		limiter: audit.NewRefusalLimiter(logger.Slog(), ComponentRegistryAPI, audit.WithRefusalMeterProvider(mp)),
		logger:  logger.Slog(),
	}
}

// Close writes the summaries of the refusal windows still open. Refusals
// after Close are not written.
func (rec *Recorder) Close() error {
	return rec.limiter.Close()
}

// requestEvent is what the audit middleware observed about one request.
type requestEvent struct {
	eventType string
	status    int
	target    map[string]string
	payload   []byte
	extra     map[string]any
}

// logRequest writes the event of a request the server served. A request with
// no verified caller, such as an anonymous read, has no event, unless the
// authorization policy decided it and the server then failed: that event has
// an anonymous actor and outcome error, and the refusal limiter bounds it. A
// verified caller authentication could not name is passed to the builder
// anyway, which refuses it and counts it on stacklok.audit.event.errors with
// reason no_actor.
func (rec *Recorder) logRequest(r *http.Request, e requestEvent) {
	ctx := r.Context()
	outcome := OutcomeFromStatus(e.status)
	opts := []audit.EventOption{
		audit.WithSource(SourceFromRequest(r)), audit.WithExtra(e.extra), audit.WithExtra(requestExtra(ctx)),
	}
	if _, ok := audit.ActorFromContext(ctx); !ok && !isUnidentified(ctx) {
		if !isPolicyDecided(ctx) || outcome != audit.OutcomeError {
			return
		}
		opts = append(opts, audit.WithActor(audit.NewAnonymousActor()))
	}
	if reason := reasonFromStatus(e.status); reason != "" {
		opts = append(opts, audit.WithReason(reason))
	}
	if len(e.payload) > 0 {
		opts = append(opts, audit.WithPayload(json.RawMessage(e.payload)))
	}
	events, err := rec.builder.NewEvent(ctx, e.eventType, requestTarget(e.target), outcome, opts...)
	if err != nil {
		rec.warnNotBuilt(ctx, e.eventType, err)
		return
	}
	rec.limiter.LogEvents(ctx, events)
}

// logRefusal writes ref through the refusal limiter.
func (rec *Recorder) logRefusal(r *http.Request, ref refusal) {
	// The subject enricher reads the event's actor from the context.
	ctx := audit.ContextWithActor(r.Context(), ref.actor)
	if ref.target.Type == "" {
		ref.target = endpointTarget(r)
	}
	opts := []audit.EventOption{
		audit.WithActor(ref.actor), audit.WithReason(ref.reason), audit.WithExtra(requestExtra(ctx)),
	}
	events, err := rec.builder.NewRefusal(ctx, ref.eventType, ref.target, opts...)
	if err != nil {
		rec.warnNotBuilt(ctx, ref.eventType, err)
		return
	}
	rec.limiter.LogEvents(ctx, events)
}

func (rec *Recorder) warnNotBuilt(ctx context.Context, eventType string, err error) {
	rec.logger.WarnContext(ctx, "Audit event not written", "type", eventType, "error", err)
}

// requestTarget maps a route's target map to the event target. The type is
// the resource type, the name the resource name, and the id joins the names
// that locate the resource, or is the request path when there are none. Every
// key of the route's map is kept beside them.
func requestTarget(t map[string]string) audit.Target {
	target := audit.Target{Type: t[targetFieldResourceType], Name: t[targetFieldResourceName], Extra: t}
	if target.Type == "" {
		target.Type = targetTypeEndpoint
	}
	var parts []string
	for _, key := range []string{
		targetFieldRegistryName, targetFieldNamespace, targetFieldEntryType, targetFieldResourceName, targetFieldVersion,
	} {
		if v := t[key]; v != "" {
			parts = append(parts, v)
		}
	}
	target.ID = strings.Join(parts, "/")
	if target.ID == "" {
		target.ID = t[targetFieldPath]
	}
	return target
}
