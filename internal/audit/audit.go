// Package audit provides audit logging for the ToolHive Registry Server.
// It uses the shared audit library from toolhive-core to emit structured
// audit events for API operations.
package audit

import (
	"net/http"
	"slices"
	"strings"
	"unicode/utf8"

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

// Caps on the client's claims, in JSON-encoded bytes. The event builder
// gives source.extra 512 bytes, keys included, and drops a key past that
// budget, so together these keep every claim whole in the event.
const (
	maxClientRequestIDLen = 64
	maxUserAgentLen       = 160
	maxForwardedForLen    = 240
)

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
		extra[audit.SourceExtraKeyRequestID] = capHead(id, maxClientRequestIDLen)
	}
	if xff := forwardedForClaim(r.Header); xff != "" {
		extra[sourceExtraKeyForwardedFor] = xff
	}
	if ua := r.Header.Get("User-Agent"); ua != "" {
		extra[audit.SourceExtraKeyUserAgent] = capHead(ua, maxUserAgentLen)
	}

	if len(extra) > 0 {
		source.Extra = extra
	}

	return source
}

// forwardedForClaim returns the request's X-Forwarded-For entries, every
// header line joined with ", ". A value whose JSON encoding is over
// maxForwardedForLen bytes keeps its last bytes, starting at the first whole
// entry within them, since the entries the proxies nearest the server append
// are at the end.
func forwardedForClaim(h http.Header) string {
	value := strings.Join(h.Values("X-Forwarded-For"), ", ")
	tail := capTail(value, maxForwardedForLen)
	if len(tail) == len(value) {
		return value
	}
	cut := len(value) - len(tail)
	// The cut falls on an entry boundary when a separator precedes it.
	if prev := value[cut-1]; prev == ',' || prev == ' ' {
		return strings.TrimLeft(tail, ", ")
	}
	if i := strings.IndexByte(tail, ','); i >= 0 {
		return strings.TrimLeft(tail[i+1:], " ")
	}
	return tail
}

// capHead returns the longest prefix of s whose JSON encoding takes at most
// n bytes.
func capHead(s string, n int) string {
	used := 0
	for i, r := range s {
		used += encodedRuneLen(r)
		if used > n {
			return s[:i]
		}
	}
	return s
}

// capTail returns the longest suffix of s whose JSON encoding takes at most
// n bytes.
func capTail(s string, n int) string {
	used := 0
	for i := len(s); i > 0; {
		r, size := utf8.DecodeLastRuneInString(s[:i])
		used += encodedRuneLen(r)
		if used > n {
			return s[i:]
		}
		i -= size
	}
	return s
}

// encodedRuneLen returns the bytes r takes inside a JSON string, counted as
// the event builder counts them; an invalid byte decodes as RuneError.
func encodedRuneLen(r rune) int {
	switch {
	case r == '"' || r == '\\' || r == '\n' || r == '\r' || r == '\t':
		return 2
	case r < 0x20, r == '<', r == '>', r == '&', r == '\u2028', r == '\u2029', r == utf8.RuneError:
		return 6
	default:
		return utf8.RuneLen(r)
	}
}
