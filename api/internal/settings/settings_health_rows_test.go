package settings

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/vtmocanu/uzi/api/internal/store"
)

// HealthNearTimeoutPctFromRows is the transaction-side read of the near-timeout percentage (#5142): ENV over
// the DB row over the compiled-in default, junk tolerated exactly as the cached accessor tolerates it, and
// never answered from the cache. The eval view resolves it on its own transaction's rows, because the cached
// accessor reloads on the pool while the view already holds a connection.
func TestHealthNearTimeoutPctFromRows(t *testing.T) {
	for _, tc := range []struct {
		name string
		env  string
		rows []store.AppSetting
		want int
	}{
		{"a DB row", "", []store.AppSetting{row(KeyHealthNearTimeoutPct, "70")}, 70},
		{"a DB row of zero disables", "", []store.AppSetting{row(KeyHealthNearTimeoutPct, "0")}, 0},
		{"a DB row below the write-time minimum is read as stored", "", []store.AppSetting{row(KeyHealthNearTimeoutPct, "10")}, 10},
		{"a padded DB row", "", []store.AppSetting{row(KeyHealthNearTimeoutPct, " 70 ")}, 70},
		{"ENV wins over the DB row", "60", []store.AppSetting{row(KeyHealthNearTimeoutPct, "70")}, 60},
		{"no rows is the compiled-in default", "", nil, 85},
		{"an empty row is the compiled-in default", "", []store.AppSetting{row(KeyHealthNearTimeoutPct, "")}, 85},
		{"another key's row is ignored", "", []store.AppSetting{row(KeyCustodyHoldLimit, "3")}, 85},
		{"junk is the compiled-in default", "", []store.AppSetting{row(KeyHealthNearTimeoutPct, "abc")}, 85},
		{"a fraction is the compiled-in default", "", []store.AppSetting{row(KeyHealthNearTimeoutPct, "70.5")}, 85},
		{"junk under an ENV value still reads the ENV value", "60", []store.AppSetting{row(KeyHealthNearTimeoutPct, "abc")}, 60},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := New(&fakeStore{}, time.Minute)
			if tc.env != "" {
				c.ConfigureSecrets(nil, map[string]string{KeyHealthNearTimeoutPct: tc.env})
			}
			got, err := c.HealthNearTimeoutPctFromRows(tc.rows)
			if err != nil || got != tc.want {
				t.Fatalf("HealthNearTimeoutPctFromRows = %d, %v; want %d, nil", got, err, tc.want)
			}
		})
	}

	t.Run("agrees with the cached accessor on every stored value", func(t *testing.T) {
		for _, stored := range []string{"70", "0", "10", " 70 ", "abc", "", "-5", "70.5"} {
			rows := []store.AppSetting{row(KeyHealthNearTimeoutPct, stored)}
			c := New(&fakeStore{rows: rows}, time.Minute)
			cached, err := c.HealthNearTimeoutPct(context.Background())
			if err != nil {
				t.Fatalf("stored %q: cached accessor: %v", stored, err)
			}
			fresh, err := c.HealthNearTimeoutPctFromRows(rows)
			if err != nil || fresh != cached {
				t.Fatalf("stored %q: rows accessor = %d, %v; cached accessor = %d", stored, fresh, err, cached)
			}
		}
	})

	t.Run("never consults the cache", func(t *testing.T) {
		fs := &fakeStore{rows: []store.AppSetting{row(KeyHealthNearTimeoutPct, "70")}}
		c := New(fs, time.Hour)
		if got, err := c.HealthNearTimeoutPct(context.Background()); err != nil || got != 70 {
			t.Fatalf("warm read = %d, %v", got, err)
		}
		calls := fs.calls.Load()
		fs.err = errors.New("the rows accessor must not read the cache's store")
		got, err := c.HealthNearTimeoutPctFromRows([]store.AppSetting{row(KeyHealthNearTimeoutPct, "60")})
		if err != nil || got != 60 {
			t.Fatalf("rows accessor = %d, %v; want the row it was given (60), not the cached 70", got, err)
		}
		if fs.calls.Load() != calls {
			t.Fatal("the rows accessor read the cache's store")
		}
		if cached, err := c.HealthNearTimeoutPct(context.Background()); err != nil || cached != 70 {
			t.Fatalf("the rows accessor changed the cache: %d, %v", cached, err)
		}
	})

	t.Run("a nil receiver is an error", func(t *testing.T) {
		var c *Cache
		if got, err := c.HealthNearTimeoutPctFromRows(nil); got != 0 || !errors.Is(err, ErrHealthNearTimeoutPctUnavailable) {
			t.Fatalf("nil cache = %d, %v; want 0 and ErrHealthNearTimeoutPctUnavailable", got, err)
		}
	})
}
