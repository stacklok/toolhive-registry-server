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
