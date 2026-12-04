// Package config loads and validates the controller's runtime configuration from
// the environment. Like the api's config package it fails loud at boot rather than
// running half-configured.
package config

import (
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/util/validation"
)

// canonicalUUIDRE is the only accepted shape of UZI_WORKER_EPOCH_RECLAIM_DELETION_CANARY_ID.
var canonicalUUIDRE = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// workerMaxConcurrentRunsCeiling is the sanity ceiling for UZI_WORKER_MAX_CONCURRENT_RUNS.
// It mirrors the api's maxAdvertisedConcurrentRuns band (api/internal/handler/
// worker_protocol.go): the api validates a worker's self-reported cap to [1, 256], so 256
// is the natural boot-time ceiling here too. Above the worker's own soft ceiling the
// worker only WARNS (it does not reject), so without this bound a typo would render a
// nonsense cap straight into the pod.
const workerMaxConcurrentRunsCeiling = 256

// The Codex command sandbox modes (PRD #1493). "off" (the default) never applies Landlock
// and runs a command unconfined behind the uid split; "required" makes Landlock mandatory;
// "best-effort" applies it where the kernel offers it and runs unconfined otherwise. The
// set is a strict allow-list — any other UZI_CODEX_COMMAND_SANDBOX value is a boot error
// rather than a silent default.
const (
	commandSandboxOff        = "off"
	commandSandboxRequired   = "required"
	commandSandboxBestEffort = "best-effort"
)

// maxSafeJSInteger is Number.MAX_SAFE_INTEGER (2^53-1): the worker parses
// UZI_CODEX_COMMAND_CACHE_RUN_BYTES as a JS number, so a larger value would lose precision.
const maxSafeJSInteger uint64 = 9007199254740991

// Config holds the controller's runtime settings.
type Config struct {
	RollConcurrency   int
	RollTargetVersion string
	// APIBaseURL is the uzi api's base URL (scheme://host[:port], no path). https
	// in k8s, where the api serves its TLS listener (Decision 4) — this is the hop
	// that carries join tokens across a shared cluster's pod network.
	APIBaseURL string
	// APICAPool verifies the api's TLS certificate (UZI_API_CA_FILE, a PEM bundle).
	//
	// nil means "use the system roots", which is right for an api behind a
	// publicly-trusted cert and wrong for the cluster-issued one: cert-manager's CA
	// is in nobody's trust store, so verification against the system roots would
	// fail closed (a loud connection error, never a silent downgrade).
	//
	// The pool is EXCLUSIVE, not additive, when set: the api is one operator-set
	// destination with one known issuer, so trusting every public CA on top of it
	// only widens who can impersonate the hop that hands out join tokens.
	APICAPool *x509.CertPool
	// Token is the controller's bearer credential. Read from a FILE, never an env
	// var: an env-borne secret is readable via /proc/<pid>/environ, the leak class
	// docs/proc-hardening.md closed for the worker and that PRD #58 Decision 3
	// deliberately keeps closed by file-mounting the worker's join token. The same
	// argument applies verbatim to this process's own credential, so there is no
	// env-var fallback to be tempted by.
	Token string
	// PollInterval is the reconcile cadence: how often the whole fleet's desired
	// state is fetched and reconciled against the cluster.
	PollInterval time.Duration
	// HTTPTimeout bounds every call to the api, so an unreachable api can never
	// wedge the reconcile loop — the same guard the api applies to its own outbound
	// calls (ForgeHTTPTimeout and friends).
	HTTPTimeout time.Duration

	// APICAPEM is the raw PEM behind APICAPool, kept so the controller can RELAY it
	// to each worker (M3). Hosted workers live in a different namespace and cannot
	// mount the api's TLS Secret, so the CA rides the per-worker Secret this
	// controller already creates — no new RBAC verb, and Decision 1's Secrets line
	// stays verbatim.
	APICAPEM []byte

	// WorkerExtraCAPEM is an operator-supplied CA bundle (UZI_WORKER_EXTRA_CA_FILE) that
	// workers trust ON TOP of the api's CA, for private-CA hosts a worker talks to: an
	// LLM gateway, a self-hosted forge, a package mirror. It rides the same per-worker
	// Secret entry as APICAPEM (appended, never replacing it). Empty means none.
	WorkerExtraCAPEM []byte

	// --- the worker namespace (M3) --------------------------------------------
	// Everything below describes the pods this controller renders. It is all
	// operator config: the api sends NAMES and this side owns every mapping to a
	// concrete pod-spec value (Decision 1), so none of it can come off the wire.

	// WorkerNamespace is the dedicated namespace holding nothing but hosted workers.
	// The emptiness is the point: it is what bounds even a compromised controller.
	WorkerNamespace string
	// WorkerServiceAccount is the workers' own zero-permission SA. It carries the
	// imagePullSecrets (so this process need not know about Harbor) and its token is
	// never automounted.
	WorkerServiceAccount string
	// WorkerImageRepo is the registry prefix the per-template agent images live under
	// (<repo>/agent-<template>:<tag>).
	WorkerImageRepo string
	// WorkerImageTag is the release tag of the agent image to run. It lives HERE, not
	// in the api's config: the api knows no image tag and M1's wire carries no image
	// field. Changing it is what rolls every hosted worker onto a new release
	// (Decision 9), via the spec hash.
	WorkerImageTag string
	// WorkerAPIURL is what a WORKER dials — necessarily the FQDN, since a short
	// Service name does not resolve cross-namespace. Deliberately separate from
	// APIBaseURL, which is this controller's own hop and may legitimately be the
	// short name.
	//
	// THE NAMESPACE IN IT IS THE API'S RELEASE NAMESPACE, NOT THE WORKER'S — the one
	// thing here that is easy to get backwards and fails as an opaque TLS handshake
	// error rather than a DNS one. The api's certificate SANs are templated off the
	// RELEASE namespace (api, api.<release-ns>, api.<release-ns>.svc,
	// api.<release-ns>.svc.<clusterDomain> — see deploy/chart/templates/
	// api-certificate.yaml), so a worker pointed at api.<WORKER-ns>.svc.cluster.local
	// would not merely fail to resolve: if it did resolve it would fail verification
	// against a cert that never carried that name. Concretely, for a release in
	// namespace `uzi`: https://api.uzi.svc.cluster.local:8443, dialled from the
	// `uzi-workers` namespace.
	WorkerAPIURL string
	// WorkerStorageClass is optional; empty means the cluster default.
	WorkerStorageClass string
	// WorkerPriorityClassName is optional (UZI_WORKER_PRIORITY_CLASS_NAME); empty means
	// worker pods carry no priorityClassName. Set by the chart when
	// workers.priorityClass.enabled, naming the cluster-scoped PriorityClass the chart
	// creates (issue #1341).
	WorkerPriorityClassName string
	// WorkerNodeSelector is the nodeSelector rendered onto every worker pod, all three
	// tiers (UZI_WORKER_NODE_SELECTOR, a JSON object of label key -> value). Unset,
	// empty, "null" or "{}" means no nodeSelector. The chart defaults it to
	// kubernetes.io/arch=amd64, because the published agent images are amd64 only and
	// would crash-loop on an arm64 node of a mixed-arch cluster.
	WorkerNodeSelector map[string]string
	// WorkerDeploymentLabels / WorkerDeploymentAnnotations are extra metadata on every
	// worker Deployment (UZI_WORKER_DEPLOYMENT_LABELS / _ANNOTATIONS, JSON objects of
	// string to string), for admission policies that key on Deployment metadata. The
	// chart passes its workloadLabels / workloadAnnotations. A label may not replace one
	// the controller stamps: those are its teardown provenance.
	WorkerDeploymentLabels      map[string]string
	WorkerDeploymentAnnotations map[string]string
	// WorkerTolerations are rendered onto every worker pod, all three tiers
	// (UZI_WORKER_TOLERATIONS, a JSON array of Kubernetes tolerations). Unset, empty,
	// "null" or "[]" means none, which keeps the pod template hash unchanged.
	WorkerTolerations []corev1.Toleration
	// WorkerNewPlacementNodeSelector / WorkerNewPlacementTolerations are an opt-in
	// second placement (UZI_WORKER_NEW_PLACEMENT_NODE_SELECTOR, a JSON object of label
	// key -> value; UZI_WORKER_NEW_PLACEMENT_TOLERATIONS, a JSON array of tolerations),
	// applied only to workers whose PVCs all carry the uzi.dev/placement: new stamp.
	// "Set" means the selector or the tolerations is non-empty. For a stamped worker
	// each field REPLACES (never merges with) the matching global field above. Parsed
	// with the same validation as the global fields; unset, empty or "null" means none,
	// as does "{}" for the selector and "[]" for the tolerations.
	WorkerNewPlacementNodeSelector map[string]string
	WorkerNewPlacementTolerations  []corev1.Toleration
	// WorkerEphemeralRequest overrides the WORKER container's
	// requests.ephemeral-storage for a PLAIN worker (issue #224 M-b;
	// UZI_WORKER_EPHEMERAL_REQUEST). Empty ⇒ the render side's built-in 512Mi.
	//
	// Validated here rather than in validateDockerTier because it applies to EVERY
	// worker, so it must be read even on an instance with the docker tier off. Its
	// docker counterpart lives with the other docker knobs below.
	WorkerEphemeralRequest string
	// WorkerEphemeralDataSize is the /data PVC size for a RUN-BOUND worker
	// (protocol.DesiredWorker.Ephemeral, issue #1815; UZI_WORKER_EPHEMERAL_DATA_SIZE,
	// chart key workers.ephemeralWorkerDataSize). "Ephemeral" here means run-bound, NOT
	// ephemeral-storage: it is unrelated to WorkerEphemeralRequest above. Empty ⇒ the
	// render side's built-in 40Gi. It REPLACES the preset's DataSize for a run-bound
	// worker; persistent workers keep the preset's. Must be a positive quantity.
	WorkerEphemeralDataSize string
	// WorkerSecretMountPath overrides where the worker's join-token Secret mounts
	// (UZI_WORKER_SECRET_MOUNT_PATH, issue #1761). Empty ⇒ /run/secrets, the render
	// default. OpenShift/OKD sets it because CRI-O shadows a volume at /run/secrets. Its
	// shape and overlap rules are checked at boot by kube.ValidateSecretMountPath, which
	// knows the other mount paths; here it is only trimmed.
	WorkerSecretMountPath string
	// WorkerSecretMountAllowUnversionedImage (UZI_WORKER_SECRET_MOUNT_ALLOW_UNVERSIONED_IMAGE)
	// lets a relocated secret mount pair with a worker image tag that is not semver (a
	// digest, `dev`), which kube.ValidateSecretMountWorkerImage cannot compare against the
	// minimum release. It never rescues an OLD semver tag.
	WorkerSecretMountAllowUnversionedImage bool
	// WorkerMaxPVCStorage is the RESTRICTED tier's LimitRange maxPVCStorage
	// (UZI_WORKER_MAX_PVC_STORAGE, issue #224). It is not used to render anything: it
	// is the admission ceiling every PVC this controller creates must fit, and it
	// exists so the controller can REFUSE TO BOOT rather than provisioning claims the
	// LimitRange will reject — a rejection that otherwise surfaces only as a worker
	// that never appears, with the reason in this process's log and nowhere else.
	//
	// Empty means the chart rendered no LimitRange for that tier, so there is no
	// ceiling and the check is skipped. It is NOT a default: guessing a ceiling would
	// be worse than not checking, since a wrong guess refuses to boot a healthy fleet.
	WorkerMaxPVCStorage string
	// WorkerMaxConcurrentRuns is the per-hosted-worker slot cap (UZI_WORKER_MAX_CONCURRENT_RUNS
	// → the pod's WORKER_MAX_CONCURRENT_RUNS). Default 1 (safe opt-in); raising it opts
	// into the intra-user concurrency residuals documented in docs/worker-setup.md
	// (PRD #58 Decision 7). Real concurrency is enforced solely by the worker-side
	// semaphore, so this pod env is the only thing pinning a hosted worker to 1.
	WorkerMaxConcurrentRuns int
	// WorkerCrossCheckSlots defaults to 1 and accepts [0, 16]; zero disables cross-checks.
	// UZI_WORKER_CROSS_CHECK_SLOTS is relayed as WORKER_CROSS_CHECK_SLOTS.
	WorkerCrossCheckSlots int

	// WorkerMemoryGuard settings have no numeric defaults. The worker validates
	// limit-relative thresholds against its live finite cgroup memory limit.
	WorkerMemoryGuardEnabled          bool
	WorkerMemoryGuardReserveBytes     int64
	WorkerMemoryGuardSampleMs         int64
	WorkerMemoryGuardHysteresisBytes  int64
	WorkerMemoryGuardRearmMs          int64
	WorkerMemoryGuardResponseBudgetMs int64
	WorkerMemoryGuardMaxInterventions int64

	// WorkerGoBuildParallelism / WorkerGoMaxProcs are optional caps relayed as
	// WORKER_GO_BUILD_PARALLELISM / WORKER_GO_MAXPROCS. 0 means unset (the env is
	// not rendered).
	WorkerGoBuildParallelism int
	WorkerGoMaxProcs         int
	// WorkerGoMemLimit is the optional UZI_WORKER_GO_MEMLIMIT, canonical
	// "<n>MiB" or "<n>GiB", relayed as WORKER_GO_MEMLIMIT. Empty means unset
	// (the env is not rendered).
	WorkerGoMemLimit string

	// WorkerRunCacheCapMaxBytes / WorkerRunCacheCapFraction are the optional per-run cache
	// cap settings (UZI_WORKER_RUN_CACHE_CAP_MAX_BYTES / UZI_WORKER_RUN_CACHE_CAP_FRACTION),
	// relayed byte-for-byte to the pod's UZI_RUN_CACHE_CAP_MAX_BYTES /
	// UZI_RUN_CACHE_CAP_FRACTION. Unlike UZI_WORKER_MAX_CONCURRENT_RUNS there is no parse,
	// trim or boot error: the worker parses them leniently. Empty means not rendered.
	WorkerRunCacheCapMaxBytes string
	WorkerRunCacheCapFraction string

	// --- Codex uid-split profile (PRD #1493 M1) -------------------------------
	// WorkerUIDSplit opts the fleet into the Codex uid-split worker profile
	// (UZI_WORKER_UID_SPLIT, default false). When on, the controller renders the
	// worker + seed-nix containers to start as root with a short fixed capability set
	// so the image's root entrypoint branch can establish Codex's three-identity
	// (worker/runner/runner-cmd) split. A set-but-unparseable value is a BOOT error
	// rather than a silent false, mirroring UZI_WORKER_FORCE_ROLL: an operator opting
	// the fleet into (or out of) the split must not have the choice silently flipped by
	// a typo. Off, the rendered pod is byte-identical to before this field existed.
	WorkerUIDSplit bool
	// WorkerCommandSandbox is the Codex command sandbox mode (UZI_CODEX_COMMAND_SANDBOX):
	// "off" (the default — Landlock never applied, the command runs unconfined behind the
	// uid split), "required" (Landlock is mandatory) or "best-effort" (Landlock applied where
	// the kernel offers it, otherwise unconfined). Strict allow-list: an unknown value is a
	// BOOT error, never a silent default, and empty/unset takes the "off" default. Rendered
	// onto the worker container as UZI_CODEX_COMMAND_SANDBOX only when it is NOT "off", so a
	// default install's pod stays byte-identical and a worker image older than the "off"
	// mode never receives a value it would refuse to boot on.
	WorkerCommandSandbox string
	// WorkerCommandCacheRunBytes is the per-run Codex command-cache byte budget
	// (UZI_CODEX_COMMAND_CACHE_RUN_BYTES), kept as the validated plain-decimal string. Empty
	// means unset: the worker applies its own default (4 GiB); "0" disables live rotation. A
	// set value must be a plain non-negative decimal no larger than 9007199254740991 (the
	// worker parses it as a JS safe integer); anything else is a BOOT error. Rendered onto the
	// worker container only when non-empty, so a default install's pod stays byte-identical.
	WorkerCommandCacheRunBytes string

	// --- drain policy (PRD #422 M5) -------------------------------------------
	// DrainDeadline bounds busy deferral for independent NONDRIFTED pressure/nix-size
	// maintenance (UZI_WORKER_DRAIN_DEADLINE). Default 24h; positive-only parsing is
	// unchanged. Age comes from API draining_since. No elapsed time authorizes busy
	// spec-hash/generation replacement or drift-associated recycle (#3103), including
	// run-bound workers, plain drains and calls without a pacing entry.
	DrainDeadline time.Duration
	// ForceRoll is the GLOBAL emergency override (UZI_WORKER_FORCE_ROLL). It bypasses
	// pacing, hold, incarnation proof and busy deferral for drifted workers, plus busy
	// deferral for independent maintenance. It may interrupt runs and lose all capacity;
	// it is neither targeted nor a recovery guarantee. Custody-held data and independent
	// DinD readiness/identity/pod-absence guards remain authoritative. Default false.
	ForceRoll bool

	// --- disk-pressure self-heal (PRD #837 M4) --------------------------------
	// WorkerDiskRecycleEnabled is the master toggle for the disk self-heal: when a
	// worker reports disk pressure (or its /nix PVC is undersized vs the resolved spec),
	// the controller recycles the affected volumes (teardown + reprovision). DEFAULT
	// TRUE (UZI_WORKER_DISK_RECYCLE_ENABLED) — self-heal is on unless deliberately
	// disabled. A set-but-unparseable value is a BOOT error rather than a silent default,
	// mirroring UZI_WORKER_FORCE_ROLL: an operator disabling self-heal by typo must not
	// silently leave it on.
	//
	// It ALSO renders UZI_DIND_PRUNE_ENABLED into docker workers' pods (issue #1759):
	// flipping it changes those pods' spec hash, so it rolls every non-ephemeral docker
	// worker.
	WorkerDiskRecycleEnabled bool
	// WorkerDinDBuilderPruneEnabled gates the pressure-only DinD builder-cache prune leg
	// (issue #4291) on docker workers. DEFAULT TRUE (UZI_WORKER_DIND_BUILDER_PRUNE_ENABLED);
	// a set-but-unparseable value is a BOOT error, like WorkerDiskRecycleEnabled. It is
	// SUBORDINATE to the disk-recycle master: the controller renders it independently as
	// UZI_DIND_BUILDER_PRUNE_ENABLED, and the agent ANDs it with UZI_DIND_PRUNE_ENABLED, so
	// disabling the master disables this leg too, while false here disables only this leg.
	// Flipping it changes docker workers' spec hash and rolls them.
	WorkerDinDBuilderPruneEnabled bool
	// WorkerDiskRecycleCooldown bounds how soon after a recycle the same worker may be
	// recycled again (UZI_WORKER_DISK_RECYCLE_COOLDOWN, default 1h). A worker back at disk
	// pressure WITHIN the cooldown is a capacity signal (its volumes are genuinely too
	// small for its workload), not a transient to reclaim, so it is surfaced rather than
	// recycled into a teardown/reprovision thrash loop. The elapsed time is measured from
	// the youngest recycled PVC's CreationTimestamp — the loop is stateless.
	WorkerDiskRecycleCooldown time.Duration

	// --- docker-capable workers (PRD #83 M3) ----------------------------------
	// Both empty unless this instance offers docker workers. They travel TOGETHER:
	// a docker worker is rendered into WorkerDockerNamespace with a DinD sidecar from
	// WorkerDinDImage, so one without the other is a half-configured docker tier and
	// Load rejects it (the same "fail at boot, not at the far end" rule the CA/https
	// coupling above follows).

	// WorkerDockerNamespace is the DEDICATED `enforce: privileged` namespace docker
	// workers render into (e.g. uzi-workers-docker). Separate from WorkerNamespace
	// (#58's restricted `uzi-workers`) precisely so the privileged tier's blast radius
	// never touches the restricted default — Decision 7's real goal, preserved even
	// though the tier is privileged not baseline (Q-B). Empty means this controller
	// renders no docker workers; a docker worker in the poll is then skipped with a
	// loud error rather than rendered into the wrong (restricted) namespace.
	WorkerDockerNamespace string

	// Holdout is opt-in and uses its own privileged worker namespace.
	Holdout               HoldoutProfile
	WorkerPodEpochRuntime string
	// WorkerEpochReclaimDeletionCanaryID names the one persistent Docker worker whose pod
	// template carries UZI_EPOCH_RECLAIM_DELETION=1. Empty means no worker does. It is
	// exactly one canonical lowercase UUID: no list, wildcard or padding.
	WorkerEpochReclaimDeletionCanaryID string
	WorkerEpochScratchDeletion         bool
	// WorkerRetireScratchOutcomes controls worker retirement-scratch outcome records
	// (UZI_RETIRE_SCRATCH_OUTCOMES). Default true; false renders the worker opt-out.
	WorkerRetireScratchOutcomes bool
	// WorkerRetireScratchReclaim controls the verified-epoch retire-scratch phase, which
	// deletes no bound `.retire-*` parent and clears the binding of a gone one (UZI_RETIRE_SCRATCH_RECLAIM). Default true; false renders the worker opt-out.
	WorkerRetireScratchReclaim bool
	// WorkerDinDImage is the fully-pinned DinD sidecar image
	// (docker:<tag>-dind-rootless@sha256:... or, non-rootless, docker:<tag>-dind@...).
	// It is operator config, not wire data — the api never names an image — and shared
	// with the compose track's / CI's pins. Required exactly when WorkerDockerNamespace
	// is set. The chart selects it by posture (uzi.workerDinDImage) and a chart
	// fail-guard rejects an image/posture mismatch, so it always agrees with
	// WorkerDinDRootless below.
	WorkerDinDImage string
	// WorkerDinDRootless is the DinD posture (PRD #89). true = rootless (PRD #83, the
	// safe default and the recommended stance everywhere it is possible); false =
	// non-rootless privileged (dockerd as REAL ROOT, the node-root residual owner-accepts
	// on nodes without unprivileged userns). It is REQUIRED and must be an unambiguous
	// bool WHEN the docker tier is configured — a docker tier that leaves the posture
	// unset refuses to boot rather than guess node-root-vs-userns. Defaults true (docker
	// tier off ⇒ irrelevant, but the safe value). Threaded to RenderConfig.DinDNonRootless
	// (inverted) so the render side's zero value stays the safe rootless posture.
	WorkerDinDRootless bool
	// WorkerDinDRequest*/WorkerDinDLimit* override the DinD sidecar's resource requests+
	// limits (PRD #89 0.8.1). Empty ⇒ the render side's built-in default ("250m"/"256Mi"
	// requests, "2"/"2Gi" limits). A cluster raises them because in-daemon image builds OOM
	// the 2Gi default (uzi's own e2e builds 5 images inside the daemon); the request is
	// raised alongside the limit so the scheduler reserves the memory. Optional even when
	// the docker tier is on — each is validated as a k8s Quantity when set, so a typo fails
	// at boot, not at admission.
	WorkerDinDRequestCPU    string
	WorkerDinDRequestMemory string
	WorkerDinDLimitCPU      string
	WorkerDinDLimitMemory   string
	// WorkerDockerEphemeralRequest overrides the WORKER container's
	// requests.ephemeral-storage for a DOCKER worker (issue #224 M-b;
	// UZI_WORKER_DOCKER_EPHEMERAL_REQUEST). It REPLACES the plain value rather than
	// adding to it. Empty ⇒ the render side's built-in 5Gi (unless remeasured). The run
	// working trees (/data/runner) are on the data PVC for BOTH tiers, so they are off
	// node ephemeral storage; the docker tier's larger default covers its writable
	// layers, container logs and the codex-cmd-cache emptyDir.
	WorkerDockerEphemeralRequest string
	// WorkerDockerMaxPVCStorage is the DOCKER tier's LimitRange maxPVCStorage
	// (UZI_WORKER_DOCKER_MAX_PVC_STORAGE, issue #224). Separate from
	// WorkerMaxPVCStorage because the two tiers are separate namespaces with separate
	// LimitRanges, and the docker tier carries a third claim (the dind data root) the
	// restricted tier does not have. Empty means no LimitRange on that tier.
	WorkerDockerMaxPVCStorage string
	// Per-tier render-time ceilings on an admin-defined size's CPU and memory LIMITS
	// (PRD #4213; chart-rendered from each tier's LimitRange max). Raw k8s quantities,
	// empty = no check for that tier/resource. The controller refuses to render a size
	// above them (size_refused) instead of letting the apiserver reject the pod.
	WorkerMaxCPU            string
	WorkerMaxMemory         string
	WorkerDockerMaxCPU      string
	WorkerDockerMaxMemory   string
	WorkerIsolatedMaxCPU    string
	WorkerIsolatedMaxMemory string
	// WorkerDinDDataSize overrides the size of the DinD daemon's data-root PVC (issue
	// #224 M-a — it was an emptyDir on node ephemeral storage, which is what got
	// workers evicted). Empty ⇒ the preset table's per-size default (s/m 20Gi, l/l-highmem 50Gi, issue #3890); a set value is a cluster-wide override that wins at every preset. Optional
	// even when the docker tier is on, and validated as a k8s Quantity when set, so a
	// typo fails at boot rather than at admission. Note the worker namespaces'
	// LimitRange caps a PVC at maxPVCStorage (50Gi by default on both worker tiers), so a larger value here is
	// rejected by the apiserver unless that is raised too.
	WorkerDinDDataSize string

	// --- the isolated research lane (PRD #1906 M5) ----------------------------
	// All three empty unless this instance offers the no-internet lane. They travel
	// TOGETHER (validateIsolatedLane): a lane worker is rendered into
	// WorkerIsolatedNamespace with UZI_FETCHER_URL and the fetcher's CA, and a lane
	// worker missing either cannot fetch anything, so a half-configured lane is a boot
	// error. Empty means an isolated worker in the poll is SKIPPED (fail closed,
	// logged), never rendered into WorkerNamespace, whose egress is wider.

	// WorkerIsolatedNamespace is the dedicated lane namespace (UZI_WORKER_ISOLATED_NAMESPACE,
	// e.g. uzi-workers-isolated). Its default-deny NetworkPolicy (DNS, the api, the
	// fetcher, the model host) is what removes the general network client, so it must
	// differ from every other namespace this controller renders into, and from the
	// controller's own (CheckIsolatedLaneOwnNamespace, called at boot).
	WorkerIsolatedNamespace string
	// WorkerIsolatedFetcherURL is the uzi-fetcher service URL a lane worker dials
	// (UZI_WORKER_ISOLATED_FETCHER_URL → the pod's UZI_FETCHER_URL). https only, no
	// userinfo, no query or fragment: the agent refuses anything else too, and the
	// fetcher leg carries the run's fetch requests across the pod network.
	WorkerIsolatedFetcherURL string
	// WorkerIsolatedFetcherCAPEM is the PEM read from UZI_WORKER_ISOLATED_FETCHER_CA_FILE
	// (a file mounted into THIS controller's pod). It is relayed into each lane worker's
	// per-worker Secret, the same way APICAPEM is, so no new object or RBAC verb is needed
	// in the lane namespace. It must contain at least one PEM certificate.
	WorkerIsolatedFetcherCAPEM []byte
}

// Load reads and validates the configuration.
func Load() (Config, error) {
	cfg := Config{
		PollInterval: parseDuration("CONTROLLER_POLL_INTERVAL", 10*time.Second),
		HTTPTimeout:  parseDuration("CONTROLLER_HTTP_TIMEOUT", 15*time.Second),
		// The independent nondrifted maintenance deadline (#3103). Default 24h; parseDuration falls back
		// on empty or a non-positive value, the same tuning-not-security split as the
		// interval knobs above.
		DrainDeadline: parseDuration("UZI_WORKER_DRAIN_DEADLINE", 24*time.Hour),
		// Safe default: rootless. Overridden (and REQUIRED explicit) when the docker tier
		// is configured — see validateDockerTier.
		WorkerDinDRootless: true,
		// The disk-pressure recycle cooldown (PRD #837 M4). Default 1h; parseDuration falls
		// back on empty or a non-positive value, the same tuning-not-security split as the
		// interval knobs above. WorkerDiskRecycleEnabled is set just below (default true).
		WorkerDiskRecycleCooldown: parseDuration("UZI_WORKER_DISK_RECYCLE_COOLDOWN", time.Hour),
	}

	// Admission limits never silently accept an invalid override.
	cfg.RollConcurrency = 1
	cfg.RollTargetVersion = strings.TrimSpace(os.Getenv("UZI_WORKER_ROLL_TARGET_VERSION"))
	if len(cfg.RollTargetVersion) > 128 {
		return Config{}, fmt.Errorf("UZI_WORKER_ROLL_TARGET_VERSION exceeds 128 bytes")
	}
	if raw := strings.TrimSpace(os.Getenv("UZI_WORKER_ROLL_CONCURRENCY")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n <= 0 {
			return Config{}, fmt.Errorf("UZI_WORKER_ROLL_CONCURRENCY must be a positive integer")
		}
		cfg.RollConcurrency = n
	}
	// The disk-pressure self-heal toggle (PRD #837 M4) defaults on. A malformed
	// override is a boot error, so a typo cannot silently re-enable self-heal.
	cfg.WorkerDiskRecycleEnabled = true
	if raw := strings.TrimSpace(os.Getenv("UZI_WORKER_DISK_RECYCLE_ENABLED")); raw != "" {
		enabled, err := strconv.ParseBool(raw)
		if err != nil {
			return Config{}, fmt.Errorf("UZI_WORKER_DISK_RECYCLE_ENABLED=%q is not a boolean (want true or false): %w", raw, err)
		}
		cfg.WorkerDiskRecycleEnabled = enabled
	}
	// The builder-cache prune leg (issue #4291) also defaults on; a typo is a boot error.
	cfg.WorkerDinDBuilderPruneEnabled = true
	if raw := strings.TrimSpace(os.Getenv("UZI_WORKER_DIND_BUILDER_PRUNE_ENABLED")); raw != "" {
		enabled, err := strconv.ParseBool(raw)
		if err != nil {
			return Config{}, fmt.Errorf("UZI_WORKER_DIND_BUILDER_PRUNE_ENABLED=%q is not a boolean (want true or false): %w", raw, err)
		}
		cfg.WorkerDinDBuilderPruneEnabled = enabled
	}

	// The emergency force-roll override (PRD #422 M5). Empty defaults false; a set but
	// unparseable value is a BOOT error rather than a silent false, mirroring
	// UZI_WORKER_DIND_ROOTLESS — an operator reaching for the emergency lever must not
	// have it silently disarmed by a typo.
	if raw := strings.TrimSpace(os.Getenv("UZI_WORKER_FORCE_ROLL")); raw != "" {
		forceRoll, err := strconv.ParseBool(raw)
		if err != nil {
			return Config{}, fmt.Errorf("UZI_WORKER_FORCE_ROLL=%q is not a boolean (want true or false): %w", raw, err)
		}
		cfg.ForceRoll = forceRoll
	}

	base := strings.TrimSpace(os.Getenv("UZI_API_URL"))
	if base == "" {
		return Config{}, fmt.Errorf("UZI_API_URL is required (the uzi api's base URL)")
	}
	norm, err := normalizeBaseURL(base)
	if err != nil {
		return Config{}, err
	}
	cfg.APIBaseURL = norm

	path := strings.TrimSpace(os.Getenv("UZI_CONTROLLER_TOKEN_FILE"))
	if path == "" {
		return Config{}, fmt.Errorf("UZI_CONTROLLER_TOKEN_FILE is required (the path to the mounted controller bearer token; this credential is deliberately not accepted from an env var)")
	}
	raw, err := os.ReadFile(path) //nolint:gosec // G304: the path is operator config (UZI_CONTROLLER_TOKEN_FILE), not user input; reading the mounted token file by its configured path is the whole point.
	if err != nil {
		// The path is operator config, not a secret; the contents never surface.
		return Config{}, fmt.Errorf("UZI_CONTROLLER_TOKEN_FILE: read %s: %w", path, err)
	}
	// Trailing newlines are near-universal in mounted secrets and in whatever the
	// operator echoed into one; a token that authenticates or not depending on a
	// stray \n is a debugging trap with no upside.
	cfg.Token = strings.TrimSpace(string(raw))
	if cfg.Token == "" {
		return Config{}, fmt.Errorf("UZI_CONTROLLER_TOKEN_FILE: %s is empty", path)
	}

	if err := loadAPICA(&cfg); err != nil {
		return Config{}, err
	}
	if err := loadWorkerExtraCA(&cfg); err != nil {
		return Config{}, err
	}
	if err := loadWorkerSettings(&cfg); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// loadWorkerSettings reads the worker-namespace knobs (M3).
//
// All required, none defaulted, and that is deliberate in each case: this process
// has exactly one job, so a controller that cannot describe the pods it renders has
// nothing to do. Every default that suggests itself is worse than refusing to boot
// — an empty image repo silently means Docker Hub, a "latest" tag means a fleet on
// an unknown release, and a guessed namespace means listing somewhere this
// controller has no RBAC.
func loadWorkerSettings(cfg *Config) error {
	cfg.WorkerPodEpochRuntime = os.Getenv("UZI_WORKER_POD_EPOCH_RUNTIME")
	switch cfg.WorkerPodEpochRuntime {
	case "", "containerd-runc", "crio-crun":
	default:
		return fmt.Errorf("UZI_WORKER_POD_EPOCH_RUNTIME must be unset, containerd-runc or crio-crun")
	}
	switch os.Getenv("UZI_WORKER_EPOCH_SCRATCH_DELETION") {
	case "", "false":
	case "true":
		cfg.WorkerEpochScratchDeletion = true
	default:
		return fmt.Errorf("UZI_WORKER_EPOCH_SCRATCH_DELETION must be empty, true or false")
	}
	switch os.Getenv("UZI_WORKER_RETIRE_SCRATCH_OUTCOMES") {
	case "", "true":
		cfg.WorkerRetireScratchOutcomes = true
	case "false":
	default:
		return fmt.Errorf("UZI_WORKER_RETIRE_SCRATCH_OUTCOMES must be empty, true or false")
	}
	switch os.Getenv("UZI_WORKER_RETIRE_SCRATCH_RECLAIM") {
	case "", "true":
		cfg.WorkerRetireScratchReclaim = true
	case "false":
	default:
		return fmt.Errorf("UZI_WORKER_RETIRE_SCRATCH_RECLAIM must be empty, true or false")
	}
	cfg.WorkerEpochReclaimDeletionCanaryID = os.Getenv("UZI_WORKER_EPOCH_RECLAIM_DELETION_CANARY_ID")
	if id := cfg.WorkerEpochReclaimDeletionCanaryID; id != "" && !canonicalUUIDRE.MatchString(id) {
		return fmt.Errorf("UZI_WORKER_EPOCH_RECLAIM_DELETION_CANARY_ID must be empty or one canonical lowercase UUID")
	}
	required := []struct {
		key  string
		dst  *string
		what string
	}{
		{"UZI_WORKER_NAMESPACE", &cfg.WorkerNamespace, "the dedicated namespace hosted workers are rendered into"},
		{"UZI_WORKER_SERVICE_ACCOUNT", &cfg.WorkerServiceAccount, "the workers' own zero-permission ServiceAccount"},
		{"UZI_WORKER_IMAGE_REPO", &cfg.WorkerImageRepo, "the registry prefix the per-template agent images live under"},
		{"UZI_WORKER_IMAGE_TAG", &cfg.WorkerImageTag, "the release tag of the agent image to run"},
		{"UZI_WORKER_API_URL", &cfg.WorkerAPIURL, "the api URL a WORKER dials (the FQDN: a short Service name does not resolve cross-namespace)"},
	}
	for _, r := range required {
		v := strings.TrimSpace(os.Getenv(r.key))
		if v == "" {
			return fmt.Errorf("%s is required (%s)", r.key, r.what)
		}
		*r.dst = v
	}
	if _, err := normalizeBaseURL(cfg.WorkerAPIURL); err != nil {
		return fmt.Errorf("UZI_WORKER_API_URL: %w", err)
	}
	// A worker verifying against the system roots cannot verify a cluster-issued
	// cert, so a CA pinned for THIS process's hop and not relayed to the workers is a
	// half-finished rollout that fails at the far end instead of here. The two travel
	// together or the operator hears about it at boot.
	if cfg.APICAPool != nil && !strings.HasPrefix(strings.ToLower(cfg.WorkerAPIURL), "https://") {
		return fmt.Errorf("UZI_API_CA_FILE is set but UZI_WORKER_API_URL is not https; the workers would carry a CA they never consult and their claim traffic — which carries the user's decrypted forge PAT and Anthropic token — would cross the pod network in the clear")
	}
	cfg.WorkerStorageClass = strings.TrimSpace(os.Getenv("UZI_WORKER_STORAGE_CLASS"))
	cfg.WorkerPriorityClassName = strings.TrimSpace(os.Getenv("UZI_WORKER_PRIORITY_CLASS_NAME"))
	sel, err := parseNodeSelector("UZI_WORKER_NODE_SELECTOR", os.Getenv("UZI_WORKER_NODE_SELECTOR"))
	if err != nil {
		return err
	}
	cfg.WorkerNodeSelector = sel
	if cfg.WorkerDeploymentLabels, err = parseDeploymentMetadata("UZI_WORKER_DEPLOYMENT_LABELS", true); err != nil {
		return err
	}
	if cfg.WorkerDeploymentAnnotations, err = parseDeploymentMetadata("UZI_WORKER_DEPLOYMENT_ANNOTATIONS", false); err != nil {
		return err
	}
	tol, err := parseTolerations("UZI_WORKER_TOLERATIONS", os.Getenv("UZI_WORKER_TOLERATIONS"))
	if err != nil {
		return err
	}
	cfg.WorkerTolerations = tol
	if cfg.WorkerNewPlacementNodeSelector, err = parseNodeSelector("UZI_WORKER_NEW_PLACEMENT_NODE_SELECTOR", os.Getenv("UZI_WORKER_NEW_PLACEMENT_NODE_SELECTOR")); err != nil {
		return err
	}
	if cfg.WorkerNewPlacementTolerations, err = parseTolerations("UZI_WORKER_NEW_PLACEMENT_TOLERATIONS", os.Getenv("UZI_WORKER_NEW_PLACEMENT_TOLERATIONS")); err != nil {
		return err
	}

	// The per-worker slot cap (UZI_WORKER_MAX_CONCURRENT_RUNS). Default 1 (empty/unset),
	// operator-configurable in [1, workerMaxConcurrentRunsCeiling]. A non-integer or an
	// out-of-range value is a boot error rather than a silent clamp — the same "fail at
	// boot, not at the far end" rule the CA/https and docker-tier couplings above follow.
	// The upper bound matters because the worker only WARNS above its soft ceiling (it
	// does not reject), so a typo like 100000 would otherwise boot and render into the
	// pod. Raising it opts into the intra-user concurrency residuals documented in
	// docs/worker-setup.md (PRD #58 Decision 7).
	if err := loadWorkerMemoryGuard(cfg); err != nil {
		return err
	}
	if err := loadWorkerGoConcurrency(cfg); err != nil {
		return err
	}

	// Per-run cache cap (#4576): relayed verbatim, no parsing here.
	cfg.WorkerRunCacheCapMaxBytes = os.Getenv("UZI_WORKER_RUN_CACHE_CAP_MAX_BYTES")
	cfg.WorkerRunCacheCapFraction = os.Getenv("UZI_WORKER_RUN_CACHE_CAP_FRACTION")

	cfg.WorkerMaxConcurrentRuns = 1
	if raw := strings.TrimSpace(os.Getenv("UZI_WORKER_MAX_CONCURRENT_RUNS")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil {
			return fmt.Errorf("UZI_WORKER_MAX_CONCURRENT_RUNS=%q is not an integer (accepted range [1, %d])", raw, workerMaxConcurrentRunsCeiling)
		}
		if n < 1 || n > workerMaxConcurrentRunsCeiling {
			return fmt.Errorf("UZI_WORKER_MAX_CONCURRENT_RUNS=%d out of range: accepted [1, %d] (a worker with no run slot can never claim a run; the ceiling matches the api's advertised-cap sanity band)", n, workerMaxConcurrentRunsCeiling)
		}
		cfg.WorkerMaxConcurrentRuns = n
	}

	cfg.WorkerCrossCheckSlots = 1
	if raw := strings.TrimSpace(os.Getenv("UZI_WORKER_CROSS_CHECK_SLOTS")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil {
			return fmt.Errorf("UZI_WORKER_CROSS_CHECK_SLOTS=%q is not an integer (accepted range [0, 16])", raw)
		}
		if n < 0 || n > 16 {
			return fmt.Errorf("UZI_WORKER_CROSS_CHECK_SLOTS=%d out of range: accepted [0, 16]", n)
		}
		cfg.WorkerCrossCheckSlots = n
	}

	// The worker container's requests.ephemeral-storage (issue #224 M-b), plain tier.
	// Optional; empty leaves the render side's built-in 512Mi. Read here, outside
	// validateDockerTier, because every worker gets one — validating it there would
	// silently skip it on an instance with the docker tier off, which is most of them.
	if err := parseQuantityEnv("UZI_WORKER_EPHEMERAL_REQUEST", &cfg.WorkerEphemeralRequest); err != nil {
		return err
	}

	// A run-bound worker's /data PVC size (issue #1815). Run-bound, not
	// ephemeral-storage. Applies to either tier, so it is read here. A zero or negative
	// size is refused at boot: it would otherwise surface as a PVC the apiserver
	// rejects, i.e. a run-bound worker that provisions and never appears.
	if err := parsePositiveQuantityEnv("UZI_WORKER_EPHEMERAL_DATA_SIZE", &cfg.WorkerEphemeralDataSize); err != nil {
		return err
	}

	// The join-token Secret mount override (issue #1761). Applies to every worker, so it
	// is read here rather than with the docker-only knobs.
	cfg.WorkerSecretMountPath = strings.TrimSpace(os.Getenv("UZI_WORKER_SECRET_MOUNT_PATH"))
	if v := strings.TrimSpace(os.Getenv("UZI_WORKER_SECRET_MOUNT_ALLOW_UNVERSIONED_IMAGE")); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return fmt.Errorf("UZI_WORKER_SECRET_MOUNT_ALLOW_UNVERSIONED_IMAGE=%q: want true or false", v)
		}
		cfg.WorkerSecretMountAllowUnversionedImage = b
	}

	// The restricted tier's PVC admission ceiling (issue #224). Read here, outside
	// validateDockerTier, for the same reason as the ephemeral request above: every
	// instance has a restricted tier, so a var read only when the docker tier is
	// configured would be silently ignored on most of them.
	if err := parseQuantityEnv("UZI_WORKER_MAX_PVC_STORAGE", &cfg.WorkerMaxPVCStorage); err != nil {
		return err
	}
	// Render-time CPU/memory ceilings for admin-defined sizes (PRD #4213). The restricted
	// and isolated tiers exist on every instance (the isolated lane may be configured or
	// not), so both are read here, outside the docker tier's early return.
	for _, q := range []struct {
		key string
		dst *string
	}{
		{"UZI_WORKER_MAX_CPU", &cfg.WorkerMaxCPU},
		{"UZI_WORKER_MAX_MEMORY", &cfg.WorkerMaxMemory},
		{"UZI_WORKER_ISOLATED_MAX_CPU", &cfg.WorkerIsolatedMaxCPU},
		{"UZI_WORKER_ISOLATED_MAX_MEMORY", &cfg.WorkerIsolatedMaxMemory},
	} {
		if err := parseQuantityEnv(q.key, q.dst); err != nil {
			return err
		}
	}

	// The Codex uid-split profile (PRD #1493 M1). Default false; a set-but-unparseable
	// value is a BOOT error rather than a silent false, mirroring UZI_WORKER_FORCE_ROLL —
	// an operator opting the fleet into (or out of) the split must not have it silently
	// flipped by a typo. It applies to every worker (plain and docker), so it is read here
	// rather than behind the docker tier's early return.
	if raw := strings.TrimSpace(os.Getenv("UZI_WORKER_UID_SPLIT")); raw != "" {
		uidSplit, err := strconv.ParseBool(raw)
		if err != nil {
			return fmt.Errorf("UZI_WORKER_UID_SPLIT=%q is not a boolean (want true or false): %w", raw, err)
		}
		cfg.WorkerUIDSplit = uidSplit
	}

	// The Codex command sandbox mode (PRD #1493). Default "off" (Landlock never applied);
	// "required" makes Landlock mandatory; "best-effort" runs a command unconfined behind
	// the uid split on a kernel without Landlock. Strict allow-list: an unknown value is a
	// BOOT error rather than a silent default — the same "fail at boot, not at the far end"
	// rule the other knobs follow. An empty/unset value takes the default.
	cfg.WorkerCommandSandbox = commandSandboxOff
	if raw := strings.TrimSpace(os.Getenv("UZI_CODEX_COMMAND_SANDBOX")); raw != "" {
		switch raw {
		case commandSandboxOff, commandSandboxRequired, commandSandboxBestEffort:
			cfg.WorkerCommandSandbox = raw
		default:
			return fmt.Errorf("UZI_CODEX_COMMAND_SANDBOX=%q is not a recognized mode (want %q, %q or %q)",
				raw, commandSandboxOff, commandSandboxRequired, commandSandboxBestEffort)
		}
	}

	// The per-run Codex command-cache byte budget: unset stays "" (worker default); a set
	// value must be a plain decimal within the JS safe-integer range, else a BOOT error.
	if raw := strings.TrimSpace(os.Getenv("UZI_CODEX_COMMAND_CACHE_RUN_BYTES")); raw != "" {
		n, perr := strconv.ParseUint(raw, 10, 64)
		if perr != nil || n > maxSafeJSInteger || (len(raw) > 1 && raw[0] == '0') {
			return fmt.Errorf("UZI_CODEX_COMMAND_CACHE_RUN_BYTES=%q is not a plain decimal byte count between 0 and %d", raw, maxSafeJSInteger)
		}
		cfg.WorkerCommandCacheRunBytes = raw
	}

	// The docker tier (PRD #83 M3): namespace + sidecar image, both or neither. No
	// silent default for the namespace — guessing it means rendering privileged pods
	// somewhere this controller may have no RBAC, or worse, into the restricted
	// default. So it is opt-in and, once opted into, the image must accompany it.
	cfg.WorkerDockerNamespace = strings.TrimSpace(os.Getenv("UZI_WORKER_DOCKER_NAMESPACE"))
	cfg.WorkerDinDImage = strings.TrimSpace(os.Getenv("UZI_WORKER_DIND_IMAGE"))
	if err := validateDockerTier(cfg); err != nil {
		return err
	}
	// The isolated research lane (PRD #1906 M5): namespace, fetcher URL and fetcher CA,
	// all or none. Read after the docker tier so the namespace-separation check can
	// compare against both other tiers.
	if err := loadIsolatedLane(cfg); err != nil {
		return err
	}
	return loadHoldoutProfile(cfg)
}

// loadIsolatedLane reads and validates the isolated lane knobs (PRD #1906 M5): all three
// or none, an https fetcher URL, a CA file holding a PEM certificate, and a lane
// namespace distinct from the restricted and docker worker namespaces.
func loadIsolatedLane(cfg *Config) error {
	ns := strings.TrimSpace(os.Getenv("UZI_WORKER_ISOLATED_NAMESPACE"))
	rawURL := strings.TrimSpace(os.Getenv("UZI_WORKER_ISOLATED_FETCHER_URL"))
	caPath := strings.TrimSpace(os.Getenv("UZI_WORKER_ISOLATED_FETCHER_CA_FILE"))
	if ns == "" && rawURL == "" && caPath == "" {
		// Lane off: an isolated worker in the poll is skipped, never rendered elsewhere.
		return nil
	}
	if ns == "" || rawURL == "" || caPath == "" {
		return fmt.Errorf("UZI_WORKER_ISOLATED_NAMESPACE, UZI_WORKER_ISOLATED_FETCHER_URL and " +
			"UZI_WORKER_ISOLATED_FETCHER_CA_FILE must be set together (a lane worker without the " +
			"fetcher URL or its CA cannot fetch anything, so a partial lane is refused rather than " +
			"rendered)")
	}
	if ns == cfg.WorkerNamespace {
		return fmt.Errorf("UZI_WORKER_ISOLATED_NAMESPACE (%q) must differ from UZI_WORKER_NAMESPACE (%q): "+
			"the lane is a SEPARATE namespace whose default-deny egress policy is what removes the "+
			"general network client", ns, cfg.WorkerNamespace)
	}
	if cfg.WorkerDockerNamespace != "" && ns == cfg.WorkerDockerNamespace {
		return fmt.Errorf("UZI_WORKER_ISOLATED_NAMESPACE (%q) must differ from UZI_WORKER_DOCKER_NAMESPACE (%q): "+
			"the lane must never share the privileged docker tier's namespace or egress", ns, cfg.WorkerDockerNamespace)
	}
	if err := validateFetcherURL(rawURL); err != nil {
		return err
	}
	pem, err := os.ReadFile(caPath) //nolint:gosec // G304: the path is operator config (UZI_WORKER_ISOLATED_FETCHER_CA_FILE), not user input; reading the mounted CA bundle by its configured path is intended.
	if err != nil {
		return fmt.Errorf("UZI_WORKER_ISOLATED_FETCHER_CA_FILE: read %s: %w", caPath, err)
	}
	if !x509.NewCertPool().AppendCertsFromPEM(pem) {
		return fmt.Errorf("UZI_WORKER_ISOLATED_FETCHER_CA_FILE: %s contains no PEM certificate", caPath)
	}
	cfg.WorkerIsolatedNamespace = ns
	cfg.WorkerIsolatedFetcherURL = rawURL
	cfg.WorkerIsolatedFetcherCAPEM = pem
	return nil
}

// validateFetcherURL refuses a fetcher URL the agent would refuse at fetch time (it
// requires a plain https URL), so the mistake surfaces at the controller's boot rather
// than as every lane run failing its first fetch.
func validateFetcherURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("UZI_WORKER_ISOLATED_FETCHER_URL is not a valid URL: %w", err)
	}
	if strings.ToLower(u.Scheme) != "https" {
		return fmt.Errorf("UZI_WORKER_ISOLATED_FETCHER_URL %q must use https (the fetcher leg carries the run's fetches across the pod network)", raw)
	}
	if u.Host == "" {
		return fmt.Errorf("UZI_WORKER_ISOLATED_FETCHER_URL %q has no host", raw)
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("UZI_WORKER_ISOLATED_FETCHER_URL %q must be a plain https URL (no userinfo, query or fragment)", raw)
	}
	return nil
}

// CheckIsolatedLaneOwnNamespace refuses a lane namespace equal to the controller's own
// namespace, as returned by readOwn (in-cluster: the ServiceAccount mount's namespace
// file). The lane's default-deny policy must never be applied to (or relaxed for) the
// release namespace holding the api and this controller. A lane that is off passes
// without calling readOwn; with the lane on, an unreadable or empty own namespace is
// refused, because the separation cannot then be verified.
func CheckIsolatedLaneOwnNamespace(cfg Config, readOwn func() (string, error)) error {
	if cfg.WorkerIsolatedNamespace == "" {
		return nil
	}
	own, err := readOwn()
	if err != nil {
		return fmt.Errorf("UZI_WORKER_ISOLATED_NAMESPACE is set but the controller's own namespace could not be read "+
			"to verify the lane differs from it: %w", err)
	}
	own = strings.TrimSpace(own)
	if own == "" {
		return errors.New("UZI_WORKER_ISOLATED_NAMESPACE is set but the controller's own namespace is empty, " +
			"so the lane cannot be verified to differ from it")
	}
	if cfg.WorkerIsolatedNamespace == own {
		return fmt.Errorf("UZI_WORKER_ISOLATED_NAMESPACE (%q) must differ from the controller's own namespace (%q)",
			cfg.WorkerIsolatedNamespace, own)
	}
	return nil
}

// validateDockerTier enforces the both-or-neither coupling of the docker knobs, the
// blast-radius separation of the two namespaces, and (PRD #89) an unambiguous DinD
// posture whenever the tier is on.
func validateDockerTier(cfg *Config) error {
	ns, img := cfg.WorkerDockerNamespace, cfg.WorkerDinDImage
	rootlessRaw := strings.TrimSpace(os.Getenv("UZI_WORKER_DIND_ROOTLESS"))
	if ns == "" && img == "" {
		// Docker tier off; docker workers are skipped in the reconcile. A stray posture
		// value with no tier is ignored (there is nothing for it to configure), and
		// WorkerDinDRootless keeps its safe default (true).
		return nil
	}
	if ns == "" || img == "" {
		return fmt.Errorf("UZI_WORKER_DOCKER_NAMESPACE and UZI_WORKER_DIND_IMAGE must be set together " +
			"(a docker worker renders a DinD sidecar into the docker namespace; one without the other is a " +
			"half-configured docker tier that would strand every docker worker)")
	}
	if ns == cfg.WorkerNamespace {
		// The whole point of the dedicated namespace is that the privileged tier's
		// blast radius never overlaps the restricted default (Decision 7 / Q-B). Equal
		// namespaces would run privileged DinD sidecars in `uzi-workers`, dissolving
		// exactly that boundary — refuse at boot rather than admit it.
		return fmt.Errorf("UZI_WORKER_DOCKER_NAMESPACE (%q) must differ from UZI_WORKER_NAMESPACE (%q): "+
			"the docker tier is a SEPARATE privileged namespace so its blast radius never touches the "+
			"restricted worker namespace", ns, cfg.WorkerNamespace)
	}
	// The DinD posture (PRD #89). When the tier is on it MUST be present and an
	// unambiguous bool: it selects node-root (non-rootless) vs a userns-mapped uid
	// (rootless), so a docker tier that leaves it unset refuses to boot rather than
	// default a security posture. The chart always sets it under workers.docker.enabled,
	// so this only bites a hand-rolled controller env that half-configured the tier.
	if rootlessRaw == "" {
		return fmt.Errorf("UZI_WORKER_DIND_ROOTLESS is required when the docker tier is configured " +
			"(it selects the DinD posture: true=rootless, false=non-rootless privileged/node-root); " +
			"refusing to guess a security posture")
	}
	rootless, err := strconv.ParseBool(rootlessRaw)
	if err != nil {
		return fmt.Errorf("UZI_WORKER_DIND_ROOTLESS=%q is not a boolean (want true or false): %w", rootlessRaw, err)
	}
	cfg.WorkerDinDRootless = rootless

	// Optional DinD resource overrides (PRD #89 0.8.1), requests + limits both, plus the
	// daemon's data-root PVC size and the docker tier's worker ephemeral-storage request
	// (issue #224). All docker-only, so they live behind the tier's early return above.
	// The PLAIN tier's ephemeral request is read in loadWorkerSettings instead, because
	// it applies to every worker.
	quantities := []struct {
		key string
		dst *string
	}{
		{"UZI_WORKER_DIND_REQUEST_CPU", &cfg.WorkerDinDRequestCPU},
		{"UZI_WORKER_DIND_REQUEST_MEMORY", &cfg.WorkerDinDRequestMemory},
		{"UZI_WORKER_DIND_LIMIT_CPU", &cfg.WorkerDinDLimitCPU},
		{"UZI_WORKER_DIND_LIMIT_MEMORY", &cfg.WorkerDinDLimitMemory},
		{"UZI_WORKER_DIND_DATA_SIZE", &cfg.WorkerDinDDataSize},
		{"UZI_WORKER_DOCKER_EPHEMERAL_REQUEST", &cfg.WorkerDockerEphemeralRequest},
		{"UZI_WORKER_DOCKER_MAX_PVC_STORAGE", &cfg.WorkerDockerMaxPVCStorage},
		{"UZI_WORKER_DOCKER_MAX_CPU", &cfg.WorkerDockerMaxCPU},
		{"UZI_WORKER_DOCKER_MAX_MEMORY", &cfg.WorkerDockerMaxMemory},
	}
	for _, q := range quantities {
		if err := parseQuantityEnv(q.key, q.dst); err != nil {
			return err
		}
	}
	return nil
}

// parseNodeSelector reads the node selector env var called name
// (UZI_WORKER_NODE_SELECTOR or UZI_WORKER_NEW_PLACEMENT_NODE_SELECTOR). Every key must be a valid label
// key and every value a valid label value, checked here at boot: the API server would
// accept neither on a Deployment, so a bad selector would otherwise surface only as
// workers that never appear. A top-level null means no selector, but a null MEMBER is
// refused: decoded into a plain string it would become "", a valid label value, and
// every worker would then require an empty label and stay Pending.
func parseNodeSelector(name, raw string) (map[string]string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "null" {
		return nil, nil
	}
	var members map[string]*string
	if err := json.Unmarshal([]byte(raw), &members); err != nil {
		return nil, fmt.Errorf("%s=%q is not a JSON object of label key to string value: %w", name, raw, err)
	}
	sel := make(map[string]string, len(members))
	for k, v := range members {
		if v == nil {
			return nil, fmt.Errorf("%s: key %q has a null value; give it a string value or remove the key", name, k)
		}
		if errs := validation.IsQualifiedName(k); len(errs) > 0 {
			return nil, fmt.Errorf("%s: key %q is not a valid label key: %s", name, k, strings.Join(errs, "; "))
		}
		if errs := validation.IsValidLabelValue(*v); len(errs) > 0 {
			return nil, fmt.Errorf("%s: value %q for key %q is not a valid label value: %s", name, *v, k, strings.Join(errs, "; "))
		}
		sel[k] = *v
	}
	if len(sel) == 0 {
		return nil, nil
	}
	return sel, nil
}

// controllerLabelKeys are the labels the controller stamps on every object it creates
// (kube.objectLabels): provenance, so operator metadata may never replace one. Kept as
// literals because config must not import kube; TestDeploymentLabelsRefuseControllerKeys
// pins them against the kube constants.
var controllerLabelKeys = []string{"app.kubernetes.io/name", "app.kubernetes.io/component", "app.kubernetes.io/managed-by", "uzi.dev/hosted-worker-id"}

// parseDeploymentMetadata reads one of the worker Deployment metadata variables: a JSON
// object of string to string. Keys must be qualified names; label values must be
// valid label values and may not use a controller-owned key. Unset, "null" or "{}"
// means none. Refused at boot, since the API server would otherwise reject every
// worker Deployment and workers would simply never appear.
func parseDeploymentMetadata(name string, labels bool) (map[string]string, error) {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" || raw == "null" {
		return nil, nil
	}
	var members map[string]*string
	if err := json.Unmarshal([]byte(raw), &members); err != nil {
		return nil, fmt.Errorf("%s=%q is not a JSON object of string to string: %w", name, raw, err)
	}
	out := make(map[string]string, len(members))
	for k, v := range members {
		if v == nil {
			return nil, fmt.Errorf("%s: key %q has a null value; give it a string value or remove the key", name, k)
		}
		if errs := validation.IsQualifiedName(k); len(errs) > 0 {
			return nil, fmt.Errorf("%s: key %q is not a valid key: %s", name, k, strings.Join(errs, "; "))
		}
		// uzi.dev/ is the controller's own namespace (worker id, spec hash, roll marker...).
		if strings.HasPrefix(k, "uzi.dev/") {
			return nil, fmt.Errorf("%s: %q uses the reserved uzi.dev/ prefix", name, k)
		}
		if labels {
			if slices.Contains(controllerLabelKeys, k) {
				return nil, fmt.Errorf("%s: %q is set by the controller and cannot be overridden", name, k)
			}
			if errs := validation.IsValidLabelValue(*v); len(errs) > 0 {
				return nil, fmt.Errorf("%s: value %q for key %q is not a valid label value: %s", name, *v, k, strings.Join(errs, "; "))
			}
		}
		out[k] = *v
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

// parseTolerations reads the toleration env var called name (UZI_WORKER_TOLERATIONS or
// UZI_WORKER_NEW_PLACEMENT_TOLERATIONS), a JSON array of tolerations, and
// applies the API server's toleration rules (Equal/Exists only) at boot: a Deployment carrying a toleration
// the API server rejects would otherwise surface only as workers that never appear.
// Unknown fields are refused so a misspelt key (e.g. "efect") fails loudly instead of
// widening the toleration to every effect.
func parseTolerations(name, raw string) ([]corev1.Toleration, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "null" {
		return nil, nil
	}
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.DisallowUnknownFields()
	var tols []corev1.Toleration
	if err := dec.Decode(&tols); err != nil {
		return nil, fmt.Errorf("%s=%q is not a JSON array of tolerations: %w", name, raw, err)
	}
	if dec.More() {
		return nil, fmt.Errorf("%s=%q has trailing data after the array", name, raw)
	}
	for i, t := range tols {
		if err := validateToleration(t); err != nil {
			return nil, fmt.Errorf("%s[%d]: %w", name, i, err)
		}
	}
	if len(tols) == 0 {
		return nil, nil
	}
	return tols, nil
}

// validateToleration applies the API server's per-toleration rules to the supported
// subset: operators Equal and Exists. The feature-gated Lt and Gt are refused.
func validateToleration(t corev1.Toleration) error {
	if t.Key != "" {
		if errs := validation.IsQualifiedName(t.Key); len(errs) > 0 {
			return fmt.Errorf("key %q is not a valid label key: %s", t.Key, strings.Join(errs, "; "))
		}
	}
	switch t.Operator {
	case corev1.TolerationOpEqual, "":
		if t.Key == "" {
			return fmt.Errorf("an empty key requires operator Exists")
		}
		if errs := validation.IsValidLabelValue(t.Value); len(errs) > 0 {
			return fmt.Errorf("value %q is not a valid label value: %s", t.Value, strings.Join(errs, "; "))
		}
	case corev1.TolerationOpExists:
		if t.Value != "" {
			return fmt.Errorf("operator Exists takes no value, got %q", t.Value)
		}
	default:
		return fmt.Errorf("operator %q is not Equal or Exists", t.Operator)
	}
	switch t.Effect {
	case "", corev1.TaintEffectNoSchedule, corev1.TaintEffectPreferNoSchedule, corev1.TaintEffectNoExecute:
	default:
		return fmt.Errorf("effect %q is not NoSchedule, PreferNoSchedule or NoExecute", t.Effect)
	}
	if t.TolerationSeconds != nil && t.Effect != corev1.TaintEffectNoExecute {
		return fmt.Errorf("tolerationSeconds requires effect NoExecute")
	}
	return nil
}

// parseQuantityEnv reads an optional k8s-quantity env var into dst, leaving dst
// untouched when the var is unset or blank (so the render side supplies its default).
//
// A typo is a BOOT error rather than a silent skip, and this one earns the strictness:
// an unparseable quantity would otherwise surface at the far end as a pod or PVC the
// apiserver rejects, i.e. a worker that provisions and never appears, with nothing in
// this controller's logs naming the cause.
func parseQuantityEnv(key string, dst *string) error {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return nil
	}
	if _, err := resource.ParseQuantity(v); err != nil {
		return fmt.Errorf("%s=%q is not a valid resource quantity (e.g. \"4\" or \"6Gi\"): %w", key, v, err)
	}
	*dst = v
	return nil
}

// parsePositiveQuantityEnv is parseQuantityEnv plus a refusal of a zero or negative
// value, naming the key. For sizes where zero is never a meaningful setting (a PVC
// request of 0 is rejected at admission), so it must fail at boot instead.
func parsePositiveQuantityEnv(key string, dst *string) error {
	var v string
	if err := parseQuantityEnv(key, &v); err != nil {
		return err
	}
	if v == "" {
		return nil
	}
	if q := resource.MustParse(v); q.Sign() <= 0 {
		return fmt.Errorf("%s=%q must be a positive resource quantity (e.g. \"20Gi\")", key, v)
	}
	*dst = v
	return nil
}

// loadAPICA reads the optional CA bundle used to verify the api's TLS certificate
// (Decision 4). Unset leaves verification on the system roots.
//
// A CA file against an http base URL is a loud failure rather than an ignored
// setting: it is precisely the shape of a half-finished TLS rollout, and the
// operator who set it believes the hop is encrypted. The same reasoning the api
// applies to a controller token hash set while hosting is off.
func loadAPICA(cfg *Config) error {
	path := strings.TrimSpace(os.Getenv("UZI_API_CA_FILE"))
	if path == "" {
		return nil
	}
	if !strings.HasPrefix(cfg.APIBaseURL, "https://") {
		return fmt.Errorf("UZI_API_CA_FILE is set but UZI_API_URL is not https; the CA would never be consulted and the join tokens this controller carries would cross the pod network in the clear")
	}
	pem, err := os.ReadFile(path) //nolint:gosec // G304: the path is operator config (UZI_API_CA_FILE), not user input; reading the mounted CA bundle by its configured path is intended.
	if err != nil {
		return fmt.Errorf("UZI_API_CA_FILE: read %s: %w", path, err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pem) {
		// AppendCertsFromPEM reports only "did anything parse", so there is nothing
		// more specific to say. An empty pool would fail every handshake at runtime;
		// failing here makes it a boot error instead.
		return fmt.Errorf("UZI_API_CA_FILE: %s contains no PEM certificate", path)
	}
	cfg.APICAPool = pool
	// Kept raw as well: the pool verifies THIS process's hop, the PEM is what gets
	// relayed into each worker's Secret so the worker can verify its own.
	cfg.APICAPEM = pem
	return nil
}

// maxWorkerExtraCABytes bounds the extra bundle so the per-worker Secret (the join token,
// the api CA, the fetcher CA and this) stays far below Kubernetes' 1 MiB Secret limit.
const maxWorkerExtraCABytes = 512 * 1024

// loadWorkerExtraCA reads the optional extra CA bundle relayed to workers next to the
// api's CA. A file holding no PEM certificate is a boot error, as for UZI_API_CA_FILE:
// the operator who set it expects workers to trust something.
func loadWorkerExtraCA(cfg *Config) error {
	path := strings.TrimSpace(os.Getenv("UZI_WORKER_EXTRA_CA_FILE"))
	if path == "" {
		return nil
	}
	pem, err := os.ReadFile(path) //nolint:gosec // G304: the path is operator config (UZI_WORKER_EXTRA_CA_FILE), not user input; reading the mounted CA bundle by its configured path is intended.
	if err != nil {
		return fmt.Errorf("UZI_WORKER_EXTRA_CA_FILE: read %s: %w", path, err)
	}
	if !x509.NewCertPool().AppendCertsFromPEM(pem) {
		return fmt.Errorf("UZI_WORKER_EXTRA_CA_FILE: %s contains no PEM certificate", path)
	}
	if len(pem) > maxWorkerExtraCABytes {
		return fmt.Errorf("UZI_WORKER_EXTRA_CA_FILE: %s is %d bytes, over the %d-byte limit: it rides each worker's Secret, which Kubernetes caps at 1 MiB", path, len(pem), maxWorkerExtraCABytes)
	}
	// The bundle rides the Secret entry the api CA creates, and the worker entrypoint
	// requires that entry wherever NODE_EXTRA_CA_CERTS points. Without the api CA, adding an
	// extra CA would point existing workers (whose write-once Secrets lack the entry) at a
	// missing file on their next roll, and a docker worker's entrypoint refuses to start.
	if len(cfg.APICAPEM) == 0 {
		return fmt.Errorf("UZI_WORKER_EXTRA_CA_FILE needs UZI_API_CA_FILE: the extra CA rides the worker's api CA bundle, so it requires api TLS")
	}
	cfg.WorkerExtraCAPEM = pem
	return nil
}

// normalizeBaseURL validates the api base URL and strips it to scheme://host[:port].
// http is still permitted (a local dev controller pointed at a plain api, where
// there is no pod network to cross), and unlike the forge allowlist this URL is not
// an SSRF surface (it is one operator-set destination, not user input) — but the
// k8s deployment sets https and a CA: see loadAPICA, and the chart's api.tls values.
func normalizeBaseURL(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("UZI_API_URL is not a valid URL: %w", err)
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https":
	default:
		return "", fmt.Errorf("UZI_API_URL %q must use http or https", raw)
	}
	if u.Host == "" {
		return "", fmt.Errorf("UZI_API_URL %q has no host", raw)
	}
	return strings.ToLower(u.Scheme) + "://" + u.Host, nil
}

// parseDuration mirrors the api's: empty or malformed falls back to the default,
// and a non-positive value is rejected (neither knob has a meaningful zero — a
// controller that never polls is a controller that does nothing).
func parseDuration(key string, def time.Duration) time.Duration {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return def
	}
	if d, err := time.ParseDuration(raw); err == nil && d > 0 {
		return d
	}
	return def
}
