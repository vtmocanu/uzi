package store

import (
	"strings"
	"testing"
)

// TestMigrateConnConfigStripsPoolParams pins that the migration connection never forwards
// pgxpool-only DSN settings (pool_max_conns etc.) to Postgres as runtime parameters: the
// server rejects an unknown setting, so a DATABASE_URL carrying pool_max_conns would fail boot
// in Migrate before OpenPool ran.
func TestMigrateConnConfigStripsPoolParams(t *testing.T) {
	for _, dsn := range []string{
		"postgres://u:p@db:5432/uzi?pool_max_conns=5&pool_min_conns=1&application_name=uzi",
		"host=db port=5432 user=u password=p dbname=uzi pool_max_conns=5 pool_min_conns=1 application_name=uzi",
	} {
		cc, err := migrateConnConfig(dsn)
		if err != nil {
			t.Fatalf("migrateConnConfig: %v", err)
		}
		for k := range cc.RuntimeParams {
			if strings.HasPrefix(k, "pool_") {
				t.Errorf("runtime param %q would be sent to Postgres; params: %v", k, cc.RuntimeParams)
			}
		}
		if got := cc.RuntimeParams["application_name"]; got != "uzi" {
			t.Errorf("application_name = %q, want uzi (ordinary runtime params must survive)", got)
		}
	}
}

// TestMigrateConnConfigRejectsInvalidPoolParam keeps boot failing on an invalid pool setting.
func TestMigrateConnConfigRejectsInvalidPoolParam(t *testing.T) {
	if _, err := migrateConnConfig("postgres://u:p@db:5432/uzi?pool_max_conns=zero"); err == nil {
		t.Fatal("migrateConnConfig accepted an invalid pool_max_conns")
	}
}

// TestMigrateConnConfigRejectsNegativeMinIdleConns keeps boot failing on a negative idle floor
// and accepts (and strips) a valid one.
func TestMigrateConnConfigRejectsNegativeMinIdleConns(t *testing.T) {
	if _, err := migrateConnConfig("postgres://u@db:5432/uzi?pool_min_idle_conns=-1"); err == nil {
		t.Fatal("migrateConnConfig accepted pool_min_idle_conns=-1")
	}
	cc, err := migrateConnConfig("postgres://u@db:5432/uzi?pool_min_idle_conns=2")
	if err != nil {
		t.Fatalf("migrateConnConfig rejected pool_min_idle_conns=2: %v", err)
	}
	if _, ok := cc.RuntimeParams["pool_min_idle_conns"]; ok {
		t.Errorf("pool_min_idle_conns would be sent to Postgres; params: %v", cc.RuntimeParams)
	}
}

// TestRegisterMigrationDSN pins the boot wiring's seam: a DSN carrying pool settings registers
// (Migrate then opens the stripped config by name), and an invalid pool setting fails boot.
func TestRegisterMigrationDSN(t *testing.T) {
	name, release, err := RegisterMigrationDSN("postgres://u:p@db:5432/uzi?pool_max_conns=5")
	if err != nil || name == "" {
		t.Fatalf("RegisterMigrationDSN = (%q, %v), want a registered name", name, err)
	}
	release()
	if _, _, err := RegisterMigrationDSN("postgres://u:p@db:5432/uzi?pool_max_conns=zero"); err == nil {
		t.Fatal("RegisterMigrationDSN accepted an invalid pool_max_conns")
	}
}
