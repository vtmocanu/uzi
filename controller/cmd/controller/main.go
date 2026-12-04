// Command controller is the uzi hosted-worker controller (PRD #58).
//
// It polls the api for the hosted fleet's desired state and applies it to the
// cluster. It listens on no port — every exchange is outbound to
// the api — and it is the only uzi component that holds kube-apiserver
// credentials (Decision 1). Nothing here writes to the database; the api owns all
// state, this process owns only the cluster.
package main

import (
	"context"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"github.com/vtmocanu/uzi/controller/internal/apiclient"
	"github.com/vtmocanu/uzi/controller/internal/config"
	"github.com/vtmocanu/uzi/controller/internal/kube"
	"github.com/vtmocanu/uzi/controller/internal/preset"
	"github.com/vtmocanu/uzi/controller/internal/reconcile"
)

// serviceAccountNamespaceFile is the in-cluster namespace file every pod's
// ServiceAccount mount carries (the same mount rest.InClusterConfig reads the token from).
const serviceAccountNamespaceFile = "/var/run/secrets/kubernetes.io/serviceaccount/namespace"

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	slog.SetDefault(log)

	cfg, err := config.Load()
	if err != nil {
		log.Error("configuration", "error", err)
		os.Exit(1)
	}

	// SIGTERM is how kubernetes asks for a shutdown; cancelling the context stops
	// the loop after the in-flight cycle rather than mid-reconcile.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	client := apiclient.New(cfg.APIBaseURL, cfg.Token, cfg.HTTPTimeout, cfg.APICAPool, log)

	resolver, err := preset.NewResolver(cfg.WorkerImageRepo, cfg.WorkerImageTag)
	if err != nil {
		log.Error("worker image configuration", "error", err)
		os.Exit(1)
	}

	// The in-cluster client. This is uzi's ONLY kube-apiserver credential, and it is
	// why this component exists at all: a Role that can create pods in a namespace can
	// mount any Secret and impersonate any ServiceAccount in it, so the api holding it
	// would turn any api compromise into namespace-wide secret exfiltration. Here it
	// is scoped to a namespace containing nothing but hosted workers.
	//
	// InClusterConfig, with no kubeconfig fallback: this process only ever runs as a
	// pod, and a fallback would let it silently pick up a developer's admin
	// kubeconfig — vastly wider than the Role it is supposed to be bounded by.
	restCfg, err := rest.InClusterConfig()
	if err != nil {
		log.Error("kube client: this controller must run in-cluster with its own ServiceAccount", "error", err)
		os.Exit(1)
	}
	restCfg.Wrap(kube.WrapMaintenanceReads)
	kubeClient, err := kubernetes.NewForConfig(restCfg)
	if err != nil {
		log.Error("kube client", "error", err)
		os.Exit(1)
	}

	// REFUSE TO BOOT on an isolated lane namespace equal to this controller's own
	// (PRD #1906 M5). Config.Load already refused one equal to either worker namespace;
	// the controller's own namespace is only knowable in-cluster, from the namespace file
	// the ServiceAccount mount carries beside the token InClusterConfig just read. With
	// the lane configured, an unreadable or empty file also refuses to boot: the
	// separation cannot be verified. With the lane off the file is never read.
	if err := config.CheckIsolatedLaneOwnNamespace(cfg, func() (string, error) {
		raw, err := os.ReadFile(serviceAccountNamespaceFile)
		return string(raw), err
	}); err != nil {
		log.Error("isolated lane configuration", "error", err)
		os.Exit(1)
	}

	materializerCfg := kube.RenderConfig{
		RollConcurrency:               cfg.RollConcurrency,
		RollTargetVersion:             cfg.RollTargetVersion,
		Namespace:                     cfg.WorkerNamespace,
		DockerNamespace:               cfg.WorkerDockerNamespace,
		PodEpochRuntime:               cfg.WorkerPodEpochRuntime,
		EpochReclaimDeletionCanaryID:  cfg.WorkerEpochReclaimDeletionCanaryID,
		EpochScratchDeletion:          cfg.WorkerEpochScratchDeletion,
		RetireScratchOutcomesDisabled: !cfg.WorkerRetireScratchOutcomes,
		RetireScratchReclaimDisabled:  !cfg.WorkerRetireScratchReclaim,
		DinDImage:                     cfg.WorkerDinDImage,
		// Config carries the POSITIVE `rootless` bool (matching the chart value); the
		// render side carries the NEGATIVE `non-rootless` so its zero value is the safe
		// rootless posture. Invert here, at the one wiring point.
		DinDNonRootless: !cfg.WorkerDinDRootless,
		// DinD resource overrides (PRD #89 0.8.1), requests + limits; empty leaves the
		// render default.
		DinDRequestCPU:    cfg.WorkerDinDRequestCPU,
		DinDRequestMemory: cfg.WorkerDinDRequestMemory,
		DinDLimitCPU:      cfg.WorkerDinDLimitCPU,
		DinDLimitMemory:   cfg.WorkerDinDLimitMemory,
		// The DinD daemon's data-root PVC size (issue #224 M-a); empty leaves the render
		// default.
		DinDDataSize: cfg.WorkerDinDDataSize,
		// A run-bound (Ephemeral) worker's /data PVC size (issue #1815); empty leaves
		// the render default (40Gi). Run-bound, not ephemeral-storage.
		EphemeralDataSize: cfg.WorkerEphemeralDataSize,
		// The worker container's requests.ephemeral-storage (issue #224 M-b), per tier;
		// docker REPLACES plain. Empty leaves the render defaults (512Mi / 4Gi).
		EphemeralRequest:       cfg.WorkerEphemeralRequest,
		DockerEphemeralRequest: cfg.WorkerDockerEphemeralRequest,
		// Each tier's PVC admission ceiling (issue #224). Renders nothing; checked once
		// at boot, just below.
		MaxPVCStorage:               cfg.WorkerMaxPVCStorage,
		DockerMaxPVCStorage:         cfg.WorkerDockerMaxPVCStorage,
		MaxCPU:                      cfg.WorkerMaxCPU,
		MaxMemory:                   cfg.WorkerMaxMemory,
		DockerMaxCPU:                cfg.WorkerDockerMaxCPU,
		DockerMaxMemory:             cfg.WorkerDockerMaxMemory,
		IsolatedMaxCPU:              cfg.WorkerIsolatedMaxCPU,
		IsolatedMaxMemory:           cfg.WorkerIsolatedMaxMemory,
		ServiceAccountName:          cfg.WorkerServiceAccount,
		APIURL:                      cfg.WorkerAPIURL,
		StorageClass:                cfg.WorkerStorageClass,
		PriorityClassName:           cfg.WorkerPriorityClassName,
		NodeSelector:                cfg.WorkerNodeSelector,
		DeploymentLabels:            cfg.WorkerDeploymentLabels,
		DeploymentAnnotations:       cfg.WorkerDeploymentAnnotations,
		Tolerations:                 cfg.WorkerTolerations,
		NewPlacementNodeSelector:    cfg.WorkerNewPlacementNodeSelector,
		NewPlacementTolerations:     cfg.WorkerNewPlacementTolerations,
		MaxConcurrentRuns:           cfg.WorkerMaxConcurrentRuns,
		MemoryGuardEnabled:          cfg.WorkerMemoryGuardEnabled,
		MemoryGuardReserveBytes:     cfg.WorkerMemoryGuardReserveBytes,
		MemoryGuardSampleMs:         cfg.WorkerMemoryGuardSampleMs,
		MemoryGuardHysteresisBytes:  cfg.WorkerMemoryGuardHysteresisBytes,
		MemoryGuardRearmMs:          cfg.WorkerMemoryGuardRearmMs,
		MemoryGuardResponseBudgetMs: cfg.WorkerMemoryGuardResponseBudgetMs,
		MemoryGuardMaxInterventions: cfg.WorkerMemoryGuardMaxInterventions,
		GoBuildParallelism:          cfg.WorkerGoBuildParallelism,
		GoMaxProcs:                  cfg.WorkerGoMaxProcs,
		GoMemLimit:                  cfg.WorkerGoMemLimit,
		RunCacheCapMaxBytes:         cfg.WorkerRunCacheCapMaxBytes,
		RunCacheCapFraction:         cfg.WorkerRunCacheCapFraction,
		CrossCheckSlots:             cfg.WorkerCrossCheckSlots,
		// The Codex uid-split worker profile (PRD #1493 M1): when on, the worker + seed-nix
		// containers start as root with a short capability set so the image entrypoint can
		// establish the split. CommandSandbox rides the worker env only when it is not the
		// default "off".
		UIDSplit:       cfg.WorkerUIDSplit,
		CommandSandbox: cfg.WorkerCommandSandbox,
		// Per-run Codex command-cache byte budget; empty renders no env (worker default).
		CommandCacheRunBytes: cfg.WorkerCommandCacheRunBytes,
		APICAPEM:             cfg.APICAPEM,
		ExtraCAPEM:           cfg.WorkerExtraCAPEM,
		// Where the join-token Secret mounts (issue #1761); empty keeps /run/secrets.
		SecretMountPath: cfg.WorkerSecretMountPath,
		// The docker worker's gated DinD prune (issue #1759) rides the disk self-heal
		// toggle: one knob governs every automatic reclaim.
		DinDPruneEnabled:        cfg.WorkerDiskRecycleEnabled,
		DinDBuilderPruneEnabled: cfg.WorkerDinDBuilderPruneEnabled,
		// The isolated research lane (PRD #1906 M5). Empty namespace = lane off: an
		// isolated worker is then skipped, never rendered into Namespace. The fetcher URL
		// and CA reach isolated pods only (UZI_FETCHER_URL, and UZI_FETCHER_CA_FILE
		// pointing at the fetcher-ca.crt key of the worker's own Secret).
		IsolatedNamespace: cfg.WorkerIsolatedNamespace,
		FetcherURL:        cfg.WorkerIsolatedFetcherURL,
		FetcherCAPEM:      cfg.WorkerIsolatedFetcherCAPEM,
	}
	// The apiclient doubles as the cordon-write channel (PRD #422 M4): its RequestDrain
	// satisfies kube.Cordoner, so a busy drifted worker is cordoned and drained rather
	// than hard-killed. DrainPolicy retains the independent NONDRIFTED maintenance
	// deadline and the GLOBAL emergency force-roll. Drift waits indefinitely for idle;
	// force-roll may interrupt runs and lose all capacity, without bypassing custody
	// or independent DinD guards (#3103).
	// The RecyclePolicy carries M4's disk self-heal toggle + cooldown (PRD #837): a
	// plain worker reporting pressure can recycle /nix and /data. Docker pressure
	// recycles only explicitly pressured /nix, always retaining /data (#3852).
	// Disabled self-heal or a recent recycle defers eligible volume recycling.
	materializer := kube.New(kubeClient, materializerCfg, resolver, client,
		kube.DrainPolicy{Deadline: cfg.DrainDeadline, ForceRoll: cfg.ForceRoll},
		kube.RecyclePolicy{Enabled: cfg.WorkerDiskRecycleEnabled, Cooldown: cfg.WorkerDiskRecycleCooldown},
		log)

	// REFUSE TO BOOT on a PVC that its namespace's LimitRange will reject (issue #224).
	//
	// It runs HERE, after the RenderConfig is assembled and before the reconcile loop
	// starts, because that config is what carries both the ceilings and the dind
	// override — this is the first point where every claimant is known. Fatal rather
	// than a warning, and that is the proportionate response: an oversized claim is
	// rejected at admission, the Deployment is never created, and the loop retries every
	// tick forever with the cause in one log line nobody reads. The worker provisions
	// and never appears. A CrashLoopBackOff naming the two numbers is strictly louder
	// than a fleet that silently never materialises.
	// REFUSE TO BOOT on a malformed or overlapping join-token mount override (issue
	// #1761): a bad value would otherwise surface only as every hosted worker
	// crash-looping on a missing token, with the cause nowhere near this config.
	if err := kube.ValidateSecretMountPath(materializerCfg); err != nil {
		log.Error("hosted-worker secret mount path is invalid; refusing to start", "error", err)
		os.Exit(1)
	}
	// A relocated Secret paired with a worker image older than the release that follows
	// it would START (the old image reads UZI_WORKER_TOKEN_FILE) but screen only
	// /run/secrets/, leaving the new directory unguarded. Refuse the pairing here.
	if err := kube.ValidateSecretMountWorkerImage(materializerCfg, cfg.WorkerImageTag, cfg.WorkerSecretMountAllowUnversionedImage); err != nil {
		log.Error("hosted-worker image is too old for the relocated secret mount; refusing to start", "error", err)
		os.Exit(1)
	}

	if err := kube.ValidatePVCCeilings(materializerCfg, resolver); err != nil {
		log.Error("hosted-worker PVC sizes do not fit their namespace's LimitRange; refusing to start", "error", err)
		os.Exit(1)
	}

	warnSharedCPU(log, cfg.WorkerMaxConcurrentRuns, resolver)

	loop := reconcile.New(client, materializer, client, cfg.PollInterval, cfg.WorkerImageTag, log)

	log.Info("controller starting",
		"api_base_url", cfg.APIBaseURL,
		// The hop's posture, at a glance, in the first line of the log: this is the
		// connection that carries join tokens across the pod network, and "is it
		// actually verifying a CA" should not require reading the env to answer.
		"api_ca_pinned", cfg.APICAPool != nil,
		"poll_interval", cfg.PollInterval.String(),
		"worker_namespace", cfg.WorkerNamespace,
		// Advancing the independent worker image tag changes the pod template, so it belongs in
		// the line you read first when a worker is running the wrong code.
		"worker_image", cfg.WorkerImageRepo+"/agent-<template>:"+cfg.WorkerImageTag,
		"worker_ca_relayed", len(cfg.APICAPEM) > 0,
		"worker_extra_ca", len(cfg.WorkerExtraCAPEM) > 0,
		// The docker tier's posture at a glance: whether this controller will render
		// docker workers at all, and into which privileged namespace (empty = off, and
		// docker workers in the poll are then skipped, not rendered into the default).
		"docker_workers", cfg.WorkerDockerNamespace != "",
		"docker_namespace", cfg.WorkerDockerNamespace,
		// The DinD posture at a glance (PRD #89): false here means dockerd runs as real
		// root and a breakout is node root — worth seeing in the first log line on a
		// cluster that opted into it.
		"docker_rootless", cfg.WorkerDinDRootless,
		// The isolated lane at a glance (PRD #1906 M5): off means isolated workers in the
		// poll are skipped, never rendered into the worker namespace.
		"isolated_lane", cfg.WorkerIsolatedNamespace != "",
		"isolated_namespace", cfg.WorkerIsolatedNamespace)
	if cfg.WorkerDockerNamespace != "" {
		session := kube.NewPodEpochSession(kubeClient, kube.PodEpochKubeResolver{Client: kubeClient}, nil, log)
		materializer.SetPodEpochSession(session)
		owner := kube.NewPodEpochWatch(kubeClient.CoreV1().RESTClient(), cfg.WorkerDockerNamespace, cfg.WorkerPodEpochRuntime, session)
		owner.Start(ctx)
		defer owner.Stop()
		timer := time.NewTimer(60 * time.Second)
		synced := owner.WaitForSync(ctx, timer.C)
		timer.Stop()
		log.Info("pod epoch initial subscription", "synced", synced)
	}
	if cfg.Holdout.Namespace != "" {
		rawNamespace, err := os.ReadFile(serviceAccountNamespaceFile)
		ownNamespace := strings.TrimSpace(string(rawNamespace))
		if err != nil || ownNamespace == "" || ownNamespace == cfg.Holdout.Namespace || ownNamespace == cfg.Holdout.EvidenceNamespace {
			log.Error("holdout namespaces must be separate from the controller")
			os.Exit(1)
		}
		holdoutCfg := materializerCfg
		holdoutCfg.DockerNamespace = cfg.Holdout.Namespace
		creator, err := kube.NewHoldoutPodCreator(restCfg)
		if err != nil {
			log.Error("holdout Kubernetes client", "error", err)
			os.Exit(1)
		}
		evidence := kube.HoldoutNodeEvidence{Client: kubeClient, Namespace: cfg.Holdout.EvidenceNamespace}
		client.EnableHoldoutTrials()
		holdouts, err := kube.NewHoldoutReconciler(client, kubeClient, creator, holdoutCfg, cfg.Holdout.WorkerImage, evidence)
		if err != nil {
			log.Error("holdout controller configuration", "error", err)
			os.Exit(1)
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			runHoldoutReconcile(ctx, cfg.PollInterval, holdouts.Reconcile, log)
		}()
		defer func() {
			stop()
			<-done
		}()
	}
	loop.Run(ctx)
	log.Info("controller stopping")
}

func runHoldoutReconcile(ctx context.Context, interval time.Duration, reconcile func(context.Context, string) (string, error), log *slog.Logger) {
	const maxPause = 5 * time.Second
	const initialBackoff = time.Second
	sweepPause := min(interval, maxPause)
	if sweepPause <= 0 {
		sweepPause = maxPause
	}
	backoff := initialBackoff
	var cursor string
	for ctx.Err() == nil {
		next, err := reconcile(ctx, cursor)
		if err != nil && ctx.Err() == nil {
			if next > cursor {
				log.Warn("holdout work page completed with item errors")
			} else {
				log.Warn("holdout reconcile failed without cursor progress")
			}
		}
		if next > cursor {
			// An item error still advances the page. Retry that item next sweep.
			cursor = next
			backoff = initialBackoff
			continue
		}

		pause := backoff
		if next == "" && err == nil {
			cursor = ""
			pause = sweepPause
			backoff = initialBackoff
		} else {
			// A failed listing or non-advancing cursor retries from the last page.
			backoff = min(2*backoff, maxPause)
		}
		timer := time.NewTimer(pause)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}
