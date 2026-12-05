#!/bin/sh
# Assert the chart's OpenShift/OKD knobs render what docs/openshift.md promises, and that
# a default install renders none of it.
#
# usage: scripts/assert-openshift-render.sh [chart-dir]
#
# Section (h) covers the isolated lane (PRD #1906 M6): its render guards, lane off,
# the two widening knobs, and its OVN pair. It also covers the operator-listed provider
# gateway hosts (PRD #4322 M3 D41, workers.isolatedLane.providerHosts): the api env, the
# Antrea and OVN allow sets, the OVN rule order, the host grammar (shared with the api's
# parser through fixtures/isolated-provider-hosts/cases.json) and the reserved env key.
# Those hosts are held to two whole-render properties as well, not only to one property
# at a time: (1) the two-host render (Antrea, OVN, and OVN without the EgressFirewall API),
# minus exactly the provider rules and the api env entry, equals the render without
# providerHosts at the same pinned values, so at that values point nothing else in any
# document, and no extra document, moves with the list; (2) the lane namespace holds exactly
# the lane's policy objects and the render has no cluster-scoped network policy, checked on
# the Antrea and OVN renders with and without hosts and on both OVN renders without the
# EgressFirewall API (default-deny alone there). The lane's networking.k8s.io/v1
# NetworkPolicy objects are also compared directly, with and without hosts, and the
# default-deny floor itself must be identical under Antrea and OVN, with and without the
# EgressFirewall API and with and without hosts (its three egress rules pinned on the
# Antrea reference), so an OVN-only widening of the floor cannot hide behind a render
# that is widened on both sides of a comparison. Each of these checks is
# proven on planted defects (a widening rule, a Pass rule, a new cluster-scoped policy,
# a renamed EgressFirewall, an extra NetworkPolicy, a lane pair without its API, an extra
# NetworkPolicy without the API, an allow-all rule in the floor without the API), exit 2
# when one does not trip.
#
# WHY THIS EXISTS. Every knob here is off by default and targets a cluster no CI job
# runs (OpenShift admission, OVN-Kubernetes, a Gateway API implementation). A template
# edit that dropped a rule, reordered the EgressFirewall, or lost a fail-guard would still
# render and lint clean, and the first signal would be a hosted worker that cannot start
# or cannot reach its forge on someone's cluster. So each property below is asserted on
# the parsed render, including the guards that must REFUSE to render.
#
# OFFLINE, AND NON-VACUOUS. `helm template` against a temp copy of the chart with the
# CNPG subchart dependency stripped (postgres is off in every render here), so no OCI
# pull is needed. A query that finds nothing where an object must exist is a BROKEN
# INSTRUMENT (exit 2), never a pass.
#
# EXIT CODES (the assert-drain-knobs-render.sh convention):
#     2 = the instrument is broken (helm/yq/chart missing, or an expected object absent)
#     1 = a property does not hold
#     0 = every property holds
set -eu

CDPATH=''
SCRIPT_DIR=$(cd -- "$(dirname -- "$0")" && pwd)
CHART_DIR="${1:-$SCRIPT_DIR/../deploy/chart}"

command -v helm >/dev/null 2>&1 || { echo "BROKEN: helm not on PATH" >&2; exit 2; }
command -v yq >/dev/null 2>&1 || { echo "BROKEN: yq (mikefarah v4) not on PATH" >&2; exit 2; }
[ -f "$CHART_DIR/Chart.yaml" ] || { echo "BROKEN: no Chart.yaml under $CHART_DIR" >&2; exit 2; }

WORK=$(mktemp -d)
trap 'rm -rf "$WORK"' EXIT INT TERM

CHART="$WORK/chart"
cp -R "$CHART_DIR" "$CHART"
rm -f "$CHART/Chart.lock"
rm -rf "$CHART/charts"
awk '
  BEGIN { skip = 0 }
  /^dependencies:/ { skip = 1; next }
  skip && /^[^[:space:]-]/ { skip = 0 }
  skip { next }
  { print }
' "$CHART_DIR/Chart.yaml" > "$CHART/Chart.yaml"

# Values shared by every worker-enabled render. A generic forge plus the TLS pairing the
# chart requires whenever workers are on.
cat > "$WORK/workers.yaml" <<'EOF'
forge:
  allowedBaseURLs: [https://git.example.com:8443, https://github.com]
api:
  tls:
    enabled: true
workers:
  enabled: true
  docker:
    enabled: true
    networkPolicy:
      enabled: true
      podCIDR: 10.128.0.0/14
      serviceCIDR: 172.30.0.0/16
      linkLocalCIDR: 169.254.0.0/16
EOF

fail=0
ok() { echo "OK: $1"; }
bad() { echo "FAIL: $1" >&2; fail=1; }

# render <out> [helm args...]: render or exit 2 (a render that must succeed and did not).
render() {
  _out="$1"; shift
  if ! helm template uzi "$CHART" --namespace uzi "$@" > "$_out" 2> "$_out.err"; then
    echo "BROKEN: a render that must succeed failed: helm template $*" >&2
    cat "$_out.err" >&2
    exit 2
  fi
}

# refuse <needle> [helm args...]: the render must FAIL, with a message containing needle.
refuse() {
  _needle="$1"; shift
  if helm template uzi "$CHART" --namespace uzi "$@" > /dev/null 2> "$WORK/refuse.err"; then
    bad "render succeeded but must refuse ($_needle): helm template $*"
  elif grep -F -q -- "$_needle" "$WORK/refuse.err"; then
    ok "refuses to render: $_needle"
  else
    bad "render failed, but not with the expected guard ($_needle):"
    cat "$WORK/refuse.err" >&2
  fi
}

# q <file> <yq expression>: evaluate across every document.
q() { yq ea "$2" "$1"; }
# qj <file> <yq expression>: the same, as one-line JSON (for exact-structure comparisons).
qj() { yq ea -o=json -I=0 "$2" "$1"; }

# count <file> <kind> [name]: number of rendered objects of that kind (and name).
count() {
  if [ $# -eq 3 ]; then
    q "$1" "[select(.kind == \"$2\" and .metadata.name == \"$3\")] | length"
  else
    q "$1" "[select(.kind == \"$2\")] | length"
  fi
}

# --- (a) defaults render none of it ------------------------------------------------------
render "$WORK/default.yaml" -f "$WORK/workers.yaml" --set workers.fqdnEgress.enabled=true
for k in HTTPRoute EgressFirewall SecurityContextConstraints; do
  [ "$(count "$WORK/default.yaml" "$k")" = 0 ] && ok "default render has no $k" || bad "default render carries a $k"
done
[ "$(count "$WORK/default.yaml" NetworkPolicy uzi-worker-egress)" = 1 ] || { echo "BROKEN: default render lost the Antrea worker-egress policy" >&2; exit 2; }
ok "default provider is antrea (crd.antrea.io worker-egress present)"
n=$(q "$WORK/default.yaml" '[select(.kind == "Namespace") | .metadata.labels | select(has("security.openshift.io/scc.podSecurityLabelSync"))] | length')
[ "$n" = 0 ] && ok "default namespaces carry no OpenShift label-sync opt-out" || bad "default namespaces carry the OpenShift label-sync opt-out"
ports=$(q "$WORK/default.yaml" '[select(.kind == "NetworkPolicy" and .apiVersion == "networking.k8s.io/v1") | .spec.egress[]? | select(.to[]?.namespaceSelector.matchLabels."kubernetes.io/metadata.name" == "kube-system") | .ports[].port] | unique | join(",")')
[ -n "$ports" ] || { echo "BROKEN: no DNS egress rule found in the default worker policies" >&2; exit 2; }
[ "$ports" = 53 ] && ok "default DNS egress port is 53" || bad "default DNS egress ports are '$ports', expected 53"

# --- (b) HTTPRoute ----------------------------------------------------------------------
refuse "web.httpRoute.enabled and web.ingress.enabled are both true" \
  --set web.httpRoute.enabled=true --set 'web.httpRoute.parentRefs[0].name=shared'
refuse "web.httpRoute.parentRefs is empty" \
  --set web.httpRoute.enabled=true --set web.ingress.enabled=false
render "$WORK/route.yaml" --set web.httpRoute.enabled=true --set web.ingress.enabled=false \
  --set 'web.httpRoute.parentRefs[0].name=shared' --set 'web.httpRoute.parentRefs[0].namespace=gateway-system' \
  --set 'web.httpRoute.hostnames[0]=uzi.example.com'
[ "$(count "$WORK/route.yaml" HTTPRoute uzi-web)" = 1 ] || { echo "BROKEN: HTTPRoute uzi-web absent" >&2; exit 2; }
[ "$(count "$WORK/route.yaml" Ingress)" = 0 ] && ok "HTTPRoute render has no Ingress" || bad "HTTPRoute render still carries an Ingress"
got=$(q "$WORK/route.yaml" 'select(.kind == "HTTPRoute") | [.spec.hostnames[0], .spec.parentRefs[0].name, .spec.parentRefs[0].namespace, .spec.rules[0].matches[0].path.type, .spec.rules[0].matches[0].path.value, .spec.rules[0].backendRefs[0].name, .spec.rules[0].backendRefs[0].port] | join(" ")')
want="uzi.example.com shared gateway-system PathPrefix / uzi-web 80"
[ "$got" = "$want" ] && ok "HTTPRoute routes uzi.example.com / to uzi-web:80 via gateway-system/shared" || bad "HTTPRoute renders '$got', expected '$want'"

# web.httpRoute.timeouts / rootTimeouts (#4401): opt-in Gateway API HTTPRouteTimeouts.
# Empty (the default) must render exactly today's route: one PathPrefix / rule, no timeouts.
ROUTE_ARGS="--set web.httpRoute.enabled=true --set web.ingress.enabled=false --set web.httpRoute.parentRefs[0].name=shared --set web.httpRoute.parentRefs[0].namespace=gateway-system --set web.httpRoute.hostnames[0]=uzi.example.com"
# routespec <out> [helm args...]: render the route args plus extras, keep the HTTPRoute .spec as JSON.
routespec() {
  _o="$1"; shift
  # shellcheck disable=SC2086 # ROUTE_ARGS is a word list of fixed helm flags
  render "$_o.yaml" $ROUTE_ARGS "$@"
  [ "$(count "$_o.yaml" HTTPRoute uzi-web)" = 1 ] || { echo "BROKEN: HTTPRoute uzi-web absent ($*)" >&2; exit 2; }
  qj "$_o.yaml" 'select(.kind == "HTTPRoute") | .spec' > "$_o.json"
}
routespec "$WORK/rt-empty"
want='{"parentRefs":[{"name":"shared","namespace":"gateway-system"}],"hostnames":["uzi.example.com"],"rules":[{"matches":[{"path":{"type":"PathPrefix","value":"/"}}],"backendRefs":[{"name":"uzi-web","port":80}]}]}'
[ "$(cat "$WORK/rt-empty.json")" = "$want" ] && ok "empty web.httpRoute.timeouts renders today's route spec (one PathPrefix / rule, no timeouts)" \
  || bad "empty timeouts renders spec '$(cat "$WORK/rt-empty.json")', expected '$want'"
q "$WORK/rt-empty.yaml" 'select(.kind == "HTTPRoute")' > "$WORK/rt-empty.route"
routespec "$WORK/rt-explicit" --set-json 'web.httpRoute.timeouts={}' --set-json 'web.httpRoute.rootTimeouts={}'
q "$WORK/rt-explicit.yaml" 'select(.kind == "HTTPRoute")' > "$WORK/rt-explicit.route"
cmp -s "$WORK/rt-empty.route" "$WORK/rt-explicit.route" && ok "explicit {} timeouts render the HTTPRoute byte-identical to the default" \
  || bad "explicit {} timeouts change the HTTPRoute render"

routespec "$WORK/rt-files" --set-json 'web.httpRoute.timeouts={"request":"300s","backendRequest":"300s"}'
got=$(q "$WORK/rt-files.yaml" 'select(.kind == "HTTPRoute") | .spec.rules | length')
[ "$got" = 2 ] && ok "set timeouts render a second route rule" || bad "set timeouts render $got rules, expected 2"
got=$(qj "$WORK/rt-files.yaml" 'select(.kind == "HTTPRoute") | .spec.rules[0]')
want='{"matches":[{"path":{"type":"PathPrefix","value":"/"}}],"backendRefs":[{"name":"uzi-web","port":80}]}'
[ "$got" = "$want" ] && ok "the PathPrefix / rule stays unchanged, without timeouts" || bad "rules[0] renders '$got', expected '$want'"
got=$(q "$WORK/rt-files.yaml" 'select(.kind == "HTTPRoute") | .spec.rules[1] | [.matches[0].path.type, .matches[0].path.value, .backendRefs[0].name, .backendRefs[0].port, .timeouts.request, .timeouts.backendRequest, (.timeouts | keys | length)] | join(" ")')
want="Exact /api/v1/files uzi-web 80 300s 300s 2"
[ "$got" = "$want" ] && ok "timeouts render on an Exact /api/v1/files rule to uzi-web:80" || bad "files rule renders '$got', expected '$want'"

routespec "$WORK/rt-req" --set-json 'web.httpRoute.timeouts={"request":"300s"}'
got=$(qj "$WORK/rt-req.yaml" 'select(.kind == "HTTPRoute") | .spec.rules[1].timeouts')
[ "$got" = '{"request":"300s"}' ] && ok "request alone renders no backendRequest" || bad "request-only timeouts render '$got'"

routespec "$WORK/rt-root" --set-json 'web.httpRoute.rootTimeouts={"request":"60s"}'
got=$(q "$WORK/rt-root.yaml" 'select(.kind == "HTTPRoute") | [(.spec.rules | length), .spec.rules[0].matches[0].path.value, .spec.rules[0].timeouts.request] | join(" ")')
[ "$got" = "1 / 60s" ] && ok "rootTimeouts render on the PathPrefix / rule only" || bad "rootTimeouts render '$got', expected '1 / 60s'"

# /api/ws routing is unchanged: no render grows a rule of its own for it.
for f in rt-empty rt-files rt-req rt-root; do
  n=$(q "$WORK/$f.yaml" '[select(.kind == "HTTPRoute") | .spec.rules[].matches[].path.value | select(test("^/api/ws"))] | length')
  [ "$n" = 0 ] || bad "$f renders an /api/ws rule"
done
ok "no render adds an /api/ws rule (WebSocket stays on PathPrefix /)"

# Validation (#4404): a falsy non-map must fail with its value path, not be skipped by a
# truthiness guard and silently render no timeouts. {} stays "off" (checked above).
for k in timeouts rootTimeouts; do
  for v in false '[]' '""' 0; do
    refuse "web.httpRoute.$k must be a map" $ROUTE_ARGS --set-json "web.httpRoute.$k=$v"
  done
done

# Validation: backendRequest <= request on parsed durations; request "0s" disables it.
refuse "web.httpRoute.timeouts.backendRequest (301s) is longer than web.httpRoute.timeouts.request (300s)" \
  $ROUTE_ARGS --set-json 'web.httpRoute.timeouts={"request":"300s","backendRequest":"301s"}'
refuse "web.httpRoute.rootTimeouts.backendRequest (2m) is longer than web.httpRoute.rootTimeouts.request (90s)" \
  $ROUTE_ARGS --set-json 'web.httpRoute.rootTimeouts={"request":"90s","backendRequest":"2m"}'
refuse "web.httpRoute.timeouts.request is 5 minutes, not a Gateway API Duration" \
  $ROUTE_ARGS --set-json 'web.httpRoute.timeouts={"request":"5 minutes"}'
refuse "web.httpRoute.timeouts.idle is not a Gateway API HTTPRouteTimeouts field" \
  $ROUTE_ARGS --set-json 'web.httpRoute.timeouts={"idle":"5s"}'
routespec "$WORK/rt-units" --set-json 'web.httpRoute.timeouts={"request":"5m","backendRequest":"300s"}'
ok "equivalent units pass (request 5m, backendRequest 300s)"
routespec "$WORK/rt-zero" --set-json 'web.httpRoute.timeouts={"request":"0s","backendRequest":"600s"}'
ok "request 0s (disabled) allows a finite backendRequest"
routespec "$WORK/rt-multi" --set-json 'web.httpRoute.timeouts={"request":"1h2m","backendRequest":"3700s"}'
ok "multi-part durations compare parsed (request 1h2m >= backendRequest 3700s)"
routespec "$WORK/rt-ms" --set-json 'web.httpRoute.timeouts={"request":"1s","backendRequest":"500ms"}'
ok "millisecond durations parse as ms, not minutes (request 1s >= backendRequest 500ms)"
refuse "web.httpRoute.timeouts.backendRequest (1s) is longer than web.httpRoute.timeouts.request (500ms)" \
  $ROUTE_ARGS --set-json 'web.httpRoute.timeouts={"request":"500ms","backendRequest":"1s"}'

# --- (c) nulled pod ids are omitted, the rest of the posture stays -----------------------
cat > "$WORK/nullids.yaml" <<'EOF'
api_podSecurityContext: {runAsUser: null, runAsGroup: null, fsGroup: null}
web_podSecurityContext: {runAsUser: null, runAsGroup: null, fsGroup: null}
controller_podSecurityContext: {runAsUser: null, runAsGroup: null, fsGroup: null}
database:
  simple:
    podSecurityContext: {runAsUser: null, runAsGroup: null, fsGroup: null}
EOF
render "$WORK/nullids.yaml.out" -f "$WORK/workers.yaml" -f "$WORK/nullids.yaml"
for d in uzi-api uzi-web uzi-controller uzi-postgres; do
  sc=$(q "$WORK/nullids.yaml.out" "select((.kind == \"Deployment\" or .kind == \"StatefulSet\") and .metadata.name == \"$d\") | .spec.template.spec.securityContext")
  [ -n "$sc" ] && [ "$sc" != null ] || { echo "BROKEN: no pod securityContext rendered for $d" >&2; exit 2; }
  pinned=$(printf '%s\n' "$sc" | yq '[has("runAsUser"), has("runAsGroup"), has("fsGroup")] | any')
  keep=$(printf '%s\n' "$sc" | yq '.runAsNonRoot == true and .seccompProfile.type == "RuntimeDefault"')
  [ "$pinned" = false ] && [ "$keep" = true ] && ok "$d omits nulled ids, keeps runAsNonRoot + seccomp" || bad "$d securityContext is: $sc"
done

# --- (d) configurable DNS ports -----------------------------------------------------------
# The documented OpenShift DNS peer (docs/openshift.md). `k8s-app: null` is load-bearing:
# Helm DEEP-MERGES maps, so without it the chart default `k8s-app: kube-dns` survives next
# to the OpenShift label and the selector matches no DNS pod (every lookup times out).
cat > "$WORK/dns-values.yaml" <<'EOF'
workers:
  networkPolicy:
    dns:
      namespace: openshift-dns
      podSelector:
        dns.operator.openshift.io/daemonset-dns: default
        k8s-app: null
      ports: [5353]
EOF
render "$WORK/dns.yaml" -f "$WORK/workers.yaml" -f "$WORK/dns-values.yaml"
got=$(q "$WORK/dns.yaml" '[select(.kind == "NetworkPolicy" and .apiVersion == "networking.k8s.io/v1") | .spec.egress[]? | select(.to[]?.namespaceSelector.matchLabels."kubernetes.io/metadata.name" == "openshift-dns") | .ports[] | .protocol + "/" + (.port | tostring)] | sort | join(",")')
[ -n "$got" ] || { echo "BROKEN: no openshift-dns egress rule rendered" >&2; exit 2; }
[ "$got" = "TCP/5353,TCP/5353,UDP/5353,UDP/5353" ] && ok "both worker policies allow DNS on UDP+TCP 5353 only" || bad "DNS egress renders '$got'"
got=$(q "$WORK/dns.yaml" '[select(.kind == "NetworkPolicy" and .apiVersion == "networking.k8s.io/v1") | .spec.egress[]? | .to[]? | select(.namespaceSelector.matchLabels."kubernetes.io/metadata.name" == "openshift-dns") | .podSelector.matchLabels | to_entries | map(.key + "=" + .value) | join("+")] | unique | join(",")')
[ "$got" = "dns.operator.openshift.io/daemonset-dns=default" ] && ok "the DNS peer selects ONLY the OpenShift DNS label (chart-default k8s-app removed)" || bad "DNS peer podSelector renders '$got' (a leftover k8s-app label matches no OpenShift DNS pod)"

# --- (e) OVN provider ---------------------------------------------------------------------
refuse "is not supported" -f "$WORK/workers.yaml" --set workers.fqdnEgress.enabled=true --set workers.fqdnEgress.provider=calico
refuse "workers.fqdnEgress.ovn.exceptCIDRs is empty" -f "$WORK/workers.yaml" --set workers.fqdnEgress.enabled=true --set workers.fqdnEgress.provider=ovn
OVNSET="--set workers.fqdnEgress.enabled=true --set workers.fqdnEgress.provider=ovn --set workers.fqdnEgress.ovn.exceptCIDRs={10.128.0.0/14,172.30.0.0/16,192.0.2.0/24,169.254.0.0/16}"
# shellcheck disable=SC2086 # OVNSET is a deliberate word list of --set flags
refuse "is a wildcard, and workers.fqdnEgress.ovn.allowWildcards is false" -f "$WORK/workers.yaml" $OVNSET
# An exact-host list renders without the wildcard opt-in.
# shellcheck disable=SC2086
render "$WORK/ovn-exact.yaml" -f "$WORK/workers.yaml" $OVNSET \
  --set 'workers.fqdnEgress.allowFQDNs[0].name=allow-anthropic' --set 'workers.fqdnEgress.allowFQDNs[0].fqdn=api.anthropic.com' \
  --set 'workers.fqdnEgress.allowFQDNs[0].ports[0]=443'
got=$(q "$WORK/ovn-exact.yaml" 'select(.kind == "EgressFirewall") | [.spec.egress[] | select(.type == "Allow") | .to.dnsName] | map(select(test("[*]"))) | length')
[ "$got" = 0 ] && ok "exact-host allowFQDNs render under provider ovn without allowWildcards" || bad "exact-host render still carries $got wildcard entries"
# shellcheck disable=SC2086
render "$WORK/ovn.yaml" -f "$WORK/workers.yaml" $OVNSET --set workers.fqdnEgress.ovn.allowWildcards=true
[ "$(count "$WORK/ovn.yaml" EgressFirewall default)" = 1 ] || { echo "BROKEN: EgressFirewall default absent under provider ovn" >&2; exit 2; }
[ "$(q "$WORK/ovn.yaml" '[select(.apiVersion == "crd.antrea.io/v1beta1")] | length')" = 0 ] && ok "provider ovn renders no Antrea policy" || bad "provider ovn still renders an Antrea policy"
ns=$(q "$WORK/ovn.yaml" 'select(.kind == "EgressFirewall") | .metadata.namespace')
[ "$ns" = uzi-workers ] && ok "EgressFirewall lives in the kube-native worker namespace" || bad "EgressFirewall namespace is '$ns'"
first=$(q "$WORK/ovn.yaml" 'select(.kind == "EgressFirewall") | .spec.egress[0] | .type + " " + .to.cidrSelector')
last=$(q "$WORK/ovn.yaml" 'select(.kind == "EgressFirewall") | .spec.egress[-1] | .type + " " + .to.cidrSelector')
[ "$first" = "Deny 169.254.169.254/32" ] && ok "EgressFirewall starts with the deny belt" || bad "EgressFirewall first rule is '$first'"
[ "$last" = "Deny 0.0.0.0/0" ] && ok "EgressFirewall ends with Deny 0.0.0.0/0" || bad "EgressFirewall last rule is '$last'"
forge=$(q "$WORK/ovn.yaml" 'select(.kind == "EgressFirewall") | [.spec.egress[] | select(.to.dnsName == "git.example.com" or .to.dnsName == "github.com") | .to.dnsName + ":" + (.ports[0].port | tostring)] | join(",")')
[ "$forge" = "git.example.com:8443,github.com:443" ] && ok "derived forge hosts allowed on their own ports" || bad "derived forge allows render '$forge'"
wild=$(q "$WORK/ovn.yaml" 'select(.kind == "EgressFirewall") | [.spec.egress[] | select(.to.dnsName == "*.anthropic.com")] | length')
[ "$wild" = 1 ] && ok "allowFQDNs carried into the EgressFirewall" || bad "allowFQDNs entry *.anthropic.com missing"
# Provider PARITY: the OVN allow set (dnsName + ports) must equal the Antrea allow set
# (fqdn + ports) for the same values. assert-chart-render.sh proves the Antrea set is
# complete and correctly shaped (canonical hosts, forge hosts, the exact Codex trio on
# 443); equality carries every one of those properties over to OVN without restating them.
antrea_set=$(q "$WORK/default.yaml" '[select(.apiVersion == "crd.antrea.io/v1beta1" and .metadata.name == "uzi-worker-egress") | .spec.egress[] | select(.action == "Allow") | .to[0].fqdn + ":" + ([.ports[] | .protocol + "/" + (.port | tostring)] | join("+"))] | sort | join(",")')
ovn_set=$(q "$WORK/ovn.yaml" '[select(.kind == "EgressFirewall") | .spec.egress[] | select(.type == "Allow") | .to.dnsName + ":" + ([.ports[] | .protocol + "/" + (.port | tostring)] | join("+"))] | sort | join(",")')
[ -n "$antrea_set" ] || { echo "BROKEN: empty Antrea allow set" >&2; exit 2; }
[ "$antrea_set" = "$ovn_set" ] && ok "OVN allow set equals the Antrea allow set ($(printf '%s' "$ovn_set" | tr ',' '\n' | wc -l | tr -d ' ') entries)" || bad "provider allow sets diverge: antrea='$antrea_set' ovn='$ovn_set'"
antrea_deny=$(q "$WORK/default.yaml" '[select(.apiVersion == "crd.antrea.io/v1beta1" and .metadata.name == "uzi-worker-egress") | .spec.egress[] | select(.action == "Drop") | .to[0].ipBlock.cidr] | join(",")')
ovn_deny=$(q "$WORK/ovn.yaml" '[select(.kind == "EgressFirewall") | .spec.egress[:-1][] | select(.type == "Deny") | .to.cidrSelector] | join(",")')
[ "$antrea_deny" = "$ovn_deny" ] && ok "OVN deny belt equals the Antrea deny belt, in order" || bad "deny belts diverge: antrea='$antrea_deny' ovn='$ovn_deny'"
exc=$(q "$WORK/ovn.yaml" 'select(.kind == "NetworkPolicy" and .metadata.name == "uzi-worker-external-egress") | .spec.egress[0].to[0].ipBlock | .cidr + " except " + (.except | join(","))')
[ "$exc" = "0.0.0.0/0 except 10.128.0.0/14,172.30.0.0/16,192.0.2.0/24,169.254.0.0/16" ] && ok "external-egress NetworkPolicy excludes the in-cluster and host ranges" || bad "external-egress NetworkPolicy renders '$exc'"

# --- (f) openshift.enabled -----------------------------------------------------------------
# The FULL SCC envelope, in both postures. Any field here that loosens widens what a worker
# pod may do; any that tightens (a missing volume type, a lost capability) stops the
# controller-rendered pods from being admitted. Both directions are regressions.
# scc_env <file>: one line per field, stable order, for an exact comparison.
scc_env() {
  # Extract the one SCC document first, then evaluate a single array expression on it:
  # a comma list at the top of a multi-document `yq ea` fans out combinatorially.
  q "$1" 'select(.kind == "SecurityContextConstraints" and .metadata.name == "uzi-worker")' > "$WORK/scc-one.yaml"
  yq '[
    "privileged=" + (.allowPrivilegedContainer | tostring),
    "escalation=" + (.allowPrivilegeEscalation | tostring),
    "hostDir=" + (.allowHostDirVolumePlugin | tostring),
    "hostIPC=" + (.allowHostIPC | tostring),
    "hostNetwork=" + (.allowHostNetwork | tostring),
    "hostPID=" + (.allowHostPID | tostring),
    "hostPorts=" + (.allowHostPorts | tostring),
    "runAsUser=" + .runAsUser.type + ":" + ((.runAsUser.uidRangeMin // "") | tostring) + "-" + ((.runAsUser.uidRangeMax // "") | tostring),
    "fsGroup=" + .fsGroup.type + ":" + ([.fsGroup.ranges[] | (.min | tostring) + "-" + (.max | tostring)] | join(",")),
    "supplementalGroups=" + .supplementalGroups.type,
    "seLinux=" + .seLinuxContext.type,
    "seccomp=" + (.seccompProfiles | join(",")),
    "volumes=" + (.volumes | sort | join(",")),
    "allowedCaps=" + ((.allowedCapabilities // []) | sort | join(",")),
    "defaultAddCaps=" + ((.defaultAddCapabilities // []) | join(",")),
    "requiredDropCaps=" + ((.requiredDropCapabilities // []) | join(",")),
    "users=" + ((.users // []) | length | tostring) + " groups=" + ((.groups // []) | length | tostring)
  ] | .[]' "$WORK/scc-one.yaml"
}
COMMON="privileged=false
escalation=false
hostDir=false
hostIPC=false
hostNetwork=false
hostPID=false
hostPorts=false"
TAIL="fsGroup=MustRunAs:10001-10001
supplementalGroups=RunAsAny
seLinux=MustRunAs
seccomp=runtime/default
volumes=emptyDir,persistentVolumeClaim,secret"
render "$WORK/os.yaml" -f "$WORK/workers.yaml" --set openshift.enabled=true --set workers.secretMountPath=/run/uzi-secrets --set workers.image.tag=0.85.0-rc.2
[ "$(count "$WORK/os.yaml" SecurityContextConstraints uzi-worker)" = 1 ] || { echo "BROKEN: SCC uzi-worker absent" >&2; exit 2; }
want="$COMMON
runAsUser=MustRunAsRange:10001-10001
$TAIL
allowedCaps=
defaultAddCaps=
requiredDropCaps=ALL
users=0 groups=0"
got=$(scc_env "$WORK/os.yaml")
[ "$got" = "$want" ] && ok "single-uid SCC envelope is exact (uid/fsGroup 10001, no caps, drop ALL, 3 volume types, no host access)" || bad "single-uid SCC envelope differs:
--- want
$want
--- got
$got"
render "$WORK/os-split.yaml" -f "$WORK/workers.yaml" --set openshift.enabled=true --set workers.secretMountPath=/run/uzi-secrets --set workers.image.tag=0.85.0-rc.2 --set workers.uidSplit.enabled=true
want="$COMMON
runAsUser=RunAsAny:-
$TAIL
allowedCaps=CHOWN,DAC_OVERRIDE,FOWNER,SETGID,SETPCAP,SETUID
defaultAddCaps=
requiredDropCaps=ALL
users=0 groups=0"
got=$(scc_env "$WORK/os-split.yaml")
[ "$got" = "$want" ] && ok "uid-split SCC envelope is exact (root allowed, exactly the rendered caps, drop ALL)" || bad "uid-split SCC envelope differs:
--- want
$want
--- got
$got"
got=$(q "$WORK/os.yaml" '[select(.kind == "Role" and (.metadata.name == "uzi-worker-scc" or .metadata.name == "uzi-worker-docker-scc")) | .metadata.namespace + "=" + .rules[0].resourceNames[0] + "/" + .rules[0].verbs[0]] | sort | join(",")')
[ "$got" = "uzi-workers-docker=privileged/use,uzi-workers=uzi-worker/use" ] && ok "SCC use grants: docker tier -> privileged, kube-native -> uzi-worker" || bad "SCC Roles render '$got'"
got=$(q "$WORK/os.yaml" '[select(.kind == "RoleBinding" and (.metadata.name == "uzi-worker-scc" or .metadata.name == "uzi-worker-docker-scc")) | .subjects[0].namespace + ":" + .subjects[0].name] | sort | join(",")')
[ "$got" = "uzi-workers-docker:uzi-hosted-worker,uzi-workers:uzi-hosted-worker" ] && ok "SCC grants bind only the worker ServiceAccounts" || bad "SCC RoleBindings render '$got'"
n=$(q "$WORK/os.yaml" '[select(.kind == "ClusterRole" or .kind == "ClusterRoleBinding") | select(.metadata.name | test("scc"))] | length')
[ "$n" = 0 ] && ok "SCC grants are namespaced (no ClusterRole/ClusterRoleBinding)" || bad "found $n cluster-scoped SCC grants"
n=$(q "$WORK/os.yaml" '[select(.kind == "Namespace") | select(.metadata.labels."security.openshift.io/scc.podSecurityLabelSync" == "false")] | length')
[ "$n" = 2 ] && ok "both worker namespaces opt out of OpenShift label sync" || bad "label-sync opt-out on $n namespaces, expected 2"
n=$(q "$WORK/os.yaml" '[select(.kind == "Role") | .rules[]?.resourceNames[]? | select(. == "anyuid")] | length')
[ "$n" = 0 ] && ok "no anyuid grant" || bad "a Role grants anyuid"

# --- (g) workers.secretMountPath (issue #1761) ------------------------------------------------
# CRI-O on OpenShift shadows a volume at /run/secrets, so the join-token Secret mount must
# move there, and openshift.enabled must not render without it.
ctrl_env() { q "$1" '[select(.kind == "Deployment" and .metadata.name == "uzi-controller") | .spec.template.spec.containers[0].env[]? | select(.name == "UZI_WORKER_SECRET_MOUNT_PATH") | .value] | join(",")'; }
render "$WORK/sm-default.yaml" -f "$WORK/workers.yaml"
[ -z "$(ctrl_env "$WORK/sm-default.yaml")" ] && ok "default: the controller carries no UZI_WORKER_SECRET_MOUNT_PATH (worker pods unchanged)" || bad "default render sets UZI_WORKER_SECRET_MOUNT_PATH"
render "$WORK/sm-custom.yaml" -f "$WORK/workers.yaml" --set workers.secretMountPath=/run/uzi-secrets --set workers.image.tag=0.85.0-rc.2
[ "$(ctrl_env "$WORK/sm-custom.yaml")" = "/run/uzi-secrets" ] && ok "a custom secretMountPath reaches the controller env" || bad "custom secretMountPath renders '$(ctrl_env "$WORK/sm-custom.yaml")'"
refuse "openshift.enabled requires workers.secretMountPath" -f "$WORK/workers.yaml" --set openshift.enabled=true
refuse "openshift.enabled requires workers.secretMountPath" -f "$WORK/workers.yaml" --set openshift.enabled=true --set workers.secretMountPath=/run/secrets
refuse "must be a single lower-case directory directly under /run" -f "$WORK/workers.yaml" --set workers.secretMountPath=/data/secrets
refuse "must be a single lower-case directory directly under /run" -f "$WORK/workers.yaml" --set workers.secretMountPath=/run/uzi-secrets/
# A relocated Secret needs a worker image whose guardrails know the new directory: an older
# image STARTS (it reads UZI_WORKER_TOKEN_FILE) but screens only /run/secrets/.
refuse "needs a worker image >= 0.85.0-rc.2" -f "$WORK/workers.yaml" --set workers.secretMountPath=/run/uzi-secrets --set workers.image.tag=0.85.0-rc.1
refuse "needs a worker image >= 0.85.0-rc.2" -f "$WORK/workers.yaml" --set workers.secretMountPath=/run/uzi-secrets --set workers.image.tag=0.84.0
refuse "is not a semver version" -f "$WORK/workers.yaml" --set workers.secretMountPath=/run/uzi-secrets --set workers.image.tag=dev
refuse "needs a worker image >= 0.85.0-rc.2" -f "$WORK/workers.yaml" --set workers.secretMountPath=/run/uzi-secrets --set workers.image.tag=0.85.0-rc.1 --set workers.secretMountPathAllowUnversionedImage=true
for tag in 0.85.0-rc.2 0.85.0-rc.10 0.85.0 0.86.0-rc.1; do
  render "$WORK/sm-tag.yaml" -f "$WORK/workers.yaml" --set workers.secretMountPath=/run/uzi-secrets --set "workers.image.tag=$tag"
  ok "a relocated Secret renders with worker image $tag"
done
render "$WORK/sm-unver.yaml" -f "$WORK/workers.yaml" --set workers.secretMountPath=/run/uzi-secrets --set workers.image.tag=dev --set workers.secretMountPathAllowUnversionedImage=true
[ "$(q "$WORK/sm-unver.yaml" '[select(.kind == "Deployment" and .metadata.name == "uzi-controller") | .spec.template.spec.containers[0].env[]? | select(.name == "UZI_WORKER_SECRET_MOUNT_ALLOW_UNVERSIONED_IMAGE") | .value] | join(",")')" = "true" ] && ok "the unversioned-image escape hatch reaches the controller env" || bad "escape hatch not rendered"
render "$WORK/sm-oldtag-default.yaml" -f "$WORK/workers.yaml" --set workers.image.tag=0.80.0
ok "the default mount path is unaffected by an old worker image tag"

# --- (h) the isolated lane (PRD #1906 M6) ---------------------------------------------------
# Its guards must refuse, lane off must render none of it, the lane policy must ignore the
# two widening knobs, the fetcher's numeric env must render as plain integers, and under
# provider ovn its composed pair must render only together, with the lane's own cluster
# ranges and the fixed non-public ranges excepted from its external allow.
cat > "$WORK/lane.yaml" <<'LANE'
workers:
  fqdnEgress:
    enabled: true
  isolatedLane:
    enabled: true
    clusterCIDRs:
      pod: [10.128.0.0/14, "fd01::/48", "2a05:d014:1::/56"]
      service: [172.30.0.0/16]
      node: [100.70.0.0/24]
LANE
refuse "workers.isolatedLane.enabled is true but workers.enabled is false" --set workers.isolatedLane.enabled=true
refuse "needs workers.isolatedLane.clusterCIDRs.pod, .service and .node" -f "$WORK/workers.yaml" \
  --set workers.fqdnEgress.enabled=true --set workers.isolatedLane.enabled=true
refuse "needs workers.isolatedLane.clusterCIDRs.pod, .service and .node" -f "$WORK/workers.yaml" -f "$WORK/lane.yaml" \
  --set 'workers.isolatedLane.clusterCIDRs.node=null'
refuse "needs workers.fqdnEgress.enabled" -f "$WORK/workers.yaml" -f "$WORK/lane.yaml" --set workers.fqdnEgress.enabled=false
refuse "is not a CIDR" -f "$WORK/workers.yaml" -f "$WORK/lane.yaml" --set 'workers.isolatedLane.clusterCIDRs.node[0]=192.0.2.0'
refuse "must be one exact hostname" -f "$WORK/workers.yaml" -f "$WORK/lane.yaml" --set 'workers.isolatedLane.modelHost=*.anthropic.com'
refuse "must be its own namespace" -f "$WORK/workers.yaml" -f "$WORK/lane.yaml" --set workers.isolatedLane.namespace=uzi-workers
refuse "needs api.tls.enabled" -f "$WORK/workers.yaml" -f "$WORK/lane.yaml" --set api.tls.enabled=false --set workers.allowPlaintextAPI=true

# Lane off (the default) renders no lane object and no lane env, with every other tier on.
lane_objs() { q "$1" '[select(.metadata.namespace == "uzi-workers-isolated" or .metadata.name == "uzi-workers-isolated" or (.metadata.name // "" | test("fetcher|isolated")))] | length'; }
lane_env() { q "$1" '[select(.kind == "Deployment") | .spec.template.spec.containers[].env[]? | select(.name | test("^UZI_WORKER_ISOLATED_|^UZI_FETCHER_TOKEN_SHA256$|^UZI_ISOLATED_PROVIDER_HOSTS$")) | .name] | length'; }
lane_rules() { q "$1" '[select(.kind == "NetworkPolicy" and .metadata.name == "uzi-api") | .spec.ingress[]?.from[]? | select(.namespaceSelector.matchLabels."kubernetes.io/metadata.name" == "uzi-workers-isolated" or .podSelector.matchLabels."app.kubernetes.io/component" == "fetcher")] | length'; }
[ "$(lane_objs "$WORK/default.yaml")" = 0 ] && ok "lane off: no lane namespace, policy, fetcher or RBAC object" || bad "lane off still renders $(lane_objs "$WORK/default.yaml") lane objects"
[ "$(lane_env "$WORK/default.yaml")" = 0 ] && ok "lane off: no UZI_WORKER_ISOLATED_* env and no UZI_FETCHER_TOKEN_SHA256" || bad "lane off still renders lane env"
[ "$(lane_rules "$WORK/default.yaml")" = 0 ] && ok "lane off: the api admits neither the lane nor a fetcher" || bad "lane off still renders api ingress for the lane"
# The lane renders below carry PINS: a render otherwise embeds a random generated database password
# and fetcher token, so two renders of the same values differ, and the whole-render comparisons of
# the providerHosts checks (below) need two renders that differ only by the list.
PINS="--set workers.isolatedLane.fetcher.token.source=existing --set database.simple.password=pinned-render-password"
# shellcheck disable=SC2086 # PINS is a deliberate word list of --set flags
render "$WORK/lane-on.yaml" -f "$WORK/workers.yaml" -f "$WORK/lane.yaml" $PINS
if [ "$(lane_objs "$WORK/lane-on.yaml")" -gt 0 ] && [ "$(lane_env "$WORK/lane-on.yaml")" = 6 ] && [ "$(lane_rules "$WORK/lane-on.yaml")" = 2 ]; then
  ok "lane on: lane objects, the 5 controller env + the api hash, and 2 api ingress rules render (the lane-off checks are not vacuous)"
else
  bad "lane on renders objs=$(lane_objs "$WORK/lane-on.yaml") env=$(lane_env "$WORK/lane-on.yaml") api-rules=$(lane_rules "$WORK/lane-on.yaml")"
fi

# Neither widening knob reaches the lane policy, while both still reach the restricted one.
render "$WORK/lane-knobs.yaml" -f "$WORK/workers.yaml" -f "$WORK/lane.yaml" \
  --set workers.networkPolicy.allowWebService=true \
  --set 'workers.networkPolicy.extraEgress[0].to[0].ipBlock.cidr=198.51.100.7/32'
knobs() { q "$WORK/lane-knobs.yaml" "[select(.kind == \"NetworkPolicy\" and .metadata.name == \"$1\") | .spec.egress[] | select(.to[]?.ipBlock.cidr == \"198.51.100.7/32\" or .to[]?.podSelector.matchLabels.\"app.kubernetes.io/component\" == \"web\")] | length"; }
[ "$(knobs uzi-worker-default-deny)" = 2 ] || { echo "BROKEN: the knob sentinels did not reach the restricted worker policy" >&2; exit 2; }
[ "$(knobs uzi-worker-isolated-default-deny)" = 0 ] && ok "allowWebService and extraEgress reach the restricted policy but not the lane's" || bad "the lane policy carries allowWebService or extraEgress"
n=$(q "$WORK/lane-knobs.yaml" 'select(.kind == "NetworkPolicy" and .metadata.name == "uzi-worker-isolated-default-deny") | .spec.egress | length')
[ "$n" = 3 ] && ok "the lane policy keeps exactly 3 egress rules with both knobs on" || bad "the lane policy has $n egress rules with both knobs on"
# fd01::/48 lies outside the fetcher's IPv6 allow (2000::/3), so it is excluded without being
# listed, and MUST NOT be listed: an except outside its cidr makes the apiserver reject the
# policy. 2a05:d014:1::/56 lies inside it, so it must be an except of the 2000::/3 block.
got=$(q "$WORK/lane-on.yaml" 'select(.kind == "NetworkPolicy" and .metadata.name == "uzi-fetcher") | [.spec.egress[] | select(.to[0].ipBlock) | .to[].ipBlock.except[] | select(. == "10.128.0.0/14" or . == "fd01::/48" or . == "172.30.0.0/16" or . == "100.70.0.0/24" or . == "2a05:d014:1::/56")] | sort | join(",")')
[ "$got" = "10.128.0.0/14,100.70.0.0/24,172.30.0.0/16,2a05:d014:1::/56" ] && ok "the fetcher policy excepts every configured cluster CIDR inside its allow, v6 included, and lists none outside it" || bad "the fetcher policy excepts '$got' of the configured CIDRs"
got=$(q "$WORK/lane-on.yaml" 'select(.kind == "NetworkPolicy" and .metadata.name == "uzi-fetcher") | [.spec.egress[] | select(.to[0].ipBlock) | .to[] | .ipBlock.cidr + ":" + ([.ipBlock.except[] | select(test(":") != (parent | parent | .cidr | test(":")))] | length | tostring)] | join(",")')
[ "$got" = "0.0.0.0/0:0,2000::/3:0" ] && ok "the fetcher's internet ipBlocks are 0.0.0.0/0 and 2000::/3, each with same-family excepts only" || bad "the fetcher's internet ipBlocks render '$got'"

# The fetcher's numeric env: a YAML integer reaches the template as a float64, which a bare
# quote renders as "5.24288e+07" and the fetcher's strconv.ParseInt refuses (crash-loop).
cat > "$WORK/lane-nums.yaml" <<'NUMS'
workers:
  isolatedLane:
    fetcher:
      maxFileBytes: 52428800
      maxInflight: 8
NUMS
render "$WORK/lane-nums.out" -f "$WORK/workers.yaml" -f "$WORK/lane.yaml" -f "$WORK/lane-nums.yaml"
got=$(q "$WORK/lane-nums.out" 'select(.kind == "Deployment" and .metadata.name == "uzi-fetcher") | [.spec.template.spec.containers[0].env[] | select(.name == "UZI_FETCHER_MAX_FILE_BYTES" or .name == "UZI_FETCHER_MAX_INFLIGHT") | .name + "=" + .value] | join(",")')
[ "$got" = "UZI_FETCHER_MAX_FILE_BYTES=52428800,UZI_FETCHER_MAX_INFLIGHT=8" ] && ok "the fetcher's numeric env renders as plain integers (52428800, 8)" || bad "the fetcher's numeric env renders '$got', want UZI_FETCHER_MAX_FILE_BYTES=52428800,UZI_FETCHER_MAX_INFLIGHT=8"
refuse "workers.isolatedLane.fetcher.maxFileBytes must be a positive whole number" -f "$WORK/workers.yaml" -f "$WORK/lane.yaml" --set-string workers.isolatedLane.fetcher.maxFileBytes=25MiB
refuse "workers.isolatedLane.fetcher.maxInflight must be a positive whole number" -f "$WORK/workers.yaml" -f "$WORK/lane.yaml" --set workers.isolatedLane.fetcher.maxInflight=-1
# Zero and a fraction are refused, not dropped or truncated: `with` would skip a 0 (no env,
# so the fetcher's default applies silently) and int64 would render 12345678.9 as 12345678.
# YAML-typed, from a values file, as a real deployment writes them (--set types a fraction
# as a string).
printf 'workers:\n  isolatedLane:\n    fetcher:\n      maxFileBytes: 12345678.9\n' > "$WORK/lane-frac.yaml"
printf 'workers:\n  isolatedLane:\n    fetcher:\n      maxInflight: 0\n' > "$WORK/lane-zero.yaml"
printf 'workers:\n  isolatedLane:\n    fetcher:\n      maxFileBytes: 0\n' > "$WORK/lane-zero-bytes.yaml"
refuse "workers.isolatedLane.fetcher.maxFileBytes must be a positive whole number" -f "$WORK/workers.yaml" -f "$WORK/lane.yaml" -f "$WORK/lane-frac.yaml"
refuse "workers.isolatedLane.fetcher.maxInflight must be a positive whole number" -f "$WORK/workers.yaml" -f "$WORK/lane.yaml" -f "$WORK/lane-zero.yaml"
refuse "workers.isolatedLane.fetcher.maxFileBytes must be a positive whole number" -f "$WORK/workers.yaml" -f "$WORK/lane.yaml" -f "$WORK/lane-zero-bytes.yaml"
refuse "workers.isolatedLane.fetcher.maxInflight must be a positive whole number" -f "$WORK/workers.yaml" -f "$WORK/lane.yaml" --set-string workers.isolatedLane.fetcher.maxInflight=2.5

# Provider ovn: the lane's pair renders only where the cluster serves EgressFirewall, and then
# allows the model host alone.
# exceptCIDRs here deliberately shares NO entry with the lane's clusterCIDRs, so the check
# below proves the lane's own cluster ranges are excepted whatever exceptCIDRs lists; its
# IPv6 entry is the sentinel for the lane dropping IPv6 excepts from its 0.0.0.0/0 block.
LANEOVN="--set workers.fqdnEgress.provider=ovn --set workers.fqdnEgress.ovn.allowWildcards=true --set workers.fqdnEgress.ovn.exceptCIDRs={10.200.0.0/16,169.254.0.0/16,fd99::/16}"
# lane_pair_count <file>: how many halves of the lane's OVN pair (its EgressFirewall, its external-egress
# NetworkPolicy) the render holds.
lane_pair_count() { q "$1" '[select(.metadata.namespace == "uzi-workers-isolated" and (.kind == "EgressFirewall" or .metadata.name == "uzi-worker-isolated-external-egress"))] | length'; }
# shellcheck disable=SC2086 # LANEOVN is a deliberate word list of --set flags
render "$WORK/lane-ovn-nocap.yaml" -f "$WORK/workers.yaml" -f "$WORK/lane.yaml" $LANEOVN $PINS
[ "$(q "$WORK/lane-ovn-nocap.yaml" '[select(.kind == "EgressFirewall" and .metadata.namespace == "uzi-workers")] | length')" = 1 ] || { echo "BROKEN: the restricted tier's EgressFirewall is absent under provider ovn" >&2; exit 2; }
n=$(lane_pair_count "$WORK/lane-ovn-nocap.yaml")
[ "$n" = 0 ] && ok "ovn without the EgressFirewall API: neither half of the lane pair renders (fail-closed)" || bad "ovn without the EgressFirewall API renders $n lane pair objects"
# shellcheck disable=SC2086
render "$WORK/lane-ovn.yaml" -f "$WORK/workers.yaml" -f "$WORK/lane.yaml" $LANEOVN --api-versions k8s.ovn.org/v1/EgressFirewall $PINS
got=$(q "$WORK/lane-ovn.yaml" 'select(.kind == "EgressFirewall" and .metadata.namespace == "uzi-workers-isolated") | [.spec.egress[] | select(.type == "Allow") | .to.dnsName + ":" + ([.ports[] | .protocol + "/" + (.port | tostring)] | join("+"))] | join(",")')
[ "$got" = "api.anthropic.com:TCP/443" ] && ok "lane EgressFirewall allows api.anthropic.com on TCP/443 and nothing else" || bad "lane EgressFirewall allows '$got'"
last=$(q "$WORK/lane-ovn.yaml" 'select(.kind == "EgressFirewall" and .metadata.namespace == "uzi-workers-isolated") | .spec.egress[-1] | .type + " " + .to.cidrSelector')
[ "$last" = "Deny 0.0.0.0/0" ] && ok "lane EgressFirewall ends with Deny 0.0.0.0/0" || bad "lane EgressFirewall last rule is '$last'"
# The EgressFirewall filters only traffic leaving the cluster, so this NetworkPolicy alone
# decides which in-cluster addresses a lane pod reaches on 443: its except list must hold
# exceptCIDRs AND the lane's IPv4 clusterCIDRs AND the fixed non-public IPv4 ranges, and no
# IPv6 entry (an except outside 0.0.0.0/0 makes the apiserver reject the policy).
got=$(q "$WORK/lane-ovn.yaml" 'select(.kind == "NetworkPolicy" and .metadata.name == "uzi-worker-isolated-external-egress") | (.spec.egress | length | tostring) + " " + (.spec.egress[0].to | length | tostring) + " " + .spec.egress[0].to[0].ipBlock.cidr + " ports " + ([.spec.egress[0].ports[] | .protocol + "/" + (.port | tostring)] | join(","))')
[ "$got" = "1 1 0.0.0.0/0 ports TCP/443" ] && ok "lane external-egress policy: one rule, 0.0.0.0/0 only, TCP/443 only" || bad "lane external-egress policy renders '$got'"
# Egress-only: an ingress rule here would be OR'd with the lane floor's `ingress: []` and
# admit whatever it names into every lane pod.
got=$(q "$WORK/lane-ovn.yaml" 'select(.kind == "NetworkPolicy" and .metadata.name == "uzi-worker-isolated-external-egress") | (.spec.policyTypes | join(",")) + " ingress=" + (.spec | has("ingress") | tostring)')
[ "$got" = "Egress ingress=false" ] && ok "lane external-egress policy: policyTypes [Egress] only, no ingress key" || bad "lane external-egress policy's policyTypes/ingress render '$got', want 'Egress ingress=false'"
exc=$(q "$WORK/lane-ovn.yaml" 'select(.kind == "NetworkPolicy" and .metadata.name == "uzi-worker-isolated-external-egress") | .spec.egress[0].to[0].ipBlock.except | join(" ")')
[ -n "$exc" ] || { echo "BROKEN: the lane external-egress policy has no except list" >&2; exit 2; }
missing=""
for c in 10.200.0.0/16 169.254.0.0/16 10.128.0.0/14 172.30.0.0/16 100.70.0.0/24 10.0.0.0/8 172.16.0.0/12 192.168.0.0/16 100.64.0.0/10 198.18.0.0/15; do
  case " $exc " in *" $c "*) ;; *) missing="$missing $c" ;; esac
done
[ -z "$missing" ] && ok "lane external-egress excepts exceptCIDRs, the lane's IPv4 cluster CIDRs and the fixed private ranges" || bad "lane external-egress does not except:$missing (it excepts: $exc)"
case "$exc" in *:*) bad "lane external-egress lists an IPv6 except in its 0.0.0.0/0 block: $exc" ;; *) ok "lane external-egress lists no IPv6 except" ;; esac
[ "$(q "$WORK/lane-ovn.yaml" '[select(.apiVersion == "crd.antrea.io/v1beta1")] | length')" = 0 ] && ok "provider ovn renders no Antrea lane policy" || bad "provider ovn still renders an Antrea policy"

# --- (h) the lane's provider gateway hosts (PRD #4322 M3 D41) ---------------------------------
# workers.isolatedLane.providerHosts renders the api's UZI_ISOLATED_PROVIDER_HOSTS (all of the
# list, de-duplicated) and one more Allow per distinct host that is not modelHost: an Antrea fqdn
# rule after every Drop, an OVN EgressFirewall Allow before the final Deny. Absent or empty it
# renders none of it. The host grammar is the shared fixture's, read here and by the api's
# config test. Every property is asserted on the parsed render, and the OVN checks are
# themselves proven on five planted defects (an Allow ahead of a Deny, an unlisted dnsName,
# a wrong port, a cidrSelector beside a dnsName, the external-egress NetworkPolicy's except
# list dropped), exit 2 when one does not trip. The lane's networking.k8s.io/v1 NetworkPolicy
# objects must also be identical with and without hosts, under both providers, and every lane
# EgressFirewall rule's type must be exactly Allow or Deny and its .to must hold exactly one key
# (dnsName for an Allow, cidrSelector for a Deny).
#
# The one-property-at-a-time checks above filter by rule type and name, so a rule they do not
# select is invisible to them: an extra Allow with an ipBlock, a Pass rule, a second policy
# object, a renamed EgressFirewall. Three whole-render checks close that, each proven on its own
# planted defects (the second block of self-tests, below):
#   * subtract-and-compare: the with-hosts render, minus exactly the provider rules (each
#     asserted to be exactly the expected rule, in its expected position) and the api env entry,
#     must equal the render without providerHosts, document for document (canon_render). Antrea,
#     OVN, and OVN without the EgressFirewall API (the lane pair must still be absent);
#   * the lane inventory: the lane namespace's policy objects are exactly the lane's, by
#     apiVersion, kind and name, and the render has no cluster-scoped network policy, in the
#     renders with and without hosts (assert-chart-render.sh (g) does the same for its CI render);
#   * the Antrea Allow rule names and the OVN rule types are listed in full, not matched by a glob.
HOSTS_FIXTURE="$SCRIPT_DIR/../fixtures/isolated-provider-hosts/cases.json"
[ -f "$HOSTS_FIXTURE" ] || { echo "BROKEN: the shared host grammar fixture is missing at $HOSTS_FIXTURE" >&2; exit 2; }
HOSTS_ACCEPT_N=$(yq '.accept | length' "$HOSTS_FIXTURE")
HOSTS_REFUSE_N=$(yq '.refuse | length' "$HOSTS_FIXTURE")
if [ "$HOSTS_ACCEPT_N" -lt 1 ] || [ "$HOSTS_REFUSE_N" -lt 1 ]; then
  echo "BROKEN: $HOSTS_FIXTURE has $HOSTS_ACCEPT_N accept and $HOSTS_REFUSE_N refuse entries; both lists must be non-empty" >&2
  exit 2
fi
LANE_FW='select(.kind == "EgressFirewall" and .metadata.namespace == "uzi-workers-isolated")'
LANE_AP='select(.apiVersion == "crd.antrea.io/v1beta1" and .metadata.name == "uzi-worker-isolated-model-egress")'
# sorted_csv: stdin names, one per line, as one sorted comma-joined line.
sorted_csv() { LC_ALL=C sort | tr '\n' ',' | sed 's/,$//'; }
lane_api_hosts() { q "$1" '[select(.kind == "Deployment" and .metadata.name == "uzi-api") | .spec.template.spec.containers[].env[]? | select(.name == "UZI_ISOLATED_PROVIDER_HOSTS") | .value] | join(";")'; }
lane_antrea_fqdns() { q "$1" "$LANE_AP | .spec.egress[] | select(.action == \"Allow\" and (.to[0] | has(\"fqdn\"))) | .to[0].fqdn"; }
lane_antrea_bad_ports() { q "$1" "[$LANE_AP | .spec.egress[] | select(.action == \"Allow\" and (.to[0] | has(\"fqdn\"))) | select((.to | length) != 1 or (.ports | length) != 1 or .ports[0].protocol != \"TCP\" or .ports[0].port != 443)] | length"; }
lane_ovn_names() { q "$1" "$LANE_FW | .spec.egress[] | select(.type == \"Allow\") | .to.dnsName"; }
lane_ovn_bad_ports() { q "$1" "[$LANE_FW | .spec.egress[] | select(.type == \"Allow\") | select((.ports | length) != 1 or .ports[0].protocol != \"TCP\" or .ports[0].port != 443)] | length"; }
# lane_ovn_bad_shapes <file>: how many lane EgressFirewall rules have a .to that is not exactly
# {dnsName} (an Allow) or {cidrSelector} (a Deny). OVN-K's EgressFirewallDestination admits ONE
# destination key per rule (MaxProperties=1), so a second key makes the cluster reject the whole
# firewall while the NetworkPolicy half stays opened.
lane_ovn_bad_shapes() { q "$1" "[$LANE_FW | .spec.egress[] | select((.type == \"Allow\" and ((.to // {} | keys | join(\",\")) != \"dnsName\")) or (.type == \"Deny\" and ((.to // {} | keys | join(\",\")) != \"cidrSelector\")))] | length"; }
# lane_ovn_bad_types <file>: how many lane EgressFirewall rules have a type that is neither Allow
# nor Deny (a Pass rule, or none). Every other rule check selects by Allow or Deny, so a rule of any
# other type is invisible to them.
lane_ovn_bad_types() { q "$1" "[$LANE_FW | .spec.egress[] | select(.type != \"Allow\" and .type != \"Deny\")] | length"; }
# lane_np_json <file>: the lane namespace's networking.k8s.io/v1 NetworkPolicy objects as one
# canonical JSON line (sorted by name, keys sorted). The Antrea crd.antrea.io policy is also a
# NetworkPolicy kind, and it legitimately changes with providerHosts, so it is excluded here by
# apiVersion: the multi-host Antrea policy is held to its expected shape by
# antrea_subtract_findings below, and assert-chart-render.sh (c) checks the CI render's one-host
# policy.
lane_np_json() { qj "$1" '[select(.kind == "NetworkPolicy" and .apiVersion == "networking.k8s.io/v1" and .metadata.namespace == "uzi-workers-isolated")] | sort_by(.metadata.name) | sort_keys(..)'; }
# lane_np_findings <render-without-hosts> <render-with-hosts>: a line when the two renders' lane
# networking.k8s.io/v1 NetworkPolicy objects differ at all. providerHosts opens hosts through the
# FQDN provider only, so these objects are expected to be identical with and without the list: a
# difference is unintended, and a dropped except list, a widened port or a new peer in the floor or
# the external-egress policy could reach in-cluster addresses, which the EgressFirewall does not
# filter (it filters only traffic leaving the cluster). Both sides must hold the objects, so a yq
# failure (empty output on both) cannot read as "identical".
lane_np_findings() {
  _npa=$(lane_np_json "$1") || { echo "yq could not read the lane NetworkPolicy objects of the render without providerHosts"; return; }
  _npb=$(lane_np_json "$2") || { echo "yq could not read the lane NetworkPolicy objects of this render"; return; }
  case "$_npa" in '[{'*) ;; *) echo "the render without providerHosts yields no lane NetworkPolicy objects ('$_npa')"; return ;; esac
  case "$_npb" in '[{'*) ;; *) echo "this render yields no lane NetworkPolicy objects ('$_npb')"; return ;; esac
  [ "$_npa" = "$_npb" ] || echo "the lane namespace's networking.k8s.io/v1 NetworkPolicy objects differ between the render without providerHosts and this one"
}
# lane_ovn_idx <file> <Allow|Deny>: the indexes of that rule type in the lane EgressFirewall.
lane_ovn_idx() { q "$1" "$LANE_FW | [.spec.egress | to_entries | .[] | select(.value.type == \"$2\") | .key] | join(\" \")"; }
# lane_ovn_order <file>: succeed iff every non-final Deny index is lower than every Allow index
# (the final rule is the closing Deny 0.0.0.0/0, which must follow the Allows). Exit 2: nothing to order.
lane_ovn_order() {
  _len=$(q "$1" "$LANE_FW | .spec.egress | length")
  printf '%s\n%s\n%s\n' "$(lane_ovn_idx "$1" Deny)" "$(lane_ovn_idx "$1" Allow)" "$_len" | awk '
    NR == 1 { nd = split($0, D, " ") }
    NR == 2 { na = split($0, A, " ") }
    NR == 3 { n = $0 + 0 }
    END {
      if (nd == 0 || na == 0) exit 2
      for (i = 1; i <= nd; i++) {
        if (D[i] + 0 == n - 1) continue
        for (j = 1; j <= na; j++) if (D[i] + 0 > A[j] + 0) exit 1
      }
      exit 0
    }'
}
# ovn_lane_findings <file> <want-csv>: one line per violated property of the lane's EgressFirewall
# (Allow destinations exactly <want-csv> with no repeat, each exactly TCP/443 and a .to of
# exactly {dnsName}, every Deny a .to of exactly {cidrSelector}, every rule's type exactly Allow or
# Deny, no Allow ahead of a non-final Deny, the last rule Deny 0.0.0.0/0), nothing when all hold.
ovn_lane_findings() {
  _got=$(lane_ovn_names "$1" | sorted_csv)
  [ "$_got" = "$2" ] || echo "the Allow destinations are '$_got', want exactly '$2'"
  _dup=$(lane_ovn_names "$1" | LC_ALL=C sort | uniq -d | tr '\n' ' ')
  [ -z "$_dup" ] || echo "Allow rules repeat a destination: $_dup"
  _bp=$(lane_ovn_bad_ports "$1")
  [ "$_bp" = 0 ] || echo "$_bp Allow rules are not exactly one TCP/443 port"
  _bs=$(lane_ovn_bad_shapes "$1")
  [ "$_bs" = 0 ] || echo "$_bs rules have a .to that is not exactly {dnsName} (Allow) or {cidrSelector} (Deny)"
  _bt=$(lane_ovn_bad_types "$1")
  [ "$_bt" = 0 ] || echo "$_bt rules have a type that is not exactly Allow or Deny"
  _ord=0; lane_ovn_order "$1" || _ord=$?
  case "$_ord" in
    0) ;;
    1) echo "an Allow rule precedes a non-final Deny rule (Deny at $(lane_ovn_idx "$1" Deny), Allow at $(lane_ovn_idx "$1" Allow))" ;;
    *) echo "the lane EgressFirewall has no Deny or no Allow rule to order" ;;
  esac
  _last=$(q "$1" "$LANE_FW | .spec.egress[-1] | .type + \" \" + .to.cidrSelector")
  [ "$_last" = "Deny 0.0.0.0/0" ] || echo "the last rule is '$_last', want Deny 0.0.0.0/0"
}
# antrea_lane_findings <file> <want-csv>: the same for the lane's Antrea policy FQDN Allows.
antrea_lane_findings() {
  _got=$(lane_antrea_fqdns "$1" | sorted_csv)
  [ "$_got" = "$2" ] || echo "the FQDN Allow destinations are '$_got', want exactly '$2'"
  _dup=$(lane_antrea_fqdns "$1" | LC_ALL=C sort | uniq -d | tr '\n' ' ')
  [ -z "$_dup" ] || echo "FQDN Allow rules repeat a destination: $_dup"
  _bp=$(lane_antrea_bad_ports "$1")
  [ "$_bp" = 0 ] || echo "$_bp FQDN Allow rules are not exactly one fqdn on one TCP/443 port"
}
# expect_findings <what> <findings>: ok when <findings> is empty, else bad with them.
expect_findings() {
  if [ -z "$2" ]; then ok "$1"; else bad "$1 does not hold: $2"; fi
}

# --- whole-render helpers (subtract-and-compare, the lane inventory) -----------------------------
# canon_render <file>: every document of a render as one line of JSON, keys sorted at every level
# (YAML comments do not survive into JSON), the documents sorted by apiVersion, kind, namespace and
# name, so two renders compare equal exactly when they hold the same objects with the same content.
CANON_EXPR='[.] | sort_by((.apiVersion // "") + "/" + (.kind // "") + "/" + (.metadata.namespace // "") + "/" + (.metadata.name // "")) | sort_keys(..) | .[]'
canon_render() { yq ea -o=json -I=0 "$CANON_EXPR" "$1"; }
# render_equal_findings <want render> <got render>: a line when the two renders' canonical forms
# differ (the count of differing document lines and the first one's identity), nothing when equal.
# An empty canonical form is a finding too, so a yq failure cannot read as "equal". Bounded output:
# the documents themselves are never printed.
render_equal_findings() {
  canon_render "$1" > "$WORK/canon-want.json" 2> /dev/null || { echo "yq could not canonicalise the render without providerHosts"; return; }
  canon_render "$2" > "$WORK/canon-got.json" 2> /dev/null || { echo "yq could not canonicalise the render under test"; return; }
  for _cf in "$WORK/canon-want.json" "$WORK/canon-got.json"; do
    grep -q '^{"' "$_cf" || { echo "a canonical render holds no document (yq produced none)"; return; }
  done
  if ! cmp -s "$WORK/canon-want.json" "$WORK/canon-got.json"; then
    _dn=$(diff "$WORK/canon-want.json" "$WORK/canon-got.json" | grep -c '^[<>]' || true)
    _d1=$(diff "$WORK/canon-want.json" "$WORK/canon-got.json" | sed -n 's/^[<>] //p' | head -n 1 | yq -p=json '(.apiVersion // "") + " " + (.kind // "") + " " + (.metadata.namespace // "-") + "/" + (.metadata.name // "")' 2> /dev/null || true)
    echo "differs from the render without providerHosts: $_dn canonical document lines differ, the first being '$_d1'"
  fi
}
# subtract_findings <what> <yq path selecting the provider rules> <with-hosts render> <render without providerHosts>:
# delete the provider rules and the api's UZI_ISOLATED_PROVIDER_HOSTS entry from the with-hosts
# render, then require the whole result to equal the render without providerHosts. A rule or
# document the list does not account for survives the deletion and shows as a difference.
API_ENV_SEL='select(.kind == "Deployment" and .metadata.name == "uzi-api") | .spec.template.spec.containers[].env[]? | select(.name == "UZI_ISOLATED_PROVIDER_HOSTS")'
subtract_findings() {
  yq ea "del($2) | del($API_ENV_SEL)" "$3" > "$WORK/subtracted.yaml" 2> /dev/null || { echo "yq could not subtract the provider additions from $1"; return; }
  _sf=$(render_equal_findings "$4" "$WORK/subtracted.yaml")
  [ -z "$_sf" ] || echo "$1 minus the provider rules and the api env entry $_sf"
}
# api_env_findings <file>: the api Deployment carries exactly one UZI_ISOLATED_PROVIDER_HOSTS entry, a
# plain name and value (the comma-joined list of PH_AB), nothing else.
WANT_API_ENV='{"name":"UZI_ISOLATED_PROVIDER_HOSTS","value":"gw-a.example.com,gw-b.example.com"}'
api_env_findings() {
  _ae=$(qj "$1" "[$API_ENV_SEL] | sort_keys(..)") || { echo "yq could not read the api env"; return; }
  [ "$_ae" = "[$WANT_API_ENV]" ] || echo "the api's UZI_ISOLATED_PROVIDER_HOSTS entries are $_ae, want exactly [$WANT_API_ENV]"
}
# The provider rules PH_AB must render, exactly (keys sorted, as canon_render prints them), one per
# listed host in list order, and the full Antrea Allow name list.
WANT_AP_PROVIDER_RULES='[{"action":"Allow","name":"allow-provider-host-0","ports":[{"port":443,"protocol":"TCP"}],"to":[{"fqdn":"gw-a.example.com"}]},{"action":"Allow","name":"allow-provider-host-1","ports":[{"port":443,"protocol":"TCP"}],"to":[{"fqdn":"gw-b.example.com"}]}]'
WANT_OVN_PROVIDER_RULES='[{"ports":[{"port":443,"protocol":"TCP"}],"to":{"dnsName":"gw-a.example.com"},"type":"Allow"},{"ports":[{"port":443,"protocol":"TCP"}],"to":{"dnsName":"gw-b.example.com"},"type":"Allow"}]'
WANT_AP_ALLOW_NAMES='allow-lane-dns,allow-lane-api,allow-lane-fetcher,allow-model-host,allow-provider-host-0,allow-provider-host-1'
AP_PROVIDER_SEL='select((.name // "") | test("^allow-provider-host-"))'
OVN_PROVIDER_SEL='select(.type == "Allow" and (.to.dnsName == "gw-a.example.com" or .to.dnsName == "gw-b.example.com"))'
# antrea_allow_names_findings <file>: the lane's Antrea Allow rules are named exactly
# WANT_AP_ALLOW_NAMES, in that order (the full list, not a suffix: a rule ahead of allow-model-host
# would otherwise pass).
antrea_allow_names_findings() {
  _an=$(q "$1" "$LANE_AP | [.spec.egress[] | select(.action == \"Allow\") | .name] | join(\",\")") || { echo "yq could not read the Antrea Allow rule names"; return; }
  [ "$_an" = "$WANT_AP_ALLOW_NAMES" ] || echo "the Antrea Allow rules are named '$_an', want exactly '$WANT_AP_ALLOW_NAMES'"
}
# antrea_hosts_rules_findings <file>: the rules named allow-provider-host-* are exactly the two
# expected ones, they are the policy's last two rules, allow-model-host is the rule before them, and
# the api env entry is exact.
antrea_hosts_rules_findings() {
  _ar=$(qj "$1" "[$LANE_AP | .spec.egress[] | $AP_PROVIDER_SEL] | sort_keys(..)") || { echo "yq could not read the Antrea provider rules"; return; }
  [ "$_ar" = "$WANT_AP_PROVIDER_RULES" ] || echo "the Antrea rules named allow-provider-host-* are $_ar, want exactly $WANT_AP_PROVIDER_RULES"
  _at=$(qj "$1" "$LANE_AP | .spec.egress[-2:] | sort_keys(..)") || { echo "yq could not read the Antrea policy's last rules"; return; }
  [ "$_at" = "$WANT_AP_PROVIDER_RULES" ] || echo "the Antrea policy's last two rules are $_at, want the two provider rules"
  _am=$(q "$1" "$LANE_AP | .spec.egress[-3].name") || { echo "yq could not read the Antrea policy's rule before the provider rules"; return; }
  [ "$_am" = allow-model-host ] || echo "the Antrea rule before the provider rules is '$_am', want allow-model-host"
  api_env_findings "$1"
}
# ovn_hosts_rules_findings <file>: the same for the lane EgressFirewall: the Allow rules for the
# listed hosts are exactly the two expected ones, they sit between the model-host Allow and the
# final Deny, and the api env entry is exact.
ovn_hosts_rules_findings() {
  _or=$(qj "$1" "[$LANE_FW | .spec.egress[] | $OVN_PROVIDER_SEL] | sort_keys(..)") || { echo "yq could not read the OVN provider rules"; return; }
  [ "$_or" = "$WANT_OVN_PROVIDER_RULES" ] || echo "the lane EgressFirewall's Allow rules for the listed hosts are $_or, want exactly $WANT_OVN_PROVIDER_RULES"
  _ot=$(qj "$1" "$LANE_FW | .spec.egress[-3:-1] | sort_keys(..)") || { echo "yq could not read the EgressFirewall's last rules"; return; }
  [ "$_ot" = "$WANT_OVN_PROVIDER_RULES" ] || echo "the lane EgressFirewall's two rules before the final one are $_ot, want the two provider Allow rules"
  _om=$(q "$1" "$LANE_FW | .spec.egress[-4] | .type + \" \" + .to.dnsName") || { echo "yq could not read the EgressFirewall's rule before the provider rules"; return; }
  [ "$_om" = "Allow api.anthropic.com" ] || echo "the lane EgressFirewall rule before the provider rules is '$_om', want Allow api.anthropic.com"
  api_env_findings "$1"
}
# antrea_subtract_findings <with-hosts render> / ovn_subtract_findings <with-hosts render>: the
# subtract-and-compare against the render without providerHosts (lane-on / lane-ovn).
antrea_subtract_findings() { subtract_findings "the Antrea render" "$LANE_AP | .spec.egress[] | $AP_PROVIDER_SEL" "$1" "$WORK/lane-on.yaml"; }
ovn_subtract_findings() { subtract_findings "the OVN render" "$LANE_FW | .spec.egress[] | $OVN_PROVIDER_SEL" "$1" "$WORK/lane-ovn.yaml"; }
# nocap_hosts_findings <file>: OVN with providerHosts but without the EgressFirewall API. Neither
# half of the lane pair may render (an external-egress NetworkPolicy alone is 0.0.0.0/0 minus
# excepts on 443 with nothing narrowing it), and the render minus the api env entry equals the
# no-capability render without providerHosts.
nocap_hosts_findings() {
  _np=$(lane_pair_count "$1") || { echo "yq could not count the lane pair objects"; return; }
  [ "$_np" = 0 ] || echo "$_np lane pair objects (an EgressFirewall or the external-egress NetworkPolicy) render without the EgressFirewall API"
  subtract_findings "the OVN render without the EgressFirewall API" "$LANE_FW | .spec.egress[] | $OVN_PROVIDER_SEL" "$1" "$WORK/lane-ovn-nocap.yaml"
  nocap_inventory_findings "$1"
}
# lane_inventory <file>: the lane namespace's policy objects, then any cluster-scoped network policy
# (suffixed), as sorted "apiVersion kind name" lines. A "policy object" is a kind ending in Policy or
# Firewall, or anything in a network-policy API group; mirrors assert-chart-render.sh (g). A second
# policy there is additive (an `egress: [{}]` NetworkPolicy, an Allow 0.0.0.0/0), so an inventory by
# apiVersion, kind and name sees what a check by rule type cannot. Plain `yq` evaluates one document
# at a time (`yq ea` would cross-multiply the concatenation across documents); it prints a `---` line
# between documents, dropped here.
INV_CLUS='^(ClusterNetworkPolicy|AdminNetworkPolicy|BaselineAdminNetworkPolicy|GlobalNetworkPolicy|CiliumClusterwideNetworkPolicy)$'
INV_GROUP='^(networking\\.k8s\\.io|policy\\.networking\\.k8s\\.io|crd\\.antrea\\.io|k8s\\.ovn\\.org|cilium\\.io|crd\\.projectcalico\\.org|projectcalico\\.org)/'
INV_ID='(.apiVersion // "") + " " + (.kind // "") + " " + (.metadata.name // "")'
lane_inventory() {
  {
    yq "select((.kind // \"\") | test(\"$INV_CLUS\")) | $INV_ID + \" (cluster-scoped)\"" "$1"
    yq "select(((.kind // \"\") | test(\"$INV_CLUS\") | not) and (((.kind // \"\") | test(\"(Policy|Firewall)\$\")) or ((.apiVersion // \"\") | test(\"$INV_GROUP\"))) and (.metadata.namespace // \"\") == \"uzi-workers-isolated\") | $INV_ID" "$1"
  } | grep -v '^---$' | LC_ALL=C sort
}
WANT_INV_ANTREA='crd.antrea.io/v1beta1 NetworkPolicy uzi-worker-isolated-model-egress
networking.k8s.io/v1 NetworkPolicy uzi-worker-isolated-default-deny'
WANT_INV_OVN='k8s.ovn.org/v1 EgressFirewall default
networking.k8s.io/v1 NetworkPolicy uzi-worker-isolated-default-deny
networking.k8s.io/v1 NetworkPolicy uzi-worker-isolated-external-egress'
# lane_inventory_findings <file> <want lines>: a line when the inventory is not exactly <want lines>.
lane_inventory_findings() {
  _inv=$(lane_inventory "$1")
  [ "$_inv" = "$2" ] || echo "the policy objects in uzi-workers-isolated (plus any cluster-scoped network policy) are not exactly the lane's: want [$(printf '%s' "$2" | tr '\n' ';')], got [$(printf '%s' "$_inv" | tr '\n' ';')]"
}
antrea_inventory_findings() { lane_inventory_findings "$1" "$WANT_INV_ANTREA"; }
ovn_inventory_findings() { lane_inventory_findings "$1" "$WANT_INV_OVN"; }
# Without the EgressFirewall API neither half of the OVN pair renders, so the lane namespace holds
# only the default-deny floor: anything else there would be egress the missing firewall cannot narrow.
WANT_INV_NOCAP='networking.k8s.io/v1 NetworkPolicy uzi-worker-isolated-default-deny'
nocap_inventory_findings() { lane_inventory_findings "$1" "$WANT_INV_NOCAP"; }
# floor_json <file>: the lane's default-deny NetworkPolicy, canonical JSON.
floor_json() { qj "$1" '[select(.kind == "NetworkPolicy" and .apiVersion == "networking.k8s.io/v1" and .metadata.namespace == "uzi-workers-isolated" and .metadata.name == "uzi-worker-isolated-default-deny")] | sort_keys(..)'; }
# floor_findings <reference render> <render>: a line when the render's default-deny floor is absent or
# differs from the reference's. The floor is provider-independent (the same helper, the same three
# in-cluster egress rules), so any difference is a widening or a defect.
floor_findings() {
  _fa=$(floor_json "$1") || { echo "yq could not read the reference default-deny floor"; return; }
  _fb=$(floor_json "$2") || { echo "yq could not read this render's default-deny floor"; return; }
  case "$_fa" in '[{'*) ;; *) echo "the reference render has no default-deny floor ('$_fa')"; return ;; esac
  case "$_fb" in '[{'*) ;; *) echo "this render has no default-deny floor ('$_fb')"; return ;; esac
  [ "$_fa" = "$_fb" ] || echo "the lane default-deny floor differs from the Antrea reference floor"
}
# antrea_hosts_findings <file>: every Antrea property of a with-hosts render, for the self-tests.
antrea_hosts_findings() {
  antrea_lane_findings "$1" "$WANT_AB"
  antrea_allow_names_findings "$1"
  antrea_hosts_rules_findings "$1"
  antrea_subtract_findings "$1"
  antrea_inventory_findings "$1"
  lane_np_findings "$WORK/lane-on.yaml" "$1"
}

PH_AB='workers.isolatedLane.providerHosts=["gw-a.example.com","gw-b.example.com"]'
PH_MODEL='workers.isolatedLane.providerHosts=["api.anthropic.com"]'
WANT_AB=$(printf '%s\n' api.anthropic.com gw-a.example.com gw-b.example.com | sorted_csv)

# Absent (the lane-on render above): no env, the model host alone, and no Allow ahead of a Deny.
[ -z "$(lane_api_hosts "$WORK/lane-on.yaml")" ] && ok "no providerHosts: the api carries no UZI_ISOLATED_PROVIDER_HOSTS" || bad "no providerHosts, yet the api carries UZI_ISOLATED_PROVIDER_HOSTS=$(lane_api_hosts "$WORK/lane-on.yaml")"
expect_findings "no providerHosts: the lane's Antrea FQDN Allows are exactly api.anthropic.com on TCP/443" "$(antrea_lane_findings "$WORK/lane-on.yaml" api.anthropic.com)"
expect_findings "no providerHosts: the lane EgressFirewall allows exactly api.anthropic.com on TCP/443, every non-final Deny precedes every Allow, and Deny 0.0.0.0/0 is last" "$(ovn_lane_findings "$WORK/lane-ovn.yaml" api.anthropic.com)"

# Two listed hosts, both providers.
# shellcheck disable=SC2086
render "$WORK/lane-hosts.yaml" -f "$WORK/workers.yaml" -f "$WORK/lane.yaml" $PINS --set-json "$PH_AB"
# shellcheck disable=SC2086
render "$WORK/lane-ovn-hosts.yaml" -f "$WORK/workers.yaml" -f "$WORK/lane.yaml" $LANEOVN --api-versions k8s.ovn.org/v1/EgressFirewall $PINS --set-json "$PH_AB"
# shellcheck disable=SC2086
render "$WORK/lane-ovn-nocap-hosts.yaml" -f "$WORK/workers.yaml" -f "$WORK/lane.yaml" $LANEOVN $PINS --set-json "$PH_AB"
[ "$(lane_env "$WORK/lane-hosts.yaml")" = 7 ] && ok "two providerHosts: the lane env is the 6 plus UZI_ISOLATED_PROVIDER_HOSTS" || bad "two providerHosts: the lane env count is $(lane_env "$WORK/lane-hosts.yaml"), want 7"
[ "$(lane_api_hosts "$WORK/lane-hosts.yaml")" = "gw-a.example.com,gw-b.example.com" ] && ok "two providerHosts: the api's UZI_ISOLATED_PROVIDER_HOSTS is exactly the comma-joined list" || bad "two providerHosts: the api carries UZI_ISOLATED_PROVIDER_HOSTS='$(lane_api_hosts "$WORK/lane-hosts.yaml")'"
expect_findings "two providerHosts: the lane's Antrea FQDN Allows are exactly {api.anthropic.com, gw-a, gw-b}, one rule each, TCP/443" "$(antrea_lane_findings "$WORK/lane-hosts.yaml" "$WANT_AB")"
expect_findings "two providerHosts: the lane EgressFirewall allows exactly {api.anthropic.com, gw-a, gw-b} on TCP/443, no Allow ahead of a non-final Deny, Deny 0.0.0.0/0 last" "$(ovn_lane_findings "$WORK/lane-ovn-hosts.yaml" "$WANT_AB")"
# The lane's networking.k8s.io/v1 NetworkPolicy objects do not change with the list, under either provider: the hosts are
# opened through the FQDN provider alone. The comparison needs objects to compare (an empty set on
# both sides would be equal).
# The guard asks for a JSON array that starts with an object: a yq failure prints nothing, which
# would pass a bare "not []" test.
for f in lane-on lane-ovn; do
  case "$(lane_np_json "$WORK/$f.yaml")" in
    '[{'*) ;;
    *) echo "BROKEN: $f.yaml has no networking.k8s.io/v1 NetworkPolicy in the lane namespace (or yq failed), so there is nothing to compare" >&2; exit 2 ;;
  esac
done
expect_findings "two providerHosts: the lane namespace's networking.k8s.io/v1 NetworkPolicy objects are identical to the Antrea render without providerHosts" "$(lane_np_findings "$WORK/lane-on.yaml" "$WORK/lane-hosts.yaml")"
expect_findings "two providerHosts: the lane namespace's networking.k8s.io/v1 NetworkPolicy objects are identical to the OVN render without providerHosts" "$(lane_np_findings "$WORK/lane-ovn.yaml" "$WORK/lane-ovn-hosts.yaml")"
# The whole renders, not one property at a time (see the section comment): each with-hosts render,
# minus its provider rules and the api env entry, is the render without providerHosts, every
# document. The provider rules are each asserted to be exactly the expected rule, in position.
expect_findings "two providerHosts: the Antrea provider rules are exactly allow-provider-host-0 and -1 (one fqdn, TCP/443 each), the last two rules after allow-model-host, and the api env entry is exact" "$(antrea_hosts_rules_findings "$WORK/lane-hosts.yaml")"
expect_findings "two providerHosts: the Antrea render minus the provider rules and the api env entry equals the render without providerHosts, document for document" "$(antrea_subtract_findings "$WORK/lane-hosts.yaml")"
expect_findings "two providerHosts: the lane EgressFirewall's provider rules are exactly Allow gw-a and gw-b (TCP/443 each) between the model-host Allow and the final Deny, and the api env entry is exact" "$(ovn_hosts_rules_findings "$WORK/lane-ovn-hosts.yaml")"
expect_findings "two providerHosts: the OVN render minus the provider rules and the api env entry equals the render without providerHosts, document for document" "$(ovn_subtract_findings "$WORK/lane-ovn-hosts.yaml")"
expect_findings "two providerHosts, ovn without the EgressFirewall API: neither half of the lane pair renders, and the render minus the api env entry equals the no-capability render without providerHosts" "$(nocap_hosts_findings "$WORK/lane-ovn-nocap-hosts.yaml")"
# The lane's policy objects, by apiVersion, kind and name, with and without hosts, under both providers.
for f in lane-on lane-hosts; do
  expect_findings "$f: the lane namespace holds exactly the lane's Antrea policy and default-deny NetworkPolicy, and the render has no cluster-scoped network policy" "$(antrea_inventory_findings "$WORK/$f.yaml")"
done
for f in lane-ovn lane-ovn-hosts; do
  expect_findings "$f: the lane namespace holds exactly the lane's EgressFirewall default and its two NetworkPolicy objects, and the render has no cluster-scoped network policy" "$(ovn_inventory_findings "$WORK/$f.yaml")"
done
for f in lane-ovn-nocap lane-ovn-nocap-hosts; do
  expect_findings "$f: without the EgressFirewall API the lane namespace holds only the default-deny NetworkPolicy, and the render has no cluster-scoped network policy" "$(nocap_inventory_findings "$WORK/$f.yaml")"
done
# The default-deny floor: three egress rules on the Antrea reference (lane-on), and identical there,
# under OVN, under OVN without the EgressFirewall API, and with hosts.
n=$(q "$WORK/lane-on.yaml" 'select(.kind == "NetworkPolicy" and .metadata.name == "uzi-worker-isolated-default-deny") | .spec.egress | length')
[ "$n" = 3 ] && ok "lane-on: the default-deny floor has exactly 3 egress rules" || bad "lane-on: the default-deny floor has '$n' egress rules, want 3"
for f in lane-hosts lane-ovn lane-ovn-hosts lane-ovn-nocap lane-ovn-nocap-hosts; do
  expect_findings "$f: the lane default-deny floor is identical to the Antrea reference floor (lane-on)" "$(floor_findings "$WORK/lane-on.yaml" "$WORK/$f.yaml")"
done
# No lane EgressFirewall rule has a type other than Allow or Deny, with and without hosts (the full
# findings are asserted above; this names the property on its own).
for f in lane-ovn lane-ovn-hosts; do
  [ "$(lane_ovn_bad_types "$WORK/$f.yaml")" = 0 ] && ok "$f: every lane EgressFirewall rule's type is exactly Allow or Deny" || bad "$f: $(lane_ovn_bad_types "$WORK/$f.yaml") lane EgressFirewall rules have a type that is neither Allow nor Deny"
done
# Antrea: the provider rules are named, and every one of them follows the whole Drop belt.
got=$(q "$WORK/lane-hosts.yaml" "$LANE_AP | [.spec.egress | to_entries | .[] | select(.value.action == \"Drop\") | .key] | sort | .[-1]")
first=$(q "$WORK/lane-hosts.yaml" "$LANE_AP | [.spec.egress | to_entries | .[] | select(.value.action == \"Allow\" and (.value.to[0] | has(\"fqdn\"))) | .key] | sort | .[0]")
if [ -n "$got" ] && [ "$got" != null ] && [ -n "$first" ] && [ "$first" != null ] && [ "$first" -gt "$got" ]; then
  ok "two providerHosts: every Antrea FQDN Allow (first at rule $first) follows every Drop (last at rule $got)"
else
  bad "two providerHosts: the first Antrea FQDN Allow is at rule '$first' but the last Drop is at rule '$got'"
fi
expect_findings "two providerHosts: the Antrea Allow rules are named exactly allow-lane-dns, allow-lane-api, allow-lane-fetcher, allow-model-host, allow-provider-host-0 and -1, in that order" "$(antrea_allow_names_findings "$WORK/lane-hosts.yaml")"

# The listed host IS the model host: the api's list keeps it, the policies render ONE rule for it.
render "$WORK/lane-hosts-model.yaml" -f "$WORK/workers.yaml" -f "$WORK/lane.yaml" --set-json "$PH_MODEL"
# shellcheck disable=SC2086
render "$WORK/lane-ovn-hosts-model.yaml" -f "$WORK/workers.yaml" -f "$WORK/lane.yaml" $LANEOVN --api-versions k8s.ovn.org/v1/EgressFirewall --set-json "$PH_MODEL"
[ "$(lane_api_hosts "$WORK/lane-hosts-model.yaml")" = "api.anthropic.com" ] && ok "providerHosts [api.anthropic.com]: the api's UZI_ISOLATED_PROVIDER_HOSTS is exactly api.anthropic.com" || bad "providerHosts [api.anthropic.com]: the api carries UZI_ISOLATED_PROVIDER_HOSTS='$(lane_api_hosts "$WORK/lane-hosts-model.yaml")'"
n=$(lane_antrea_fqdns "$WORK/lane-hosts-model.yaml" | grep -c -x -F api.anthropic.com || true)
expect_findings "providerHosts [api.anthropic.com]: Antrea carries exactly ONE TCP/443 rule for api.anthropic.com (found $n)" "$( [ "$n" = 1 ] || echo "$n rules"; antrea_lane_findings "$WORK/lane-hosts-model.yaml" api.anthropic.com)"
n=$(lane_ovn_names "$WORK/lane-ovn-hosts-model.yaml" | grep -c -x -F api.anthropic.com || true)
expect_findings "providerHosts [api.anthropic.com]: OVN carries exactly ONE TCP/443 rule for api.anthropic.com (found $n)" "$( [ "$n" = 1 ] || echo "$n rules"; ovn_lane_findings "$WORK/lane-ovn-hosts-model.yaml" api.anthropic.com)"

# Absent and an explicit empty list render the lane byte-for-byte alike (PINS, defined above: the generated
# fetcher token and the generated database password are random per render).
# shellcheck disable=SC2086
render "$WORK/pin-absent.yaml" -f "$WORK/workers.yaml" -f "$WORK/lane.yaml" $PINS
# shellcheck disable=SC2086
render "$WORK/pin-empty.yaml" -f "$WORK/workers.yaml" -f "$WORK/lane.yaml" $PINS --set-json 'workers.isolatedLane.providerHosts=[]'
# shellcheck disable=SC2086
render "$WORK/pin-ovn-absent.yaml" -f "$WORK/workers.yaml" -f "$WORK/lane.yaml" $LANEOVN --api-versions k8s.ovn.org/v1/EgressFirewall $PINS
# shellcheck disable=SC2086
render "$WORK/pin-ovn-empty.yaml" -f "$WORK/workers.yaml" -f "$WORK/lane.yaml" $LANEOVN --api-versions k8s.ovn.org/v1/EgressFirewall $PINS --set-json 'workers.isolatedLane.providerHosts=[]'
cmp -s "$WORK/pin-absent.yaml" "$WORK/pin-empty.yaml" && ok "an empty providerHosts renders the Antrea lane byte-identical to an absent one" || bad "an empty providerHosts changes the Antrea lane render"
cmp -s "$WORK/pin-ovn-absent.yaml" "$WORK/pin-ovn-empty.yaml" && ok "an empty providerHosts renders the OVN lane byte-identical to an absent one" || bad "an empty providerHosts changes the OVN lane render"

# The five planted defects, against the OVN render with hosts. Each must trip its own finding.
HOSTS_MUT_SEL="$LANE_FW | .spec.egress"
# ovn_hosts_findings <file>: every OVN property of a with-hosts render: the EgressFirewall's own, the
# lane networking.k8s.io/v1 NetworkPolicy objects' identity with the OVN render without hosts, the
# provider rules and the api env entry, the subtract-and-compare, and the lane's policy inventory.
ovn_hosts_findings() {
  ovn_lane_findings "$1" "$WANT_AB"
  lane_np_findings "$WORK/lane-ovn.yaml" "$1"
  ovn_hosts_rules_findings "$1"
  ovn_subtract_findings "$1"
  ovn_inventory_findings "$1"
}
ovn_mutant_trips() { # <what> <finding needle> <yq expression>
  yq ea "$3" "$WORK/lane-ovn-hosts.yaml" > "$WORK/ovn-mutant.yaml"
  if cmp -s "$WORK/ovn-mutant.yaml" "$WORK/lane-ovn-hosts.yaml"; then
    echo "BROKEN: the OVN mutant '$1' left the render unchanged, so there is nothing to detect" >&2
    exit 2
  fi
  _out=$(ovn_hosts_findings "$WORK/ovn-mutant.yaml")
  case "$_out" in
    *"$2"*) ok "OVN mutant self-test: $1 trips the lane OVN check ($2)" ;;
    *) echo "BROKEN: the OVN mutant '$1' did not trip '$2': the check is not working, so that defect in a real render would read as green. Findings were: ${_out:-none}" >&2
       exit 2 ;;
  esac
}

# The whole-render checks, proven on eight more planted defects of the real renders. Each is a defect
# that no rule filter above selects: an Allow by ipBlock where they look at fqdn, a rule of a type
# they do not read, a policy object beside the lane's own, a renamed EgressFirewall, a lane pair
# rendered without its API. Each is built with yq from the real render (a rule inserted, a name
# changed, or a document yq builds appended), and must trip the NEW check named, exit 2 when it does
# not.
#   G3  Antrea, two hosts: an Allow rule for ipBlock 0.0.0.0/0 on TCP/443 just before allow-model-host;
#   L   OVN, two hosts: a rule of type Pass, to cidrSelector 0.0.0.0/0, before the final Deny;
#   F   OVN, two hosts: a cluster-scoped AdminNetworkPolicy for the lane namespace, Allow 0.0.0.0/0;
#   D2  OVN, two hosts: the lane EgressFirewall renamed away from `default`;
#   K   OVN, no hosts: an extra lane NetworkPolicy with `egress: [{}]`;
#   H   OVN, two hosts, no EgressFirewall API: the external-egress NetworkPolicy rendering alone;
#   N1  OVN, no EgressFirewall API (with and without hosts): an extra lane NetworkPolicy with `egress: [{}]`;
#   N3  OVN, no EgressFirewall API: an allow-all `{}` egress rule appended to the default-deny floor.
# planted_trips <what> <finding needle> <findings function> <source render> <mutant render>
planted_trips() {
  if cmp -s "$4" "$5"; then
    echo "BROKEN: the planted defect '$1' left the render unchanged, so there is nothing to detect" >&2
    exit 2
  fi
  _pt=$("$3" "$5")
  case "$_pt" in
    *"$2"*) ok "self-test: $1 trips the check ($2)" ;;
    *) echo "BROKEN: the planted defect '$1' did not trip '$2': the check is not working, so that defect in a real render would read as green. Findings were: ${_pt:-none}" >&2
       exit 2 ;;
  esac
}
# selftest_ready <what> <findings of the unmutated render>: succeed when the real render has none.
# Otherwise the real-render checks above have already failed the run, a planted defect proves nothing
# on a render that is already red, and the caller skips its self-tests (return 1): the run ends 1 (a
# property does not hold), not 2 (a broken instrument), and the checks after these still run.
selftest_ready() {
  [ -z "$2" ] && return 0
  bad "$1 already has findings (reported above), so its planted-defect self-tests prove nothing and are skipped"
  return 1
}
if selftest_ready "the OVN render with providerHosts" "$(ovn_hosts_findings "$WORK/lane-ovn-hosts.yaml")"; then
  ovn_mutant_trips "an Allow moved ahead of a Deny" "precedes a non-final Deny" \
    "($HOSTS_MUT_SEL) |= ([.[] | select(.to.dnsName == \"gw-b.example.com\")] + [.[] | select(.to.dnsName != \"gw-b.example.com\")])"
  ovn_mutant_trips "an unlisted dnsName" "the Allow destinations are" \
    "($LANE_FW | .spec.egress[] | select(.to.dnsName == \"gw-b.example.com\") | .to.dnsName) = \"unlisted.example.net\""
  ovn_mutant_trips "a wrong port" "not exactly one TCP/443 port" \
    "($LANE_FW | .spec.egress[] | select(.to.dnsName == \"gw-b.example.com\") | .ports[0].port) = 8443"
  ovn_mutant_trips "a cidrSelector beside a provider Allow's dnsName" "have a .to that is not exactly" \
    "($LANE_FW | .spec.egress[] | select(.to.dnsName == \"gw-b.example.com\") | .to.cidrSelector) = \"0.0.0.0/0\""
  ovn_mutant_trips "the external-egress NetworkPolicy without its except list" "NetworkPolicy objects differ" \
    "del(select(.kind == \"NetworkPolicy\" and .metadata.name == \"uzi-worker-isolated-external-egress\") | .spec.egress[0].to[0].ipBlock.except)"

  yq ea "($LANE_FW | .spec.egress) |= (.[:-1] + [{\"type\": \"Pass\", \"to\": {\"cidrSelector\": \"0.0.0.0/0\"}}] + .[-1:])" "$WORK/lane-ovn-hosts.yaml" > "$WORK/mut-l.yaml"
  planted_trips "L, a Pass 0.0.0.0/0 rule before the final Deny (OVN, two hosts)" "not exactly Allow or Deny" ovn_hosts_findings "$WORK/lane-ovn-hosts.yaml" "$WORK/mut-l.yaml"
  planted_trips "L, a Pass 0.0.0.0/0 rule before the final Deny (OVN, two hosts)" "differs from the render without providerHosts" ovn_hosts_findings "$WORK/lane-ovn-hosts.yaml" "$WORK/mut-l.yaml"

  {
    cat "$WORK/lane-ovn-hosts.yaml"
    echo '---'
    yq -n '.apiVersion = "policy.networking.k8s.io/v1alpha1" | .kind = "AdminNetworkPolicy" | .metadata.name = "uzi-lane-open" | .spec.priority = 10 | .spec.subject.namespaces.matchLabels."kubernetes.io/metadata.name" = "uzi-workers-isolated" | .spec.egress = [{"name": "open", "action": "Allow", "to": [{"networks": ["0.0.0.0/0"]}]}]'
  } > "$WORK/mut-f.yaml"
  planted_trips "F, a cluster-scoped AdminNetworkPolicy for the lane namespace (OVN, two hosts)" "the policy objects in uzi-workers-isolated" ovn_hosts_findings "$WORK/lane-ovn-hosts.yaml" "$WORK/mut-f.yaml"
  planted_trips "F, a cluster-scoped AdminNetworkPolicy for the lane namespace (OVN, two hosts)" "differs from the render without providerHosts" ovn_hosts_findings "$WORK/lane-ovn-hosts.yaml" "$WORK/mut-f.yaml"

  yq ea "($LANE_FW | .metadata.name) = \"renamed-default\"" "$WORK/lane-ovn-hosts.yaml" > "$WORK/mut-d2.yaml"
  planted_trips "D2, the lane EgressFirewall renamed away from default (OVN, two hosts)" "the policy objects in uzi-workers-isolated" ovn_hosts_findings "$WORK/lane-ovn-hosts.yaml" "$WORK/mut-d2.yaml"
  planted_trips "D2, the lane EgressFirewall renamed away from default (OVN, two hosts)" "differs from the render without providerHosts" ovn_hosts_findings "$WORK/lane-ovn-hosts.yaml" "$WORK/mut-d2.yaml"
fi

if selftest_ready "the Antrea render with providerHosts" "$(antrea_hosts_findings "$WORK/lane-hosts.yaml")"; then
  # G3: where allow-model-host sits in the real policy, found by name.
  g3_at=$(q "$WORK/lane-hosts.yaml" "$LANE_AP | [.spec.egress | to_entries | .[] | select(.value.name == \"allow-model-host\") | .key] | .[0]")
  case "$g3_at" in ''|*[!0-9]*) echo "BROKEN: allow-model-host is not in the lane's Antrea policy (index '$g3_at')" >&2; exit 2 ;; esac
  yq ea "($LANE_AP | .spec.egress) |= (.[:$g3_at] + [{\"name\": \"allow-extra\", \"action\": \"Allow\", \"to\": [{\"ipBlock\": {\"cidr\": \"0.0.0.0/0\"}}], \"ports\": [{\"protocol\": \"TCP\", \"port\": 443}]}] + .[$g3_at:])" "$WORK/lane-hosts.yaml" > "$WORK/mut-g3.yaml"
  planted_trips "G3, an Allow 0.0.0.0/0 ipBlock rule ahead of allow-model-host (Antrea, two hosts)" "the Antrea Allow rules are named" antrea_hosts_findings "$WORK/lane-hosts.yaml" "$WORK/mut-g3.yaml"
  planted_trips "G3, an Allow 0.0.0.0/0 ipBlock rule ahead of allow-model-host (Antrea, two hosts)" "differs from the render without providerHosts" antrea_hosts_findings "$WORK/lane-hosts.yaml" "$WORK/mut-g3.yaml"
fi

if selftest_ready "the OVN render without providerHosts" "$(ovn_inventory_findings "$WORK/lane-ovn.yaml")"; then
  {
    cat "$WORK/lane-ovn.yaml"
    echo '---'
    yq ea 'select(.kind == "NetworkPolicy" and .apiVersion == "networking.k8s.io/v1" and .metadata.name == "uzi-worker-isolated-default-deny") | .metadata.name = "uzi-worker-isolated-extra" | .spec.egress = [{}]' "$WORK/lane-ovn.yaml"
  } > "$WORK/mut-k.yaml"
  planted_trips "K, an extra lane NetworkPolicy with egress [{}] (OVN, no hosts)" "the policy objects in uzi-workers-isolated" ovn_inventory_findings "$WORK/lane-ovn.yaml" "$WORK/mut-k.yaml"
fi

if selftest_ready "the OVN render with providerHosts and without the EgressFirewall API" "$(nocap_hosts_findings "$WORK/lane-ovn-nocap-hosts.yaml")"; then
  {
    cat "$WORK/lane-ovn-nocap-hosts.yaml"
    echo '---'
    yq ea 'select(.kind == "NetworkPolicy" and .metadata.namespace == "uzi-workers-isolated" and .metadata.name == "uzi-worker-isolated-external-egress")' "$WORK/lane-ovn-hosts.yaml"
  } > "$WORK/mut-h.yaml"
  planted_trips "H, the external-egress NetworkPolicy rendering alone (OVN, two hosts, no EgressFirewall API)" "lane pair objects" nocap_hosts_findings "$WORK/lane-ovn-nocap-hosts.yaml" "$WORK/mut-h.yaml"
  planted_trips "H, the external-egress NetworkPolicy rendering alone (OVN, two hosts, no EgressFirewall API)" "differs from the render without providerHosts" nocap_hosts_findings "$WORK/lane-ovn-nocap-hosts.yaml" "$WORK/mut-h.yaml"
  {
    cat "$WORK/lane-ovn-nocap-hosts.yaml"
    echo '---'
    yq ea 'select(.kind == "NetworkPolicy" and .apiVersion == "networking.k8s.io/v1" and .metadata.name == "uzi-worker-isolated-default-deny") | .metadata.name = "uzi-worker-isolated-fallback" | .spec.egress = [{}]' "$WORK/lane-ovn-nocap-hosts.yaml"
  } > "$WORK/mut-n1h.yaml"
  planted_trips "N1, an extra lane NetworkPolicy with egress [{}] (OVN, two hosts, no EgressFirewall API)" "the policy objects in uzi-workers-isolated" nocap_hosts_findings "$WORK/lane-ovn-nocap-hosts.yaml" "$WORK/mut-n1h.yaml"
fi

if selftest_ready "the OVN render without providerHosts and without the EgressFirewall API" "$(nocap_inventory_findings "$WORK/lane-ovn-nocap.yaml")"; then
  {
    cat "$WORK/lane-ovn-nocap.yaml"
    echo '---'
    yq ea 'select(.kind == "NetworkPolicy" and .apiVersion == "networking.k8s.io/v1" and .metadata.name == "uzi-worker-isolated-default-deny") | .metadata.name = "uzi-worker-isolated-fallback" | .spec.egress = [{}]' "$WORK/lane-ovn-nocap.yaml"
  } > "$WORK/mut-n1.yaml"
  planted_trips "N1, an extra lane NetworkPolicy with egress [{}] (OVN, no hosts, no EgressFirewall API)" "the policy objects in uzi-workers-isolated" nocap_inventory_findings "$WORK/lane-ovn-nocap.yaml" "$WORK/mut-n1.yaml"
fi

# floor_vs_reference <render>: floor_findings against the Antrea reference, for planted_trips.
floor_vs_reference() { floor_findings "$WORK/lane-on.yaml" "$1"; }
if selftest_ready "the OVN render without the EgressFirewall API (floor)" "$(floor_vs_reference "$WORK/lane-ovn-nocap.yaml")"; then
  yq ea '(select(.kind == "NetworkPolicy" and .apiVersion == "networking.k8s.io/v1" and .metadata.name == "uzi-worker-isolated-default-deny") | .spec.egress) += [{}]' "$WORK/lane-ovn-nocap.yaml" > "$WORK/mut-floor.yaml"
  planted_trips "N3, an allow-all egress rule appended to the default-deny floor (OVN, no EgressFirewall API)" "differs from the Antrea reference floor" floor_vs_reference "$WORK/lane-ovn-nocap.yaml" "$WORK/mut-floor.yaml"
fi

# Lane off renders none of it, and does not read the list: not the env, not a rule, and not even an invalid entry.
render "$WORK/lane-off-hosts.yaml" -f "$WORK/workers.yaml" --set workers.fqdnEgress.enabled=true --set-json "$PH_AB"
render "$WORK/lane-off-badhosts.yaml" -f "$WORK/workers.yaml" --set workers.fqdnEgress.enabled=true --set-json 'workers.isolatedLane.providerHosts=["Not A Host"]'
for f in lane-off-hosts lane-off-badhosts; do
  [ "$(lane_objs "$WORK/$f.yaml")" = 0 ] && [ "$(lane_env "$WORK/$f.yaml")" = 0 ] && [ -z "$(lane_api_hosts "$WORK/$f.yaml")" ] \
    && ok "lane off with providerHosts set ($f): no lane object, no lane env, no UZI_ISOLATED_PROVIDER_HOSTS" \
    || bad "lane off with providerHosts set ($f) still renders lane objects, env or UZI_ISOLATED_PROVIDER_HOSTS"
done

# The reserved key, whether or not the lane is on.
refuse "Set UZI_ISOLATED_PROVIDER_HOSTS through workers.isolatedLane.providerHosts, not api.config" -f "$WORK/workers.yaml" -f "$WORK/lane.yaml" --set api.config.UZI_ISOLATED_PROVIDER_HOSTS=gw-a.example.com
refuse "Set UZI_ISOLATED_PROVIDER_HOSTS through workers.isolatedLane.providerHosts, not api.secretEnv" -f "$WORK/workers.yaml" -f "$WORK/lane.yaml" --set api.secretEnv.UZI_ISOLATED_PROVIDER_HOSTS=gw-a.example.com
refuse "Set UZI_ISOLATED_PROVIDER_HOSTS through workers.isolatedLane.providerHosts, not api.config" -f "$WORK/workers.yaml" --set api.config.UZI_ISOLATED_PROVIDER_HOSTS=gw-a.example.com
refuse "Set UZI_ISOLATED_PROVIDER_HOSTS through workers.isolatedLane.providerHosts, not api.secretEnv" -f "$WORK/workers.yaml" --set api.secretEnv.UZI_ISOLATED_PROVIDER_HOSTS=gw-a.example.com
# A value that is not a list is refused, not read as one host.
refuse "workers.isolatedLane.providerHosts must be a list of exact host names" -f "$WORK/workers.yaml" -f "$WORK/lane.yaml" --set-json 'workers.isolatedLane.providerHosts="gw-a.example.com"'
refuse "workers.isolatedLane.providerHosts entry 1 is not a string" -f "$WORK/workers.yaml" -f "$WORK/lane.yaml" --set-json 'workers.isolatedLane.providerHosts=[443]'

# The shared grammar (fixtures/isolated-provider-hosts/cases.json). Every accept entry in ONE list (the
# first one repeated, to exercise the de-duplication): it renders, the api env carries each once in order,
# and the Antrea FQDN Allows are the accept set plus the model host, one rule each.
accept_json=$(yq -o=json -I=0 '.accept + [.accept[0]]' "$HOSTS_FIXTURE")
render "$WORK/lane-hosts-accept.yaml" -f "$WORK/workers.yaml" -f "$WORK/lane.yaml" --set-json "workers.isolatedLane.providerHosts=$accept_json"
want_env=$(yq -o=yaml '.accept | join(",")' "$HOSTS_FIXTURE")
[ "$(lane_api_hosts "$WORK/lane-hosts-accept.yaml")" = "$want_env" ] && ok "all $HOSTS_ACCEPT_N accept entries render as one providerHosts list; the api env carries each once, in order" || bad "the accept entries render UZI_ISOLATED_PROVIDER_HOSTS='$(lane_api_hosts "$WORK/lane-hosts-accept.yaml")', want '$want_env'"
want_set=$( { yq -o=yaml '.accept[]' "$HOSTS_FIXTURE"; echo api.anthropic.com; } | LC_ALL=C sort -u | tr '\n' ',' | sed 's/,$//')
expect_findings "the accept entries' Antrea FQDN Allows are exactly the accept set plus the model host, one TCP/443 rule each" "$(antrea_lane_findings "$WORK/lane-hosts-accept.yaml" "$want_set")"
# Each refuse entry ALONE, in its own render: it must fail naming the key and entry 1, and the
# message must never carry the entry's text. --set-json carries the entry exactly (an empty
# string and a string with a space stay what they are).
refused=0
i=0
while [ "$i" -lt "$HOSTS_REFUSE_N" ]; do
  one_json=$(yq -o=json -I=0 ".refuse[$i] | [.]" "$HOSTS_FIXTURE")
  entry=$(yq -o=yaml ".refuse[$i]" "$HOSTS_FIXTURE")
  refuse "workers.isolatedLane.providerHosts entry 1 " -f "$WORK/workers.yaml" -f "$WORK/lane.yaml" --set-json "workers.isolatedLane.providerHosts=$one_json" > "$WORK/refuse-one.out"
  if grep -q '^OK' "$WORK/refuse-one.out"; then
    refused=$((refused + 1))
    if [ -n "$entry" ] && grep -F -q -- "$entry" "$WORK/refuse.err"; then
      bad "the refusal of refuse entry $((i + 1)) of the fixture echoes the entry's text"
    fi
  fi
  i=$((i + 1))
done
[ "$refused" = "$HOSTS_REFUSE_N" ] && ok "all $HOSTS_REFUSE_N refuse entries each make the render fail naming workers.isolatedLane.providerHosts entry 1, without echoing the entry" || bad "only $refused of $HOSTS_REFUSE_N refuse entries made the render fail naming workers.isolatedLane.providerHosts entry 1"
# A bad entry among good ones is named by its 1-based position, not its text.
refuse "workers.isolatedLane.providerHosts entry 3 " -f "$WORK/workers.yaml" -f "$WORK/lane.yaml" --set-json 'workers.isolatedLane.providerHosts=["gw-a.example.com","gw-b.example.com","gw.internal"]'

# OpenShift: the lane namespace opts out of label sync and its worker SA may use the SCC.
render "$WORK/lane-os.yaml" -f "$WORK/workers.yaml" -f "$WORK/lane.yaml" --set openshift.enabled=true --set workers.secretMountPath=/run/uzi-secrets --set workers.image.tag=0.85.0-rc.2
got=$(q "$WORK/lane-os.yaml" 'select(.kind == "Namespace" and .metadata.name == "uzi-workers-isolated") | .metadata.labels."security.openshift.io/scc.podSecurityLabelSync" + " " + .metadata.labels."pod-security.kubernetes.io/enforce"')
[ "$got" = "false restricted" ] && ok "lane namespace: label sync off, enforce restricted" || bad "lane namespace labels render '$got'"
got=$(q "$WORK/lane-os.yaml" 'select(.kind == "Role" and .metadata.name == "uzi-worker-isolated-scc") | .metadata.namespace + "=" + .rules[0].resourceNames[0] + "/" + .rules[0].verbs[0]')
[ "$got" = "uzi-workers-isolated=uzi-worker/use" ] && ok "lane SCC grant: uzi-worker, use only" || bad "lane SCC Role renders '$got'"

if [ "$fail" -ne 0 ]; then
  echo "FAIL: the OpenShift/OKD chart knobs do not render as documented (docs/openshift.md)" >&2
  exit 1
fi
echo "OK: every OpenShift/OKD render property holds"
