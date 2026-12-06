package api_test

// Stage 1 failure tests: what the gateway does when the request or the
// provider goes wrong. The expected status codes come from DESIGN.md §5.1.
//
// Helpers (helpers_test.go, failure_helpers_test.go): newTestEnv, postChat,
// decodeError, eventually.

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/kesharibhai84/tollgate/internal/mockllm"
	"github.com/kesharibhai84/tollgate/internal/openai"
)

// assertMockNotCalled checks that the gateway rejected the request itself,
// before spending a provider call on it.
func assertMockNotCalled(t *testing.T, env *testEnv) {
	t.Helper()
	if got := env.Mock.Stats().Requests; got != 0 {
		t.Errorf("mock was called %d times, want 0 (the gateway should reject this before calling a provider)", got)
	}
}

// deref turns a nil *string into "<nil>" so failure messages stay readable.
func deref(p *string) string {
	if p == nil {
		return "<nil>"
	}
	return *p
}

// 1. The client sent broken JSON.
func TestMalformedJSONReturns400(t *testing.T) {
	env := newTestEnv(t, defaultConfig())

	resp, body := postChat(t, env.GatewayURL, `{"model":"mock-model","messages":[`)

	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body: %s", resp.StatusCode, body)
	}
	if e := decodeError(t, body); e.Type != openai.ErrTypeInvalidRequest {
		t.Errorf("error type = %q, want %q", e.Type, openai.ErrTypeInvalidRequest)
	}
	assertMockNotCalled(t, env)
}

// 2. The client sent a body bigger than the limit. The body is valid JSON on
// purpose: otherwise a JSON error could make the test pass without the size
// limit existing at all.
func TestOversizedBodyReturns413(t *testing.T) {
	cfg := defaultConfig()
	env := newTestEnv(t, cfg)

	huge := strings.Repeat("a", int(cfg.MaxBodyBytes)+1024)
	body := `{"model":"mock-model","messages":[{"role":"user","content":"` + huge + `"}]}`

	resp, respBody := postChat(t, env.GatewayURL, body)

	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want 413; body: %.200s", resp.StatusCode, respBody)
	}
	if e := decodeError(t, respBody); e.Type != openai.ErrTypeInvalidRequest {
		t.Errorf("error type = %q, want %q", e.Type, openai.ErrTypeInvalidRequest)
	}
	assertMockNotCalled(t, env)
}

// 3. The request has nothing to answer: no messages, or an empty list.
func TestMissingOrEmptyMessagesReturns400(t *testing.T) {
	cases := map[string]string{
		"missing": `{"model":"mock-model"}`,
		"empty":   `{"model":"mock-model","messages":[]}`,
	}
	for name, reqBody := range cases {
		t.Run(name, func(t *testing.T) {
			env := newTestEnv(t, defaultConfig())

			resp, body := postChat(t, env.GatewayURL, reqBody)

			if resp.StatusCode != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400; body: %s", resp.StatusCode, body)
			}
			if e := decodeError(t, body); deref(e.Param) != "messages" {
				t.Errorf("error.param = %s, want \"messages\"", deref(e.Param))
			}
			assertMockNotCalled(t, env)
		})
	}
}

// 4. The client asked for a model the gateway doesn't serve.
func TestUnknownModelReturns404(t *testing.T) {
	env := newTestEnv(t, defaultConfig())

	resp, body := postChat(t, env.GatewayURL, `{"model":"no-such-model","messages":[{"role":"user","content":"hi"}]}`)

	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("status = %d, want 404; body: %s", resp.StatusCode, body)
	}
	if e := decodeError(t, body); deref(e.Code) != "model_not_found" {
		t.Errorf("error.code = %s, want \"model_not_found\"", deref(e.Code))
	}
	assertMockNotCalled(t, env)
}

// 5. The provider crashed (500). The mock's error message contains internal
// details ("node=mock-7 shard=3"); none of it may reach our client.
func TestUpstream500Returns502WithoutLeakingDetails(t *testing.T) {
	env := newTestEnv(t, defaultConfig())
	env.Mock.SetScenario(mockllm.Scenario{Status: http.StatusInternalServerError})

	resp, body := postChat(t, env.GatewayURL, validBody)

	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502; body: %s", resp.StatusCode, body)
	}
	decodeError(t, body) // still a well-formed OpenAI error
	for _, secret := range []string{"node=mock-7", "shard=3", "mock:"} {
		if strings.Contains(string(body), secret) {
			t.Errorf("response leaks upstream detail %q: %s", secret, body)
		}
	}
}

// 6. The provider never answers. The gateway must give up at its deadline,
// say so (504), and actually abandon the upstream call rather than leave it
// running in the background.
func TestUpstreamTimeoutReturns504AndCancelsUpstream(t *testing.T) {
	cfg := defaultConfig() // RequestTimeout: 500ms
	env := newTestEnv(t, cfg)
	env.Mock.SetScenario(mockllm.Scenario{Hang: true})

	start := time.Now()
	resp, body := postChat(t, env.GatewayURL, validBody)
	elapsed := time.Since(start)

	if resp.StatusCode != http.StatusGatewayTimeout {
		t.Fatalf("status = %d after %v, want 504; body: %s", resp.StatusCode, elapsed, body)
	}
	// Not before the deadline (that would mean a wrong timeout), and not much
	// after it (that would mean the deadline isn't enforced). 300ms of margin
	// absorbs a slow CI machine without hiding a missing timeout.
	const margin = 300 * time.Millisecond
	if elapsed < cfg.RequestTimeout || elapsed > cfg.RequestTimeout+margin {
		t.Errorf("answered after %v, want between %v and %v", elapsed, cfg.RequestTimeout, cfg.RequestTimeout+margin)
	}
	eventually(t, time.Second, func() bool { return env.Mock.Stats().Cancelled == 1 },
		"the mock should see its request cancelled once the gateway gives up")
}

// 7. The provider said 200 but sent garbage instead of JSON.
func TestUpstreamInvalidJSONReturns502(t *testing.T) {
	env := newTestEnv(t, defaultConfig())
	env.Mock.SetScenario(mockllm.Scenario{RawBody: "{this is not json"})

	resp, body := postChat(t, env.GatewayURL, validBody)

	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502; body: %s", resp.StatusCode, body)
	}
	decodeError(t, body)
}

// 8. The client used a feature the gateway doesn't support (decision 7).
// "n": 1 is the one value of n we do support, so it must still work.
func TestUnsupportedParameterReturns400(t *testing.T) {
	cases := []struct {
		name, body, param string
	}{
		{"tools", `{"model":"mock-model","messages":[{"role":"user","content":"hi"}],"tools":[{"type":"function","function":{"name":"f"}}]}`, "tools"},
		{"n=2", `{"model":"mock-model","messages":[{"role":"user","content":"hi"}],"n":2}`, "n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := newTestEnv(t, defaultConfig())

			resp, body := postChat(t, env.GatewayURL, tc.body)

			if resp.StatusCode != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400; body: %s", resp.StatusCode, body)
			}
			if e := decodeError(t, body); deref(e.Param) != tc.param {
				t.Errorf("error.param = %s, want %q", deref(e.Param), tc.param)
			}
			assertMockNotCalled(t, env)
		})
	}

	t.Run("n=1 is accepted", func(t *testing.T) {
		env := newTestEnv(t, defaultConfig())
		resp, body := postChat(t, env.GatewayURL, `{"model":"mock-model","messages":[{"role":"user","content":"hi"}],"n":1}`)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, want 200; body: %s", resp.StatusCode, body)
		}
	})
}

// 9. The provider is rate-limiting us (decision 8): the client gets 503, not
// 429, because it's the gateway's capacity that ran out, not the client's
// quota. Retry-After is passed on so the client knows when to retry.
func TestUpstream429Returns503WithRetryAfter(t *testing.T) {
	env := newTestEnv(t, defaultConfig())
	env.Mock.SetScenario(mockllm.Scenario{Status: http.StatusTooManyRequests, RetryAfter: "7"})

	resp, body := postChat(t, env.GatewayURL, validBody)

	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503; body: %s", resp.StatusCode, body)
	}
	if got := resp.Header.Get("Retry-After"); got != "7" {
		t.Errorf("Retry-After = %q, want \"7\"", got)
	}
	decodeError(t, body)
}
