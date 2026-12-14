# Audit logging

The Registry Server can record an audit event for every API operation, for a
SIEM or another log pipeline to collect. Events use the toolhive-core audit
event format.

## Configuration

```yaml
audit:
  enabled: true
  # logFile: /var/log/registry/audit.log
  # eventTypes: [source.create, source.delete]
  # excludeEventTypes: [server.list]
  # includeRequestData: false
  # maxDataSize: 1024
```

| Option | Default | Description |
|--------|---------|-------------|
| `enabled` | `false` | Turns audit events on. This is the only gate: when it is `false`, no audit line is written, whatever the log level. |
| `logFile` | (stdout) | Writes audit lines to this file instead of stdout. |
| `eventTypes` | (all) | Records only these event types. |
| `excludeEventTypes` | (none) | Never records these event types. Takes precedence over `eventTypes`. |
| `includeRequestData` | `false` | Records the request body of `POST`, `PUT` and `DELETE` requests. |
| `maxDataSize` | `1024` | Maximum captured request body size, in bytes. |

## Output

The server has one logger. Its outermost handler is the toolhive-core audit
handler middleware, which splits audit records from operator records:

- Audit records are written as one JSON line each to stdout, or to `logFile`.
  They never reach the operator log on stderr.
- Operator records go to stderr unchanged, whatever the audit settings.

Every audit line has `"msg":"audit_event"`, `"level":"AUDIT"` and
`"logger":"audit"`, so a collector can select audit lines with one rule on
either field. Audit lines carry only the event's own keys: attributes added
to the operator logger, and the `trace_id` and `span_id` of trace
correlation, appear on operator records only.

A failed or short write of an audit line never fails the request. Each one
increments the `stacklok.audit.write.failures` counter (see
[Observability](observability.md#metrics-reference)); alert on it to detect
lost audit events.

## Events

Every event is built by the toolhive-core event builder and passes its
conformance checks (`audittest.Checker`). A request to an audited route writes
one event after the response, with the route's event type, the outcome of the
response, and the caller from `subjects`. A request refused before it ran
writes a refusal event instead (see [Refusals](#refusals)).

### Event types

The server writes these request event types. They keep the names they
shipped with, so `eventTypes` and `excludeEventTypes` filters and SIEM rules
keep matching:

| Area | Event types |
|------|-------------|
| Consumer reads | `server.list`, `server.versions.list`, `server.version.read`, `skill.list`, `skill.read`, `skill.versions.list`, `skill.version.read`, `plugin.list`, `plugin.read`, `plugin.versions.list`, `plugin.version.read` |
| Sources | `source.list`, `source.read`, `source.entries.list`, `source.create`, `source.update`, `source.delete` |
| Registries | `registry.list`, `registry.read`, `registry.entries.list`, `registry.create`, `registry.update`, `registry.delete` |
| Entries | `entry.publish`, `entry.delete`, `entry.claims.read`, `entry.claims.update` |
| Caller | `user.info` |

A `PUT` that creates a source or registry is a `*.create`, and one that
changes an existing one a `*.update`. A failed `PUT` is a `*.update` only when
the server found the resource before the request failed; any other failed
`PUT`, including one whose body could not be decoded, is a `*.create`.

### Refusals

A request the server refuses before it runs writes a refusal event instead
of its request event:

| Event type | When | `subjects` | `metadata.extra.reason` |
|------------|------|------------|-------------------------|
| `registry.request.authenticate` | Authentication refused the request (401). | `principal_kind: anonymous`, no `user_id`. | `missing_token` (no bearer token), `invalid_token` (malformed or failed validation), or `unauthenticated`. |
| `registry.request.authenticate` | Cedar mode: the policy denied an anonymous caller, or an anonymous caller called an action that needs authentication. | `principal_kind: anonymous`. | `policy_denied`, `missing_token` |
| `registry.request.authorize` | A role check refused a verified caller (403). | The caller. | `forbidden` |
| `registry.request.authorize` | Cedar mode: the policy denied a verified caller (403). | The caller. | `policy_denied` |

A refusal's outcome is `denied`, its `target` is the request's `method` and
`path` (type `endpoint`, id `<METHOD> <path>`), or in Cedar mode the Cedar
action and resource (see [Cedar authorization](authorization-cedar.md#audit)),
and its `source` is the
server's own host (type `local`): a refusal never records the client's
address or claims, since behind a proxy they would not tell callers apart.
`metadata.extra.request_id` joins it to the access log, which holds them.

Any caller can cause a refusal, so refusals are bounded on each replica:

- A verified caller's refusals are written once per caller, event type,
  reason and target in a one-minute window. When the window closes, one
  summary event with the same type, caller and target records the rest in
  `metadata.extra.suppressed`.
- Anonymous refusals share a budget of 100 lines a minute, the overflow
  summary included. Past it, one `audit.anonymous_refusal.overflow` event
  counts the rest in `metadata.extra.suppressed` and, per event type, in
  `metadata.extra.suppressed_by_type`.
- On shutdown, once the server has drained, the summaries of the windows
  still open are written.

The `stacklok.audit.refusals` counter (attributes `type` and `recorded`)
counts every refusal, written or not. A 403 a handler returns after the
request reached the store, such as a registry the caller's claims do not
reach, is not a refusal: it is the request's own event, with outcome
`denied` and reason `forbidden`, written every time.

### Subjects

`subjects` describes the caller the request authenticated as:

| Key | Value |
|-----|-------|
| `user_id` | The caller's stable id: the claim the token's provider names in `subjectClaim`, by default `sub` (see [Subject claim](authentication.md#subject-claim)). |
| `principal_kind` | `user` for a verified token; `service_account` for a token without its provider's subject claim. |
| `issuer` | The token's `iss`. |
| `user` | A display name: the token's `name`, `preferred_username` or `email`, the first one set. Informational; never match on it. |
| `client_id` | The OAuth client the token was issued to: its `azp`, `cid` or `client_id`, the first one set. |
| `cedar_principal` | Cedar mode only: the opaque principal id the policy evaluated for the caller. |
| `actor_fallback` | When the token lacked its provider's subject claim: the claim `user_id` was taken from instead, `sub`, `azp`, `cid` or `client_id`. |

`cedar_principal` and `actor_fallback` describe the verified caller, so an
anonymous refusal never carries them, even when authentication had verified
a token before the request was refused. In Cedar mode every event the policy
decided also carries `metadata.extra.policy_revision`.

A request with no verified caller, which is every request with `auth.mode:
anonymous`, writes no request event. Two kinds of event are still written
for such a request, with an anonymous actor and within the anonymous budget:
refusals, such as a 401 on a route that needs a caller or a Cedar deny (see
[Refusals](#refusals)), and, in Cedar mode, the event of a request the policy
decided and the server then failed, with outcome `error`. The server logs a
warning at startup when audit is enabled in anonymous mode.

### Outcome and reason

`outcome` is `success` for a 2xx response, `denied` for a 403, `failure` for
any other 4xx, and `error` for a 5xx. A client error also has
`metadata.extra.reason`: `invalid_request` (400, 422), `unauthenticated`
(401), `forbidden` (403), `not_found` (404), `conflict` (409) or
`rate_limited` (429).

### Target

`target.type` is the resource type (`source`, `registry`, `entry`, `server`,
`skill`, `plugin`, `user`), `target.name` the resource name when the route has
one, and `target.id` the names that locate the resource joined with `/`
(registry, namespace, entry type, name, version), or the request path when
there are none. The route's `method`, `path`, `resource_type`,
`resource_name`, `registry_name`, `namespace`, `entry_type` and `version`
keys are kept beside them.

### Size

Each audit line, its newline included, is at most 16 KiB. With
`includeRequestData`, the request body is the first value cut when an event
is too large: `data` then holds a JSON string of its leading bytes, and
`metadata.extra.truncated` records the cut.

## Request IDs

The server generates a UUID for every request on the public port and returns
it in the `X-Request-ID` response header, also on requests that
authentication rejects. The request's audit events carry it in
`metadata.extra.request_id`, and its access log line (`"msg":"HTTP request"`)
in `request_id`, so an event can be joined to the access log and to the
response a client received.

A request id the client sends is never used as the id, because a client can
choose it. It is recorded as the client's claim in `source.extra.request_id`,
capped at 64 bytes, and in `client_request_id` on the access log line,
capped at 512 bytes, whether or not audit is enabled. Behind a proxy that
sets its own `X-Request-ID`, that value joins the event and the access log
line to the proxy's access log.

## Source

`source.value` is the address of the connection the request arrived on
(`RemoteAddr`). Behind an ingress or load balancer, this is the proxy's
address. The server never reads the source address from `X-Forwarded-For` or
`X-Real-IP`, which a client can set. It records these headers as the
client's claims in `source.extra`:

| Key | Value |
|-----|-------|
| `request_id` | The client's `X-Request-ID`, up to 64 bytes. |
| `x_forwarded_for` | The client's `X-Forwarded-For`, every header line joined with `, `. A value over 240 bytes keeps its last bytes, starting at the first whole entry within them, since the entries the proxies nearest the server append are at the end. |
| `user_agent` | The client's `User-Agent`, up to 160 bytes. |

Lengths are measured as JSON-encoded bytes. Together the three fit the space
the event gives `source.extra`, so a long value in one never cuts or drops
another.

## Example

A consumer read by a verified user, sent with `X-Request-Id: client-chosen`
and a forwarded-for list:

```json
{"time":"2026-12-11T17:50:47.397626+01:00","level":"AUDIT","msg":"audit_event","logger":"audit","audit_id":"511955f0-0045-4dcb-8ed2-9ed03d4e828e","type":"server.list","logged_at":"2026-12-11T16:50:47.397386Z","outcome":"success","component":"toolhive-registry-api","source":{"type":"network","value":"127.0.0.1:52030","extra":{"request_id":"client-chosen","user_agent":"curl/8.7.1","x_forwarded_for":"10.20.30.141, 10.20.30.142"}},"subjects":{"issuer":"https://idp.example.com","principal_kind":"user","user_id":"alice"},"target":{"id":"main","method":"GET","path":"/registry/main/v0.1/servers","registry_name":"main","resource_type":"server","type":"server"},"metadata":{"extra":{"duration_ms":0,"request_id":"3c43004c-8105-47ab-8a07-f6065f3434e2","response_bytes":14,"schema_version":1}}}
```

The response to that request carried
`X-Request-ID: 3c43004c-8105-47ab-8a07-f6065f3434e2`.
