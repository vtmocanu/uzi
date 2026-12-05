package issuetracker

import "strings"

// Kind names an issue tracker driver. The string is the stored value.
type Kind string

// KindYouTrack is the JetBrains YouTrack driver.
const KindYouTrack Kind = "youtrack"

// KindAsana is the Asana driver (PRD #4765).
const KindAsana Kind = "asana"

// SupportedKinds lists every driver, in the order a connect UI would offer them.
func SupportedKinds() []Kind {
	return []Kind{KindYouTrack, KindAsana}
}

// UsesWorkspace reports whether a connection of this kind is bound to a workspace chosen
// at connect (PRD #4765 A4): Asana is, YouTrack has none.
func (k Kind) UsesWorkspace() bool { return k == KindAsana }

// ParseKind returns the driver named by s, or false when s names none.
// Matching is exact.
func ParseKind(s string) (Kind, bool) {
	for _, k := range SupportedKinds() {
		if string(k) == s {
			return k, true
		}
	}
	return "", false
}

// SupportedKindsList renders SupportedKinds for an error message.
func SupportedKindsList() string {
	kinds := SupportedKinds()
	names := make([]string, 0, len(kinds))
	for _, k := range kinds {
		names = append(names, string(k))
	}
	return strings.Join(names, ", ")
}
