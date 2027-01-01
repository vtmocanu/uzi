package workersvc

import ("testing"; "encoding/hex"; "encoding/json"; "github.com/vtmocanu/uzi/api/internal/store")

func TestZZDbgLiveDB(t *testing.T) {
	f := newExhaustedProceedFixture(t, 0)
	f.candidate.Milestones = []byte(`[{"id":"m1","title":"Behavior"}]`)
	f.decideRounds(t, 1, exhaustedFindings)
	enrollExhaustedSemantic(t, f)
	q := store.New(f.env.pool)
	cc, err := q.GetPlanCrossCheck(f.env.ctx, f.lead)
	sem, err2 := rehydrateSemanticChecker(f.env.ctx, q, cc)
	t.Log(err, err2)
	c := f.candidate
	if sem != nil {
		c.CandidateIdentityVersion, c.SemanticCandidate = semanticIdentityVersion, sem
		d, err := semanticCheckerDigest(c, *sem)
		t.Log(hex.EncodeToString(d), sem.Digest, hex.EncodeToString(cc.CandidateDigest), err)
		j, _ := json.Marshal(sem); t.Log(string(j))
	}
	_, err = crossCheckClaimInput(cc, sem)
	t.Logf("%v plan=%q ms=%s caps=%v tools=%v size=%v base=%v", err, cc.PlanMd.String, cc.Milestones, cc.RequiredCapabilities, cc.RequiredTools, cc.SizeClass, cc.BaseCommit)
	t.Logf("%+v", f.candidate)
	t.Fatal("x")
}
