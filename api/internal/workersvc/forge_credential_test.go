package workersvc

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/capability"
	"github.com/vtmocanu/uzi/api/internal/forgecred"
	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/runkind"
	"github.com/vtmocanu/uzi/api/internal/store"
)

func TestGitCredentialUsernameKeepsBotAttributionSeparate(t *testing.T) {
	bot := "multica-bot[bot]"
	for _, tc := range []struct{ name, kind, token, want string }{
		{"installation", "github", "ghs_" + "installation-test-canary", "x-access-token"},
		{"classic_pat", "github", "ghp_" + "classic-test-canary", bot},
		{"legacy_opaque", "github", "opaque-test-canary", bot},
		{"gitlab", "gitlab", "ghs_" + "installation-test-canary", bot},
		{"forgejo", "forgejo", "ghs_" + "installation-test-canary", bot},
		{"empty", "github", "", bot},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := gitCredentialUsername(tc.kind, bot, tc.token); got != tc.want {
				t.Fatalf("git auth username = %q, want %q", got, tc.want)
			}
		})
	}
}

const appKeyCanary = "private-key-canary-only"

// sealedAppConnection seals an App envelope through the real write path, so the claim
// decrypts it and reaches the worker-delivery refusal rather than failing to open it.
func sealedAppConnection(t *testing.T, s *Service) store.GetRunClaimContextRow {
	t.Helper()
	envelope := `{"auth_type":"github_app","app_id":"1","installation_id":2,"private_key":"` + appKeyCanary + `","repositories":["widgets"]}`
	sealed, err := forgecred.Seal(s.box, envelope)
	if err != nil {
		t.Fatal(err)
	}
	return store.GetRunClaimContextRow{ForgeType: "github", BaseUrl: "https://github.com", RepoPath: "acme/widgets",
		RepoWebUrl: "https://github.com/acme/widgets", ForgeProjectID: 42, TokenCiphertext: sealed, BotUsername: "fixture-bot[bot]"}
}

func assertAppRefused(t *testing.T, payload *ClaimPayload, err error) {
	t.Helper()
	if payload != nil || !errors.Is(err, errAppWorkerDeliveryOff) || !errors.Is(err, errCredentialUnavailable) {
		t.Fatalf("claim = %v, %v; want the terminal App worker-delivery refusal", payload, err)
	}
	if strings.Contains(err.Error(), appKeyCanary) {
		t.Fatal("refusal error carried the App private key")
	}
}

// An issue claim on an App connection is refused at claim assembly. The test fails if the
// refuseAppForWorker call in assembleClaim is removed.
func TestClaimAssemblyRefusesAnAppConnection(t *testing.T) {
	fs := &fakeStore{}
	s := New(fs, newBox(t), testParams())
	fs.claimCtx = sealedAppConnection(t, s)
	run := store.Run{ID: uuid.New(), Kind: runkind.Issue, Harness: harnessClaude, Status: "claimed", ClaimGeneration: 1,
		RepoID: pgconv.UUID(uuid.New())}
	payload, err := s.assembleClaim(context.Background(), store.Worker{ID: uuid.New()}, run)
	assertAppRefused(t, payload, err)
	if !fs.claimCtxCalled {
		t.Fatal("the claim never read its connection, so the refusal was not exercised")
	}
}

// gradeClaimStore adds the grade-claim read to the fake store.
type gradeClaimStore struct {
	*fakeStore
}

func (gradeClaimStore) GetClaimedEvalGrade(context.Context, store.GetClaimedEvalGradeParams) (store.GetClaimedEvalGradeRow, error) {
	return store.GetClaimedEvalGradeRow{Mode: "grade"}, nil
}

// An eval grade claim ships the stored credential as its fetch credential, so an App connection
// is refused before the payload is built. The test fails if the refuseAppForWorker call in
// readGradePayload is removed.
func TestEvalGradeClaimRefusesAnAppConnection(t *testing.T) {
	fs := &fakeStore{}
	s := New(gradeClaimStore{fs}, newBox(t), testParams())
	fs.claimCtx = sealedAppConnection(t, s)
	worker := store.Worker{ID: uuid.New(), UserID: uuid.New(), ProtocolCapabilities: []string{capability.EvalGradeV1},
		SnapshotRegisterNonce: pgtype.Text{String: "nonce", Valid: true}}
	run := store.Run{ID: uuid.New(), Kind: runkind.EvalGrade, ClaimGeneration: 1, RepoID: pgconv.UUID(uuid.New())}
	payload, err := s.readGradePayload(context.Background(), worker, run)
	assertAppRefused(t, payload, err)
}

// A stored PAT is not an App connection and is not refused.
func TestRefuseAppForWorkerPassesAPAT(t *testing.T) {
	if err := refuseAppForWorker([]byte("ghp_" + "fixture-pat")); err != nil {
		t.Fatalf("a PAT was refused: %v", err)
	}
}
