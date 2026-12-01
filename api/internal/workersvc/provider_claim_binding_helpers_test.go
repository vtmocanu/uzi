package workersvc

import (
	"github.com/google/uuid"

	"github.com/vtmocanu/uzi/api/internal/store"
)

// payloadBindingOf is the provider object a delivered claim would carry for the run's own frozen
// provider and revision: the last argument of lockedProviderRefusal in a test that drives the final
// decision directly. It carries no key mode or custody facts, which is exactly what a per-user-key
// binding carries. A run without a provider id or revision has no payload binding.
func payloadBindingOf(run store.Run) *ClaimProviderBinding {
	if !run.ModelProviderID.Valid || !run.ModelProviderRevision.Valid {
		return nil
	}
	return &ClaimProviderBinding{ProviderID: uuid.UUID(run.ModelProviderID.Bytes).String(), Revision: run.ModelProviderRevision.Int32}
}
