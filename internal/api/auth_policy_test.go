package api_test

// Stage 4 failure tests at the HTTP layer: API keys (decisions 19, 20) and
// tenant policy (DESIGN.md §6.3, §6.4). Each refusal must happen before any
// upstream call, so every test also checks that the mock saw nothing.

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/kesharibhai84/tollgate/internal/auth"
	"github.com/kesharibhai84/tollgate/internal/policy"
)

func storeWith(t *testing.T, ps ...*policy.Policy) *policy.Store {
	t.Helper()
	snap, err := policy.NewSnapshot(ps...)
	if err != nil {
		t.Fatal(err)
	}
	st := policy.NewStore()
	st.Set(snap)
	return st
}

func requireNoUpstream(t *testing.T, env *testEnv) {
	t.Helper()
	if n := env.Mock.Stats().Requests; n != 0 {
		t.Errorf("mock called %d times, want 0", n)
	}
}

func requireError(t *testing.T, resp *http.Response, body []byte, status int, code string) {
	t.Helper()
	if resp.StatusCode != status {
		t.Fatalf("status = %d, want %d; body: %s", resp.StatusCode, status, body)
	}
	e := decodeError(t, body)
	if e.Code == nil || *e.Code != code {
		t.Errorf("code = %v, want %q", e.Code, code)
	}
}

func readAll(t *testing.T, resp *http.Response) []byte {
	t.Helper()
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// Missing, malformed, unknown and revoked keys: the same 401 and the same
// body, byte for byte, so the answer tells nothing about which keys exist.
func TestRejectedKeysGetIdentical401(t *testing.T) {
	env := newTestEnv(t, defaultConfig())
	unknown := mustKey()
	var first []byte
	for name, header := range map[string]string{
		"missing":      "",
		"wrong scheme": "Basic " + testKey.Secret,
		"malformed":    "Bearer sk-gw-nope",
		"unknown":      "Bearer " + unknown.Secret,
		"revoked":      "Bearer " + revokedKey.Secret,
	} {
		resp := send(t, env.GatewayURL, validBody, header)
		body := readAll(t, resp)
		requireError(t, resp, body, http.StatusUnauthorized, "invalid_api_key")
		if resp.Header.Get("WWW-Authenticate") != "Bearer" {
			t.Errorf("%s: WWW-Authenticate = %q, want Bearer", name, resp.Header.Get("WWW-Authenticate"))
		}
		if first == nil {
			first = body
		} else if string(body) != string(first) {
			t.Errorf("%s: body %s differs from %s", name, body, first)
		}
	}
	requireNoUpstream(t, env)
}

// The key is checked before the body is read: an unauthenticated client
// can't make the gateway read (or answer about) a large body.
func TestKeyCheckedBeforeBody(t *testing.T) {
	env := newTestEnv(t, defaultConfig())
	big := `{"model":"mock-model","messages":[{"role":"user","content":"` + strings.Repeat("x", 128<<10) + `"}]}`
	resp := send(t, env.GatewayURL, big, "")
	requireError(t, resp, readAll(t, resp), http.StatusUnauthorized, "invalid_api_key")
}

type downKeys struct{}

func (downKeys) LookupKey(context.Context, [32]byte) (auth.Record, error) {
	return auth.Record{}, errors.New("connection refused")
}

// Postgres down and the key not cached: 503, never a pass and never a 401
// (the key may well be valid).
func TestKeyStoreDownGives503(t *testing.T) {
	cfg := defaultConfig()
	cfg.Auth = auth.New(downKeys{}, auth.Options{TTL: time.Minute, NegativeTTL: time.Second, StaleTTL: time.Minute})
	env := newTestEnv(t, cfg)
	resp, body := postChat(t, env.GatewayURL, validBody)
	requireError(t, resp, body, http.StatusServiceUnavailable, "auth_unavailable")
	requireNoUpstream(t, env)
}

// No valid policy at startup: not ready, and every request is refused with
// 503, before any upstream call. Liveness is unaffected.
func TestNoPolicyLoadedRefusesEverything(t *testing.T) {
	cfg := defaultConfig()
	cfg.Policies = policy.NewStore() // nothing loaded
	env := newTestEnv(t, cfg)

	for _, body := range []string{validBody, streamBody("hi")} {
		resp, b := postChat(t, env.GatewayURL, body)
		requireError(t, resp, b, http.StatusServiceUnavailable, "policy_unavailable")
	}
	requireNoUpstream(t, env)
	for path, want := range map[string]int{"/readyz": http.StatusServiceUnavailable, "/healthz": http.StatusOK} {
		resp, err := http.Get(env.GatewayURL + path)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != want {
			t.Errorf("%s = %d, want %d", path, resp.StatusCode, want)
		}
	}
}

func TestReadyWithPolicy(t *testing.T) {
	env := newTestEnv(t, defaultConfig())
	resp, err := http.Get(env.GatewayURL + "/readyz")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("/readyz = %d, want 200", resp.StatusCode)
	}
}

// A valid key whose tenant has no policy file: 403.
func TestTenantWithoutPolicyGets403(t *testing.T) {
	cfg := defaultConfig()
	cfg.Policies = storeWith(t, &policy.Policy{Tenant: "someone-else", Residency: policy.Residency{AllowedRegions: []string{testRegion}}})
	env := newTestEnv(t, cfg)
	resp, body := postChat(t, env.GatewayURL, validBody)
	requireError(t, resp, body, http.StatusForbidden, "no_policy")
	requireNoUpstream(t, env)
}

// Default deny, end to end: a policy with no allowed regions refuses the
// request with 403 and counts it, for chat and for streams.
func TestEmptyAllowedRegionsGets403(t *testing.T) {
	reg := prometheus.NewRegistry()
	cfg := defaultConfig()
	cfg.Policies = storeWith(t, &policy.Policy{Tenant: testTenant})
	cfg.PolicyMetrics = policy.NewMetrics(reg)
	cfg.Metrics, cfg.Gatherer = reg, reg
	env := newTestEnv(t, cfg)
	for _, body := range []string{validBody, streamBody("hi")} {
		resp, b := postChat(t, env.GatewayURL, body)
		requireError(t, resp, b, http.StatusForbidden, "policy_denied")
	}
	requireNoUpstream(t, env)
	resp, err := http.Get(env.GatewayURL + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	if m := string(readAll(t, resp)); !strings.Contains(m, `tollgate_policy_denials_total{reason="no_allowed_provider"} 2`) {
		t.Errorf("/metrics lacks the two denials")
	}
}

// deny_providers beats allowed_regions at the HTTP layer too.
func TestDeniedProviderGets403(t *testing.T) {
	cfg := defaultConfig()
	cfg.Policies = storeWith(t, &policy.Policy{Tenant: testTenant, Residency: policy.Residency{
		AllowedRegions: []string{testRegion}, DenyProviders: []string{"mock"}}})
	env := newTestEnv(t, cfg)
	resp, body := postChat(t, env.GatewayURL, validBody)
	requireError(t, resp, body, http.StatusForbidden, "policy_denied")
	requireNoUpstream(t, env)
}

// Every served response says where it was processed and under which
// policy version.
func TestAuditHeaders(t *testing.T) {
	cfg := defaultConfig()
	env := newTestEnv(t, cfg)
	version := cfg.Policies.Current().Version()
	for name, body := range map[string]string{"chat": validBody, "stream": streamBody("hi")} {
		resp, b := postChat(t, env.GatewayURL, body)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s: status %d: %s", name, resp.StatusCode, b)
		}
		for h, want := range map[string]string{
			"X-Tollgate-Provider": "mock", "X-Tollgate-Region": testRegion,
			"X-Tollgate-Policy-Version": version, "X-Tollgate-Attempts": "1",
		} {
			if got := resp.Header.Get(h); got != want {
				t.Errorf("%s: %s = %q, want %q", name, h, got, want)
			}
		}
	}
}
