package config_test

import (
	"testing"

	"github.com/kesharibhai84/tollgate/internal/config"
)

// The shipped local config must always load.
func TestLocalConfigLoads(t *testing.T) {
	if _, err := config.Load("../../config/local.yaml"); err != nil {
		t.Fatal(err)
	}
}
