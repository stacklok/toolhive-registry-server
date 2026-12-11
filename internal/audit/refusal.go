package audit

import (
	"context"
	"maps"
	"net/http"
	"sync"

	"github.com/stacklok/toolhive-core/audit"
)

// Event types of refusals: requests the server refused before they ran.
const (
	// EventRequestAuthenticate is a request refused because its caller was
	// not authenticated. Its actor is anonymous.
	EventRequestAuthenticate = "registry.request.authenticate"
	// EventRequestAuthorize is a request by a verified caller refused by an
	// authorization check.
	EventRequestAuthorize = "registry.request.authorize"
)

// Reasons of refusals.
const (
	// ReasonMissingToken is a request with no bearer token.
	ReasonMissingToken = "missing_token"
	// ReasonInvalidToken is a request whose bearer token is malformed or
	// failed validation.
	ReasonInvalidToken = "invalid_token"
	// ReasonForbidden is a caller without the role a route requires.
	ReasonForbidden = reasonForbidden
	// ReasonPolicyDenied is a caller the authorization policy denied.
	ReasonPolicyDenied = "policy_denied"
)

// Keys the server adds to its events.
const (
	// subjectKeyCedarPrincipal is the opaque principal id the Cedar policy
	// evaluated for the caller.
	subjectKeyCedarPrincipal = "cedar_principal"
	// subjectKeyActorFallback names the claim the actor was keyed on when
	// the token lacked its provider's subject claim.
	subjectKeyActorFallback = "actor_fallback"
	// extraKeyPolicyRevision is the revision of the Cedar policy that
	// decided the request.
	extraKeyPolicyRevision = "policy_revision"
)

// refusal is a request the server refused before it ran, marked where it was
// refused.
type refusal struct {
	eventType string
	reason    string
	actor     audit.Actor
	target    audit.Target
}

// requestState is the audit state of one request. The outermost audit
// middleware installs it, and the code it wraps records into it, so the
// middleware sees what was recorded below it after the request returns.
type requestState struct {
	mu       sync.Mutex
	refusal  *refusal
	recorded bool
	// unidentified is set when authentication verified the caller but could
	// not name it, so its events cannot be built.
	unidentified bool
	// policyDecided is set once the authorization policy decided the request.
	policyDecided bool
	// subjects are the keys the subject enricher adds to the request's
	// events, and extra the keys added to their metadata.extra.
	subjects map[string]string
	extra    map[string]any
}

type requestStateKey struct{}

// withRequestState returns r with a request state, reusing the one an outer
// audit middleware installed.
func withRequestState(r *http.Request) (*requestState, *http.Request) {
	if state := stateFromContext(r.Context()); state != nil {
		return state, r
	}
	state := &requestState{}
	return state, r.WithContext(context.WithValue(r.Context(), requestStateKey{}, state))
}

func stateFromContext(ctx context.Context) *requestState {
	state, _ := ctx.Value(requestStateKey{}).(*requestState)
	return state
}

// mark records ref as the request's refusal, unless one is already marked.
func (s *requestState) mark(ref refusal) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.refusal == nil {
		s.refusal = &ref
	}
}

// takeRefusal returns the marked refusal if no audit middleware has recorded
// the request yet, and marks the request recorded.
func (s *requestState) takeRefusal() (refusal, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.refusal == nil || s.recorded {
		return refusal{}, false
	}
	s.recorded = true
	return *s.refusal, true
}

func (s *requestState) setSubject(key, value string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.subjects == nil {
		s.subjects = make(map[string]string, 2)
	}
	s.subjects[key] = value
}

func (s *requestState) setExtra(key string, value any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.extra == nil {
		s.extra = make(map[string]any, 1)
	}
	s.extra[key] = value
}

// annotations returns copies of the keys recorded for the request's events.
func (s *requestState) annotations() (subjects map[string]string, extra map[string]any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return maps.Clone(s.subjects), maps.Clone(s.extra)
}

// setRecorded marks that an audit middleware recorded the request.
func (s *requestState) setRecorded() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.recorded = true
}

// isRecorded reports whether an audit middleware recorded the request.
func (s *requestState) isRecorded() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.recorded
}

// MarkAuthenticationRefusal marks the request as refused because its caller
// was not authenticated, for reason. Its event has an anonymous actor and
// target, or, when target is the zero Target, the request's method and path.
// It is a no-op when audit is off.
func MarkAuthenticationRefusal(ctx context.Context, reason string, target audit.Target) {
	if state := stateFromContext(ctx); state != nil {
		state.mark(refusal{
			eventType: EventRequestAuthenticate, reason: reason, actor: audit.NewAnonymousActor(), target: target,
		})
	}
}

// MarkAuthorizationRefusal marks the request as refused by an authorization
// check of the caller in ctx, for reason. A request with no verified caller
// is an authentication refusal instead. It is a no-op when audit is off.
func MarkAuthorizationRefusal(ctx context.Context, reason string, target audit.Target) {
	state := stateFromContext(ctx)
	if state == nil {
		return
	}
	actor, ok := audit.ActorFromContext(ctx)
	if !ok || actor.Kind() == audit.PrincipalKindAnonymous {
		MarkAuthenticationRefusal(ctx, reason, target)
		return
	}
	state.mark(refusal{eventType: EventRequestAuthorize, reason: reason, actor: actor, target: target})
}

// RecordPolicyDecision records, on every event of the request, the revision
// of the Cedar policy that decided it, in metadata.extra.policy_revision, and
// the opaque principal id the policy evaluated for a verified caller, in
// subjects.cedar_principal. An empty principal records no principal. It is a
// no-op when audit is off.
func RecordPolicyDecision(ctx context.Context, principal, revision string) {
	state := stateFromContext(ctx)
	if state == nil {
		return
	}
	state.setExtra(extraKeyPolicyRevision, revision)
	state.mu.Lock()
	state.policyDecided = true
	state.mu.Unlock()
	if principal != "" {
		state.setSubject(subjectKeyCedarPrincipal, principal)
	}
}

// RecordUnidentifiedCaller records that authentication verified the caller
// but found no claim to key its actor on. The request's event is then counted
// as an event the builder could not build, unlike a request with no verified
// caller, which is not audited. It is a no-op when audit is off.
func RecordUnidentifiedCaller(ctx context.Context) {
	if state := stateFromContext(ctx); state != nil {
		state.mu.Lock()
		defer state.mu.Unlock()
		state.unidentified = true
	}
}

// isUnidentified reports whether RecordUnidentifiedCaller was called for the
// request in ctx.
func isUnidentified(ctx context.Context) bool {
	state := stateFromContext(ctx)
	if state == nil {
		return false
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	return state.unidentified
}

// isPolicyDecided reports whether RecordPolicyDecision was called for the
// request in ctx.
func isPolicyDecided(ctx context.Context) bool {
	state := stateFromContext(ctx)
	if state == nil {
		return false
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	return state.policyDecided
}

// RecordActorFallback records, on every event of the request, that the
// caller's token lacked its provider's subject claim, so its actor is keyed
// on claim instead, in subjects.actor_fallback. It is a no-op when audit is
// off.
func RecordActorFallback(ctx context.Context, claim string) {
	if state := stateFromContext(ctx); state != nil {
		state.setSubject(subjectKeyActorFallback, claim)
	}
}

// requestSubjects is the recorder's subject enricher: the subject keys
// recorded for the request. They describe the verified caller, so an event
// whose actor is anonymous gets none.
func requestSubjects(ctx context.Context) map[string]string {
	state := stateFromContext(ctx)
	if state == nil {
		return nil
	}
	if actor, ok := audit.ActorFromContext(ctx); !ok || actor.Kind() == audit.PrincipalKindAnonymous {
		return nil
	}
	subjects, _ := state.annotations()
	return subjects
}

// requestExtra returns the metadata.extra keys recorded for the request.
func requestExtra(ctx context.Context) map[string]any {
	state := stateFromContext(ctx)
	if state == nil {
		return nil
	}
	_, extra := state.annotations()
	return extra
}

// endpointTarget is the target of a refusal no route resolved: the request's
// method and path.
func endpointTarget(r *http.Request) audit.Target {
	return audit.Target{
		Type: targetTypeEndpoint, ID: r.Method + " " + r.URL.Path,
		Extra: map[string]string{targetFieldMethod: r.Method, targetFieldPath: r.URL.Path},
	}
}
