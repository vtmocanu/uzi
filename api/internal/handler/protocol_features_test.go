package handler

import (
	"slices"
	"testing"
)

// TestRegisterAdvertisesProtocolFeatures pins the register response's protocol_features to
// EXACTLY the union, including worker_memory_pressure_v1, of the tokens the landed PRDs ship — #1392 M1's recovery pair, #1391 Run
// A's heartbeat_outbox, issue #2213's worker_residue_quarantine, #1247's claim_generation_fence (this api implements the fence, so it
// advertises server support), #1391 Run B M3c's terminal_fence (the api now fences a terminal
// transition on messages_through_seq contiguity), issue #1766 M2's recovery_cause_vault_locked
// (unconditional), #1795 M1's gate_revision_v1 (unconditional), PRD #1809 M5's
// recovery_cause_data_volume_full (unconditional), PRD #1809 M6's run_checkpoint_durability
// (unconditional), issue #2085's repo_agent_folder (unconditional), and #1390 M2a's active_run_snapshot when the feature is enabled — in slice
// order (append order = declaration order). terminal_fence sits AFTER claim_generation_fence,
// then recovery_cause_vault_locked, then gate_revision_v1, then milestone_reconciliation_v1, then plan_revision_retry_v1 (#3001),
// then recovery_cause_data_volume_full,
// then run_checkpoint_durability, then repo_agent_folder, then terminal_rejection_report
// (independent of the snapshot kill switch), then issue #3181's credential_switch_hold (unconditional), then issue #3985's clarification_revision_settlement_v1 (unconditional), then issue #4479's followup_finalize_admission_v1 (unconditional), then issue #5068's plan_approval_expiry_v1 (unconditional), then issue #5142's eval_wall_extend_v1 (unconditional), then issue #3607's provider_policy_hold_v1 (unconditional), then issue #4838's publication_hold_forge_auth_v1 and issue #4918's recovery_detail_evidence_v1 (both unconditional; publication_resume_v1 follows while enrollment is on), then active_run_snapshot and pending_outcome_scoped_claim_v1, and issue #2545's
// recovery_held_publication_v1 followed by recovery_held_publication_v2 (gated on UZI_HELD_PUBLICATION) are last. A drift here is a
// wire-contract change a worker negotiates on. Issue #2507 adds
// recovery_completed_publication_v1 beside the recovery inventory feature, and issue #2625 adds
// recovery_archive_redundancy_v1 right after it (the api accepts the archive redundancy claim).
func TestRegisterAdvertisesProtocolFeatures(t *testing.T) {
	got := protocolFeatures(true, true, true, false)
	want := []string{"forge_clone_success_v1", "capability_inference_evidence_v1", "heartbeat_protocol_refresh_v1", "codex_account_admission_signal_v1", "codex_account_operation_admission_v1", "completion_non_closing_v1", "refresh_publication_context_v1", "completion_semantic_publication_v1", "dind_maintenance_v1", "hibernation_inventory_v1", "worker_memory_pressure_v1", "memory_park_settlement_v1", "worker_memory_authority_claim_v1", "recovery_park_cause", "recovery_release_exact_echo", "recovery_inventory_v1", "recovery_completed_publication_v1", "recovery_archive_redundancy_v1", "recovery_bindingless_closed_v1", "recovery_run_open_holds_v1", "heartbeat_outbox", "heartbeat_outbox_root_unusable", "worker_residue_quarantine", "claim_generation_fence", "terminal_fence", "recovery_cause_vault_locked", "recovery_cause_codex_account_unavailable", "gate_revision_v1", "milestone_reconciliation_v1", "plan_revision_retry_v1", "recovery_cause_codex_idle_stall_v1", "recovery_cause_retained_recovery_exhausted", "retained_recovery_capacity_hold_v1", "recovery_detail_adoption_refusal_v1", "retained_source_end_hold_v1", "run_registration_evidence_v1", "checkpoint_publication_withheld_v1", "recovery_cause_retained_recovery_adoption_failed", "recovery_cause_data_volume_full", "recovery_cause_provider_outage", "recovery_cause_anthropic_spend_limit", "provider_progress_on_recovery_park_v1", "run_checkpoint_durability", "repo_agent_folder", "repo_agent_source_v1", "plan_agent_source_v1", "terminal_rejection_report", "credential_switch_hold", "credential_switch_apply_v1", "codex_credential_switch_apply_v1", "codex_switch_stopped_v1", "clarification_revision_settlement_v1", "followup_finalize_admission_v1", "plan_approval_expiry_v1", "eval_wall_extend_v1", "provider_policy_hold_v1", "publication_hold_forge_auth_v1", "recovery_detail_evidence_v1", "publication_resume_v1", "active_run_snapshot", "pending_outcome_scoped_claim_v1", "recovery_held_publication_v1", "recovery_held_publication_v2"}
	if !slices.Equal(got, want) {
		t.Fatalf("protocolFeatures(true, true, true, false) = %v, want exactly %v", got, want)
	}
	// Fresh slice: a caller mutating the result must not corrupt the advertised set.
	got[0] = "clobbered"
	if protocolFeatures(true, true, true, false)[0] == "clobbered" {
		t.Fatal("protocolFeatures returns an aliasable view; it must return a fresh slice")
	}
}

// TestProtocolFeaturesOmitsSnapshotWhenDisabled pins the D7 rollback surface: an api started
// with UZI_ACTIVE_SNAPSHOT_DISABLED omits active_run_snapshot from the advertised set (so a
// worker never sends the snapshot) while every other landed token stays exactly as it was.
func TestProtocolFeaturesOmitsSnapshotWhenDisabled(t *testing.T) {
	got := protocolFeatures(false, true, true, false)
	want := []string{"forge_clone_success_v1", "capability_inference_evidence_v1", "heartbeat_protocol_refresh_v1", "codex_account_admission_signal_v1", "codex_account_operation_admission_v1", "completion_non_closing_v1", "refresh_publication_context_v1", "completion_semantic_publication_v1", "dind_maintenance_v1", "hibernation_inventory_v1", "worker_memory_pressure_v1", "memory_park_settlement_v1", "worker_memory_authority_claim_v1", "recovery_park_cause", "recovery_release_exact_echo", "recovery_inventory_v1", "recovery_completed_publication_v1", "recovery_archive_redundancy_v1", "recovery_bindingless_closed_v1", "recovery_run_open_holds_v1", "heartbeat_outbox", "heartbeat_outbox_root_unusable", "worker_residue_quarantine", "claim_generation_fence", "terminal_fence", "recovery_cause_vault_locked", "recovery_cause_codex_account_unavailable", "gate_revision_v1", "milestone_reconciliation_v1", "plan_revision_retry_v1", "recovery_cause_codex_idle_stall_v1", "recovery_cause_retained_recovery_exhausted", "retained_recovery_capacity_hold_v1", "recovery_detail_adoption_refusal_v1", "retained_source_end_hold_v1", "run_registration_evidence_v1", "checkpoint_publication_withheld_v1", "recovery_cause_retained_recovery_adoption_failed", "recovery_cause_data_volume_full", "recovery_cause_provider_outage", "recovery_cause_anthropic_spend_limit", "provider_progress_on_recovery_park_v1", "run_checkpoint_durability", "repo_agent_folder", "repo_agent_source_v1", "plan_agent_source_v1", "terminal_rejection_report", "credential_switch_hold", "credential_switch_apply_v1", "codex_credential_switch_apply_v1", "codex_switch_stopped_v1", "clarification_revision_settlement_v1", "followup_finalize_admission_v1", "plan_approval_expiry_v1", "eval_wall_extend_v1", "provider_policy_hold_v1", "publication_hold_forge_auth_v1", "recovery_detail_evidence_v1", "publication_resume_v1", "recovery_held_publication_v1", "recovery_held_publication_v2"}
	if !slices.Equal(got, want) {
		t.Fatalf("protocolFeatures(false, true, true, false) = %v, want exactly %v", got, want)
	}
	if slices.Contains(got, "active_run_snapshot") {
		t.Fatal("protocolFeatures(false, true, true, false) advertises active_run_snapshot; the feature is disabled and it must be omitted")
	}
}

// TestProtocolFeaturesHeldPublicationSwitch pins issue #2545's server feature: it is advertised
// as its own trailing group while UZI_HELD_PUBLICATION is on and omitted, with every other
// token untouched, while it is off (a worker then defers nothing and archives as before).
func TestProtocolFeaturesHeldPublicationSwitch(t *testing.T) {
	for _, snapshot := range []bool{true, false} {
		on, off := protocolFeatures(snapshot, true, true, false), protocolFeatures(snapshot, false, true, false)
		if !slices.Contains(on, "recovery_held_publication_v1") || !slices.Equal(on[len(on)-2:], []string{"recovery_held_publication_v1", "recovery_held_publication_v2"}) {
			t.Fatalf("snapshot=%t: switch on = %v, want V1 then V2 last", snapshot, on)
		}
		if slices.Contains(off, "recovery_held_publication_v1") || slices.Contains(off, "recovery_held_publication_v2") {
			t.Fatalf("snapshot=%t: switch off still advertises recovery_held_publication_v1: %v", snapshot, off)
		}
		if !slices.Equal(on[:len(on)-2], off) {
			t.Fatalf("snapshot=%t: the switch changed more than its own token: on=%v off=%v", snapshot, on, off)
		}
	}
}

// TestProtocolFeaturesPublicationResumeSwitch pins issue #1324's feature switch: the token is
// advertised only while RUN_PUBLICATION_RESUME_ENABLED is on, and nothing else changes.
func TestProtocolFeaturesPublicationResumeSwitch(t *testing.T) {
	on, off := protocolFeatures(true, true, true, false), protocolFeatures(true, true, false, false)
	if !slices.Contains(on, "publication_resume_v1") || slices.Contains(off, "publication_resume_v1") {
		t.Fatalf("on=%v off=%v", on, off)
	}
	if len(on) != len(off)+1 {
		t.Fatalf("the switch changed more than its own token: on=%v off=%v", on, off)
	}
}

func TestProtocolFeaturesBindinglessClosedUnconditional(t *testing.T) {
	for _, snapshot := range []bool{false, true} {
		for _, held := range []bool{false, true} {
			for _, resume := range []bool{false, true} {
				for _, closure := range []bool{false, true} {
					got := protocolFeatures(snapshot, held, resume, closure)
					if !slices.Contains(got, "recovery_bindingless_closed_v1") {
						t.Fatalf("read feature missing: snapshot=%t held=%t resume=%t closure=%t: %v", snapshot, held, resume, closure, got)
					}
					if slices.Contains(got, "recovery_held_publication_v2") != held {
						t.Fatal("read capability changed publication write enablement")
					}
				}
			}
		}
	}
}

func TestSourceEndDeclinedFeaturePair(t *testing.T) {
	for _, snapshot := range []bool{false, true} {
		got := protocolFeatures(snapshot, false, false, false)
		i := slices.Index(got, "run_registration_evidence_v1")
		if i <= 0 || got[i-1] != "retained_source_end_hold_v1" {
			t.Fatalf("source-end hold must accompany registration evidence: %v", got)
		}
	}
}
