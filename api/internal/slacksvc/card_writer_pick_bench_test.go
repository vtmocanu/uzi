package slacksvc

import (
	"testing"
	"time"

	"github.com/google/uuid"
)

// BenchmarkCardWriterPick measures one pick over dirty sets of live-run size. The set mixes due
// entries, entries backed off into the future (every third) and telemetry entries inside the
// telemetry floor (every fifth). pick advances pend and pickSeq but never removes an entry, so the
// same set serves every iteration.
func BenchmarkCardWriterPick(b *testing.B) {
	sizes := []struct {
		name string
		n    int
	}{
		{"60", 60}, {"200", 200}, {"1000", 1000}, {"4096", 4096}, {"10000-synthetic", 10000},
	}
	for _, sz := range sizes {
		b.Run(sz.name, func(b *testing.B) {
			w := newCardWriter(nil)
			now := time.Now()
			for i := 0; i < sz.n; i++ {
				id := uuid.New()
				e := &cardMark{gen: 1, prio: Priority(i%3 + 1)}
				if i%3 == 0 {
					e.notBefore = now.Add(time.Minute)
				}
				if i%5 == 0 {
					e.prio = PriorityTelemetry
				}
				w.dirty[id] = e
				if i < cardMemoMax {
					w.lastWrite[id] = now.Add(-time.Duration(i%7) * time.Second)
				}
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if _, found, _ := w.pick(now); !found {
					b.Fatal("the set must hold a due entry")
				}
			}
		})
	}
}
