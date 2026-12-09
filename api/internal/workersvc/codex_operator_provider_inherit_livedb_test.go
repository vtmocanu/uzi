package workersvc

import (
	"errors"
	"testing"

	"github.com/google/uuid"
)

// codex_operator_provider_inherit_livedb_test.go is PRD #5028 M2 (m3) against a real Postgres: the INHERITING
// run kinds of an organization-funded Codex run (mr_rework, a task review, a then-fix; each created through its
// production path, which copies the source run's binding through inheritProviderBinding and never reads the
// owner's current Codex source). The Codex twins of operator_provider_inherit_livedb_test.go. A retired
// definition keeps the binding of the runs that froze it, so a successor created after the retirement
// inherits it and its claim delivers the key; a source switch or clear after the source froze does not move
// the successor either; a rotated, disabled or deleted key, a revoked grant and a removed destination refuse
// the successor in the order stale, not granted, destination, with no run inserted. Skipped unless
// UZI_TEST_DATABASE_URL points at a throwaway Postgres; run via ./e2e/run-store-it.sh. Every test name ends
// LiveDB.

// TestCodexOperatorRetiredDefinitionInheritsLiveDB is the positive control of the retirement cases for the
// inheriting kinds: a definition retired AFTER its source run froze it, with the grant, key and destination
// intact, still admits a successor (an mr_rework, a task review, a then-fix) created afterwards, which inherits
// the frozen binding and whose claim delivers the organization key through one sealed-key read. It is the
// case that reddens a retirement refusal added to the inherit path's definition-row fence.
func TestCodexOperatorRetiredDefinitionInheritsLiveDB(t *testing.T) {
	for _, admission := range codexAdmissions {
		for _, k := range codexOpInheritKinds() {
			t.Run(admission+"/"+k.kind, func(t *testing.T) {
				f := newCodexKindFix(t, admission)
				src := f.inheritSource(t)
				f.d.retire()
				created, err := k.create(t, f, src)
				if err != nil {
					t.Fatalf("create a %s successor after the definition was retired: %v", k.kind, err)
				}
				successor := mustRun(t, f.env, created.ID)
				f.wantCodexOperatorBound(t, successor)
				if bindingOfRun(successor) != bindingOfRun(src) {
					t.Fatalf("successor binding %+v != source %+v", bindingOfRun(successor), bindingOfRun(src))
				}
				f.wantCodexClaimDelivers(t, successor.ID)
			})
		}
	}
}

// TestCodexOperatorSuccessorsInheritTheFrozenBindingAfterASourceSwitchLiveDB: the owner switches the Codex
// source to another usable definition, or clears it, AFTER the source run froze the organization-funded
// definition d1 (d1 is never deleted). Every inheriting kind still creates a successor bound to d1 with the
// source's exact binding, never to the new source and never to a vendor credential, and its claim delivers
// d1's key. These are the cases that redden an inherit that freezes from the owner's current source.
func TestCodexOperatorSuccessorsInheritTheFrozenBindingAfterASourceSwitchLiveDB(t *testing.T) {
	for _, admission := range codexAdmissions {
		for _, change := range []string{"switched to another definition", "cleared"} {
			for _, k := range codexOpInheritKinds() {
				t.Run(admission+"/"+change+"/"+k.kind, func(t *testing.T) {
					f := newCodexKindFix(t, admission)
					d1 := f.d
					src := f.inheritSource(t)
					if change == "cleared" {
						if err := setCodexSourceAs(t, f.env, f.svc, f.userID, nil); err != nil {
							t.Fatal(err)
						}
					} else {
						d2 := newOpDefFor(t, f.env, f.userID, harnessCodex)
						d2.admit(admission)
						if err := setCodexSourceAs(t, f.env, f.svc, f.userID, &d2.op); err != nil {
							t.Fatalf("switch the source to the second definition: %v", err)
						}
					}
					created, err := k.create(t, f, src)
					if err != nil {
						t.Fatalf("create a %s successor after the %s: %v", k.kind, change, err)
					}
					successor := mustRun(t, f.env, created.ID)
					if bindingOfRun(successor) != bindingOfRun(src) || uuid.UUID(successor.ModelProviderID.Bytes) != d1.op {
						t.Fatalf("successor binding %+v, want the frozen %+v of %s", bindingOfRun(successor), bindingOfRun(src), d1.op)
					}
					f.wantCodexOperatorBound(t, successor)
					f.wantCodexClaimDelivers(t, successor.ID)
				})
			}
		}
	}
}

// TestCodexOperatorInheritingKindsRefuseABrokenBindingLiveDB: a successor of an organization-funded Codex run
// is refused, with no run inserted, when the source's binding broke after it froze: a rotated, disabled or
// deleted key is stale (ErrProviderBindingStale), also after the definition is retired; a revoked grant (the
// named grant deleted, or all-users switched off) is ErrProviderNotGranted; a frozen base URL no longer on the
// allowlist is ErrProviderDestinationNotAllowed. Identity is judged before the grant, the grant before the
// destination. The refusal is the creation's own: nothing is read from the owner's current source.
func TestCodexOperatorInheritingKindsRefuseABrokenBindingLiveDB(t *testing.T) {
	type breakage struct {
		name  string
		admit string
		do    func(f *opClaim)
		want  error
	}
	cases := []breakage{
		{"key rotation", codexAdmitNamed, func(f *opClaim) { f.d.replaceKey() }, ErrProviderBindingStale},
		{"key disable", codexAdmitNamed, func(f *opClaim) { f.d.disableKey() }, ErrProviderBindingStale},
		{"key delete", codexAdmitNamed, func(f *opClaim) { f.d.deleteKey() }, ErrProviderBindingStale},
		{"key rotation after the definition is retired", codexAdmitNamed, func(f *opClaim) { f.d.retire(); f.d.replaceKey() }, ErrProviderBindingStale},
		{"stale and revoked", codexAdmitNamed, func(f *opClaim) { f.d.replaceKey(); f.d.unadmit(codexAdmitNamed) }, ErrProviderBindingStale},
		{"revoked named grant", codexAdmitNamed, func(f *opClaim) { f.d.unadmit(codexAdmitNamed) }, ErrProviderNotGranted},
		{"all-users switched off", codexAdmitAllUsers, func(f *opClaim) { f.d.unadmit(codexAdmitAllUsers) }, ErrProviderNotGranted},
		{"revoked and destination removed", codexAdmitNamed, func(f *opClaim) { f.d.unadmit(codexAdmitNamed); f.allow(pcOtherURL) }, ErrProviderNotGranted},
		{"destination removed", codexAdmitNamed, func(f *opClaim) { f.allow(pcOtherURL) }, ErrProviderDestinationNotAllowed},
	}
	for _, c := range cases {
		for _, k := range codexOpInheritKinds() {
			t.Run(c.name+"/"+k.kind, func(t *testing.T) {
				f := newCodexKindFix(t, c.admit)
				src := f.inheritSource(t)
				c.do(f)
				before := f.env.countRunsForUser(t, f.userID)
				if _, err := k.create(t, f, src); !errors.Is(err, c.want) {
					t.Fatalf("create a %s successor after %s = %v, want %v", k.kind, c.name, err, c.want)
				}
				if f.env.countRunsForUser(t, f.userID) != before {
					t.Fatal("a refused successor inserted a run")
				}
			})
		}
	}
}
