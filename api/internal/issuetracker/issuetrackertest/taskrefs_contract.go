package issuetrackertest

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/vtmocanu/uzi/api/internal/issuetracker"
)

// RunTaskRefsContract holds a TaskRefs implementation to the behaviour the Asana driver
// relies on (PRD #4765 A1): the in-memory one and the store-backed one run the same cases,
// so the contract suite and production agree. newRefs returns a fresh, empty TaskRefs
// scoped to one connection and project.
func RunTaskRefsContract(t *testing.T, newRefs func(t *testing.T) issuetracker.TaskRefs) {
	t.Helper()
	ctx := context.Background()
	t.Run("numbering starts at 1 and is idempotent", func(t *testing.T) {
		refs := newRefs(t)
		first, err := refs.Numbers(ctx, []string{"9001"})
		if err != nil || first["9001"] != 1 {
			t.Fatalf("first = %v, %v; numbering must start at 1", first, err)
		}
		again, err := refs.Numbers(ctx, []string{"9001"})
		if err != nil || again["9001"] != 1 {
			t.Fatalf("the same gid again = %v, %v", again, err)
		}
	})
	t.Run("distinct gids get distinct numbers and a batch keeps its gids", func(t *testing.T) {
		refs := newRefs(t)
		got, err := refs.Numbers(ctx, []string{"a1", "b2", "a1", "c3"})
		if err != nil || len(got) != 3 {
			t.Fatalf("got %v, %v", got, err)
		}
		seen := map[int64]bool{}
		for gid, n := range got {
			if n < 1 || n > 3 || seen[n] {
				t.Errorf("%s = %d: numbers must be distinct and gap free from 1", gid, n)
			}
			seen[n] = true
		}
		later, _ := refs.Numbers(ctx, []string{"d4"})
		if later["d4"] != 4 {
			t.Errorf("the next gid = %d, want 4", later["d4"])
		}
	})
	t.Run("an unknown number is not found and a known one resolves to its gid", func(t *testing.T) {
		refs := newRefs(t)
		if _, err := refs.External(ctx, 1); !errors.Is(err, issuetracker.ErrTaskRefNotFound) {
			t.Errorf("unknown number 1: %v", err)
		}
		for _, n := range []int64{0, -1} {
			if _, err := refs.External(ctx, n); !errors.Is(err, issuetracker.ErrTaskRefNotFound) {
				t.Errorf("number %d: %v", n, err)
			}
		}
		got, _ := refs.Numbers(ctx, []string{"77"})
		gid, err := refs.External(ctx, got["77"])
		if err != nil || gid != "77" {
			t.Errorf("External(%d) = %q, %v", got["77"], gid, err)
		}
		if _, err := refs.External(ctx, got["77"]+1); !errors.Is(err, issuetracker.ErrTaskRefNotFound) {
			t.Errorf("the number after the last: %v", err)
		}
	})
	t.Run("Lookup never allocates and leaves an unknown gid out", func(t *testing.T) {
		refs := newRefs(t)
		got, err := refs.Lookup(ctx, []string{"x", "y"})
		if err != nil || len(got) != 0 {
			t.Fatalf("lookup on an empty set = %v, %v", got, err)
		}
		if _, err := refs.External(ctx, 1); !errors.Is(err, issuetracker.ErrTaskRefNotFound) {
			t.Errorf("Lookup allocated a number: %v", err)
		}
		_, _ = refs.Numbers(ctx, []string{"x"})
		got, err = refs.Lookup(ctx, []string{"x", "y"})
		if err != nil || len(got) != 1 || got["x"] != 1 {
			t.Errorf("lookup = %v, %v; want only x=1", got, err)
		}
		if _, err := refs.External(ctx, 2); !errors.Is(err, issuetracker.ErrTaskRefNotFound) {
			t.Errorf("Lookup of an unknown gid allocated a number: %v", err)
		}
	})
	t.Run("an empty batch is empty", func(t *testing.T) {
		refs := newRefs(t)
		if got, err := refs.Numbers(ctx, nil); err != nil || len(got) != 0 {
			t.Errorf("Numbers(nil) = %v, %v", got, err)
		}
		if got, err := refs.Lookup(ctx, nil); err != nil || len(got) != 0 {
			t.Errorf("Lookup(nil) = %v, %v", got, err)
		}
	})
	t.Run("concurrent first sightings of one gid allocate exactly one number", func(t *testing.T) {
		refs := newRefs(t)
		const workers = 16
		got := make([]int64, workers)
		errs := make([]error, workers)
		var wg sync.WaitGroup
		for i := range workers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				m, err := refs.Numbers(ctx, []string{"same"})
				got[i], errs[i] = m["same"], err
			}()
		}
		wg.Wait()
		for i := range workers {
			if errs[i] != nil || got[i] != 1 {
				t.Fatalf("worker %d: %d, %v; every worker must see number 1", i, got[i], errs[i])
			}
		}
		if _, err := refs.External(ctx, 2); !errors.Is(err, issuetracker.ErrTaskRefNotFound) {
			t.Errorf("a second number was allocated: %v", err)
		}
	})
	t.Run("concurrent first sightings of distinct gids allocate distinct gap free numbers", func(t *testing.T) {
		refs := newRefs(t)
		const workers = 24
		got := make([]int64, workers)
		errs := make([]error, workers)
		var wg sync.WaitGroup
		for i := range workers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				gid := fmt.Sprintf("g%02d", i)
				m, err := refs.Numbers(ctx, []string{gid})
				got[i], errs[i] = m[gid], err
			}()
		}
		wg.Wait()
		seen := map[int64]bool{}
		for i := range workers {
			if errs[i] != nil {
				t.Fatalf("worker %d: %v", i, errs[i])
			}
			if got[i] < 1 || got[i] > workers || seen[got[i]] {
				t.Fatalf("worker %d got %d: numbers must be distinct within 1..%d", i, got[i], workers)
			}
			seen[got[i]] = true
		}
	})
}
