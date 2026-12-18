package config

import (
	"encoding/base64"
	"testing"

	"github.com/vtmocanu/uzi/api/internal/secretbox"
)

// TestLoadEvalWallExtend exercises the eval wall-extension rollout switch end to end
// through Load(): off by default, on when set, independent of the other eval switches,
// and a malformed value aborting boot like the paired-admission switch.
func TestLoadEvalWallExtend(t *testing.T) {
	setBase := func(t *testing.T) {
		t.Setenv("DATABASE_URL", "postgres://uzi:pw@db:5432/uzi?sslmode=disable")
		t.Setenv("JWT_SECRET", "unit-test-jwt-signing-key-not-a-real-secret")
		varied := make([]byte, secretbox.KeySize)
		for i := range varied {
			varied[i] = byte(i + 1)
		}
		t.Setenv("UZI_SECRET_KEY", base64.StdEncoding.EncodeToString(varied))
		t.Setenv("UZI_EVAL_WALL_EXTEND_ENABLED", "")
		t.Setenv("UZI_EVAL_PAIRED_ADMISSION_ENABLED", "")
		t.Setenv("UZI_EVAL_GRADING_ENABLED", "")
	}

	t.Run("defaults off", func(t *testing.T) {
		setBase(t)
		cfg, err := Load()
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if cfg.EvalWallExtendEnabled {
			t.Error("EvalWallExtendEnabled should default to false")
		}
	})

	t.Run("explicit enable", func(t *testing.T) {
		setBase(t)
		t.Setenv("UZI_EVAL_WALL_EXTEND_ENABLED", "true")
		cfg, err := Load()
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if !cfg.EvalWallExtendEnabled {
			t.Error("EvalWallExtendEnabled should be true")
		}
	})

	t.Run("independent of the other eval switches", func(t *testing.T) {
		setBase(t)
		t.Setenv("UZI_EVAL_GRADING_ENABLED", "true")
		t.Setenv("UZI_EVAL_PAIRED_ADMISSION_ENABLED", "true")
		cfg, err := Load()
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if !cfg.EvalGradingEnabled || !cfg.EvalPairedAdmissionEnabled || cfg.EvalWallExtendEnabled {
			t.Errorf("grading=%v paired=%v extend=%v, want true/true/false",
				cfg.EvalGradingEnabled, cfg.EvalPairedAdmissionEnabled, cfg.EvalWallExtendEnabled)
		}
		t.Setenv("UZI_EVAL_WALL_EXTEND_ENABLED", "true")
		t.Setenv("UZI_EVAL_GRADING_ENABLED", "")
		t.Setenv("UZI_EVAL_PAIRED_ADMISSION_ENABLED", "")
		cfg, err = Load()
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if cfg.EvalGradingEnabled || cfg.EvalPairedAdmissionEnabled || !cfg.EvalWallExtendEnabled {
			t.Errorf("grading=%v paired=%v extend=%v, want false/false/true",
				cfg.EvalGradingEnabled, cfg.EvalPairedAdmissionEnabled, cfg.EvalWallExtendEnabled)
		}
	})

	t.Run("malformed value aborts boot", func(t *testing.T) {
		setBase(t)
		t.Setenv("UZI_EVAL_WALL_EXTEND_ENABLED", "maybe")
		if _, err := Load(); err == nil {
			t.Fatal("a malformed UZI_EVAL_WALL_EXTEND_ENABLED must abort boot")
		}
	})
}
