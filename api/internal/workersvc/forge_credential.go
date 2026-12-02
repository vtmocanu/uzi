package workersvc

import (
	"errors"
	"fmt"
	"strings"

	"github.com/vtmocanu/uzi/api/internal/forge"
)

// gitCredentialUsername separates machine HTTP authentication from commit/PR attribution.
func gitCredentialUsername(kind, username, token string) string {
	if kind == string(forge.TypeGitHub) && strings.HasPrefix(token, "ghs_") {
		return "x-access-token"
	}
	return username
}

// forgeAppWorkerDelivery stays false until an App installation token can be renewed on the worker,
// scoped to one run's repository, and refreshed only within what its claim was granted. The API
// still uses the App itself (branch-protection guard, prerequisite closure, publication, retention).
// A worker never sees an App token, so every claim that carries a forge credential refuses an App
// connection.
const forgeAppWorkerDelivery = false

// errAppWorkerDeliveryOff is the refusal of an App connection on a worker claim.
var errAppWorkerDeliveryOff = errors.New("GitHub App connections are not delivered to workers yet")

// refuseAppForWorker returns a terminal credential error for an App connection while worker
// delivery is off. It carries no connection or key material.
func refuseAppForWorker(plain []byte) error {
	if !forgeAppWorkerDelivery && forge.IsGitHubAppCredential(string(plain)) {
		return fmt.Errorf("%w: %w", errCredentialUnavailable, errAppWorkerDeliveryOff)
	}
	return nil
}
