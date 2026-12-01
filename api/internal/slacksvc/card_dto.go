package slacksvc

import (
	"time"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
)

// CardDTOView is the allowlisted projection of a run detail DTO that the Slack live run card
// reads. Nothing outside it reaches Slack. Absent data stays nil or empty so a renderer drops
// the segment instead of printing a placeholder.
//
// The handler's RunDetail with ForCard set skips every overlay this projection never reads
// (see RunDetailOptions.ForCard); the equivalence is pinned by TestRunDetailForCardEquivalenceLiveDB.
type CardDTOView struct {
	Progress    *CardProgress
	Activity    *CardActivity
	Timing      CardTiming
	Engine      CardEngine
	Usage       *CardUsage
	QueueReason string
	Milestones  CardMilestones
}

// CardProgress is the progress segment. Pct is set only when State is "percent".
type CardProgress struct {
	State                string
	Pct                  *int
	MilestoneDone        int
	MilestoneTotal       int
	ActiveMilestoneTitle string
	Phase                string
	NowNote              string
}

// CardActivity is the newest recorded tool frame, shown with its own time.
type CardActivity struct {
	Agent      string
	AgentLabel string
	Tool       string
	Detail     string
	At         time.Time
}

// CardTiming is the start, budget and deadline segment.
type CardTiming struct {
	FirstStartedAt     *time.Time
	BudgetUsedSeconds  *int
	BudgetTotalSeconds *int
	DeadlineAt         *time.Time
}

// CardEngine is the harness and, when the current lead-config phase records one, the model.
// ModelConfigured is true when Model is the requested (configured) model, not an observed one.
type CardEngine struct {
	Harness         string
	Model           string
	ModelConfigured bool
}

// CardUsage is the usage rollup. TotalInput is input + cache read + cache creation tokens.
// The estimated usage tail is deliberately never projected.
type CardUsage struct {
	TotalInput int64
	Output     int64
	CostUSD    float64
	CostStatus string
}

// CardMilestones is the frozen milestone list with its completed and in-progress id sets.
type CardMilestones struct {
	IDs        []string
	Titles     map[string]string
	Completed  map[string]bool
	InProgress map[string]bool
}

// ProjectCardDTO projects a run detail DTO onto the card allowlist. It is pure.
func ProjectCardDTO(d apitypes.RunDTO) CardDTOView {
	v := CardDTOView{
		Timing: CardTiming{
			FirstStartedAt:     d.FirstStartedAt,
			BudgetUsedSeconds:  d.BudgetUsedSeconds,
			BudgetTotalSeconds: d.BudgetTotalSeconds,
			DeadlineAt:         d.DeadlineAt,
		},
		Engine: projectCardEngine(d),
	}
	if d.QueueReason != nil {
		v.QueueReason = *d.QueueReason
	}
	for _, m := range d.Milestones {
		v.Milestones.IDs = append(v.Milestones.IDs, m.ID)
		if v.Milestones.Titles == nil {
			v.Milestones.Titles = map[string]string{}
		}
		v.Milestones.Titles[m.ID] = m.Title
	}
	v.Milestones.Completed = idSet(d.MilestonesCompleted)
	v.Milestones.InProgress = idSet(d.MilestonesInProgress)
	if p := d.Progress; p != nil {
		cp := &CardProgress{
			State:          p.State,
			MilestoneDone:  p.MilestoneDone,
			MilestoneTotal: p.MilestoneTotal,
			Phase:          p.Phase,
		}
		if p.State == "percent" && p.Pct != nil {
			pct := *p.Pct
			cp.Pct = &pct
		}
		if p.ActiveMilestoneID != "" {
			for _, m := range d.Milestones {
				if m.ID == p.ActiveMilestoneID {
					cp.ActiveMilestoneTitle = m.Title
					break
				}
			}
		}
		if p.NowNote != nil {
			cp.NowNote = p.NowNote.Text
		}
		v.Progress = cp
	}
	if a := d.CurrentActivity; a != nil {
		v.Activity = &CardActivity{Agent: a.Agent, AgentLabel: a.AgentLabel, Tool: a.Tool, Detail: a.Detail, At: a.At}
	}
	if u := d.Usage; u != nil {
		v.Usage = &CardUsage{
			TotalInput: u.InputTokens + u.CacheReadTokens + u.CacheCreationTokens,
			Output:     u.OutputTokens,
			CostUSD:    u.CostUSD,
			CostStatus: u.CostStatus,
		}
	}
	return v
}

func idSet(ids []string) map[string]bool {
	if len(ids) == 0 {
		return nil
	}
	out := make(map[string]bool, len(ids))
	for _, id := range ids {
		out[id] = true
	}
	return out
}

// projectCardEngine takes the model from the current lead-config phase: implement when present,
// else plan, and only when the config is for the run's current claim generation.
func projectCardEngine(d apitypes.RunDTO) CardEngine {
	e := CardEngine{Harness: d.Harness}
	lc := d.LeadConfig
	if lc == nil || !lc.Current {
		return e
	}
	var phase *apitypes.LeadPhaseConfigDTO
	for i := range lc.Phases {
		switch lc.Phases[i].Phase {
		case "implement":
			phase = &lc.Phases[i]
		case "plan":
			if phase == nil {
				phase = &lc.Phases[i]
			}
		}
	}
	if phase == nil {
		return e
	}
	switch {
	case phase.ObservedModel != nil && *phase.ObservedModel != "":
		e.Model = *phase.ObservedModel
	case phase.RequestedModel != nil && *phase.RequestedModel != "":
		e.Model = *phase.RequestedModel
		e.ModelConfigured = true
	}
	return e
}
