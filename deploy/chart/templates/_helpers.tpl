{{- define "uzi.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{- define "uzi.fullname" -}}
{{- if .Values.fullnameOverride -}}
{{- .Values.fullnameOverride | trunc 63 | trimSuffix "-" -}}
{{- else -}}
{{- include "uzi.name" . | trunc 63 | trimSuffix "-" -}}
{{- end -}}
{{- end -}}

{{- define "uzi.labels" -}}
app.kubernetes.io/name: {{ include "uzi.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- if .Chart.AppVersion }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
{{- end }}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
{{- end -}}

{{- /*
  workloadLabels / workloadAnnotations: the operator's extra metadata for every
  Deployment and StatefulSet the chart renders (values.yaml). Each renders the bare
  map, or nothing when unset. A label may not replace one the chart sets: those keys
  feed selectors and NetworkPolicies, so a collision fails the render.
*/ -}}
{{- define "uzi.workloadLabels" -}}
{{- $extra := .Values.workloadLabels | default dict -}}
{{- $owned := include "uzi.labels" . | fromYaml -}}
{{- range $k, $v := $extra -}}
{{- if or (hasKey $owned $k) (eq $k "app.kubernetes.io/component") (hasPrefix "uzi.dev/" $k) -}}
{{- fail (printf "workloadLabels: %q is set by the chart and cannot be overridden" $k) -}}
{{- end -}}
{{- if not (kindIs "string" $v) -}}
{{- fail (printf "workloadLabels: %q must be a string (quote it)" $k) -}}
{{- end -}}
{{- end -}}
{{- with $extra }}{{ toYaml . }}{{ end -}}
{{- end -}}

{{- define "uzi.workloadAnnotations" -}}
{{- range $k, $v := .Values.workloadAnnotations | default dict -}}
{{- if hasPrefix "uzi.dev/" $k -}}
{{- fail (printf "workloadAnnotations: %q uses the reserved uzi.dev/ prefix" $k) -}}
{{- end -}}
{{- if not (kindIs "string" $v) -}}
{{- fail (printf "workloadAnnotations: %q must be a string (quote it)" $k) -}}
{{- end -}}
{{- end -}}
{{- with .Values.workloadAnnotations -}}
annotations:
  {{- toYaml . | nindent 2 }}
{{- end -}}
{{- end -}}

{{- define "uzi.selectorLabels" -}}
app.kubernetes.io/name: {{ include "uzi.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end -}}

{{- /*
  Database backend selection (database.mode: simple | cnpg | external).
  All three converge on ONE seam: the api reads DATABASE_URL from a Secret via the
  two helpers below, so api-deployment.yaml is identical across modes and only the
  Secret's producer changes.
    simple   -> the chart's own <fullname>-postgres Secret, key `uri`
    cnpg     -> the CNPG-generated api.database.secretName, key api.database.secretKey
    external -> the user-supplied api.database.secretName / secretKey
*/ -}}
{{- define "uzi.database.simple.name" -}}
{{- printf "%s-postgres" (include "uzi.fullname" .) -}}
{{- end -}}

{{- define "uzi.database.secretName" -}}
{{- if eq .Values.database.mode "simple" -}}
{{- include "uzi.database.simple.name" . -}}
{{- else -}}
{{- .Values.api.database.secretName -}}
{{- end -}}
{{- end -}}

{{- define "uzi.database.secretKey" -}}
{{- if eq .Values.database.mode "simple" -}}uri{{- else -}}{{ .Values.api.database.secretKey }}{{- end -}}
{{- end -}}

{{- /*
  uzi.database.simple.password: the bundled-postgres password. Explicit override wins;
  otherwise reuse the value already stored in the applied Secret (a bare `helm upgrade`
  never rotates it); otherwise generate a fresh URL-safe 32-char password. NOTE: lookup
  returns empty under `helm template` / server-side dry-run, which is fine — the simple
  mode is for `helm install` (the CNPG path serves the ArgoCD/GitOps installs).
*/ -}}
{{- define "uzi.database.simple.password" -}}
{{- if .Values.database.simple.password -}}
{{- .Values.database.simple.password -}}
{{- else -}}
{{- $existing := lookup "v1" "Secret" .Release.Namespace (include "uzi.database.simple.name" .) -}}
{{- if and $existing (hasKey ($existing.data | default dict) "POSTGRES_PASSWORD") -}}
{{- index $existing.data "POSTGRES_PASSWORD" | b64dec -}}
{{- else -}}
{{- randAlphaNum 32 -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{- /*
  uzi.validateDatabaseMode: fail fast on an invalid mode or a mode/postgres.enabled
  mismatch. Require an explicit CNPG image and reject catalog paths so the
  subchart cannot select the operand's major from a new chart default.
*/ -}}
{{- define "uzi.validateDatabaseMode" -}}
{{- $m := .Values.database.mode -}}
{{- if not (has $m (list "simple" "cnpg" "external")) -}}
{{- fail (printf "database.mode must be one of simple|cnpg|external, got %q" $m) -}}
{{- end -}}
{{- if and (eq $m "simple") .Values.postgres.enabled -}}
{{- fail "database.mode: simple bundles a plain Postgres, but postgres.enabled is true (that is the CNPG operator path). Set postgres.enabled: false, or use database.mode: cnpg." -}}
{{- end -}}
{{- if eq $m "cnpg" -}}
{{- if not .Values.postgres.enabled -}}
{{- fail "database.mode: cnpg needs the CloudNativePG subchart. Set postgres.enabled: true." -}}
{{- end -}}
{{- $cluster := .Values.postgres.cluster -}}
{{- $catalogRef := $cluster.imageCatalogRef | default dict -}}
{{- $generatedCatalog := .Values.postgres.imageCatalog | default dict -}}
{{- if or $catalogRef.name (and $generatedCatalog.create $generatedCatalog.images) -}}
{{- fail "database.mode: cnpg: image catalogs are not supported in uzi's CNPG mode. Remove the catalog configuration and set postgres.cluster.imageName. See https://github.com/vtmocanu/uzi/blob/main/docs/vps-deployment.md#cloudnativepg." -}}
{{- end -}}
{{- if not (trim (default "" $cluster.imageName)) -}}
{{- fail "database.mode: cnpg requires an explicit image: set postgres.cluster.imageName. For an existing cluster, pin its current image before upgrading the chart. See https://github.com/vtmocanu/uzi/blob/main/docs/vps-deployment.md#cloudnativepg." -}}
{{- end -}}
{{- end -}}
{{- if and (eq $m "external") .Values.postgres.enabled -}}
{{- fail "database.mode: external expects an out-of-chart DB via api.database.secretName. Set postgres.enabled: false." -}}
{{- end -}}
{{- end -}}

{{- /*
  uzi.validateCommandSandbox: fail fast on an unrecognized workers.codex.commandSandbox
  (PRD #1493 M4). The controller and the worker both parse it as a strict allow-list
  (off|required|best-effort) and refuse to boot on anything else, so this catches a typo at
  `helm template` time — where the message can name the fix — rather than as a controller
  CrashLoop after deploy. Called unconditionally from api-deployment.yaml alongside
  uzi.validateDatabaseMode, so it fires even with workers disabled; renders nothing on a
  valid value, so a good install is byte-unchanged.
*/ -}}
{{- define "uzi.validateCommandSandbox" -}}
{{- $s := .Values.workers.codex.commandSandbox | toString -}}
{{- if not (has $s (list "off" "required" "best-effort")) -}}
{{- fail (printf "workers.codex.commandSandbox must be one of off|required|best-effort (quote \"off\": bare off is YAML false), got %q" $s) -}}
{{- end -}}
{{- end -}}

{{- /*
  uzi.validateSecretMountPath (issue #1761): workers.secretMountPath is empty (the
  /run/secrets default) or ONE lower-case directory directly under /run, the same rule
  the controller enforces at boot (kube.ValidateSecretMountPath, which also refuses an
  overlap with another worker mount). With openshift.enabled the default is refused:
  CRI-O shadows a volume at /run/secrets, so every hosted worker would crash-loop on a
  missing token. Renders nothing for a valid value.
*/ -}}
{{- define "uzi.validateSecretMountPath" -}}
{{- $p := .Values.workers.secretMountPath | default "" -}}
{{- if and $p (ne $p "/run/secrets") (not (regexMatch "^/run/[a-z0-9][a-z0-9._-]*$" $p)) -}}
{{- fail (printf "workers.secretMountPath must be a single lower-case directory directly under /run (for example /run/uzi-secrets), got %q" $p) -}}
{{- end -}}
{{- /* A relocated Secret needs a worker image whose guardrails know the new directory
  (issue #1761): an older image still starts (it reads UZI_WORKER_TOKEN_FILE) but screens
  only /run/secrets/. Keep MIN in lockstep with kube.MinRelocatableMountWorkerTag; the
  controller refuses the same pairing at boot. A non-semver tag cannot be compared and is
  refused unless workers.secretMountPathAllowUnversionedImage says the image carries it. */ -}}
{{- if and $p (ne $p "/run/secrets") .Values.workers.enabled -}}
{{- $min := "0.85.0-rc.2" -}}
{{- $tag := toString (.Values.workers.image.tag | default "") -}}
{{- if regexMatch "^v?(0|[1-9][0-9]*)\\.(0|[1-9][0-9]*)\\.(0|[1-9][0-9]*)(-[0-9A-Za-z.-]+)?(\\+[0-9A-Za-z.-]+)?$" $tag -}}
{{- if lt ((semver $tag).Compare (semver $min)) 0 -}}
{{- fail (printf "workers.secretMountPath %q needs a worker image >= %s (its guardrails must know the relocated Secret directory), but workers.image.tag is %q" $p $min $tag) -}}
{{- end -}}
{{- else if not .Values.workers.secretMountPathAllowUnversionedImage -}}
{{- fail (printf "workers.secretMountPath %q needs a worker image >= %s, but workers.image.tag %q is not a semver version; set workers.secretMountPathAllowUnversionedImage=true only if that image carries the relocated-Secret support" $p $min $tag) -}}
{{- end -}}
{{- end -}}
{{- if and .Values.workers.enabled .Values.openshift.enabled (or (not $p) (eq $p "/run/secrets")) -}}
{{- fail "openshift.enabled requires workers.secretMountPath (for example /run/uzi-secrets): CRI-O on OpenShift shadows a volume mounted at /run/secrets, so hosted workers would find no join token. The worker image must carry the matching change; see docs/openshift.md." -}}
{{- end -}}
{{- end -}}

{{- /*
  uzi.apiServiceName: the in-cluster name of the api Service. LOAD-BEARING: the web
  nginx reverse-proxies `/api/*` to this exact name (same-origin, no CORS), so it
  MUST resolve to the api pods in the release namespace. Defaults to "api" (what the
  compose service is called), overridable via api.service.name.
*/ -}}
{{- define "uzi.apiServiceName" -}}
{{- default "api" .Values.api.service.name -}}
{{- end -}}

{{- /*
  uzi.apiTLSSecretName: the Secret holding the api's TLS pair (PRD #58 Decision 4).
  Written by the cert-manager Certificate, mounted by the api (tls.crt + tls.key)
  and — by ca.crt alone — by everything that dials the api's TLS listener. Defaults
  to <fullname>-api-tls; api.tls.secretName points it at a pre-created Secret when
  cert-manager is not doing the issuing.
*/ -}}
{{- define "uzi.apiTLSSecretName" -}}
{{- if .Values.api.tls.secretName -}}
{{- .Values.api.tls.secretName -}}
{{- else if .Values.api.tls.certManager.enabled -}}
{{- printf "%s-api-tls" (include "uzi.fullname" .) -}}
{{- else -}}
{{- /*
  cert-manager off AND no secretName: nothing creates the Secret, so defaulting the
  name would render a pod mounting a Secret that does not exist — it templates fine,
  installs fine, and then hangs in ContainerCreating with nothing saying why. Fail at
  TEMPLATE time instead, where the message can name the fix.
*/ -}}
{{- required "api.tls.secretName is required when api.tls.certManager.enabled is false: with cert-manager off the chart creates no Certificate, so you must point this at a PRE-CREATED Secret holding tls.crt + tls.key (and ca.crt for the clients). Otherwise the api pod mounts a Secret nobody creates and hangs in ContainerCreating." .Values.api.tls.secretName -}}
{{- end -}}
{{- end -}}

{{- /*
  uzi.apiTLSDir: where the api's TLS pair is mounted. The api reads PATHS
  (API_TLS_CERT/API_TLS_KEY), never the material, so this is the one place the
  layout is decided.
*/ -}}
{{- define "uzi.apiTLSDir" -}}
/etc/uzi/tls
{{- end -}}

{{- /*
  uzi.workerAPIPort: the api port the CONTROLLER and the HOSTED WORKERS dial
  (PRD #58). They reach the api directly, with no nginx in the path, and a claim
  response carries the user's DECRYPTED forge PAT and Anthropic token — so once
  api.tls.enabled is on, that is the TLS listener and nothing else.

  IT REFUSES TO RENDER 8080 FOR HOSTED WORKERS, and that is the whole point of the
  guard below. This helper is only ever reached when workers.enabled, and the two
  flags have no coupling: they are separate values blocks, and M6's job is to flip
  workers.enabled on a cluster where api.tls.enabled defaults false. That
  combination WORKS PERFECTLY AND IS SILENTLY INSECURE — no error, no failed probe,
  nothing to notice — because port 8080 serves the FULL router with NO stripXFF
  (cmd/server/main.go puts both layers on the TLS listener only). A worker admitted
  there gets back /api/auth/* and /api/admin/*, and its pod IP sits inside the
  cluster's TRUSTED_PROXIES (the pod CIDR), so it can forge X-Forwarded-For and
  defeat the login rate limit — the exact bypass measured at 12x401/zero-429s. It
  also contradicts Decision 5(a) verbatim ("to the TLS port only") and puts the
  decrypted PAT on the pod network in the clear, which is Decision 4's whole reason
  for existing.

  Prose in values.yaml cannot hold this: "turn it on together with hosting" is
  guidance, and guidance is true by bookkeeping rather than by construction — the
  same failure mode this PRD already rejected twice (narrowing TRUSTED_PROXIES, and
  the CIDR-vs-FQDN allowlist). So it is a template error instead.

  There is NO legitimate k8s configuration that wants plaintext here: a cluster
  without cert-manager still sets api.tls.enabled: true and supplies a pre-created
  api.tls.secretName. "TLS off + hosted workers on" is only ever a mistake — except
  on KinD, which has no cert-manager at all and is a TEST target, never a deploy
  one. That deviation gets an explicit opt-in (workers.allowPlaintextAPI) rather
  than a silent default, so it is visible in the values file that chose it.
*/ -}}
{{- define "uzi.workerAPIPort" -}}
{{- if .Values.api.tls.enabled -}}
{{- .Values.api.tls.port -}}
{{- else if .Values.workers.allowPlaintextAPI -}}
8080
{{- else -}}
{{- fail "workers.enabled is true but api.tls.enabled is false: hosted workers would be admitted to the api's PLAINTEXT port 8080, which serves the full router (including /api/auth/* and /api/admin/*) and does NOT strip X-Forwarded-For. A worker pod's IP is inside TRUSTED_PROXIES, so it could forge its rate-limit key and defeat the login brute-force control, and its claim traffic — carrying the user's decrypted forge PAT and Anthropic token — would cross the pod network in the clear. Set api.tls.enabled: true (with api.tls.secretName if you have no cert-manager). If you genuinely intend plaintext — a throwaway test cluster, never a deployment — set workers.allowPlaintextAPI: true to say so out loud." -}}
{{- end -}}
{{- end -}}

{{- /*
  uzi.apiInClusterURL: the base URL the CONTROLLER and the HOSTED WORKERS dial
  (PRD #58 M6). Always the FQDN, and always the RELEASE namespace.

  Both halves are the easy things to get wrong, and both fail obscurely:
    * a SHORT name (api:8443) resolves for the controller (same namespace) and NOT
      for a worker (another namespace) — so it would work in every render you look
      at and break only the pods you cannot see;
    * the WORKER's namespace in the name would be a name the certificate never
      carried (api-certificate.yaml templates its SANs off .Release.Namespace), so
      it fails as an opaque TLS verification error rather than a DNS one.
  One helper for both clients means there is one thing to get right.

  The scheme follows api.tls.enabled, and the port comes from uzi.workerAPIPort —
  so the plaintext guard above governs this URL too, and http is only ever
  reachable through the explicit workers.allowPlaintextAPI opt-in.
*/ -}}
{{- define "uzi.apiInClusterURL" -}}
{{- $scheme := ternary "https" "http" .Values.api.tls.enabled -}}
{{- printf "%s://%s.%s.svc.%s:%v" $scheme (include "uzi.apiServiceName" .) .Release.Namespace .Values.api.tls.clusterDomain (include "uzi.workerAPIPort" .) -}}
{{- end -}}

{{- /*
  Where the controller's own two mounted files live. It reads PATHS
  (UZI_CONTROLLER_TOKEN_FILE / UZI_API_CA_FILE) and never takes either as an env
  var, so these are the one place the layout is decided.

  The token is file-mounted rather than env-injected on purpose: an env-borne
  secret is readable through /proc/<pid>/environ, the leak class
  docs/proc-hardening.md closed for the worker. The controller's config has no
  env fallback to be tempted by.
*/ -}}
{{- define "uzi.controllerTokenDir" -}}
/etc/uzi/controller
{{- end -}}

{{- define "uzi.controllerCADir" -}}
/etc/uzi/ca
{{- end -}}

{{- define "uzi.controllerWorkerExtraCADir" -}}
/etc/uzi/worker-extra-ca
{{- end -}}

{{- /*
  uzi.workerExtraCAConfigMap: the ConfigMap holding workers.extraCA, or empty when no
  extra CA is configured. Inline pem wins a chart-owned name; both set is refused.
*/ -}}
{{- define "uzi.workerExtraCAConfigMap" -}}
{{- $ca := .Values.workers.extraCA | default dict -}}
{{- $cm := $ca.configMap | default dict -}}
{{- if and $ca.pem $cm.name -}}
{{- fail "workers.extraCA: set pem OR configMap.name, not both" -}}
{{- end -}}
{{- if and (or $ca.pem $cm.name) (not .Values.api.tls.enabled) -}}
{{- fail "workers.extraCA needs api.tls.enabled: the extra CA rides the bundle workers verify the api with" -}}
{{- end -}}
{{- if $ca.pem -}}
{{- printf "%s-worker-extra-ca" (include "uzi.fullname" .) -}}
{{- else if $cm.name -}}
{{- $cm.name -}}
{{- end -}}
{{- end -}}

{{- define "uzi.controllerFetcherCADir" -}}
/etc/uzi/fetcher-ca
{{- end -}}

{{- /*
  uzi.apiHostingEnabled: whether the API turns its hosted-worker surface on
  (WORKER_HOSTING_ENABLED — the provision endpoints, the quota setting, the UI's
  provision card). Non-empty = true, per Helm's truthiness.

  It follows the CONTROLLER, not workers.enabled, and that is the whole point of the
  helper. `workers.enabled` alone means the envelope exists; without a controller
  nothing materializes a pod, so hosting-on would let users provision workers that
  never appear — a row pending until its token expires, surfacing only as a worker
  that never comes online (Decision 10), with the cause invisible.

  The api and the controller therefore switch on together, from one place.
*/ -}}
{{- define "uzi.apiHostingEnabled" -}}
{{- if and .Values.workers.enabled .Values.workers.controller.enabled -}}
true
{{- end -}}
{{- end -}}

{{- /*
  uzi.workerDinDImage: the pinned DinD sidecar image, SELECTED by posture (PRD #89
  OQ-A hybrid). workers.docker.image (an explicit override) wins; otherwise
  rootlessImage when workers.docker.rootless, else nonRootlessImage. The coherence
  fail-guard in worker-invariants.yaml rejects a posture/image mismatch, so every
  caller can treat the result as coherent with workers.docker.rootless.

  This is the single definition of the selection; controller-deployment.yaml passes it
  as UZI_WORKER_DIND_IMAGE and worker-invariants.yaml validates it, so the two never drift.
*/ -}}
{{- define "uzi.workerDinDImage" -}}
{{- $d := .Values.workers.docker -}}
{{- if $d.image -}}
{{- $d.image -}}
{{- else if $d.rootless -}}
{{- $d.rootlessImage -}}
{{- else -}}
{{- $d.nonRootlessImage -}}
{{- end -}}
{{- end -}}

{{- /*
  uzi.quantityBytes: a Kubernetes resource quantity ("20Gi", "512Mi", "10G") as a
  number of bytes, so two of them can be COMPARED. Helm has no quantity type and
  sprig has no parser for one, and the strings cannot be compared directly: "20Gi" >
  "800Gi" lexically, and "20Gi" vs "20000M" is a real inequality no string compare
  finds. Callers wrap it in `float64` (it returns a rendered string) and use `gt`/`lt`.

  🔴 IT FAILS CLOSED, AND THAT IS THE WHOLE REASON IT IS A HELPER RATHER THAN THREE
  LINES AT THE CALL SITE. The obvious version of this — regex the digits, look the
  suffix up in a table, multiply — returns 0 for anything it does not understand,
  because a missing dict key multiplies to zero. Measured while writing it: "20GB"
  (a plausible typo for 20G) rendered as 0, silently. A guard built on that would let
  every malformed quantity through as "smaller than everything", i.e. it would pass
  precisely the misconfigurations it exists to catch, and it would look like it was
  working. Both the digits and the suffix are therefore checked explicitly and a
  failure is a `fail`, not a fallback.

  Binary suffixes are powers of 1024 and decimal ones powers of 1000, per the
  Kubernetes quantity spec. Exponent notation ("2e3") is NOT supported — the API
  accepts it, nothing in this chart writes it, and a silent misparse is worse than a
  refusal.

  🔴 `m` (milli) IS DELIBERATELY ABSENT FROM THE TABLE, and it is the one omission that
  is a safety fix rather than a simplification. It was here "for completeness". Every
  other wrong-case suffix fails closed — `gi`, `ki`, `mi`, `ti`, `pi`, `K`, `g`, `t`,
  `p` are all rejected naming the mistake — but `20M` and `20m` BOTH parsed, and they
  differ by 10⁹: `20M` is 2e+07 bytes while `20m` is **0.02 bytes**. A single-keystroke
  slip on a storage value therefore produced a number so small that no ceiling check
  could ever fire on it, silently. Storage quantities are never expressed in milli-
  units, so dropping `m` costs nothing real and converts the tenth typo into the same
  loud failure as the other nine. If a caller ever genuinely needs milli-units, add it
  back for THAT caller, not to this shared helper.

  AND NOTE WHAT A CALLER CAN AND CANNOT BUILD ON THIS: it supports a CEILING check
  ("is X larger than the max?") and structurally cannot support a FLOOR one. A value
  that is absurdly small is, to every `gt` comparison here, simply "not too big" — so
  a nonsense-but-tiny quantity passes every guard written on top of this helper. That
  is the direction dropping `m` closes off at the parse step, because no guard above
  could have closed it.
*/ -}}
{{- define "uzi.quantityBytes" -}}
{{- $q := . | toString | trim -}}
{{- $num := regexFind "^[0-9]+(\\.[0-9]+)?" $q -}}
{{- if eq $num "" -}}
{{- fail (printf "uzi.quantityBytes: %q is not a Kubernetes resource quantity (expected a number optionally followed by Ki/Mi/Gi/Ti/Pi or k/M/G/T/P, e.g. \"20Gi\")" $q) -}}
{{- end -}}
{{- $suffix := trimPrefix $num $q -}}
{{- $factors := dict "" 1.0 "k" 1e3 "M" 1e6 "G" 1e9 "T" 1e12 "P" 1e15 "Ki" 1024.0 "Mi" 1048576.0 "Gi" 1073741824.0 "Ti" 1099511627776.0 "Pi" 1125899906842624.0 -}}
{{- if not (hasKey $factors $suffix) -}}
{{- fail (printf "uzi.quantityBytes: %q in %q is not a valid quantity suffix (expected one of Ki/Mi/Gi/Ti/Pi, k/M/G/T/P, or none — note the unit is case-sensitive, so \"Gi\" not \"gi\" and \"G\" not \"GB\")" $suffix $q) -}}
{{- end -}}
{{- mulf (float64 $num) (get $factors $suffix) -}}
{{- end -}}

{{- /*
  uzi.quantityBytesOrEmpty (issue #4910): the NON-FAILING sibling of uzi.quantityBytes. A
  Kubernetes resource quantity as a whole number of bytes, rounded UP and capped at 2^62
  (4611686018427387904), printed as a base-10 integer. A quantity it does not understand
  yields the EMPTY string and never fails the render. The caller reads empty as "no value"
  and omits whatever it was deriving; uzi.quantityBytes, which fails the render, and its
  callers are untouched. Argument: a string, an int64 (--set) or a float64 (a YAML number,
  formatted with %v, which prints 1073741824 as 1.073741824e+09, an accepted exponent form).

  THE GRAMMAR IS FROZEN at exactly this; anything else returns empty:
    - a decimal number, digits with an optional fractional part ("1", "1.5"); no sign, no
      ".5", no "5.", no surrounding whitespace;
    - optionally followed by ONE of: a binary suffix Ki Mi Gi Ti Pi Ei; a decimal suffix
      n u m k M G T P E; or a decimal exponent e/E with an optional sign and an integer
      exponent in [-9, 18] ("1e9", "1E-3", "1e+3").
  A spelling Kubernetes accepts but this does not (".5Gi", "1e19", "1e-10") therefore gets
  no derived value; a spelling Kubernetes refuses ("1GiB", "1gi") gets none either.

  Method: exact, no floats. The value is D x 10^p x 2^(10k), D the mantissa digits with the
  decimal point removed and leading zeros dropped, p the decimal suffix or exponent minus
  the fraction digit count, k the binary suffix's power (Ki=1 ... Ei=6).
    1. The exponent is range-checked from its text BEFORE any use, so "1e999" is refused
       by its length and nothing is ever repeated, looped or padded by it.
    2. A binary suffix multiplies D by 1024, k (at most 6) times, as a digit string via
       uzi.decMul1024, so nothing is multiplied as an int64.
    3. p >= 0 appends p (at most 18) zeros to D. p < 0 keeps the leading len(D)+p digits
       and rounds UP when any discarded digit is nonzero.
    4. The integer part is compared with 2^62 as a string once it has 19 digits, and is
       treated as capped when it has more, so atoi only ever sees a value below 2^62.
  The only loops are the at most 6 uzi.decMul1024 calls, itself linear in the digits.
  scripts/assert-api-memory-render.sh asserts exact values for every form above.
*/ -}}
{{- define "uzi.quantityBytesOrEmpty" -}}
{{- $raw := printf "%v" . -}}
{{- if regexMatch "^[0-9]+([.][0-9]+)?(Ki|Mi|Gi|Ti|Pi|Ei|n|u|m|k|M|G|T|P|E|[eE][+-]?[0-9]+)?$" $raw -}}
{{- $mant := regexFind "^[0-9]+([.][0-9]+)?" $raw -}}
{{- $suffix := trimPrefix $mant $raw -}}
{{- $parts := splitList "." $mant -}}
{{- $fpart := "" -}}
{{- if gt (len $parts) 1 -}}
{{- $fpart = index $parts 1 -}}
{{- end -}}
{{- $bin := dict "Ki" 1 "Mi" 2 "Gi" 3 "Ti" 4 "Pi" 5 "Ei" 6 -}}
{{- $si := dict "n" -9 "u" -6 "m" -3 "" 0 "k" 3 "M" 6 "G" 9 "T" 12 "P" 15 "E" 18 -}}
{{- $k := 0 -}}
{{- $shift := 0 -}}
{{- $inRange := true -}}
{{- if hasKey $bin $suffix -}}
{{- $k = int (get $bin $suffix) -}}
{{- else if hasKey $si $suffix -}}
{{- $shift = int (get $si $suffix) -}}
{{- else -}}
{{- $ed := regexReplaceAll "^0+" (regexFind "[0-9]+$" $suffix) "" -}}
{{- if gt (len $ed) 2 -}}
{{- $inRange = false -}}
{{- else -}}
{{- $ev := int (atoi (default "0" $ed)) -}}
{{- if contains "-" $suffix -}}
{{- $ev = int (sub 0 $ev) -}}
{{- end -}}
{{- if or (lt $ev -9) (gt $ev 18) -}}
{{- $inRange = false -}}
{{- else -}}
{{- $shift = $ev -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- if $inRange -}}
{{- $d := regexReplaceAll "^0+" (printf "%s%s" (index $parts 0) $fpart) "" -}}
{{- $z := "" -}}
{{- $up := 0 -}}
{{- if $d -}}
{{- range $i := until $k -}}
{{- $d = include "uzi.decMul1024" $d -}}
{{- end -}}
{{- $p := int (sub $shift (len $fpart)) -}}
{{- if ge $p 0 -}}
{{- $z = printf "%s%s" $d (repeat $p "0") -}}
{{- else -}}
{{- $cut := int (add (len $d) $p) -}}
{{- if gt $cut 0 -}}
{{- $z = substr 0 $cut $d -}}
{{- if regexMatch "[1-9]" (substr $cut (len $d) $d) -}}
{{- $up = 1 -}}
{{- end -}}
{{- else -}}
{{- $up = 1 -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- $capStr := "4611686018427387904" -}}
{{- $z = regexReplaceAll "^0+" $z "" -}}
{{- if or (gt (len $z) 19) (and (eq (len $z) 19) (ge $z $capStr)) -}}
{{- $capStr -}}
{{- else -}}
{{- $base := 0 -}}
{{- if $z -}}
{{- $base = atoi $z -}}
{{- end -}}
{{- add $base $up -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{- /*
  uzi.validateBaseURLEntry: the ONE shape check for an allowlist base URL entry
  (forge.allowedBaseURLs, issueTracker.allowedBaseURLs). It only ever fails; it renders
  nothing, so include it as `{{- include "uzi.validateBaseURLEntry" (dict ...) -}}`.
  Args (dict): "key" (the values key, for the message), "pos" (1-based entry position),
  "entry" (the raw value), "rejectSeparators" (bool: also refuse a comma or whitespace,
  for lists that are joined with "," into one env var).

  NO fail message prints the entry or any part of it: an entry can carry credentials
  (https://user:pw@host, ?private_token=...) and a render error ends up in CI logs and
  Argo UI. Messages are "<key> entry <pos>: <reason>".

  Every check runs on the RAW string, before any urlParse: sprig's urlParse aborts the
  render with the raw text on malformed input, and reports empty userinfo for "https://@h"
  and empty query/fragment for a bare "?" / "#", so URL-parsed fields cannot be trusted
  to catch those. Order matters: userinfo, separators, query, fragment, path, shape.
  An entry that passes the final anchored regex is made only of: https scheme, a host of
  [A-Za-z0-9._-] or a bracketed run of [0-9A-Fa-f:.], an optional numeric port, an
  optional trailing slash. A bracketed host is only SHAPE-checked: https://[:::] or
  https://[1] pass, so a passing entry is not guaranteed to be a valid IPv6 literal; an
  invalid one renders here and is refused by the api at boot instead. This helper never
  calls urlParse on them. uzi.forgeEgressHosts refuses
  a bracketed host itself, before its urlParse, because urlParse aborts the render echoing
  the raw entry when a bracketed host is not a valid IP.
*/}}
{{- define "uzi.validateBaseURLEntry" -}}
{{- $raw := toString .entry }}
{{- $where := printf "%s entry %d" .key (int .pos) }}
{{- if contains "@" $raw }}
{{- fail (printf "%s: must not contain userinfo (user@ or user:password@); list the bare https://host[:port]" $where) }}
{{- end }}
{{- if and .rejectSeparators (regexMatch "[,\\s]" $raw) }}
{{- /* The list is joined with "," and the api splits on ",", so an entry holding one would smuggle in a second URL past the https check. */}}
{{- fail (printf "%s: must not contain a comma or whitespace (the entries are joined with \",\" into ISSUE_TRACKER_ALLOWED_BASE_URLS; list each URL as its own entry)" $where) }}
{{- end }}
{{- if contains "?" $raw }}
{{- fail (printf "%s: has a query; only https://host[:port] with an optional trailing / is allowed" $where) }}
{{- end }}
{{- if contains "#" $raw }}
{{- fail (printf "%s: has a fragment; only https://host[:port] with an optional trailing / is allowed" $where) }}
{{- end }}
{{- if regexMatch "^[A-Za-z][A-Za-z0-9+.-]*://[^/]*/." $raw }}
{{- fail (printf "%s: has a path; only https://host[:port] with an optional trailing / is allowed" $where) }}
{{- end }}
{{- if not (regexMatch "^(?i:https)://([A-Za-z0-9._-]+|\\[[0-9A-Fa-f:.]+\\])(:[0-9]{1,5})?/?$" $raw) }}
{{- fail (printf "%s: must be an absolute https URL with a host, e.g. https://github.com (non-ASCII hosts use the xn-- form)" $where) }}
{{- end }}
{{- end }}

{{- /*
  uzi.forgeEgressHosts: the worker egress destinations DERIVED from forge.allowedBaseURLs
  (PRD #808), as a JSON list of {"host": ..., "port": ...}. It is the ONE derivation every
  FQDN-egress provider consumes (Antrea ANNP, OVN EgressFirewall), so a forge host is
  declared once and cannot diverge between the api SSRF allowlist and any provider.

  urlParse .hostname gives the bare host (no :port); the port is derived from the URL too
  (default 443), so a non-standard forge port does NOT diverge from the api, which preserves
  the port in NormalizeForgeBaseURL.

  Validated fail-CLOSED to mirror the api: every entry goes through uzi.validateBaseURLEntry
  first (so urlParse only ever sees a well-formed bare https://host[:port]), and a render
  that would emit an empty name (match-nothing at best, match-anything at worst) is a hard
  render failure rather than a malformed rule.
  Consumers: `fromJsonArray (include "uzi.forgeEgressHosts" .)`.
*/}}
{{- define "uzi.forgeEgressHosts" -}}
{{- $out := list }}
{{- range $i, $e := .Values.forge.allowedBaseURLs }}
{{- include "uzi.validateBaseURLEntry" (dict "key" "forge.allowedBaseURLs" "pos" (add1 $i) "entry" $e "rejectSeparators" false) -}}
{{- /* A bracketed host is refused BEFORE urlParse: urlParse aborts echoing the raw entry on a bracketed non-IP, and the message must not print the entry. */}}
{{- if regexMatch "^(?i:https)://\\[" (toString $e) }}
{{- fail (printf "forge.allowedBaseURLs entry %d resolves to an IP-literal host. FQDN egress rules cannot express an IP address. Configure a DNS hostname, or express an IP-literal forge with an ipBlock-based egress policy instead." (add1 $i)) }}
{{- end }}
{{- $u := urlParse (toString $e) }}
{{- $host := $u.hostname }}
{{- if regexMatch "^[0-9]+(\\.[0-9]+)+$" $host }}
{{- fail (printf "forge.allowedBaseURLs entry %d resolves to an IP-literal host. FQDN egress rules cannot express an IP address. Configure a DNS hostname, or express an IP-literal forge with an ipBlock-based egress policy instead." (add1 $i)) }}
{{- end }}
{{- /* urlParse has no .port field; .host carries host[:port], so split it out (default 443). */}}
{{- $port := "443" }}
{{- if contains ":" $u.host }}{{- $port = last (splitList ":" $u.host) }}{{- end }}
{{- $out = append $out (dict "host" $host "port" $port) }}
{{- end }}
{{- toJson $out }}
{{- end }}

{{- /*
  uzi.issueTrackerAllowedBaseURLs: issueTracker.allowedBaseURLs (PRD #4173 S3) as a JSON
  list, validated fail-CLOSED like uzi.forgeEgressHosts: every entry goes through
  uzi.validateBaseURLEntry (bare https://host[:port], optional trailing /; no userinfo,
  path, query or fragment; no comma or whitespace), mirroring what the api refuses at boot.
  Unlike the forge list there is no IP-literal check, because nothing here derives an FQDN
  egress rule from it (a worker never calls an issue tracker). Entries are returned as given.
  Consumers: `fromJsonArray (include "uzi.issueTrackerAllowedBaseURLs" .)`.
*/}}
{{- define "uzi.issueTrackerAllowedBaseURLs" -}}
{{- $out := list }}
{{- range $i, $e := (.Values.issueTracker).allowedBaseURLs }}
{{- include "uzi.validateBaseURLEntry" (dict "key" "issueTracker.allowedBaseURLs" "pos" (add1 $i) "entry" $e "rejectSeparators" true) -}}
{{- $out = append $out $e }}
{{- end }}
{{- toJson $out }}
{{- end }}

{{- /*
  uzi.validateProviderBaseURLEntry: the shape check for a providers.allowedBaseURLs entry
  (PRD #4320). Unlike uzi.validateBaseURLEntry, a provider entry is an EXACT base URL WITH
  a path (https://gateway.example.com/anthropic), because the api matches a provider's URL
  against it character for character (scheme and host case-folded, one trailing slash
  ignored). It only ever fails; include it as
  `{{- include "uzi.validateProviderBaseURLEntry" (dict "key" ... "pos" ... "entry" ...) -}}`.
  Mirrors the api's providers.NormalizeBaseURL where a template can: https only; printable
  ASCII only; no userinfo, query, fragment, percent sign, semicolon, backslash, comma or
  whitespace (the list is joined with "," into one env var), no empty or dot path
  segments. What a template cannot judge (a trailing-dot host, a numeric-shorthand IPv4
  host, an unspecified or link-local IP literal, a loopback host) renders here and is
  refused by the api at boot. No message prints the entry, which can carry credentials.
*/}}
{{- define "uzi.validateProviderBaseURLEntry" -}}
{{- $raw := toString .entry }}
{{- $where := printf "%s entry %d" .key (int .pos) }}
{{- if contains "@" $raw }}
{{- fail (printf "%s: must not contain userinfo (user@ or user:password@)" $where) }}
{{- end }}
{{- if regexMatch "[,\\s]" $raw }}
{{- fail (printf "%s: must not contain a comma or whitespace (the entries are joined with \",\" into UZI_PROVIDER_ALLOWED_BASE_URLS; list each URL as its own entry)" $where) }}
{{- end }}
{{- if contains "?" $raw }}
{{- fail (printf "%s: has a query; only an https URL with a path is allowed" $where) }}
{{- end }}
{{- if contains "#" $raw }}
{{- fail (printf "%s: has a fragment; only an https URL with a path is allowed" $where) }}
{{- end }}
{{- if contains "%" $raw }}
{{- fail (printf "%s: must not contain percent-encoding" $where) }}
{{- end }}
{{- if contains ";" $raw }}
{{- fail (printf "%s: must not contain a semicolon" $where) }}
{{- end }}
{{- if contains "\\" $raw }}
{{- fail (printf "%s: must not contain a backslash" $where) }}
{{- end }}
{{- if not (regexMatch "^[\\x21-\\x7E]+$" $raw) }}
{{- fail (printf "%s: must contain only printable ASCII characters (non-ASCII hosts use the xn-- form)" $where) }}
{{- end }}
{{- if not (regexMatch "^(?i:https)://([A-Za-z0-9._-]+|\\[[0-9A-Fa-f:.]+\\])(:[0-9]{1,5})?(/.*)?$" $raw) }}
{{- fail (printf "%s: must be an absolute https URL with a host, e.g. https://gateway.example.com/anthropic" $where) }}
{{- end }}
{{- $path := regexReplaceAll "^[^:]+://[^/]*" $raw "" }}
{{- if regexMatch "(^|/)[.][.]?(/|$)" $path }}
{{- fail (printf "%s: path must not contain dot segments" $where) }}
{{- end }}
{{- if contains "//" $path }}
{{- fail (printf "%s: path must not contain empty segments" $where) }}
{{- end }}
{{- end }}

{{- /*
  uzi.providerAllowedBaseURLs: providers.allowedBaseURLs (PRD #4320) as a JSON list, every
  entry validated fail-CLOSED by uzi.validateProviderBaseURLEntry. Entries are returned as
  given. Nothing derives a worker egress rule from it (the api, not a worker, dials a
  provider's base URL for the Test probe). Consumers:
  `fromJsonArray (include "uzi.providerAllowedBaseURLs" .)`.
*/}}
{{- define "uzi.providerAllowedBaseURLs" -}}
{{- $out := list }}
{{- range $i, $e := (.Values.providers).allowedBaseURLs }}
{{- include "uzi.validateProviderBaseURLEntry" (dict "key" "providers.allowedBaseURLs" "pos" (add1 $i) "entry" $e) -}}
{{- $out = append $out $e }}
{{- end }}
{{- toJson $out }}
{{- end }}

{{- define "uzi.apiProviderExtraCADir" -}}
/etc/uzi/provider-extra-ca
{{- end -}}

{{- /*
  uzi.validateFQDNEgress: the shared preconditions for every FQDN-egress provider.
  An empty forge list would leave the api on its built-in default forge while the egress
  policy allows none, silently blocking clone/fetch on the kube-native tier.
*/}}
{{- define "uzi.validateFQDNEgress" -}}
{{- if not .Values.forge.allowedBaseURLs }}
{{- fail "workers.fqdnEgress.enabled is true but forge.allowedBaseURLs is empty. The api falls back to its built-in default forge (https://github.com), which this egress policy would NOT allow, silently blocking git clone/fetch on the kube-native worker tier. Set forge.allowedBaseURLs to your forge base URL(s) — it single-sources both FORGE_ALLOWED_BASE_URLS and this egress list." }}
{{- end }}
{{- $p := .Values.workers.fqdnEgress.provider | default "antrea" }}
{{- if not (has $p (list "antrea" "ovn")) }}
{{- fail (printf "workers.fqdnEgress.provider %q is not supported; use \"antrea\" (crd.antrea.io NetworkPolicy) or \"ovn\" (k8s.ovn.org EgressFirewall + a NetworkPolicy external allow)." $p) }}
{{- end }}
{{- end }}

{{- /*
  The isolated lane (PRD #1906 M6): a third worker namespace with no internet, and the
  uzi-fetcher Deployment that is its only content path. Everything the lane adds renders
  only when uzi.isolatedLaneEnabled is non-empty, so a default install renders no new object.
*/ -}}
{{- define "uzi.isolatedLaneEnabled" -}}
{{- if and .Values.workers.enabled .Values.workers.isolatedLane.enabled -}}
true
{{- end -}}
{{- end -}}

{{- define "uzi.fetcherName" -}}
{{- printf "%s-fetcher" (include "uzi.fullname" .) -}}
{{- end -}}

{{- /*
  uzi.fetcherURL: the base URL a lane worker dials. The FQDN in the RELEASE namespace, for
  the same two reasons as uzi.apiInClusterURL: the lane is another namespace (a short name
  does not resolve there), and the name must be one the fetcher's certificate carries.
*/ -}}
{{- define "uzi.fetcherURL" -}}
{{- printf "https://%s.%s.svc.%s:%v" (include "uzi.fetcherName" .) .Release.Namespace .Values.api.tls.clusterDomain .Values.workers.isolatedLane.fetcher.port -}}
{{- end -}}

{{- /*
  uzi.fetcherTLSSecretName: the fetcher's serving pair (tls.crt, tls.key) and ca.crt, the
  CA that signed it. Written by the fetcher Certificate when cert-manager issues the api's
  certificate; otherwise a pre-created Secret named by isolatedLane.fetcher.tls.secretName.
*/ -}}
{{- define "uzi.fetcherTLSSecretName" -}}
{{- if .Values.workers.isolatedLane.fetcher.tls.secretName -}}
{{- .Values.workers.isolatedLane.fetcher.tls.secretName -}}
{{- else if .Values.api.tls.certManager.enabled -}}
{{- printf "%s-tls" (include "uzi.fetcherName" .) -}}
{{- else -}}
{{- required "workers.isolatedLane.fetcher.tls.secretName is required when api.tls.certManager.enabled is false: the chart then issues no fetcher certificate, so point this at a PRE-CREATED Secret holding tls.crt + tls.key + ca.crt for the fetcher Service's names." .Values.workers.isolatedLane.fetcher.tls.secretName -}}
{{- end -}}
{{- end -}}

{{- /*
  uzi.fetcherToken: the fetcher's service token when the chart generates it
  (isolatedLane.fetcher.token.source: generated). Reuses the value already stored in the
  applied Secret, so a `helm upgrade` does not rotate it; otherwise a fresh 48-char token.
  `lookup` returns nothing under `helm template` and under Argo CD, which renders with
  `helm template`: there every render is a NEW token (see values.yaml, and use
  source: existing for a GitOps install).
*/ -}}
{{- define "uzi.fetcherToken" -}}
{{- $existing := lookup "v1" "Secret" .Release.Namespace (printf "%s-token" (include "uzi.fetcherName" .)) -}}
{{- if and $existing (hasKey ($existing.data | default dict) "token") -}}
{{- index $existing.data "token" | b64dec -}}
{{- else -}}
{{- randAlphaNum 48 -}}
{{- end -}}
{{- end -}}

{{- /*
  uzi.fetcherTokenSecret: the Secret and keys the fetcher token (a file in the fetcher)
  and its hex sha256 (an env var in the api) come from, as JSON
  {"name": ..., "tokenKey": ..., "hashKey": ...}.
*/ -}}
{{- define "uzi.fetcherTokenSecret" -}}
{{- $t := .Values.workers.isolatedLane.fetcher.token -}}
{{- if eq $t.source "existing" -}}
{{- toJson (dict "name" .Values.infisical.app.managedSecretName "tokenKey" $t.tokenSecretKey "hashKey" $t.tokenHashSecretKey) -}}
{{- else -}}
{{- toJson (dict "name" (printf "%s-token" (include "uzi.fetcherName" .)) "tokenKey" "token" "hashKey" "token-sha256") -}}
{{- end -}}
{{- end -}}

{{- /*
  uzi.isolatedLaneBlockedCIDRs: the cluster's pod, service and node CIDRs, in that order, as
  a JSON list. The fetcher refuses them itself (UZI_FETCHER_BLOCKED_CIDRS) and its
  NetworkPolicy excludes them from the internet allow, so one list feeds both.
*/ -}}
{{- define "uzi.isolatedLaneBlockedCIDRs" -}}
{{- $c := .Values.workers.isolatedLane.clusterCIDRs -}}
{{- toJson (concat ($c.pod | default list) ($c.service | default list) ($c.node | default list)) -}}
{{- end -}}

{{- /*
  uzi.isolatedLaneFloorEgress: the isolated lane's three in-cluster egress rules (cluster DNS,
  the api's worker port, uzi-fetcher), as a YAML list. Called with
  (dict "root" $ "antrea" false) by the lane floor (worker-isolated-networkpolicy.yaml)
  and with "antrea" true by the lane's Antrea model-egress policy, which needs the same
  three peers as named Allow rules ahead of its drop belt (see there). One definition, so
  the two can never admit different in-cluster peers.
*/ -}}
{{- define "uzi.isolatedLaneFloorEgress" -}}
{{- $r := .root -}}
# DNS, the same peer as the restricted tier's. Also what lets the FQDN provider learn
# the model host's addresses (Antrea snoops the responses).
- {{ if .antrea }}name: allow-lane-dns
  action: Allow
  {{ end }}to:
    - namespaceSelector:
        matchLabels:
          kubernetes.io/metadata.name: {{ $r.Values.workers.networkPolicy.dns.namespace }}
      podSelector:
        matchLabels:
          {{- toYaml $r.Values.workers.networkPolicy.dns.podSelector | nindent 10 }}
  ports:
    {{- range $r.Values.workers.networkPolicy.dns.ports }}
    - protocol: UDP
      port: {{ . }}
    - protocol: TCP
      port: {{ . }}
    {{- end }}
# The api's worker port (register, claim, heartbeat, the run's own routes).
# Selector-based: an FQDN rule cannot match an in-cluster Service.
- {{ if .antrea }}name: allow-lane-api
  action: Allow
  {{ end }}to:
    - namespaceSelector:
        matchLabels:
          kubernetes.io/metadata.name: {{ $r.Release.Namespace }}
      podSelector:
        matchLabels:
          {{- include "uzi.selectorLabels" $r | nindent 10 }}
          app.kubernetes.io/component: api
  ports:
    - protocol: TCP
      port: {{ include "uzi.workerAPIPort" $r }}
# uzi-fetcher, on its container port (the policy sees the post-DNAT pod address and
# port). The lane's only path to web content.
- {{ if .antrea }}name: allow-lane-fetcher
  action: Allow
  {{ end }}to:
    - namespaceSelector:
        matchLabels:
          kubernetes.io/metadata.name: {{ $r.Release.Namespace }}
      podSelector:
        matchLabels:
          {{- include "uzi.selectorLabels" $r | nindent 10 }}
          app.kubernetes.io/component: fetcher
  ports:
    - protocol: TCP
      port: {{ $r.Values.workers.isolatedLane.fetcher.port }}
{{- end -}}

{{- /*
  uzi.isolatedLaneExceptV4: what an isolated-lane IPv4 internet allow (cidr 0.0.0.0/0) must
  except, as a JSON list: every non-public IPv4 range uzi-fetcher's own address policy
  refuses (api/internal/fetcher/addrpolicy.go blockedPrefixes, the IPv4 half, entry for
  entry) followed by the lane's IPv4 cluster CIDRs. Used by the fetcher's NetworkPolicy and
  by the lane's OVN external-egress policy; scripts/assert-chart-render.sh compares the
  rendered list with addrpolicy.go, so a range added there fails CI until it is added here.
*/ -}}
{{- define "uzi.isolatedLaneExceptV4" -}}
{{- $out := list "0.0.0.0/8" "10.0.0.0/8" "100.64.0.0/10" "127.0.0.0/8" "169.254.0.0/16" "172.16.0.0/12" "192.0.0.0/24" "192.0.2.0/24" "192.88.99.0/24" "192.168.0.0/16" "198.18.0.0/15" "198.51.100.0/24" "203.0.113.0/24" "224.0.0.0/4" "240.0.0.0/4" -}}
{{- range fromJsonArray (include "uzi.isolatedLaneBlockedCIDRs" .) -}}
{{- if not (contains ":" .) -}}
{{- $out = append $out . -}}
{{- end -}}
{{- end -}}
{{- toJson (uniq $out) -}}
{{- end -}}

{{- /*
  uzi.isolatedLaneExceptV6: the except list of the fetcher's IPv6 internet allow, whose cidr
  is 2000::/3 (global unicast), not ::/0, matching addrpolicy.go, which admits IPv6 only
  inside 2000::/3. Everything outside it (loopback, IPv4-mapped and -compatible, NAT64,
  discard, SRv6, unique-local, link-local, site-local, multicast) is therefore never
  allowed; what remains to except are addrpolicy.go's ranges INSIDE 2000::/3 (IETF protocol
  assignments 2001::/23, documentation, 6to4) and the lane's IPv6 cluster CIDRs that fall
  inside 2000::/3. A cluster CIDR outside it (fd00::/8 and the like) is already excluded,
  and must not be listed: an ipBlock except has to lie within its cidr, or the apiserver
  rejects the policy. "Inside 2000::/3" is a first hextet written with four hex digits
  starting 2 or 3 (0x2000-0x3fff); a shorter first hextet is below 0x1000.
*/ -}}
{{- define "uzi.isolatedLaneExceptV6" -}}
{{- $out := list "2001::/23" "2001:db8::/32" "2002::/16" "3fff::/20" -}}
{{- range fromJsonArray (include "uzi.isolatedLaneBlockedCIDRs" .) -}}
{{- if regexMatch "^[23][0-9a-fA-F]{3}:" . -}}
{{- $out = append $out . -}}
{{- end -}}
{{- end -}}
{{- toJson (uniq $out) -}}
{{- end -}}

{{- /*
  uzi.isolatedLaneAntreaDropCIDRs: the lane Antrea policy's drop belt (beyond its named
  fqdnEgress.denyCIDRs rules and its fd00:ec2::254/128 rule), as a JSON list, deduplicated
  and with those named entries left out. It is the union of: the lane's cluster CIDRs (both
  families), uzi.isolatedLaneExceptV4 (the IPv4 half of addrpolicy.go, the same set the OVN
  branch excepts), uzi.isolatedLaneExceptV6 (addrpolicy.go's ranges inside 2000::/3), and
  addrpolicy.go's IPv6 ranges outside 2000::/3 (unique-local fc00::/7, link-local, NAT64,
  and the rest). So an FQDN answer for the model host naming any address uzi-fetcher would
  refuse is dropped here too. The one addrpolicy.go range left out is ::ffff:0:0/96
  (IPv4-mapped): a socket dialling one sends an IPv4 packet, which the IPv4 entries drop.
*/ -}}
{{- define "uzi.isolatedLaneAntreaDropCIDRs" -}}
{{- $v6 := list "::/96" "::1/128" "64:ff9b::/96" "64:ff9b:1::/48" "100::/64" "5f00::/16" "fc00::/7" "fe80::/10" "fec0::/10" "ff00::/8" -}}
{{- $named := list "fd00:ec2::254/128" -}}
{{- range .Values.workers.fqdnEgress.denyCIDRs -}}
{{- $named = append $named .cidr -}}
{{- end -}}
{{- $out := list -}}
{{- range concat (fromJsonArray (include "uzi.isolatedLaneBlockedCIDRs" .)) (fromJsonArray (include "uzi.isolatedLaneExceptV4" .)) (fromJsonArray (include "uzi.isolatedLaneExceptV6" .)) $v6 -}}
{{- if not (has . $named) -}}
{{- $out = append $out . -}}
{{- end -}}
{{- end -}}
{{- toJson (uniq $out) -}}
{{- end -}}

{{- /*
  uzi.isolatedProviderHostRefusal: the host-name grammar of workers.isolatedLane.providerHosts
  (PRD #4322 M3 D41), called with ONE entry. It prints a fixed reason when the entry is not
  acceptable and nothing when it is, so the caller can name the entry by position without ever
  echoing its text. The api parses UZI_ISOLATED_PROVIDER_HOSTS with the same rule
  (checkIsolatedProviderHost in api/internal/config/config.go), and
  fixtures/isolated-provider-hosts/cases.json pins both: an entry is accepted only when it is
    * lowercase ASCII letters, digits, hyphens and dots, at most 253 bytes in all;
    * at least two labels of 1 to 63 bytes, with no empty label and no leading or trailing
      hyphen (xn-- punycode labels included);
    * ended by a label that starts with a letter, which refuses dotted-decimal IPs, numeric
      TLDs and numeric shorthand such as 0x7f.0x1;
    * not ending in .localhost, .local, .internal, .arpa, .svc or .cluster.local: names the
      cluster's own DNS can be steered to answer. In-cluster and private gateways are
      unsupported, and the lane's Drop belt keeps those addresses unreachable regardless.
  The characters are checked first, so a wildcard, scheme, port, path, uppercase letter or IPv6
  literal never reaches the label rules.
*/ -}}
{{- define "uzi.isolatedProviderHostRefusal" -}}
{{- $h := . -}}
{{- if not (kindIs "string" $h) -}}
is not a string
{{- else if eq $h "" -}}
is empty
{{- else if gt (len $h) 253 -}}
is longer than 253 bytes
{{- else if not (regexMatch "^[a-z0-9.-]+$" $h) -}}
is not an exact lowercase host name (ASCII letters, digits, hyphens and dots only: no uppercase, wildcard, scheme, port, path, IPv6 literal or non-ASCII)
{{- else if not (contains "." $h) -}}
needs at least two labels
{{- else if not (regexMatch "^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)+$" $h) -}}
has an empty label, a label longer than 63 bytes, or a label that starts or ends with a hyphen
{{- else if not (regexMatch "\\.[a-z][a-z0-9-]*$" $h) -}}
its last label must start with a letter (an IP address or numeric name is not a host name)
{{- else if or (hasSuffix ".localhost" $h) (hasSuffix ".local" $h) (hasSuffix ".internal" $h) (hasSuffix ".arpa" $h) (hasSuffix ".svc" $h) (hasSuffix ".cluster.local" $h) -}}
ends in a special-use or in-cluster suffix (.localhost, .local, .internal, .arpa, .svc, .cluster.local): in-cluster and private gateways are unsupported
{{- end -}}
{{- end -}}

{{- /*
  uzi.isolatedProviderHosts: workers.isolatedLane.providerHosts as a JSON array, deduplicated
  keeping the first-seen order. Every template reads the list through this one helper, so the
  api env and both network-policy branches always see the same hosts. A value that is not a
  list yields [] here; uzi.validateIsolatedLane is what refuses it, so the refusal names the
  key instead of a template type error. Entries are already validated when the lane is on, and
  the helper is only called with the lane on.
*/ -}}
{{- define "uzi.isolatedProviderHosts" -}}
{{- $ph := .Values.workers.isolatedLane.providerHosts -}}
{{- if and (kindIs "slice" $ph) $ph -}}
{{- toJson (uniq $ph) -}}
{{- else -}}
[]
{{- end -}}
{{- end -}}

{{- /*
  uzi.isolatedProviderExtraHosts: uzi.isolatedProviderHosts without modelHost, as a JSON array.
  The lane's network policies already carry an Allow for modelHost, so a gateway listed on
  that same name renders no second rule; the api's env keeps it, because the api's list is
  what admits a provider on that host.
*/ -}}
{{- define "uzi.isolatedProviderExtraHosts" -}}
{{- $model := .Values.workers.isolatedLane.modelHost -}}
{{- $out := list -}}
{{- range fromJsonArray (include "uzi.isolatedProviderHosts" .) -}}
{{- if ne . $model -}}
{{- $out = append $out . -}}
{{- end -}}
{{- end -}}
{{- if $out -}}
{{- toJson $out -}}
{{- else -}}
[]
{{- end -}}
{{- end -}}

{{- /*
  uzi.validateIsolatedLane: every precondition of the lane, checked once, at render time.
  Each one, left unchecked, renders a lane that is either unreachable or wider than
  promised, and nothing else reports it.
*/ -}}
{{- define "uzi.validateIsolatedLane" -}}
{{- $l := .Values.workers.isolatedLane -}}
{{- if and $l.enabled (not .Values.workers.enabled) -}}
{{- fail "workers.isolatedLane.enabled is true but workers.enabled is false. The lane is a hosted-worker namespace; turn on workers.enabled (and its controller) with it." -}}
{{- end -}}
{{- if include "uzi.isolatedLaneEnabled" . -}}
{{- if not .Values.workers.fqdnEgress.enabled -}}
{{- fail "workers.isolatedLane.enabled needs workers.fqdnEgress.enabled: the lane reaches its model host (workers.isolatedLane.modelHost) only through the FQDN egress provider (Antrea or OVN). Without it the lane's default-deny floor admits DNS, the api and the fetcher only, so every run there fails at its first model call." -}}
{{- end -}}
{{- if not .Values.api.tls.enabled -}}
{{- fail "workers.isolatedLane.enabled needs api.tls.enabled: uzi-fetcher dials the api over https only (its service token and every run credential cross that hop), and workers.allowPlaintextAPI does not apply to it." -}}
{{- end -}}
{{- $c := $l.clusterCIDRs -}}
{{- if or (not $c.pod) (not $c.service) (not $c.node) -}}
{{- fail "workers.isolatedLane.enabled needs workers.isolatedLane.clusterCIDRs.pod, .service and .node (each a non-empty list): the fetcher's NetworkPolicy subtracts them from its internet allow and the fetcher refuses them itself, so an unset list leaves the fetcher able to reach in-cluster addresses at the network layer." -}}
{{- end -}}
{{- range fromJsonArray (include "uzi.isolatedLaneBlockedCIDRs" .) -}}
{{- if not (regexMatch "^([0-9]{1,3}(\\.[0-9]{1,3}){3}|[0-9a-fA-F:]*:[0-9a-fA-F:]*)/[0-9]{1,3}$" .) -}}
{{- fail (printf "workers.isolatedLane.clusterCIDRs entry %q is not a CIDR (an address, a slash and a prefix length, e.g. 10.244.0.0/16 or fd00:10:244::/56)." .) -}}
{{- end -}}
{{- end -}}
{{- if or (not $l.modelHost) (contains "*" $l.modelHost) -}}
{{- fail (printf "workers.isolatedLane.modelHost must be one exact hostname (e.g. api.anthropic.com), got %q: the lane admits its model host by exact name only, never a wildcard." ($l.modelHost | toString)) -}}
{{- end -}}
{{- /*
  providerHosts (PRD #4322 M3 D41): a list of exact host names, each checked by the one grammar
  in uzi.isolatedProviderHostRefusal. The failure names the key and the entry's 1-based
  position and never the entry's text. A null value is "unset" (an empty list); anything else
  that is not a list is refused rather than read as one host.
*/ -}}
{{- if not (or (kindIs "invalid" $l.providerHosts) (kindIs "slice" $l.providerHosts)) -}}
{{- fail "workers.isolatedLane.providerHosts must be a list of exact host names (for example [gateway.example.com]); an empty list admits no provider gateway." -}}
{{- end -}}
{{- range $i, $h := ($l.providerHosts | default list) -}}
{{- $why := include "uzi.isolatedProviderHostRefusal" $h -}}
{{- if $why -}}
{{- fail (printf "workers.isolatedLane.providerHosts entry %d %s. Each entry must be one exact lowercase gateway host name; the lane admits it by that name on TCP 443 only." (add1 $i) $why) -}}
{{- end -}}
{{- end -}}
{{- if or (eq $l.namespace .Values.workers.namespace) (eq $l.namespace .Values.workers.docker.namespace) (eq $l.namespace .Release.Namespace) -}}
{{- fail (printf "workers.isolatedLane.namespace %q must be its own namespace, distinct from workers.namespace, workers.docker.namespace and the release namespace: the lane's default-deny policy selects every pod in it." $l.namespace) -}}
{{- end -}}
{{- if not (has $l.fetcher.token.source (list "generated" "existing")) -}}
{{- fail (printf "workers.isolatedLane.fetcher.token.source must be generated or existing, got %q" ($l.fetcher.token.source | toString)) -}}
{{- end -}}
{{- /*
  The fetcher parses these with strconv (a positive decimal integer) and refuses to start
  otherwise. A YAML integer reaches the template as a float64, which `toString` would
  print as 5.24288e+07, so worker-isolated-fetcher.yaml renders int64 | toString; this
  refuses what that conversion cannot carry: a unit suffix, a negative number, zero (the
  template's `with` would otherwise drop it and render no env at all, silently) and a
  fraction (int64 would truncate 12345678.9 to 12345678, silently). Only an unset value
  (null or "") means "the fetcher's own default".
*/ -}}
{{- range $k := list "maxFileBytes" "maxInflight" -}}
{{- $v := index $l.fetcher $k -}}
{{- if not (or (kindIs "invalid" $v) (and (kindIs "string" $v) (eq $v ""))) -}}
{{- if or (le (int64 $v) 0) (ne (float64 (int64 $v)) (float64 $v)) (not (regexMatch "^[0-9]+(\\.0+)?$|^[0-9](\\.[0-9]+)?e\\+[0-9]+$" (toString $v))) -}}
{{- fail (printf "workers.isolatedLane.fetcher.%s must be a positive whole number (a byte count for maxFileBytes, a count for maxInflight), got %q" $k (toString $v)) -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{- /*
  uzi.decMul1024: multiply a non-negative decimal digit string (no leading zeros) by
  1024 and return the digit string. Schoolbook, right to left. The carry stays below
  1024: digit <= 9, so digit*1024 + carry <= 9216 + 1023 = 10239, and 10239/10 = 1023.
  Every intermediate is therefore a few thousand at most; nothing approaches int64.
  A nonzero input yields an output with no leading zero, because the top digit gives
  t >= 1024 and a nonzero carry is always prepended.
*/ -}}
{{- define "uzi.decMul1024" -}}
{{- $s := . -}}
{{- $n := len $s -}}
{{- $carry := 0 -}}
{{- $out := "" -}}
{{- range $i := until $n -}}
{{- $d := atoi (substr (int (sub (sub $n 1) $i)) (int (sub $n $i)) $s) -}}
{{- $t := add (mul $d 1024) $carry -}}
{{- $out = printf "%d%s" (mod $t 10) $out -}}
{{- $carry = div $t 10 -}}
{{- end -}}
{{- if $carry -}}
{{- $out = printf "%d%s" $carry $out -}}
{{- end -}}
{{- $out -}}
{{- end -}}

{{- /*
  uzi.quantityToBytes: a Kubernetes resource.Quantity -> bytes, as a base-10 integer
  string, rounded UP exactly like resource.Quantity.Value(). Argument: a dict with
  "path" (the values path, for error messages) and "value" (a string, an int64 from
  --set, or a float64 from a YAML number; a float64 is formatted with %v, which prints
  large integers as e.g. 1.073741824e+10, itself a valid exponent quantity).

  Grammar (Kubernetes): optional sign; mantissa digits | digits. | digits.digits |
  .digits; optional suffix Ki Mi Gi Ti Pi Ei (binary), n u m "" k M G T P E (decimal),
  or an exponent [eE][+-]?digits.

  Method: value = D x 10^p x 2^k, D a digit string with no leading or trailing zeros
  (the fraction digit count, the SI exponent and any explicit exponent fold into the
  one power of ten p). Exact; no precision limit on the mantissa.
    1. If len(D) + p > 19 the value is >= 10^19 > 2^60: rejected first, before any
       multiplication or zero padding, so an absurd exponent or length never allocates.
       Fraction digits past 64 are then cut with a sticky flag (see the in-body proof),
       bounding D to at most 83 digits.
    2. Binary suffix: D is multiplied by 1024^n as a digit string (uzi.decMul1024); this
       is the only multiplication, so nothing can overflow.
    3. p >= 0: the integer part is D followed by p zeros. p < 0: it is the leading
       len(D)+p digits of D (empty = 0) and the rest is the discarded fraction; the
       result is rounded up when any discarded digit is nonzero.
    4. The integer part has at most 19 digits and is compared with 2^60 as a string
       (same length) before atoi, so atoi only ever sees a value <= 2^60 < 2^63.
  Rejected (render fails, naming the path): not a valid quantity; zero or negative; above
  1 EiB = 2^60 = 1152921504606846976 bytes. The ceiling matches the range the api
  accepts for DB_STORAGE_CAPACITY_BYTES and keeps all arithmetic far from int64 wrap;
  no real PVC approaches it. Nothing is rejected for digit count or precision.
*/ -}}
{{- define "uzi.quantityToBytes" -}}
{{- $path := .path -}}
{{- $raw := printf "%v" .value -}}
{{- $help := printf "%s must be a positive Kubernetes quantity (e.g. 8Gi, 500M, 1.5Gi, 8e9, 10737418240) of at most 1Ei (1152921504606846976 bytes), got %q" $path $raw -}}
{{- $bound := "1152921504606846976" -}}
{{- if not (regexMatch "^[+-]?[0-9]*[.]?[0-9]*(Ki|Mi|Gi|Ti|Pi|Ei|n|u|m|k|M|G|T|P|E|[eE][+-]?[0-9]+)?$" $raw) -}}
{{- fail $help -}}
{{- end -}}
{{- $neg := hasPrefix "-" $raw -}}
{{- $body := regexReplaceAll "^[+-]" $raw "" -}}
{{- $mant := regexFind "^[0-9]*[.]?[0-9]*" $body -}}
{{- $suffix := trimPrefix $mant $body -}}
{{- if not (regexMatch "[0-9]" $mant) -}}
{{- fail $help -}}
{{- end -}}
{{- $parts := splitList "." $mant -}}
{{- $ipart := index $parts 0 -}}
{{- $fpart := "" -}}
{{- if gt (len $parts) 1 -}}
{{- $fpart = index $parts 1 -}}
{{- end -}}
{{- $m := regexReplaceAll "^0+" (printf "%s%s" $ipart $fpart) "" -}}
{{- if or $neg (eq $m "") -}}
{{- fail $help -}}
{{- end -}}
{{- $tz := len (regexFind "0*$" $m) -}}
{{- $m = substr 0 (int (sub (len $m) $tz)) $m -}}
{{- $p := sub $tz (len $fpart) -}}
{{- $bin := dict "Ki" 1 "Mi" 2 "Gi" 3 "Ti" 4 "Pi" 5 "Ei" 6 -}}
{{- $si := dict "n" -9 "u" -6 "m" -3 "" 0 "k" 3 "M" 6 "G" 9 "T" 12 "P" 15 "E" 18 -}}
{{- $k := 0 -}}
{{- if hasKey $bin $suffix -}}
{{- $k = int (get $bin $suffix) -}}
{{- else if hasKey $si $suffix -}}
{{- $p = add $p (get $si $suffix) -}}
{{- else -}}
{{- /* explicit exponent. Digits past 18 clamp to 18 nines (int64-safe for atoi). Outcome-preserving: the other terms of p (the fraction and trailing-zero counts, at most the input length, far below 10^17) and len(D) cannot offset an exponent of magnitude >= 10^18 - 1, so p has the exponent's sign and |p| > 10^17 clamped or not. A large positive p fails the bound check below; a large negative p leaves no integer digits and only the round-up flag. */ -}}
{{- $es := regexFind "[0-9]+$" $suffix -}}
{{- $es = regexReplaceAll "^0+" $es "" -}}
{{- if gt (len $es) 18 -}}
{{- $es = "999999999999999999" -}}
{{- end -}}
{{- $ev := int64 (atoi (default "0" $es)) -}}
{{- if hasPrefix "-" (substr 1 (len $suffix) $suffix) -}}
{{- $ev = sub 0 $ev -}}
{{- end -}}
{{- $p = add $p $ev -}}
{{- end -}}
{{- /* Over-bound reject BEFORE any work: the binary multiplication only grows the value, and D x 10^p >= 10^(len(D)+p-1), so len(D)+p > 19 means >= 10^19 > 2^60. */ -}}
{{- if gt (add (len $m) $p) 19 -}}
{{- fail $help -}}
{{- end -}}
{{- /* Fraction truncation, exact. Let x = D x 10^p (p < 0), s = 10k <= 60 the binary shift, K = 64 >= s. Write x = xh + t, xh = x cut to K fraction digits, 0 <= t < 10^-K. y = xh x 2^s = A x 2^s / 10^K is a multiple of 2^s/10^K, so if y is not an integer it is at least 2^s/10^K (K >= s) below the next integer, while t x 2^s < 2^s/10^K: ceil(y + t x 2^s) = ceil(y). If y is an integer the result is y, plus 1 when t > 0. So computing ceil(y) with a sticky "tail was nonzero" flag ORed into the round-up flag gives exactly ceil(x x 2^s). D has no trailing zero, so any dropped digit makes t > 0. After this, len(D) <= 19 + 64, so the work below is bounded whatever the input length. */ -}}
{{- $tail := false -}}
{{- if lt $p -64 -}}
{{- $drop := int (sub (sub 0 $p) 64) -}}
{{- $tail = true -}}
{{- if ge $drop (len $m) -}}
{{- $m = "" -}}
{{- else -}}
{{- $m = substr 0 (int (sub (len $m) $drop)) $m -}}
{{- end -}}
{{- $p = -64 -}}
{{- end -}}
{{- range $i := until $k -}}
{{- $m = include "uzi.decMul1024" $m -}}
{{- end -}}
{{- if gt (add (len $m) $p) 19 -}}
{{- fail $help -}}
{{- end -}}
{{- $ip := "" -}}
{{- $rnz := $tail -}}
{{- if ge $p 0 -}}
{{- $ip = printf "%s%s" $m (repeat (int $p) "0") -}}
{{- else if gt (len $m) (sub 0 $p) -}}
{{- $cut := sub (len $m) (sub 0 $p) -}}
{{- $ip = substr 0 (int $cut) $m -}}
{{- $rnz = or $tail (regexMatch "[1-9]" (substr (int $cut) (len $m) $m)) -}}
{{- else -}}
{{- $rnz = true -}}
{{- end -}}
{{- if gt (len $ip) 19 -}}
{{- fail $help -}}
{{- end -}}
{{- if eq (len $ip) 19 -}}
{{- if or (gt $ip $bound) (and $rnz (eq $ip $bound)) -}}
{{- fail $help -}}
{{- end -}}
{{- end -}}
{{- $base := 0 -}}
{{- if $ip -}}
{{- $base = atoi $ip -}}
{{- end -}}
{{- if $rnz -}}
{{- $base = add $base 1 -}}
{{- end -}}
{{- $base -}}
{{- end -}}

{{- /*
  uzi.decMulN: a decimal digit string (no sign) multiplied by a small positive integer
  factor (at most 3125 = 5^5), as a digit string. Same schoolbook method as
  uzi.decMul1024: every intermediate is at most 9 x 3125 + carry, a few thousand, so
  nothing approaches int64. Argument: a dict with "s" (the digits) and "f" (the factor).
*/ -}}
{{- define "uzi.decMulN" -}}
{{- $s := .s -}}
{{- $f := int .f -}}
{{- $n := len $s -}}
{{- $carry := 0 -}}
{{- $out := "" -}}
{{- range $i := until $n -}}
{{- $d := atoi (substr (int (sub (sub $n 1) $i)) (int (sub $n $i)) $s) -}}
{{- $t := add (mul $d $f) $carry -}}
{{- $out = printf "%d%s" (mod $t 10) $out -}}
{{- $carry = div $t 10 -}}
{{- end -}}
{{- if $carry -}}
{{- $out = printf "%d%s" $carry $out -}}
{{- end -}}
{{- $out -}}
{{- end -}}

{{- /*
  uzi.quantityFloorRaw: the exact parse behind uzi.quantityFloorUnits. Prints ONE status
  token and never fails: "N:<n>" (n a non-negative integer, possibly 0), "NEG" (negative),
  "BAD" (not a quantity, or over 100 characters), "OVF" (the floored result is >= 10^18).
  Argument: a dict with "value" and "unit" ("milli" | "MiB" | "GiB" | "count").

  Method, no floats anywhere. The value is D x 10^p, D a digit string with no leading or
  trailing zeros (fraction digits, SI suffix and decimal exponent fold into p). The unit
  conversion is a power of two, e: milli = x 1000 x 2^(10k), MiB = x 2^(10k-20), GiB =
  x 2^(10k-30), k the binary suffix's power (Ki=1 ... Ei=6, none/SI = 0). A negative e is
  a multiplication by 5^|e| and a shift of p by -|e| (x/2^j = x*5^j/10^j), a positive e is
  a multiplication by 2^e, both on the digit string via uzi.decMulN, so the arithmetic is
  exact and the result is the integer part of D x 10^p, a leading-digits slice. Nothing
  derives from uzi.quantityToBytes, which rounds UP to whole bytes: 1048575500m is 1048575.5
  bytes, so it rounds to 1048576 bytes = 1 MiB, while the floor in MiB is 0.
  Overflow is detected, never wrapped: len(D)+p > 40 is rejected before any multiplication
  (the value is then >= 10^39 / 2^30 > 10^18), and the integer part must have at most 18
  digits, so atoi only ever sees a value below 10^18 < 2^63. The 100 character cap bounds
  D, so the work is bounded whatever the input. Exponent digits past 18 clamp to 18 nines,
  which keeps the outcome (a large positive p is OVF, a large negative p floors to 0).
  "count" is a plain non-negative integer of at most 18 digits (a deployments quota).
*/ -}}
{{- define "uzi.quantityFloorRaw" -}}
{{- $raw := printf "%v" .value -}}
{{- $unit := .unit -}}
{{- $st := "" -}}
{{- $res := "0" -}}
{{- if gt (len $raw) 100 -}}
{{- $st = "BAD" -}}
{{- else if eq $unit "count" -}}
{{- if not (regexMatch "^[0-9]+$" $raw) -}}
{{- $st = "BAD" -}}
{{- else -}}
{{- $digits := regexReplaceAll "^0+" $raw "" -}}
{{- if gt (len $digits) 18 -}}
{{- $st = "OVF" -}}
{{- else if $digits -}}
{{- $res = $digits -}}
{{- end -}}
{{- end -}}
{{- else if not (regexMatch "^[+-]?[0-9]*[.]?[0-9]*(Ki|Mi|Gi|Ti|Pi|Ei|n|u|m|k|M|G|T|P|E|[eE][+-]?[0-9]+)?$" $raw) -}}
{{- $st = "BAD" -}}
{{- else -}}
{{- $neg := hasPrefix "-" $raw -}}
{{- $body := regexReplaceAll "^[+-]" $raw "" -}}
{{- $mant := regexFind "^[0-9]*[.]?[0-9]*" $body -}}
{{- $suffix := trimPrefix $mant $body -}}
{{- if not (regexMatch "[0-9]" $mant) -}}
{{- $st = "BAD" -}}
{{- else -}}
{{- $parts := splitList "." $mant -}}
{{- $ipart := index $parts 0 -}}
{{- $fpart := "" -}}
{{- if gt (len $parts) 1 -}}
{{- $fpart = index $parts 1 -}}
{{- end -}}
{{- $m := regexReplaceAll "^0+" (printf "%s%s" $ipart $fpart) "" -}}
{{- if eq $m "" -}}
{{- /* zero: the result is 0 whatever the suffix */ -}}
{{- else if $neg -}}
{{- $st = "NEG" -}}
{{- else -}}
{{- $tz := len (regexFind "0*$" $m) -}}
{{- $m = substr 0 (int (sub (len $m) $tz)) $m -}}
{{- $p := sub $tz (len $fpart) -}}
{{- $bin := dict "Ki" 1 "Mi" 2 "Gi" 3 "Ti" 4 "Pi" 5 "Ei" 6 -}}
{{- $si := dict "n" -9 "u" -6 "m" -3 "" 0 "k" 3 "M" 6 "G" 9 "T" 12 "P" 15 "E" 18 -}}
{{- $k := 0 -}}
{{- if hasKey $bin $suffix -}}
{{- $k = int (get $bin $suffix) -}}
{{- else if hasKey $si $suffix -}}
{{- $p = add $p (get $si $suffix) -}}
{{- else -}}
{{- $es := regexFind "[0-9]+$" $suffix -}}
{{- $es = regexReplaceAll "^0+" $es "" -}}
{{- if gt (len $es) 18 -}}
{{- $es = "999999999999999999" -}}
{{- end -}}
{{- $ev := int64 (atoi (default "0" $es)) -}}
{{- if hasPrefix "-" (substr 1 (len $suffix) $suffix) -}}
{{- $ev = sub 0 $ev -}}
{{- end -}}
{{- $p = add $p $ev -}}
{{- end -}}
{{- $e := mul $k 10 -}}
{{- if eq $unit "milli" -}}
{{- $p = add $p 3 -}}
{{- else if eq $unit "MiB" -}}
{{- $e = sub $e 20 -}}
{{- else if eq $unit "GiB" -}}
{{- $e = sub $e 30 -}}
{{- end -}}
{{- if gt (add (len $m) $p) 40 -}}
{{- $st = "OVF" -}}
{{- else -}}
{{- if lt $e 0 -}}
{{- $j := int (sub 0 $e) -}}
{{- $p = sub $p $j -}}
{{- range $i := until (int (div $j 5)) -}}
{{- $m = include "uzi.decMulN" (dict "s" $m "f" 3125) -}}
{{- end -}}
{{- $f := 1 -}}
{{- range $i := until (int (mod $j 5)) -}}
{{- $f = mul $f 5 -}}
{{- end -}}
{{- $m = include "uzi.decMulN" (dict "s" $m "f" $f) -}}
{{- else if gt $e 0 -}}
{{- range $i := until (int (div $e 10)) -}}
{{- $m = include "uzi.decMulN" (dict "s" $m "f" 1024) -}}
{{- end -}}
{{- $f := 1 -}}
{{- range $i := until (int (mod $e 10)) -}}
{{- $f = mul $f 2 -}}
{{- end -}}
{{- $m = include "uzi.decMulN" (dict "s" $m "f" $f) -}}
{{- end -}}
{{- $ip := "" -}}
{{- if ge $p 0 -}}
{{- $ip = printf "%s%s" $m (repeat (int $p) "0") -}}
{{- else if gt (len $m) (sub 0 $p) -}}
{{- $ip = substr 0 (int (sub (len $m) (sub 0 $p))) $m -}}
{{- end -}}
{{- if gt (len $ip) 18 -}}
{{- $st = "OVF" -}}
{{- else if $ip -}}
{{- $res = $ip -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- if $st -}}{{- $st -}}{{- else -}}N:{{ $res }}{{- end -}}
{{- end -}}

{{- /*
  uzi.quantityFloorUnits: a Kubernetes quantity -> floor(value in unit) as a base-10
  integer string. Argument: a dict with "path" (the values path, for the error), "value",
  "unit" ("milli" | "MiB" | "GiB" | "count"), "allowZero" (bool) and "soft" (bool).
  An empty or unset value prints nothing in either mode (the caller then renders no env).
  Hard mode (soft false), the ceilings: malformed, negative, zero-result (unless
  allowZero) or overflowing values fail the render naming the path.
  Soft mode (soft true), the quotas: malformed, negative or overflowing values print
  nothing and never fail; the advisory consumer then reports the quota as unavailable.
  allowZero true prints "0" for zero and for values that floor to zero.
*/ -}}
{{- define "uzi.quantityFloorUnits" -}}
{{- $raw := printf "%v" .value -}}
{{- if and (ne $raw "") (ne $raw "<nil>") -}}
{{- $r := include "uzi.quantityFloorRaw" (dict "value" .value "unit" .unit) -}}
{{- $isN := hasPrefix "N:" $r -}}
{{- $n := trimPrefix "N:" $r -}}
{{- if .soft -}}
{{- if and $isN (or .allowZero (ne $n "0")) -}}{{- $n -}}{{- end -}}
{{- else if and $isN (or .allowZero (ne $n "0")) -}}
{{- $n -}}
{{- else if $isN -}}
{{- fail (printf "%s=%q floors to zero %s, so the ceiling it sets is unusable. Raise it to at least one whole %s." .path $raw .unit .unit) -}}
{{- else if eq $r "OVF" -}}
{{- fail (printf "%s=%q is too large: its value in %s must stay below 10^18." .path $raw .unit) -}}
{{- else -}}
{{- fail (printf "%s must be a positive Kubernetes quantity (e.g. 4, 500m, 32Gi, 50Gi, 1.5Gi), got %q" .path $raw) -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{- /*
  uzi.workerSizeEnv: the api Deployment's hosted-worker size env (PRD #4213), as a YAML
  list body, plus the validation of every enabled tier's LimitRange ceilings (it is also
  included from worker-invariants.yaml so a bad ceiling fails the render there, whether or
  not the api is rendered). Ceilings (cpu millicores, memory MiB, PVC GiB; the isolated
  lane has no PVC ceiling, its /data is ephemeralWorkerDataSize) are floored integers and
  fail the render when malformed or zero. Quota values (requests cpu millicores, requests
  memory MiB, deployments) are soft: zero renders "0", an unparsable one renders no env
  for that key and never fails, because the namespace templates quote these values into a
  ResourceQuota as-is on installs that predate this. An empty ceiling or quota value
  renders no env for that key.
*/ -}}
{{- define "uzi.workerSizeEnv" -}}
{{- $specs := list (dict "tier" "restricted" "upper" "RESTRICTED" "prefix" "workers" "cfg" .Values.workers "pvc" true) -}}
{{- if .Values.workers.docker.enabled -}}
{{- $specs = append $specs (dict "tier" "docker" "upper" "DOCKER" "prefix" "workers.docker" "cfg" .Values.workers.docker "pvc" true) -}}
{{- end -}}
{{- if include "uzi.isolatedLaneEnabled" . -}}
{{- $specs = append $specs (dict "tier" "isolated" "upper" "ISOLATED" "prefix" "workers.isolatedLane" "cfg" .Values.workers.isolatedLane "pvc" false) -}}
{{- end -}}
{{- $tiers := list -}}
{{- range $s := $specs -}}
{{- $tiers = append $tiers $s.tier -}}
{{- end }}
- name: UZI_WORKER_SIZE_TIERS
  value: {{ join "," $tiers | quote }}
{{- range $s := $specs }}
{{- $lr := $s.cfg.limitRange | default dict }}
{{- if $lr.enabled }}
{{- $max := $lr.max | default dict }}
{{- $cpu := include "uzi.quantityFloorUnits" (dict "path" (printf "%s.limitRange.max.cpu" $s.prefix) "value" $max.cpu "unit" "milli") }}
{{- if $cpu }}
- name: UZI_WORKER_SIZE_CEILING_{{ $s.upper }}_CPU_MILLICORES
  value: {{ $cpu | quote }}
{{- end }}
{{- $mem := include "uzi.quantityFloorUnits" (dict "path" (printf "%s.limitRange.max.memory" $s.prefix) "value" $max.memory "unit" "MiB") }}
{{- if $mem }}
- name: UZI_WORKER_SIZE_CEILING_{{ $s.upper }}_MEMORY_MIB
  value: {{ $mem | quote }}
{{- end }}
{{- if $s.pvc }}
{{- $pvc := include "uzi.quantityFloorUnits" (dict "path" (printf "%s.limitRange.maxPVCStorage" $s.prefix) "value" $lr.maxPVCStorage "unit" "GiB") }}
{{- if $pvc }}
- name: UZI_WORKER_SIZE_CEILING_{{ $s.upper }}_PVC_GIB
  value: {{ $pvc | quote }}
{{- end }}
{{- end }}
{{- end }}
{{- $q := $s.cfg.quota | default dict }}
{{- if $q.enabled }}
{{- $qcpu := include "uzi.quantityFloorUnits" (dict "path" "quota.requestsCPU" "value" $q.requestsCPU "unit" "milli" "allowZero" true "soft" true) }}
{{- if $qcpu }}
- name: UZI_WORKER_SIZE_QUOTA_{{ $s.upper }}_REQUESTS_CPU_MILLICORES
  value: {{ $qcpu | quote }}
{{- end }}
{{- $qmem := include "uzi.quantityFloorUnits" (dict "path" "quota.requestsMemory" "value" $q.requestsMemory "unit" "MiB" "allowZero" true "soft" true) }}
{{- if $qmem }}
- name: UZI_WORKER_SIZE_QUOTA_{{ $s.upper }}_REQUESTS_MEMORY_MIB
  value: {{ $qmem | quote }}
{{- end }}
{{- $qdep := include "uzi.quantityFloorUnits" (dict "path" "quota.deployments" "value" $q.deployments "unit" "count" "allowZero" true "soft" true) }}
{{- if $qdep }}
- name: UZI_WORKER_SIZE_QUOTA_{{ $s.upper }}_DEPLOYMENTS
  value: {{ $qdep | quote }}
{{- end }}
{{- end }}
{{- end }}
{{- if and .Values.workers.docker.enabled .Values.workers.docker.dindDataSize }}
- name: UZI_WORKER_DIND_DATA_SIZE_OVERRIDDEN
  value: "1"
{{- end }}
{{- end -}}

{{- /*
  uzi.dbStorageCapacityBytes: the managed database's storage size in bytes, which the
  api reads as DB_STORAGE_CAPACITY_BYTES (the admin-health db.size budget). simple reads
  database.simple.storage.size, cnpg reads postgres.cluster.storage.size, external
  renders "" (the chart does not know the size; set api.config.DB_STORAGE_CAPACITY_BYTES).
*/ -}}
{{- define "uzi.dbStorageCapacityBytes" -}}
{{- if eq .Values.database.mode "simple" -}}
{{- include "uzi.quantityToBytes" (dict "path" "database.simple.storage.size" "value" .Values.database.simple.storage.size) -}}
{{- else if eq .Values.database.mode "cnpg" -}}
{{- include "uzi.quantityToBytes" (dict "path" "postgres.cluster.storage.size" "value" .Values.postgres.cluster.storage.size) -}}
{{- end -}}
{{- end -}}

{{- /*
  uzi.apiConfigMapEnabled: whether the api ConfigMap is rendered, and so whether the api
  Deployment must envFrom it. ONE condition for both templates (api-configmap.yaml and
  api-deployment.yaml), so a key the ConfigMap carries always reaches the pod. Non-empty
  = true.
*/ -}}
{{- define "uzi.apiConfigMapEnabled" -}}
{{- if and .Values.api.enabled (or .Values.api.config .Values.forge.allowedBaseURLs (.Values.issueTracker).allowedBaseURLs (.Values.api.adminRunDebug).enabled .Values.releaseCheck (include "uzi.apiHostingEnabled" .) (include "uzi.dbStorageCapacityBytes" .)) -}}
true
{{- end -}}
{{- end -}}

{{/*
Gateway API Duration (GEP-2257, ^([0-9]{1,5}(h|m|s|ms)){1,4}$) to milliseconds, as a
decimal string. The caller has already checked the format with uzi.httpRouteTimeouts.
*/}}
{{- define "uzi.gatewayDurationMs" -}}
{{- $ms := 0 -}}
{{- range regexFindAll "[0-9]+(ms|h|m|s)" . -1 -}}
{{- $n := atoi (regexFind "^[0-9]+" .) -}}
{{- $u := regexFind "(ms|h|m|s)$" . -}}
{{- if eq $u "h" }}{{ $ms = add $ms (mul $n 3600000) }}{{ else if eq $u "m" }}{{ $ms = add $ms (mul $n 60000) }}{{ else if eq $u "s" }}{{ $ms = add $ms (mul $n 1000) }}{{ else }}{{ $ms = add $ms $n }}{{ end -}}
{{- end -}}
{{- $ms -}}
{{- end -}}

{{/*
Validate one Gateway API HTTPRouteTimeouts value (web.httpRoute.timeouts / rootTimeouts),
failing the render on: a key other than request/backendRequest, a value that is not a
Gateway API Duration, or backendRequest longer than request. Durations compare parsed
(300s == 5m), and a zero request ("0s") disables that timeout, so any backendRequest passes,
mirroring the HTTPRoute CRD's own rule. Call with (dict "path" "web.httpRoute.timeouts" "t" $t).
*/}}
{{- define "uzi.httpRouteTimeouts" -}}
{{- $path := .path -}}
{{- $t := .t -}}
{{- if not (kindIs "map" $t) -}}
{{- fail (printf "%s must be a map with request and/or backendRequest (Gateway API HTTPRouteTimeouts), got %v" $path $t) -}}
{{- end -}}
{{- range $k, $v := $t -}}
{{- if not (has $k (list "request" "backendRequest")) -}}
{{- fail (printf "%s.%s is not a Gateway API HTTPRouteTimeouts field: only request and backendRequest are allowed" $path $k) -}}
{{- end -}}
{{- if not (and (kindIs "string" $v) (regexMatch "^([0-9]{1,5}(h|m|s|ms)){1,4}$" $v)) -}}
{{- fail (printf "%s.%s is %v, not a Gateway API Duration (e.g. \"300s\", \"5m\", \"1h30m\"; quote it)" $path $k $v) -}}
{{- end -}}
{{- end -}}
{{- if and (hasKey $t "request") (hasKey $t "backendRequest") -}}
{{- $req := atoi (include "uzi.gatewayDurationMs" $t.request) -}}
{{- $be := atoi (include "uzi.gatewayDurationMs" $t.backendRequest) -}}
{{- if and (ne $req 0) (gt $be $req) -}}
{{- fail (printf "%s.backendRequest (%s) is longer than %s.request (%s): Gateway API requires backendRequest <= request (a request of \"0s\" disables that timeout)" $path $t.backendRequest $path $t.request) -}}
{{- end -}}
{{- end -}}
{{- end -}}
