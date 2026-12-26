{{/*
Chart name, release-qualified fullname, and the label sets. Standard Helm idioms.
*/}}
{{- define "map.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{/*
Truncated to 50, not the usual 63: every resource appends a component suffix (the
longest is "-controlplane", 13 chars), and the result must stay within the 63-char
DNS label limit for Service names. 50 + 13 = 63. Helm caps release names at 53, so
a long release name would otherwise render an invalid > 63-char Service name.
*/}}
{{- define "map.fullname" -}}
{{- if .Values.fullnameOverride -}}
{{- .Values.fullnameOverride | trunc 50 | trimSuffix "-" -}}
{{- else -}}
{{- $name := default .Chart.Name .Values.nameOverride -}}
{{- if contains $name .Release.Name -}}
{{- .Release.Name | trunc 50 | trimSuffix "-" -}}
{{- else -}}
{{- printf "%s-%s" .Release.Name $name | trunc 50 | trimSuffix "-" -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{/* The cipher in an external Secret is known only at startup. */}}
{{- define "map.kmsEntrypointSuffix" -}}
{{- if or .Values.existingSecret .Values.gcpKMS.keyName -}}-kms-v2{{- end -}}
{{- end -}}

{{- define "map.chart" -}}
{{- printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{/*
A YAML values file can give Helm a float64 where --set gives it an int64.
Go's integer parsers reject scientific notation. Format only integral floats
so malformed fractions still fail validation. Quote values above 2^53 in the
file to keep the YAML decoder from losing precision.
*/}}
{{- define "map.integerEnvValue" -}}
{{- if and (kindIs "float64" .) (eq . (floor .)) -}}
{{- printf "%.0f" . | quote -}}
{{- else -}}
{{- . | quote -}}
{{- end -}}
{{- end -}}

{{/* Labels shared by every object. */}}
{{- define "map.labels" -}}
helm.sh/chart: {{ include "map.chart" . }}
app.kubernetes.io/name: {{ include "map.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
app.kubernetes.io/part-of: managed-agent-platform
{{- end -}}

{{/*
Per-component selector labels. Call with a dict: (dict "ctx" . "component" "brain").
Selector labels are immutable on a Deployment, so keep this set minimal and stable.
*/}}
{{- define "map.selectorLabels" -}}
app.kubernetes.io/name: {{ include "map.name" .ctx }}
app.kubernetes.io/instance: {{ .ctx.Release.Name }}
app.kubernetes.io/component: {{ .component }}
{{- end -}}

{{/* Name of the Secret every process reads credentials from. */}}
{{- define "map.secretName" -}}
{{- if .Values.existingSecret -}}
{{- .Values.existingSecret -}}
{{- else -}}
{{- include "map.fullname" . -}}
{{- end -}}
{{- end -}}

{{/*
Image reference for a component. Call with (dict "ctx" . "component" "controlplane").
{registry}/{repository}/{component}:{tag}, tag defaulting to the chart appVersion.
*/}}
{{- define "map.image" -}}
{{- $img := .ctx.Values.image -}}
{{- $tag := default .ctx.Chart.AppVersion $img.tag -}}
{{- printf "%s/%s/%s:%s" $img.registry $img.repository .component $tag -}}
{{- end -}}

{{/*
The env entries every process shares: DATABASE_URL and the OTLP wiring. Rendered
inside a container's `env:` list. Call with the root context.
*/}}
{{- define "map.commonEnv" -}}
- name: DATABASE_URL
  valueFrom:
    secretKeyRef:
      name: {{ include "map.secretName" . }}
      key: database-url
{{- $shared := get (.Values.externalDatabase | default dict) "sharedId" }}
{{- if not (kindIs "string" $shared) }}
{{- fail "externalDatabase.sharedId must be a string" }}
{{- end }}
{{- if not .Values.postgresql.enabled }}
- name: DATABASE_HELM_RELEASE
  value: {{ printf "%s/%s" .Release.Namespace .Release.Name | quote }}
{{- if $shared }}
{{- if not (regexMatch "^[a-zA-Z0-9_.-]{1,128}$" $shared) }}
{{- fail "externalDatabase.sharedId must contain 1 to 128 letters, digits, underscores, periods or hyphens" }}
{{- end }}
- name: DATABASE_HELM_SHARED_ID
  value: {{ $shared | quote }}
{{- end }}
{{- else if $shared }}
{{- fail "externalDatabase.sharedId requires postgresql.enabled=false" }}
{{- end }}
{{- if .Values.otlp.endpoint }}
- name: OTEL_EXPORTER_OTLP_ENDPOINT
  value: {{ .Values.otlp.endpoint | quote }}
- name: OTEL_EXPORTER_OTLP_INSECURE
  value: {{ .Values.otlp.insecure | quote }}
{{- end }}
{{- end -}}

{{/*
The BLOB_* env entries for processes that reach object storage (the
controlplane; the executor joined with skills materialization; the brain
joined with plan 21's file-rubric snapshots). Every key is optional: a chart
Secret rendered without blob-* keys — or an existingSecret that never carried
them — deploys the platform without object storage, and the processes serve
with skills (and file-rubric grading) unavailable instead of crash-looping.
*/}}
{{- define "map.blobEnv" -}}
{{- range $var, $key := dict "BLOB_BACKEND" "blob-backend" "BLOB_ENDPOINT" "blob-endpoint" "BLOB_ACCESS_KEY" "blob-access-key" "BLOB_SECRET_KEY" "blob-secret-key" "BLOB_BUCKET" "blob-bucket" "BLOB_REGION" "blob-region" "BLOB_TLS" "blob-tls" "BLOB_BUCKET_PRECREATED" "blob-bucket-precreated" }}
- name: {{ $var }}
  valueFrom:
    secretKeyRef:
      name: {{ include "map.secretName" $ }}
      key: {{ $key }}
      optional: true
{{- end }}
{{- end -}}

{{/*
The SECRETS_ and BAO_ env entries for processes that use the credential cipher
(docs/plan/12_vaults-credentials.md for the controlplane, which encrypts on
write and decrypts for mcp_oauth_validate and for egress substitution at the
gate-config endpoint; plans 25 and 29 for the executor, which decrypts a
repository's sealed token and an MCP dial's vault credential; plan 59 for the
model gateway, which seals and opens vendor keys; the brain holds no cipher,
and the BYOC worker never talks to bao). Every key is optional, exactly like
map.blobEnv: a chart Secret rendered without secrets-* keys — or an
existingSecret that never carried them — deploys without a cipher, and the
control plane and executor serve with vault credential storage unavailable
instead of crash-looping. The model gateway is the exception: it needs the
cipher, so its Deployment refuses to render without one.
*/}}
{{- define "map.secretsEnv" -}}
{{- range $var, $key := dict "SECRETS_BACKEND" "secrets-backend" "BAO_ADDR" "bao-addr" "BAO_TOKEN" "bao-token" "BAO_TRANSIT_KEY" "bao-transit-key" "SECRETS_MASTER_KEY" "secrets-master-key" "SECRETS_KEY_ID" "secrets-key-id" "GCPKMS_KEY_NAME" "gcpkms-key-name" }}
- name: {{ $var }}
  valueFrom:
    secretKeyRef:
      name: {{ include "map.secretName" $ }}
      key: {{ $key }}
      optional: true
{{- end }}
{{- end -}}

{{/*
The credential cipher the release resolves — "openbao", "local", "gcpkms", or
empty for none — in the order secret.yaml validates the options and refuses two
at once. secret.yaml writes it as the secrets-backend key, and the model
gateway's Deployment refuses a release with none, so the two cannot disagree on
what counts as a cipher.
*/}}
{{- define "map.secretsBackend" -}}
{{- if or .Values.openbao.enabled .Values.externalOpenBao.address -}}
openbao
{{- else if .Values.localCipher.masterKey -}}
local
{{- else if .Values.gcpKMS.keyName -}}
gcpkms
{{- end -}}
{{- end -}}

{{/*
The control plane alone talks to the IdP at sign-in.
Each remaining variable is emitted only when set, so the platform's own defaults
(the `roles`/`email`/`name` claim names, the five-algorithm allowlist) come from
the binary rather than being restated here in a second place they could drift.
*/}}
{{- define "map.identityEnv" -}}
{{- $identity := .Values.identity -}}
{{- if $identity.mode }}
- name: IDENTITY_MODE
  value: {{ $identity.mode | quote }}
{{- /* A dict, like map.blobEnv's: the twelve are uniform, and `range` over a map
       is sorted by key, so a given values file always renders the same list. */}}
{{- range $var, $value := dict
      "IDENTITY_OIDC_ISSUER" $identity.oidc.issuer
      "IDENTITY_OIDC_AUDIENCE" $identity.oidc.audience
      "IDENTITY_OIDC_JWKS_URL" $identity.oidc.jwksURL
      "IDENTITY_PROXY_PRESET" $identity.proxy.preset
      "IDENTITY_PROXY_HEADER" $identity.proxy.header
      "IDENTITY_PROXY_ISSUER" $identity.proxy.issuer
      "IDENTITY_PROXY_AUDIENCE" $identity.proxy.audience
      "IDENTITY_PROXY_KEYS_URL" $identity.proxy.keysURL
      "IDENTITY_PROXY_ALGS" $identity.proxy.algs
      "IDENTITY_CLAIM_ROLES" $identity.claims.roles
      "IDENTITY_CLAIM_EMAIL" $identity.claims.email
      "IDENTITY_CLAIM_NAME" $identity.claims.name }}
{{- if $value }}
- name: {{ $var }}
  value: {{ $value | quote }}
{{- end }}
{{- end }}
{{- /* The role map is written as a map — the shape it is — and encoded here into
       the flat `value=role,value=role` the verifier parses, so nobody hand-writes
       an env-var dialect (the same trade sandboxPlacement makes). A YAML map also
       makes a duplicate source value impossible to express, which is the one
       defect the verifier calls out as a silent authority change.

       `,` and `=` are this encoding's separators, so a claim value or a role
       carrying one would render as a DIFFERENT, still-valid map that the verifier
       accepts without complaint. Neither is legal in a role name, and a group name
       containing one cannot be configured through IDENTITY_ROLE_MAP at all, so
       refusing here costs nothing and turns the encoding's one silent failure into
       a render error. Non-strings are refused for the reason the node selector
       refuses them: Helm decodes an unquoted value in a file as float64, which
       renders as something no role name ever is. */}}
{{- $pairs := list }}
{{- range $value, $role := $identity.roleMap }}
{{- if not (kindIs "string" $role) }}
{{- fail (printf "identity.roleMap[%s]: a role must be one of the quoted strings user, developer or admin (legacy viewer means user; got %s)" $value (kindOf $role)) }}
{{- end }}
{{- if or (contains "," $value) (contains "=" $value) (contains "," $role) (contains "=" $role) }}
{{- fail (printf "identity.roleMap[%s]=%s: neither a claim value nor a role may contain ',' or '=' — they separate entries in IDENTITY_ROLE_MAP" $value $role) }}
{{- end }}
{{- $pairs = append $pairs (printf "%s=%s" $value $role) }}
{{- end }}
{{- with $pairs }}
- name: IDENTITY_ROLE_MAP
  value: {{ join "," . | quote }}
{{- end }}
{{- end }}
{{- end -}}

{{/* Validate independently of Secret generation, including existingSecret renders. */}}
{{- define "map.validateConsole" -}}
{{- $console := .Values.console -}}
{{- $identity := .Values.identity -}}
{{- if or (not (kindIs "bool" $console.enabled)) (not (kindIs "bool" .Values.developmentMode)) -}}
{{- fail "console.enabled and developmentMode must be booleans, not quoted strings" -}}
{{- end -}}
{{- if not (has $identity.mode (list "password" "oidc" "trusted_proxy")) -}}
{{- fail "identity.mode must select a login mode: password, oidc or trusted_proxy" -}}
{{- end -}}
{{- if not $console.publicOrigin -}}
{{- fail "a login mode requires console.publicOrigin for native browser sessions" -}}
{{- end -}}
{{- if not $console.enabled -}}
{{- fail "native login requires console.enabled" -}}
{{- end -}}
{{- if and (eq $identity.mode "password") (or (not .Values.developmentMode) (not $console.publicOrigin)) -}}
{{- fail "password mode requires developmentMode=true and console.publicOrigin" -}}
{{- end -}}
{{- with $console.publicOrigin -}}
{{- if not (kindIs "string" .) -}}{{- fail "console.publicOrigin must be a quoted origin string" -}}{{- end -}}
{{- /* Shape checks here; login.ConfigFromEnv remains the canonical host/IP parser. */ -}}
{{- $https := regexMatch "^https://([a-z0-9]([a-z0-9.-]*[a-z0-9])?|\\[[0-9a-f:]+\\])(:[1-9][0-9]{0,4})?$" . -}}
{{- $http := and $.Values.developmentMode (regexMatch "^http://(localhost|127\\.([0-9]{1,3}\\.){2}[0-9]{1,3}|\\[::1\\])(:[1-9][0-9]{0,4})?$" .) -}}
{{- $port := regexFind ":[0-9]+$" . -}}
{{- if or (not (or $https $http)) (and $https (eq $port ":443")) (and $http (eq $port ":80")) (and $port (gt (atoi (trimPrefix ":" $port)) 65535)) -}}
{{- fail "console.publicOrigin must be a canonical HTTPS origin; literal-loopback HTTP requires developmentMode=true" -}}
{{- end -}}
{{- end -}}
{{- if and (eq $identity.mode "oidc") $console.publicOrigin -}}
{{- if or (not $identity.oidc.clientId) (ne $identity.oidc.clientId $identity.oidc.audience) -}}
{{- fail "native OIDC requires identity.oidc.clientId equal to identity.oidc.audience" -}}
{{- end -}}
{{- if not (kindIs "string" $identity.oidc.clientSecret) -}}
{{- fail "identity.oidc.clientSecret must be a quoted string" -}}
{{- end -}}
{{- if and .Values.existingSecret $identity.oidc.clientSecret -}}
{{- fail "existingSecret writes no RP secret: use identity.oidc.clientSecretKey in that Secret, not clientSecret" -}}
{{- end -}}
{{- if and $identity.oidc.clientSecretKey (not .Values.existingSecret) -}}
{{- fail "identity.oidc.clientSecretKey requires existingSecret" -}}
{{- end -}}
{{- if .Values.casdoor.enabled -}}
{{- if or (ne $identity.oidc.clientId .Values.casdoor.console.clientId) (and $identity.oidc.clientSecret (ne $identity.oidc.clientSecret .Values.casdoor.console.clientSecret)) $identity.oidc.clientSecretKey -}}
{{- fail "bundled Casdoor native RP client ID and secret must match casdoor.console; clientSecretKey is not used" -}}
{{- end -}}
{{- if ne (toJson .Values.casdoor.console.redirectURIs) (toJson (list (printf "%s/api/auth/callback" $console.publicOrigin))) -}}
{{- fail "native Casdoor redirectURIs must contain only <console.publicOrigin>/api/auth/callback (control-plane RP)" -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- if and $console.enabled (not (regexMatch "@sha256:[a-f0-9]{64}$" $console.image)) -}}
{{- fail "console.image must be an independent immutable digest reference" -}}
{{- end -}}
{{- if and $console.enabled (not (regexMatch "@sha256:[a-f0-9]{64}$" .Values.appEdge.image)) -}}
{{- fail "appEdge.image must be an immutable digest reference" -}}
{{- end -}}
{{- end -}}

{{/* Session readers share origin/development only, never RP credentials. */}}
{{- define "map.sessionEnv" -}}
{{- if .Values.console.publicOrigin }}
- name: CONSOLE_PUBLIC_ORIGIN
  value: {{ .Values.console.publicOrigin | quote }}
- name: DEVELOPMENT_MODE
  value: {{ .Values.developmentMode | quote }}
{{- end }}
{{- end -}}

{{/* CP alone is the relying party. Bundled Casdoor and CP read one Secret. */}}
{{- define "map.rpEnv" -}}
{{- if .Values.identity.caSecret }}
- name: SSL_CERT_FILE
  value: /etc/identity-ca/ca.crt
{{- end }}
{{- if and (eq .Values.identity.mode "oidc") .Values.console.publicOrigin }}
- name: IDENTITY_OIDC_CLIENT_ID
  value: {{ .Values.identity.oidc.clientId | quote }}
{{- if or .Values.casdoor.enabled .Values.identity.oidc.clientSecret .Values.identity.oidc.clientSecretKey }}
- name: IDENTITY_OIDC_CLIENT_SECRET
  valueFrom:
    secretKeyRef:
      {{- if .Values.casdoor.enabled }}
      name: {{ include "map.fullname" . }}-casdoor-init-data
      key: client-secret
      {{- else }}
      name: {{ include "map.secretName" . }}
      key: {{ default "identity-oidc-client-secret" .Values.identity.oidc.clientSecretKey | quote }}
      {{- end }}
      optional: false
{{- end }}
{{- end }}
{{- end -}}

{{/*
The bundled IdP's external URL: `https://` + the ingress host, and nothing else.

It is one value with two jobs, which is why it is computed in one place. Casdoor
takes it as `origin` — the base of every redirect its login page issues, and the
`iss` claim of every token it mints — and the verifier compares `iss` exactly, so
identity.oidc.issuer has to equal this string byte for byte. The scheme is not a
knob: the platform refuses a plain-HTTP issuer and key set, so an http origin here
would be an IdP this control plane could not be wired to.
*/}}
{{- define "map.casdoorOrigin" -}}
{{- if not .Values.casdoor.ingress.host -}}
{{- fail "casdoor.ingress.host is required when casdoor.enabled: it is the address the browser reaches the IdP on, and Casdoor stamps it into every token as the `iss` claim." -}}
{{- end -}}
{{- printf "https://%s" .Values.casdoor.ingress.host -}}
{{- end -}}

{{/*
The Cloud SQL Auth Proxy sidecar (#269), rendered under the podSpec of each
process that opens the database — the controlplane, the brain, the executor and
the model gateway.
Emits nothing at all unless cloudSQLProxy.enabled. Call with the root context at
the podSpec's own indentation.

A NATIVE sidecar — an initContainer with `restartPolicy: Always` — which is the
shape Google documents for GKE, and here it is load-bearing rather than modern:
each of them opens the database as it starts (store.Open migrates), so an
ordinary container would let them race the proxy and crash-loop until it caught
up. A native sidecar with a startupProbe starts first and is *ready* first, and
is torn down last.

Not `--auto-iam-authn`, which Google's example carries: that selects IAM database
authentication, and the platform authenticates as an ordinary PostgreSQL role
whose password rides the DSN — the role deploy/gcp/dbinit.sql creates, precisely
so it is not a Cloud SQL Admin API user.

The guards live here rather than in secret.yaml, where the chart's other
mutually-exclusive-value refusals live, because everything past that file's
first three refusals sits inside its `if not .Values.existingSecret` block and
is skipped when existingSecret is set — and existingSecret is exactly how the
GCP mode this sidecar exists for is deployed, so a guard written in that block
would never fire for the deployments that need it.
*/}}
{{- define "map.cloudSQLProxy" -}}
{{- if .Values.cloudSQLProxy.enabled }}
{{- if .Values.postgresql.enabled }}
{{- fail "cloudSQLProxy.enabled is incompatible with postgresql.enabled: the bundled Postgres is the database in that mode, and one `database-url` cannot name both it and the proxy's loopback socket. Set postgresql.enabled=false." }}
{{- end }}
{{- if not .Values.cloudSQLProxy.instanceConnectionName }}
{{- fail "cloudSQLProxy.instanceConnectionName is required when cloudSQLProxy.enabled: PROJECT:REGION:INSTANCE, from `terraform output -raw sql_instance_connection_name`." }}
{{- end }}
{{- /* Three colon-separated segments, or four for a legacy domain-scoped
       project (`google.com:project:region:instance`) — and every one of them
       non-empty. That catches most of what a bad substitution produces: a bare
       address (`10.1.2.3`), a bare word, and an empty part (`a::b`, `p:r:`).

       It does NOT catch an address WITH a port. `127.0.0.1:5432:x` is three
       non-empty segments and passes, as does a well-formed name whose project
       or instance is simply wrong. This is a shape filter, and what catches
       the rest is downstream: the application's own startup ping once the DSN
       routes through the proxy, and `cloudSQLProxy.connectionTest` before
       that. Neither is this guard's job.

       Checking the SHAPE and stopping there is deliberate. Google's own rules
       for the three parts are narrower, and encoding them here would refuse a
       valid name the day Google widens one — the proxy is the authority on its
       own argument. */}}
{{- $segments := splitList ":" .Values.cloudSQLProxy.instanceConnectionName }}
{{- $empty := false }}
{{- range $segments }}{{- if eq . "" }}{{- $empty = true }}{{- end }}{{- end }}
{{- if or $empty (lt (len $segments) 3) (gt (len $segments) 4) }}
{{- fail (printf "cloudSQLProxy.instanceConnectionName must be an instance connection name — PROJECT:REGION:INSTANCE, or DOMAIN:PROJECT:REGION:INSTANCE for a domain-scoped project, with no empty part. Not %q. The proxy is given a name, never an address." .Values.cloudSQLProxy.instanceConnectionName) }}
{{- end }}
initContainers:
  - name: cloud-sql-proxy
    image: {{ .Values.cloudSQLProxy.image | quote }}
    restartPolicy: Always
    args:
      - "--structured-logs"
      {{- /* 127.0.0.1 is the proxy's own default address and is not restated as
             a flag, because it is the whole safety argument for the
             `sslmode=disable` this topology asks for: bind it anywhere else and
             the loopback claim stops being true. */}}
      - "--port=5432"
      {{- if .Values.cloudSQLProxy.privateIP }}
      - "--private-ip"
      {{- end }}
      {{- /* Makes the proxy dial the instance before reporting itself up.
             Without it the proxy reports started as soon as its listener is
             bound — measured, not assumed: the same image against an instance
             it cannot even authenticate for still logs "ready for new
             connections" and keeps running, while the same run with this flag
             exits 1.

             What it is NOT is the only thing standing between a wrong instance
             and a green release. Once `database-url` names the proxy's loopback
             socket, the application is its own reachability check: `store.Open`
             pings before serving and the process exits non-zero when that
             fails, so the pods crash-loop and `--atomic` rolls back anyway.
             What the operator gets there is application containers
             failing to reach Postgres, and the work of tracing that back to a
             proxy pointed at an instance that does not exist.

             Where it is genuinely load-bearing is the window where the proxy is
             enabled but the DSN does not route through it yet — the deliberate
             step one of a cutover, where the proxy "runs unused". Nothing
             touches it there, so a wrong connection name stays invisible until
             the DSN moves, possibly days later. This flag makes it prove itself
             immediately.

             Off by default because for a DSN that already routes through the
             proxy it mostly duplicates a check the application performs a
             second later, and moving a failure earlier is a choice a chart
             default should not make for every deployment. #493. */}}
      {{- if .Values.cloudSQLProxy.connectionTest }}
      - "--run-connection-test"
      {{- end }}
      {{- /* The health endpoints are what make the startupProbe below possible;
             they must bind 0.0.0.0 because the kubelet probes the pod's address,
             not its loopback. They serve `/startup`, `/liveness` and
             `/readiness` and nothing else — no database traffic crosses them. */}}
      - "--health-check"
      - "--http-address=0.0.0.0"
      - "--http-port=9801"
      - {{ .Values.cloudSQLProxy.instanceConnectionName | quote }}
    {{- /* A native sidecar without a startupProbe only promises that the
           process was STARTED before the application container, which is not
           the promise that matters — the listener is what the application needs.
           With one, the kubelet holds the application back until `/startup`
           answers 200. */}}
    startupProbe:
      httpGet:
        path: /startup
        port: 9801
      periodSeconds: 1
      failureThreshold: 60
    livenessProbe:
      httpGet:
        path: /liveness
        port: 9801
      periodSeconds: 10
      failureThreshold: 3
    securityContext:
      runAsNonRoot: true
      allowPrivilegeEscalation: false
      capabilities:
        drop: ["ALL"]
    {{- with .Values.cloudSQLProxy.resources }}
    resources:
      {{- toYaml . | nindent 6 }}
    {{- end }}
{{- end }}
{{- end -}}

{{/* imagePullSecrets block, rendered under a podSpec. */}}
{{- define "map.imagePullSecrets" -}}
{{- with .Values.imagePullSecrets }}
imagePullSecrets:
{{- toYaml . | nindent 0 }}
{{- end }}
{{- end -}}

{{/* Use the release identity, including its namespace, even with a fullname override. */}}
{{- define "map.sandboxNamespace" -}}
{{- $name := .Values.sandboxNamespace -}}
{{- if not (kindIs "string" $name) -}}
{{- fail "sandboxNamespace must be a string" -}}
{{- end -}}
{{- $hash := printf "%s/%s" .Release.Namespace .Release.Name | sha256sum | trunc 16 -}}
{{- $managed := printf "map-%s-sandbox-%s" (.Release.Name | replace "." "-" | trunc 32 | trimSuffix "-") $hash -}}
{{- if eq $name "" -}}
{{- $name = $managed -}}
{{- else if eq $name $managed -}}
{{- fail "sandboxNamespace cannot name the Helm-managed namespace. Leave it empty or choose a separate pre-created namespace." -}}
{{- end -}}
{{- if or (gt (len $name) 63) (not (regexMatch "^[a-z0-9]([-a-z0-9]*[a-z0-9])?$" $name)) -}}
{{- fail "sandboxNamespace must be a DNS label of at most 63 characters" -}}
{{- end -}}
{{- if or (eq $name .Release.Namespace) (has $name (list "default" "kube-system" "kube-public" "kube-node-lease")) -}}
{{- fail "sandboxNamespace must be dedicated to this release's sandboxes" -}}
{{- end -}}
{{- $name -}}
{{- end -}}
