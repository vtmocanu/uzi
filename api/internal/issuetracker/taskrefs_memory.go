package issuetracker

import (
	"context"
	"sync"
)

// memoryTaskRefs is TaskRefs in memory, for the tests and the contract suite; the store
// behind a real connection is in issuetrackersvc. A number is allocated once per id,
// from 1, and never reused.
type memoryTaskRefs struct {
	mu    sync.Mutex
	byID  map[string]int64
	byIID map[int64]string
}

// NewMemoryTaskRefs returns an empty in-memory TaskRefs.
func NewMemoryTaskRefs() TaskRefs {
	return &memoryTaskRefs{byID: map[string]int64{}, byIID: map[int64]string{}}
}

func (m *memoryTaskRefs) Numbers(_ context.Context, ids []string) (map[string]int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make(map[string]int64, len(ids))
	for _, id := range ids {
		n, ok := m.byID[id]
		if !ok {
			n = int64(len(m.byID) + 1)
			m.byID[id], m.byIID[n] = n, id
		}
		out[id] = n
	}
	return out, nil
}

func (m *memoryTaskRefs) Lookup(_ context.Context, ids []string) (map[string]int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make(map[string]int64, len(ids))
	for _, id := range ids {
		if n, ok := m.byID[id]; ok {
			out[id] = n
		}
	}
	return out, nil
}

func (m *memoryTaskRefs) External(_ context.Context, number int64) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if id, ok := m.byIID[number]; ok {
		return id, nil
	}
	return "", ErrTaskRefNotFound
}
