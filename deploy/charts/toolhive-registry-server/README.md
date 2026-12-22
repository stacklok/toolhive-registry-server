# ToolHive Registry Server Helm Chart

A Helm chart for deploying the ToolHive Registry Server - the central metadata hub for enterprise MCP governance and discovery

**Homepage:** <https://github.com/stacklok/toolhive-registry-server>

## Source Code

* <https://github.com/stacklok/toolhive-registry-server>

---

## TL;DR

```console
helm upgrade -i toolhive-registry-server oci://ghcr.io/stacklok/toolhive-registry-server/toolhive-registry-server -n toolhive-system --create-namespace
```

Or for a custom values file:

```consoleCustom
helm upgrade -i toolhive-registry-server oci://ghcr.io/stacklok/toolhive-registry-server/toolhive-registry-server -n toolhive-system --create-namespace --values values-custom.yaml
```

## Prerequisites

- Kubernetes 1.25+
- Helm 3.10+ minimum, 3.14+ recommended

## Usage

### Installing from the Chart

Install one of the available versions:

```shell
helm upgrade -i <release_name> oci://ghcr.io/stacklok/toolhive-registry-server/toolhive-registry-server --version=<version> -n toolhive-system --create-namespace
```

> **Tip**: List all releases using `helm list`

### Uninstalling the Chart

To uninstall/delete the `toolhive-registry-server` deployment:

```console
helm uninstall <release_name>
```

The command removes all the Kubernetes components associated with the chart and deletes the release. You will have to delete the namespace manually if you used Helm to create it.

### Internal Port Exposure

The Service exposes `service.internalPort` (default `8081`: `/health`, `/readiness`,
`/version`, and `/metrics` when telemetry is enabled) alongside the public API port.
Unlike the public port, the internal port carries no authentication, no audit logging,
and no rate limiting by design — it is meant for Kubernetes probes and Prometheus
scrapers only.

This does not expose the internal port outside the cluster (the default Service `type`
is `ClusterIP`), but with the default Service type any pod elsewhere in the cluster can
reach it, not just the registry server's own pod. If your cluster does not already treat
all in-cluster workloads as equally trusted, restrict the internal port to your metrics
scraper and probe traffic with a NetworkPolicy, e.g.:

```yaml
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata:
  name: toolhive-registry-server-internal
spec:
  podSelector:
    matchLabels:
      app.kubernetes.io/name: toolhive-registry-server
  policyTypes:
    - Ingress
  ingress:
    - from:
        - namespaceSelector:
            matchLabels:
              kubernetes.io/metadata.name: monitoring
      ports:
        - port: 8081
          protocol: TCP
```

**Non-default `service.type`**: the internal port has no per-port guard, so changing
`service.type` to anything that publishes the Service externally (e.g. `LoadBalancer`,
or `NodePort` reachable from outside the cluster) publishes the unauthenticated internal
port externally too — there is no Ingress in this chart to preempt it. Set
`service.exposeInternalPort: false` if you change `service.type` and don't want that;
Kubernetes probes are unaffected, since kubelet reaches the container's port directly
rather than through the Service.

### Audit logging

The chart turns audit logging on: when `config.audit` is absent, null, or has
no `enabled` key, the rendered `config.yaml` carries `audit.enabled: true`, and
the rest of the block is kept. Set `config.audit.enabled: false` to turn it off.
The default applies after `configOverrides` is merged, so an override can set
`audit.enabled` either way.

While `config.auth.mode` is `anonymous`, the chart default, the server writes
no request events until OAuth is configured. Refusals, such as a 401 on a route
that needs a caller, are still written, bounded by the anonymous budget.

### Config overrides

`config` holds static values. `configOverrides` takes a template string that
the chart renders with `tpl` in its own context, parses as YAML, and deep-merges
over `config`, so a parent chart can derive configuration from its own values.
In a parent chart, `.Values` inside the template is this chart's values, which
include the parent's `global` values:

```yaml
toolhive-registry-server:
  configOverrides: |
    auth:
      oauth:
        realm: {{ .Values.global.example.realm | quote }}
```

Maps merge key by key, so the example sets `auth.oauth.realm` and keeps every
other key under `auth`. A list replaces the list in `config`. `configOverrides`
is one value: setting it in your own values replaces a template a parent chart
sets, so copy the parent's template into yours when you need both. A template
error, or a result that is not a YAML map, fails the render with a message
naming `configOverrides`.

The pods' `toolhive.stacklok.dev/config-hash` annotation hashes the rendered
`config.yaml`, so a change that arrives through `configOverrides` or
`global.postgres` rolls the pods.

### Templated pod values

`extraEnv`, `extraEnvFrom`, `extraVolumes` and `extraVolumeMounts` are rendered
with `tpl` in this chart's context, so a parent chart can derive a Secret or
ConfigMap name, a mount path or a value from its own values, including
`global`. A parent chart that takes the database password's Secret name from a
global value looks like this; quote the template so the values file stays valid YAML:

```yaml
toolhive-registry-server:
  extraEnv:
    - name: THV_REGISTRY_DATABASE_PASSWORD
      valueFrom:
        secretKeyRef:
          name: "{{ .Values.global.postgres.existingSecret }}"
          key: password
```

Values without a `{{` render unchanged. To write a literal `{{`, use
`{{ "{{" }}` inside the value. Inside a double-quoted YAML value that
escape is a syntax error, so wrap the value in single quotes
(`value: '{{ "{{" }} literal'`). The list is rendered as YAML text before `tpl`
runs, so a derived value that contains a quote character can break the quoting
around it; keep derived values to names and paths.

## Values

| Key | Type | Default | Description |
|-----|------|---------|-------------|
| affinity | object | `{}` | Node and pod affinity rules for scheduling Registry Server pods. |
| config | object | `{"auth":{"mode":"anonymous"},"database":{"database":"toolhive_registry","host":"","port":5432,"sslMode":"require","user":"thv_user"},"registries":[{"name":"default","sources":["toolhive"]}],"sources":[{"git":{"branch":"main","path":"pkg/catalog/toolhive/data/registry-upstream.json","repository":"https://github.com/stacklok/toolhive-catalog.git"},"name":"toolhive","syncPolicy":{"interval":"30m"}}]}` | Registry Server application configuration rendered as `config.yaml` in a Kubernetes ConfigMap. Accepts any valid Registry Server configuration field. See [Configuration](https://github.com/stacklok/toolhive-registry-server/blob/main/docs/configuration.md). Supply database passwords through Secret-backed environment variables in `extraEnv`, a PostgreSQL password file, or dynamic authentication. Audit logging is on unless `config.audit.enabled` is `false`: an absent or null `audit` block, or one without `enabled`, renders `enabled: true`. With `auth.mode: anonymous`, the default, the server writes no request events, only refusals. See [Audit logging](#audit-logging). |
| configOverrides | string | `""` | Template string rendered with `tpl` in this chart's context, parsed as YAML and deep-merged over `config` to produce `config.yaml`: maps merge key by key, and a list replaces the list. Lets a parent chart derive configuration from values such as `.Values.global`. It is a single value, so setting it replaces any template a parent chart sets. A template error, or a result that is not a YAML map, fails the render. See [Config overrides](#config-overrides). |
| extraEnv | list | `[]` | Additional environment variables for the Registry Server container. Use `valueFrom.secretKeyRef` to supply passwords from Kubernetes Secrets. The list is rendered with `tpl` in this chart's context, so a parent chart can derive a Secret name or a value from `.Values.global`; write a literal `{{` as `{{ "{{" }}`. |
| extraEnvFrom | list | `[]` | ConfigMap or Secret references whose keys become environment variables in the Registry Server container. Rendered with `tpl`, like `extraEnv`. |
| extraVolumeMounts | list | `[]` | Additional volume mounts for the Registry Server container, referencing volumes declared in `extraVolumes`. Rendered with `tpl`, like `extraEnv`. |
| extraVolumes | list | `[]` | Additional Kubernetes volumes available to the Registry Server pod. Mount them with `extraVolumeMounts` or an init container's `volumeMounts`. Rendered with `tpl`, like `extraEnv`. |
| fullnameOverride | string | `""` | Override the generated name of the Deployment, Service, and related resources. |
| image.pullPolicy | string | `"IfNotPresent"` | Image pull policy for the Registry Server container. |
| image.registryServerUrl | string | `"ghcr.io/stacklok/thv-registry-api:v1.10.0"` | Registry Server container image reference, including the tag or digest. |
| imagePullSecrets | list | `[]` | References to Secrets in the release namespace used to pull private container images. |
| initContainers | list | `[]` | Init container specifications run before the Registry Server container. Each init container defines its own volume mounts and can mount volumes declared in `extraVolumes`, for example to prepare a PostgreSQL password file. |
| livenessProbe | object | `{"httpGet":{"path":"/health","port":"internal-http"},"initialDelaySeconds":30,"periodSeconds":10}` | Kubernetes liveness probe for the Registry Server container. |
| migrationJob.backoffLimit | int | `3` | Number of times Kubernetes retries a failed migration Job before the install or upgrade fails. |
| migrationJob.enabled | bool | `false` | Run database migrations in a Job before each install and upgrade, and start the Registry Server with `config.database.skipMigrations: true` so it applies none. The Job runs `migrate up` with the same `config`, so the migration credentials belong in the `migrationJob` environment and volumes below, and the serving pod needs only the application user's. The Job is a Helm hook that runs before the release's other resources exist: Secrets and ConfigMaps it references must already be in the namespace. The Job creates the schema when `config.database.schema` is set and it is missing. |
| migrationJob.extraEnv | list | `[]` | Environment variables for the migration container only, for example `THV_REGISTRY_DATABASE_MIGRATIONPASSWORD` from a Secret. Rendered with `tpl`, like `extraEnv`. |
| migrationJob.extraEnvFrom | list | `[]` | ConfigMap or Secret references whose keys become environment variables in the migration container. Rendered with `tpl`, like `extraEnv`. |
| migrationJob.extraVolumeMounts | list | `[]` | Volume mounts for the migration container, referencing `migrationJob.extraVolumes`. Rendered with `tpl`, like `extraEnv`. |
| migrationJob.extraVolumes | list | `[]` | Additional volumes for the migration pod, for example a PostgreSQL password file. Rendered with `tpl`, like `extraEnv`. |
| migrationJob.resources | object | `{}` | CPU and memory requests and limits for the migration container. |
| migrationJob.serviceAccountName | string | `""` | Name of an existing ServiceAccount for the migration Job. Leave empty to run the Job as the namespace's `default` ServiceAccount with no API token mounted. Set it when the migration user authenticates through the pod's identity, as with `config.database.dynamicAuth` on AWS RDS IAM. The chart's own ServiceAccount does not exist yet when the pre-install hook runs, so it cannot be used here. |
| nameOverride | string | `""` | Override the chart name used in resource labels and generated names. |
| nodeSelector | object | `{}` | Node labels that Registry Server pods require for scheduling. |
| podAnnotations | object | `{}` | Additional annotations on Registry Server pods. |
| podLabels | object | `{}` | Additional labels on Registry Server pods. |
| podSecurityContext | object | `{}` | Kubernetes security context applied to Registry Server pods. |
| rbac | object | `{"allowedNamespaces":[],"scope":"cluster"}` | Kubernetes role-based access control (RBAC) settings for watching ToolHive resources and Services. |
| rbac.allowedNamespaces | list | `[]` | Namespaces to watch when `rbac.scope` is `namespace`. This list must be nonempty for namespace scope and empty for cluster scope. |
| rbac.scope | string | `"cluster"` | Scope of permissions to watch ToolHive resources and Services. `cluster` creates a ClusterRoleBinding for all namespaces. `namespace` creates a RoleBinding in each namespace listed in `rbac.allowedNamespaces` and restricts the server's watches to those namespaces. |
| readinessProbe | object | `{"httpGet":{"path":"/readiness","port":"internal-http"},"initialDelaySeconds":5,"periodSeconds":5}` | Kubernetes readiness probe for the Registry Server container. |
| replicaCount | int | `1` | Number of Registry Server pod replicas. |
| resources | object | `{"limits":{"cpu":"500m","memory":"512Mi"},"requests":{"cpu":"100m","memory":"128Mi"}}` | CPU and memory requests and limits for the Registry Server container. |
| securityContext | object | `{"allowPrivilegeEscalation":false,"capabilities":{"drop":["ALL"]},"readOnlyRootFilesystem":true,"runAsNonRoot":true,"runAsUser":65535,"seccompProfile":{"type":"RuntimeDefault"}}` | Kubernetes security context applied to the Registry Server container. |
| service.annotations | object | `{}` | Annotations on the Registry Server Service. |
| service.exposeInternalPort | bool | `true` | Publish the internal listener through the Service. This listener serves health checks and metrics without authentication, audit logging, or rate limiting. Set to false to omit it from the Service; Kubernetes probes still reach the container directly. With an externally accessible Service type, enabling this setting also exposes the internal listener externally. |
| service.internalPort | int | `8081` | Service port forwarding to the internal listener on container port 8081. Applies when `service.exposeInternalPort` is true. Changing this value changes the Service port; the container port stays at 8081 with the default listener settings. |
| service.port | int | `8080` | Service port for the Registry Server API, forwarding to container port 8080. |
| service.type | string | `"ClusterIP"` | Kubernetes Service type. External Service types also expose the internal port when `service.exposeInternalPort` is true. |
| serviceAccount.annotations | object | `{}` | Annotations on the ServiceAccount created by this chart. |
| serviceAccount.create | bool | `true` | Create the ServiceAccount named by `serviceAccount.name`. Set to false to use an existing ServiceAccount. |
| serviceAccount.name | string | `"toolhive-registry-server"` | ServiceAccount name used by the pods and RBAC bindings. When `serviceAccount.create` is false, this account must already exist in the release namespace. |
| tolerations | list | `[]` | Tolerations that allow Registry Server pods to be scheduled on tainted nodes. |
