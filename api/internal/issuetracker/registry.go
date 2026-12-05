package issuetracker

import (
	"fmt"
	"net/url"
	"strings"
)

// Constructor builds a driver from options. A build error never carries the
// token, a part of it or any other remote content, because callers show it to
// the user.
type Constructor func(Options) (Driver, error)

// constructors maps each Kind to its driver constructor. A driver adds one
// entry here; there is no init-time registration.
var constructors = map[Kind]Constructor{KindYouTrack: newYouTrack, KindAsana: newAsana}

// tagVerdicts maps each Kind to how it judges a tag for a link: whether the
// connection's account can apply it, and whether someone else can. Who may apply
// a tag is a property of each issue tracker's sharing model, so the rule lives
// with the kind, not in the link (PRD #4765 A1). A kind with no entry judges
// every tag unusable.
var tagVerdicts = map[Kind]func(Tag, Account) (accountCanApply, othersCanApply bool){
	KindYouTrack: youTrackTagVerdicts,
	KindAsana:    asanaTagVerdicts,
}

// TagVerdicts judges tag t for account a under kind's sharing rules. An unknown
// kind fails closed: neither verdict holds.
func TagVerdicts(kind Kind, t Tag, a Account) (accountCanApply, othersCanApply bool) {
	judge, ok := tagVerdicts[kind]
	if !ok {
		return false, false
	}
	return judge(t, a)
}

// idGrammars maps each Kind to the grammar of its project and tag ids, on top of
// the kind-neutral stored shape (ValidProjectID). A kind with no entry accepts no id.
var idGrammars = map[Kind]func(string) bool{
	KindYouTrack: entityIDRE.MatchString,
	// Asana guarantees no grammar for a gid (digits today), so the stored shape is all
	// it is held to: a letter or digit, then letters, digits, "-" and "_", which is a
	// safe path segment (PRD #4765 A1).
	KindAsana: ValidProjectID,
}

// ValidIDFor reports whether id is a project or tag id that kind accepts: the
// kind-neutral stored shape and the kind's own grammar. The service checks it at
// its boundary, from the owner-scoped connection's kind, before any driver is
// built or request made, so a malformed id is a 400 there for every kind (PRD
// #4765 A1). An unknown kind accepts none.
func ValidIDFor(kind Kind, id string) bool {
	grammar, ok := idGrammars[kind]
	return ok && ValidProjectID(id) && grammar(id)
}

// ValidBaseURLFor checks an already normalized HTTPS allowlist entry against the
// tracker kind. Only the documented origin accepts Asana credentials. Reserve its
// hostname for Asana even if an operator lists it with a port or a final DNS dot.
func ValidBaseURLFor(kind Kind, normalizedBaseURL string) bool {
	const asanaHost = "app.asana.com"
	switch kind {
	case KindAsana:
		return normalizedBaseURL == "https://"+asanaHost
	case KindYouTrack:
		u, err := url.Parse(normalizedBaseURL)
		return err == nil && u.Hostname() != "" && strings.TrimSuffix(u.Hostname(), ".") != asanaHost
	default:
		return false
	}
}

// New constructs the driver for kind. An unknown kind wraps ErrUnsupportedKind.
// Like every Constructor, it never puts the token in an error.
func New(kind Kind, opts Options) (Driver, error) {
	ctor, ok := constructors[kind]
	if !ok {
		return nil, fmt.Errorf("%w: %q (supported: %s)", ErrUnsupportedKind, string(kind), SupportedKindsList())
	}
	return ctor(opts)
}
