// Package audit provides audit logging for the ToolHive Registry Server.
// It uses the shared audit library from toolhive-core to emit structured
// audit events for API operations.
package audit

import (
	"net/http"
	"slices"
	"strings"

	"github.com/stacklok/toolhive-core/audit"
)

// ComponentRegistryAPI is the component name for the registry server
// (distinct from toolhive's "toolhive-api").
const ComponentRegistryAPI = "toolhive-registry-api"

// Target field values for resource types.
const (
	ResourceTypeSource   = "source"
	ResourceTypeRegistry = "registry"
	ResourceTypeEntry    = "entry"
	ResourceTypeUser     = "user"
	ResourceTypeServer   = "server"
	ResourceTypeSkill    = "skill"
	ResourceTypePlugin   = "plugin"
)

// Target field keys.
const (
	targetFieldMethod       = "method"
	targetFieldPath         = "path"
	targetFieldResourceType = "resource_type"
	targetFieldResourceName = "resource_name"
	targetFieldRegistryName = "registry_name"
	targetFieldNamespace    = "namespace"
	targetFieldEntryType    = "entry_type"
	targetFieldVersion      = "version"
)

// Event types for the MCP registry v0.1 discovery API.
const (
	EventServerList         = "server.list"
	EventServerVersionsList = "server.versions.list"
	EventServerVersionRead  = "server.version.read"
)

// Event types for the skills extension API.
const (
	EventSkillList         = "skill.list"
	EventSkillRead         = "skill.read"
	EventSkillVersionsList = "skill.versions.list"
	EventSkillVersionRead  = "skill.version.read"
)

// Event types for the plugins extension API.
const (
	EventPluginList         = "plugin.list"
	EventPluginRead         = "plugin.read"
	EventPluginVersionsList = "plugin.versions.list"
	EventPluginVersionRead  = "plugin.version.read"
)

// Event types for audit logging — write operations.
const (
	EventSourceCreate   = "source.create"
	EventSourceUpdate   = "source.update"
	EventSourceDelete   = "source.delete"
	EventRegistryCreate = "registry.create"
	EventRegistryUpdate = "registry.update"
	EventRegistryDelete = "registry.delete"
	EventEntryPublish   = "entry.publish"
	EventEntryDelete    = "entry.delete"
	EventEntryClaims    = "entry.claims.update"
)

// Event types for audit logging — read operations.
const (
	EventSourceList          = "source.list"
	EventSourceRead          = "source.read"
	EventSourceEntriesList   = "source.entries.list"
	EventRegistryList        = "registry.list"
	EventRegistryRead        = "registry.read"
	EventRegistryEntriesList = "registry.entries.list"
	EventEntryClaimsRead     = "entry.claims.read"
	EventUserInfo            = "user.info"
)

// Event types for audit logging — security events.
const (
	// EventAuthUnauthenticated is emitted when a request fails authentication
	// (HTTP 401). Captured by the pre-auth middleware so that auth failures
	// are visible to SIEM systems even though the post-auth audit middleware
	// never fires for rejected requests.
	EventAuthUnauthenticated = "auth.unauthenticated"
)

// legacyEventTypes are the request event types the server shipped before
// event types took the <area>.<resource>.<verb> form. They are never renamed,
// because eventTypes and excludeEventTypes filters and SIEM rules match on
// them.
var legacyEventTypes = []string{
	EventServerList, EventServerVersionsList, EventServerVersionRead,
	EventSkillList, EventSkillRead, EventSkillVersionsList, EventSkillVersionRead,
	EventPluginList, EventPluginRead, EventPluginVersionsList, EventPluginVersionRead,
	EventSourceCreate, EventSourceUpdate, EventSourceDelete,
	EventRegistryCreate, EventRegistryUpdate, EventRegistryDelete,
	EventEntryPublish, EventEntryDelete, EventEntryClaims,
	EventSourceList, EventSourceRead, EventSourceEntriesList,
	EventRegistryList, EventRegistryRead, EventRegistryEntriesList,
	EventEntryClaimsRead, EventUserInfo,
}

// LegacyEventTypes returns the shipped event types that predate the
// <area>.<resource>.<verb> form, for the conformance checker's legacy list.
func LegacyEventTypes() []string {
	return slices.Clone(legacyEventTypes)
}

// OutcomeFromStatus maps an HTTP status code to an audit outcome string.
func OutcomeFromStatus(status int) string {
	switch {
	case status >= 200 && status < 300:
		return audit.OutcomeSuccess
	case status == http.StatusForbidden:
		return audit.OutcomeDenied
	case status >= 400 && status < 500:
		return audit.OutcomeFailure
	default:
		return audit.OutcomeError
	}
}

// Reasons recorded in metadata.extra.reason.
const (
	reasonInvalidRequest  = "invalid_request"
	reasonUnauthenticated = "unauthenticated"
	reasonForbidden       = "forbidden"
	reasonNotFound        = "not_found"
	reasonConflict        = "conflict"
	reasonRateLimited     = "rate_limited"
)

// reasonFromStatus returns the reason for a client error status, or "" when
// the status has none.
func reasonFromStatus(status int) string {
	switch status {
	case http.StatusBadRequest, http.StatusUnprocessableEntity:
		return reasonInvalidRequest
	case http.StatusUnauthorized:
		return reasonUnauthenticated
	case http.StatusForbidden:
		return reasonForbidden
	case http.StatusNotFound:
		return reasonNotFound
	case http.StatusConflict:
		return reasonConflict
	case http.StatusTooManyRequests:
		return reasonRateLimited
	default:
		return ""
	}
}

// maxUserAgentLen is the maximum length for captured User-Agent values
// to prevent log bloat from malicious clients.
const maxUserAgentLen = 512

// maxClientRequestIDLen is the maximum length for the captured client
// X-Request-ID, for the same reason.
const maxClientRequestIDLen = 512

// maxForwardedForLen is the maximum length for the captured X-Forwarded-For.
const maxForwardedForLen = 512

// sourceExtraKeyForwardedFor is the source.extra key of the X-Forwarded-For
// claim.
const sourceExtraKeyForwardedFor = "x_forwarded_for"

// SourceFromRequest extracts the client address and the client's claims for
// audit events.
//
// The address is r.RemoteAddr, the direct peer (typically the ingress or
// proxy in front of the server). It is never resolved from X-Forwarded-For or
// X-Real-IP, which a client can set. The client's X-Request-ID, X-Forwarded-For
// and User-Agent are recorded in source.extra as its claims; the request id
// the server generated is in metadata.extra.request_id.
func SourceFromRequest(r *http.Request) audit.EventSource {
	source := audit.EventSource{
		Type:  audit.SourceTypeNetwork,
		Value: r.RemoteAddr,
	}

	extra := make(map[string]any, 3)

	if id := r.Header.Get(RequestIDHeader); id != "" {
		extra[audit.SourceExtraKeyRequestID] = truncate(id, maxClientRequestIDLen)
	}
	if xff := forwardedForClaim(r.Header); xff != "" {
		extra[sourceExtraKeyForwardedFor] = xff
	}
	if ua := r.Header.Get("User-Agent"); ua != "" {
		extra[audit.SourceExtraKeyUserAgent] = truncate(ua, maxUserAgentLen)
	}

	if len(extra) > 0 {
		source.Extra = extra
	}

	return source
}

// forwardedForClaim returns the request's X-Forwarded-For entries, every
// header line joined with ", ". A value over maxForwardedForLen keeps its last
// bytes, starting at the first whole entry within them, since the entries the
// proxies nearest the server append are at the end.
func forwardedForClaim(h http.Header) string {
	value := strings.Join(h.Values("X-Forwarded-For"), ", ")
	if len(value) <= maxForwardedForLen {
		return value
	}
	tail := value[len(value)-maxForwardedForLen:]
	if i := strings.IndexByte(tail, ','); i >= 0 {
		return strings.TrimLeft(tail[i+1:], " ")
	}
	return tail
}

func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}
