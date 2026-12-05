package workersvc

import (
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/vtmocanu/uzi/api/internal/providers"
)

// provider_isolated.go is the host decision of PRD #4322 M3 (D41): a provider-bound site-list job runs
// on the isolated lane, whose network policy admits only the model host and the operator-listed provider
// hosts (UZI_ISOLATED_PROVIDER_HOSTS, TCP 443). The api admits such a job only when the frozen provider's
// host is one of those listed names, at create (CreateJobRun's insert closure) and again at every claim
// (assembleUserKeyBinding, assembleOperatorBinding, lockedUserKeyRefusal, lockedOperatorRefusal).

// isolatedProviderHostAdmitted reports whether baseURL (the provider's allowlist entry, or the base URL of
// the revision a claim re-reads) names a host the isolated lane may carry a provider binding to. It is pure
// and fails closed: an empty list, an unparseable URL, userinfo, a scheme other than https, a loopback host
// or an effective port other than 443 (no port and an explicit :443 are the same) is never admitted.
//
// Only an exact entry of hosts admits. The comparison is on the lowercased host name; a list entry holds an
// exact lowercase name (config.parseIsolatedProviderHosts refuses everything else), so a trailing dot, a
// wildcard, an IP literal or a name with another case on the list side never matches. An implicit model host
// is NOT admitted: api.anthropic.com passes only when the operator lists it explicitly.
func isolatedProviderHostAdmitted(baseURL string, hosts []string) bool {
	if len(hosts) == 0 {
		return false
	}
	u, err := url.Parse(baseURL)
	if err != nil || u.User != nil || !strings.EqualFold(u.Scheme, "https") {
		return false
	}
	host := strings.ToLower(u.Hostname())
	if host == "" || providers.IsLoopbackHost(host) {
		return false
	}
	if port := u.Port(); port != "" {
		if n, perr := strconv.Atoi(port); perr != nil || n != 443 {
			return false
		}
	}
	return slices.Contains(hosts, host)
}
