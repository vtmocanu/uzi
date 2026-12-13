package providers

import "strings"

// ResolvesToEffortOff reports whether a run's model resolves to a model-map entry whose effort is
// EffortOff (issue #5115): it records configuration, never evidence of what the gateway received. The
// observed model is tried first against the entries' gateway model names (case-insensitive); only when it
// names none, the requested model is tried against the gateway names and then against the map's
// alias/slot keys (also case-insensitive). The first rule that names an entry decides, so an observed
// model of a mapped entry that does not carry off is never overridden by the requested one. Either name
// may be empty (not observed, no request).
func (m ModelMap) ResolvesToEffortOff(observed, requested string) bool {
	if e, ok := m.entryByGatewayModel(observed); ok {
		return e.Effort == EffortOff
	}
	if e, ok := m.entryByGatewayModel(requested); ok {
		return e.Effort == EffortOff
	}
	if requested == "" {
		return false
	}
	for key, e := range m {
		if strings.EqualFold(key, requested) {
			return e.Effort == EffortOff
		}
	}
	return false
}

// entryByGatewayModel returns an entry whose gateway model equals name case-insensitively. Entries that
// share a gateway model must agree on off (validateModelMap), so which of them is returned does not
// change the off answer.
func (m ModelMap) entryByGatewayModel(name string) (ModelEntry, bool) {
	if name == "" {
		return ModelEntry{}, false
	}
	for _, e := range m {
		if strings.EqualFold(e.Model, name) {
			return e, true
		}
	}
	return ModelEntry{}, false
}
