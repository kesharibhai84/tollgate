package config_test

import (
	"path/filepath"
	"testing"

	"github.com/kesharibhai84/tollgate/internal/config"
)

// The shipped configs must always load.
func TestShippedConfigsLoad(t *testing.T) {
	for _, f := range []string{"local.yaml", "chaos-breaker-on.yaml", "chaos-breaker-off.yaml"} {
		if _, err := config.Load("../../config/" + f); err != nil {
			t.Error(err)
		}
	}
}

// A relative policy dir is relative to the config file, not to the
// directory the gateway was started from.
func TestPolicyDirIsRelativeToConfigFile(t *testing.T) {
	cfg, err := config.Load("../../config/local.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join("..", "..", "config", "tenants"); cfg.Policy.Dir != want {
		t.Errorf("policy dir = %q, want %q", cfg.Policy.Dir, want)
	}
}
