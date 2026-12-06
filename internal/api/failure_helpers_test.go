package api_test

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/kesharibhai84/tollgate/internal/openai"
)

// Helpers used by the failure tests in handler_failure_test.go. They live in
// their own file so they are committed together with the tests that use them.

// decodeError parses an OpenAI-shaped error body, failing the test if the
// body isn't one.
func decodeError(t *testing.T, body []byte) openai.ErrorBody {
	t.Helper()
	var e openai.ErrorResponse
	if err := json.Unmarshal(body, &e); err != nil {
		t.Fatalf("response is not an OpenAI error body: %v\nbody: %s", err, body)
	}
	if e.Error.Message == "" || e.Error.Type == "" {
		t.Fatalf("error body missing message or type: %s", body)
	}
	return e.Error
}

// eventually polls cond until it is true or timeout passes. Use it for things
// that happen asynchronously, such as the mock noticing a cancellation.
func eventually(t *testing.T, timeout time.Duration, cond func() bool, msg string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("condition not met within %v: %s", timeout, msg)
		}
		time.Sleep(5 * time.Millisecond)
	}
}
