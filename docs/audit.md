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

## Request IDs

The server generates a UUID for every request on the public port and returns
it in the `X-Request-ID` response header, also on requests that
authentication rejects. The request's audit events carry it in
`metadata.extra.request_id`, and its access log line (`"msg":"HTTP request"`)
in `request_id`, so an event can be joined to the access log and to the
response a client received.

A request id the client sends is never used as the id, because a client can
choose it. It is recorded as the client's claim in `source.extra.request_id`,
and in `client_request_id` on the access log line, whether or not audit is
enabled. Both are capped at 512 bytes. Behind a proxy that sets its own
`X-Request-ID`, that value joins the event and the access log line to the
proxy's access log.

## Source

`source.value` is the address of the connection the request arrived on
(`RemoteAddr`). Behind an ingress or load balancer, this is the proxy's
address. The server never reads the source address from `X-Forwarded-For` or
`X-Real-IP`, which a client can set. It records these headers as the
client's claims in `source.extra`:

| Key | Value |
|-----|-------|
| `request_id` | The client's `X-Request-ID`, up to 512 bytes. |
| `x_forwarded_for` | The client's `X-Forwarded-For`, every header line joined with `, `. A value over 512 bytes keeps its last bytes, starting at the first whole entry within them, since the entries the proxies nearest the server append are at the end. |
| `user_agent` | The client's `User-Agent`, up to 512 bytes. |

## Example

A consumer read sent with `X-Request-Id: client-chosen` and a forwarded-for
list (shortened here):

```json
{"time":"2026-12-11T17:11:38.744179+01:00","level":"AUDIT","msg":"audit_event","logger":"audit","audit_id":"f71bff45-2899-4bfd-b1ae-c8adbf4f40cd","type":"server.list","logged_at":"2026-12-11T16:11:38.744162Z","outcome":"success","component":"toolhive-registry-api","source":{"type":"network","value":"127.0.0.1:52030","extra":{"request_id":"client-chosen","user_agent":"curl/8.7.1","x_forwarded_for":"10.20.30.141, 10.20.30.142"}},"subjects":{"identity":"anonymous"},"target":{"method":"GET","path":"/registry/main/v0.1/servers","registry_name":"main","resource_type":"server"},"metadata":{"extra":{"duration_ms":17,"request_id":"c8aa8a5f-59f1-451f-af3d-09ed76ea955c","response_bytes":38}}}
```

The response to that request carried
`X-Request-ID: c8aa8a5f-59f1-451f-af3d-09ed76ea955c`.
