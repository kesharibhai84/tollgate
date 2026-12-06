package api_test

import (
	"testing"

	"go.uber.org/goleak"
)

// TestMain fails the package's test run if any goroutine is still running
// after every test (and its cleanups) has finished: a stream the gateway
// abandoned without closing would leave one behind (decision 10).
func TestMain(m *testing.M) {
	goleak.VerifyTestMain(m)
}
