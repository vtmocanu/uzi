package settings

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/vtmocanu/uzi/api/internal/store"
)

// RunExtensionCapSecondsFromRows is the transaction-side read of the extension cap (PRD #4846):
// ENV over the DB row over the compiled-in default, junk tolerated exactly as the cached accessor
// tolerates it, and never answered from the cache.
func TestRunExtensionCapSecondsFromRows(t *testing.T) {
	for _, tc := range []struct {
		name string
		env  string
		rows []store.AppSetting
		want int
	}{
		{"a DB row", "", []store.AppSetting{row(KeyRunExtensionCapSeconds, "7200")}, 7200},
		{"a DB row of zero disables", "", []store.AppSetting{row(KeyRunExtensionCapSeconds, "0")}, 0},
		{"a DB row below the write-time minimum is read as stored", "", []store.AppSetting{row(KeyRunExtensionCapSeconds, "1800")}, 1800},
		{"a padded DB row", "", []store.AppSetting{row(KeyRunExtensionCapSeconds, " 7200 ")}, 7200},
		{"ENV wins over the DB row", "5400", []store.AppSetting{row(KeyRunExtensionCapSeconds, "7200")}, 5400},
		{"no rows is the compiled-in default", "", nil, 57600},
		{"an empty row is the compiled-in default", "", []store.AppSetting{row(KeyRunExtensionCapSeconds, "")}, 57600},
		{"another key's row is ignored", "", []store.AppSetting{row(KeyCustodyHoldLimit, "3")}, 57600},
		{"junk is the compiled-in default", "", []store.AppSetting{row(KeyRunExtensionCapSeconds, "abc")}, 57600},
		{"a fraction is the compiled-in default", "", []store.AppSetting{row(KeyRunExtensionCapSeconds, "7200.5")}, 57600},
		{"junk under an ENV value still reads the ENV value", "5400", []store.AppSetting{row(KeyRunExtensionCapSeconds, "abc")}, 5400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := New(&fakeStore{}, time.Minute)
			if tc.env != "" {
				c.ConfigureSecrets(nil, map[string]string{KeyRunExtensionCapSeconds: tc.env})
			}
			got, err := c.RunExtensionCapSecondsFromRows(tc.rows)
			if err != nil || got != tc.want {
				t.Fatalf("RunExtensionCapSecondsFromRows = %d, %v; want %d, nil", got, err, tc.want)
			}
		})
	}

	t.Run("agrees with the cached accessor on every stored value", func(t *testing.T) {
		for _, stored := range []string{"7200", "0", "1800", " 7200 ", "abc", "", "-5"} {
			rows := []store.AppSetting{row(KeyRunExtensionCapSeconds, stored)}
			c := New(&fakeStore{rows: rows}, time.Minute)
			cached, err := c.RunExtensionCapSeconds(context.Background())
			if err != nil {
				t.Fatalf("stored %q: cached accessor: %v", stored, err)
			}
			fresh, err := c.RunExtensionCapSecondsFromRows(rows)
			if err != nil || fresh != cached {
				t.Fatalf("stored %q: rows accessor = %d, %v; cached accessor = %d", stored, fresh, err, cached)
			}
		}
	})

	t.Run("never consults the cache", func(t *testing.T) {
		fs := &fakeStore{rows: []store.AppSetting{row(KeyRunExtensionCapSeconds, "7200")}}
		c := New(fs, time.Hour)
		if got, err := c.RunExtensionCapSeconds(context.Background()); err != nil || got != 7200 {
			t.Fatalf("warm read = %d, %v", got, err)
		}
		calls := fs.calls.Load()
		fs.err = errors.New("the rows accessor must not read the cache's store")
		got, err := c.RunExtensionCapSecondsFromRows([]store.AppSetting{row(KeyRunExtensionCapSeconds, "3600")})
		if err != nil || got != 3600 {
			t.Fatalf("rows accessor = %d, %v; want the row it was given (3600), not the cached 7200", got, err)
		}
		if fs.calls.Load() != calls {
			t.Fatal("the rows accessor read the cache's store")
		}
		if cached, err := c.RunExtensionCapSeconds(context.Background()); err != nil || cached != 7200 {
			t.Fatalf("the rows accessor changed the cache: %d, %v", cached, err)
		}
	})

	t.Run("a nil receiver is an error", func(t *testing.T) {
		var c *Cache
		if got, err := c.RunExtensionCapSecondsFromRows(nil); got != 0 || !errors.Is(err, ErrRunExtensionCapUnavailable) {
			t.Fatalf("nil cache = %d, %v; want 0 and ErrRunExtensionCapUnavailable", got, err)
		}
	})
}
