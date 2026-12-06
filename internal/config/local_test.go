package config_test

import (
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
