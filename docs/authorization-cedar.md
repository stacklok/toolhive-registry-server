# Cedar authorization

The registry server authorizes requests in one of two modes, chosen once per
deployment:

| | Claims mode (default) | Cedar mode |
| --- | --- | --- |
| Selected by | no `authorization` block | an `authorization` block |
| Who may call what | `auth.authz` roles (`superAdmin`, `manageSources`, …) | a Cedar policy |
| What a caller sees | entries whose claims match the caller's token claims | every entry of a registry the policy lets them read |
| Admin API (`/v1`) | always served, with claims fields, `/v1/me` and entry-claims endpoints | served only with `admin.enabled`; no claims, roles, `/v1/me` or entry-claims endpoints |

Claims mode is v1.5.4's model and is described in
[authentication.md](authentication.md). This page covers Cedar mode.

## One mode per deployment

The server records its mode in the database on its first start and refuses to
start with the other mode:

```
authorization mode mismatch: this database uses claims mode but the configuration
selects cedar mode; an existing deployment cannot switch modes, so start cedar mode
on a new database
```

Databases upgraded from v1.5.4 or earlier are recorded as claims mode. To move a
claims-mode deployment to Cedar, start a new instance on a new database: synced
sources fill themselves on the first sync, and only entries published through
`POST /v1/entries` need publishing again.

## What Cedar decides

Cedar admits or refuses each request at the route. It never filters entries:

- every consumer read (`/registry/{registryName}/v0.1/...`, including skills and
  plugins) needs `catalog.read` on `Registry::View::"<registryName>"`;
- `/openapi.json` needs `metadata.read`;
- admin routes need `sources.read|write|delete`, `views.read|write|delete`,
  `entries.publish` or `entries.delete` on `Registry::Instance::"catalog"`.

Every caller admitted to a registry sees the same entries. An entry reachable
through two registries is readable through either one the caller may read, so
keep registry composition consistent with who should see what, or use separate
instances for stronger isolation.

The schema is [`pkg/registry/cedar/schema.cedarschema`](../pkg/registry/cedar/schema.cedarschema).
The authorizer lives in the `pkg/registry/cedar` library package, so hosts that
embed the registry library can use the same policies.

## Configure Cedar mode

```yaml
auth:
  mode: oauth
  oauth:
    resourceUrl: https://registry.example.org
    providers:
      - name: company
        issuerUrl: https://id.example.org
        audience: registry-api
authorization:
  policyFile: /etc/registry/policies.cedar   # absolute path; omit for the built-in policy
  allowAnonymousCatalog: false
  identityMappings:
    - issuer: https://id.example.org
      groups:
        claim: groups                         # token claim holding the caller's groups
        format: string-array                  # or space-delimited
admin:
  enabled: true                               # default false; requires auth.mode oauth
```

In Cedar mode the server rejects claims-mode settings: `auth.authz`,
`auth.publicPaths`, and `claims` on sources or registries. Claims mode rejects
the `admin` block. Kubernetes `toolhive.stacklok.dev/authz-claims` annotations
are not read in Cedar mode, so even a malformed one does not keep a resource
out of the registry (claims mode skips such a resource, as v1.5.4 did).

| Setting | Meaning |
| --- | --- |
| `authorization.policyFile` | Absolute path to a Cedar policy file (a regular file of at most 1 MiB). Without it the built-in policy permits every action to every caller that passes authentication, **including the admin API when it is enabled**. |
| `authorization.allowAnonymousCatalog` | Lets requests without a token through as the `anonymous` principal. A request that carries a token is always validated; an invalid token never falls back to anonymous. Required with `auth.mode: anonymous`. |
| `authorization.identityMappings` | Per OAuth issuer, the token claims that become the principal's `groups` and `scopes`. Formats: `string-array` (a JSON array of strings) or `space-delimited` (a string such as OAuth `scope`). At most 256 values, 4096 bytes per value and 16 KiB per attribute. A missing claim grants nothing; a malformed one rejects the request (401). |
| `admin.enabled` | Serves the admin API under `/v1`. Off by default, and needs `auth.mode: oauth`. Anonymous callers never reach admin routes. |

Environment overrides: `THV_REGISTRY_AUTHORIZATION_POLICYFILE`,
`THV_REGISTRY_AUTHORIZATION_ALLOWANONYMOUSCATALOG` and `THV_REGISTRY_ADMIN_ENABLED`.
Setting either authorization variable selects Cedar mode.

A policy that is missing, empty, unreadable, not valid Cedar or not valid against
the schema stops the server at startup; it never falls back to the built-in policy.
Policy edits take effect on restart.

## Principals

An authenticated caller is `Registry::Principal::"authenticated:<sha256>"`, an ID
derived from the token's issuer and subject, with attributes:

| Attribute | Value |
| --- | --- |
| `authenticated` | `true` (`false` for the anonymous principal) |
| `issuer`, `subject` | the token's `iss` and `sub` |
| `groups`, `scopes` | optional, from the issuer's identity mapping |

Anonymous callers are `Registry::Principal::"anonymous"` with `authenticated`
set to `false`.

## Write a policy

Permits grant access; anything not permitted is refused, and a `forbid` overrides
any permit. Check the issuer so a same-named group from another provider grants
nothing, and use `principal has groups` for tokens without the attribute.

```cedar
// Engineering may read the engineering registry, not finance.
permit (
    principal is Registry::Principal,
    action == Registry::Action::"catalog.read",
    resource == Registry::View::"engineering"
) when {
    principal.authenticated && principal.issuer == "https://id.example.org" &&
    principal has groups && principal.groups.contains("engineering")
};

// The API description is a separate grant.
permit (
    principal is Registry::Principal,
    action == Registry::Action::"metadata.read",
    resource == Registry::Instance::"catalog"
) when {
    principal.authenticated && principal.issuer == "https://id.example.org" &&
    principal has groups && principal.groups.contains("engineering")
};

// Publishers may publish and delete entry versions.
permit (
    principal is Registry::Principal,
    action in [Registry::Action::"entries.publish", Registry::Action::"entries.delete"],
    resource == Registry::Instance::"catalog"
) when {
    principal.authenticated && principal.issuer == "https://id.example.org" &&
    principal has groups && principal.groups.contains("registry-publishers")
};

// Operators manage sources and registries.
permit (
    principal is Registry::Principal,
    action in [
        Registry::Action::"sources.read", Registry::Action::"sources.write",
        Registry::Action::"sources.delete", Registry::Action::"views.read",
        Registry::Action::"views.write", Registry::Action::"views.delete"
    ],
    resource == Registry::Instance::"catalog"
) when {
    principal.authenticated && principal.issuer == "https://id.example.org" &&
    principal has groups && principal.groups.contains("registry-operators")
};

// Optional: anyone may read the public registry (needs allowAnonymousCatalog).
permit (
    principal,
    action == Registry::Action::"catalog.read",
    resource == Registry::View::"public"
);
```

Grants are independent: a publisher who should also browse needs a
`catalog.read` grant too.

## Responses

| Situation | Status | Body |
| --- | --- | --- |
| Permitted | the route's normal response | |
| No token where one is required, invalid token, malformed mapped claim | 401 | `{"error":"unauthorized"}` with a `WWW-Authenticate` challenge pointing at `/.well-known/oauth-protected-resource` |
| Valid caller without a permit | 403 | `{"error":"authorization denied or unavailable"}` |
| Policy evaluation failure | 503 | `{"error":"authorization denied or unavailable"}` |
| Admin route with `admin.enabled` off, `/v1/me`, `/v1/entries/{type}/{name}/claims` | 404 | |

Cedar admits a request before the registry is looked up, so a registry name the caller
has no `catalog.read` permit for returns 403 whether or not the registry exists. Callers
cannot use the status to learn which registry names exist. A caller permitted to read any
registry (for example through `resource is Registry::View`) gets 404 `{"error":"not found"}`
for one that doesn't exist. Claims mode returns 404 `{"error":"registry not found"}` in both
cases.

### Differences from claims mode

Cedar mode is new, so these differences break no existing client, but they matter if you
move a client from a claims-mode deployment:

- **Admin error bodies are categories**, not the claims-mode messages. A failed admin request
  returns a short category such as `invalid request` (400), `referenced source not found` (400),
  `source type or location change not allowed` (400), `cannot modify config-created resource`
  (403), `not found` (404), `resource conflict` (409) and `internal server error` (500). For
  example, publishing a version that already exists returns 409 `resource conflict` rather
  than a message naming the server and version.
- **`POST /v1/entries` returns the stored server or skill as published**, without the empty
  `_meta` object claims mode adds to servers. Consumer reads still return `_meta`.
- **Unknown registries return 403** unless the policy permits reads of every registry; see
  above.

Only `/.well-known/oauth-protected-resource` is served without authorization.
Health, readiness, version and metrics stay on the internal port.

## Audit

With audit logging enabled (see [Audit logging](audit.md)), a Cedar decision
is recorded on the request's own events, not as a separate event:

- An allow writes no event of its own. The request's event (`server.list`,
  `source.create`, …) carries the policy revision in
  `metadata.extra.policy_revision` (`sha256:` of the policy).
- A deny of a verified caller is a `registry.request.authorize` refusal with
  reason `policy_denied`, the caller's `subjects`, and the Cedar action and
  resource as its target: `target.type` is the action (for example
  `sources.write`) and `target.id` the resource (for example
  `Registry::Instance::"catalog"`). The first deny for a caller, action and
  resource in a minute is written; a summary counts the rest.
- A deny of an anonymous caller is a `registry.request.authenticate`
  refusal with reason `policy_denied`, and an anonymous caller on an action
  that needs authentication one with reason `missing_token`. Anonymous
  refusals share the budget of 100 lines a minute.
- An evaluation error is the request's event, with outcome `error`. For an
  anonymous caller that event has an anonymous actor, records the server's
  own host as source, and shares the anonymous budget.

A route with no audit event type, such as `/openapi.json`, has no request
event: an allow on it writes no event, and neither does an evaluation error,
for a verified or an anonymous caller. A deny on it is still written as a
refusal, with the Cedar action and resource as its target.

Every event of a verified caller carries `subjects.cedar_principal`, the
opaque principal id the policy evaluated, so an event can be joined to the
decision. The events never contain tokens, claims or policy text. An allowed
anonymous request, such as an anonymous catalog read, writes no event.
`audit.includeRequestData` captures request bodies of allowed requests;
leave it off unless that is acceptable for your audit sink.
