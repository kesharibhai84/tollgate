package policy_test

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/kesharibhai84/tollgate/internal/policy"
)

type reloadEnv struct {
	dir      string
	store    *policy.Store
	reg      *prometheus.Registry
	reloader *policy.Reloader
}

func newReloadEnv(t *testing.T, acmeYAML string) *reloadEnv {
	t.Helper()
	e := &reloadEnv{dir: writeDir(t, map[string]string{"acme-jp.yaml": acmeYAML}), store: policy.NewStore(), reg: prometheus.NewRegistry()}
	e.reloader = policy.NewReloader(e.dir, e.store, policy.NewMetrics(e.reg), slog.New(slog.NewTextHandler(io.Discard, nil)))
	return e
}

func (e *reloadEnv) write(t *testing.T, acmeYAML string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(e.dir, "acme-jp.yaml"), []byte(acmeYAML), 0o600); err != nil {
		t.Fatal(err)
	}
}

// metricValue returns the value of a gauge or counter, summed over the
// series whose labels include all of want; -1 if there is no such metric.
func metricValue(t *testing.T, reg *prometheus.Registry, name string, want map[string]string) float64 {
	t.Helper()
	mfs, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	total, found := 0.0, false
	for _, mf := range mfs {
		if mf.GetName() != name {
			continue
		}
	series:
		for _, m := range mf.GetMetric() {
			labels := map[string]string{}
			for _, l := range m.GetLabel() {
				labels[l.GetName()] = l.GetValue()
			}
			for k, v := range want {
				if labels[k] != v {
					continue series
				}
			}
			found = true
			total += m.GetGauge().GetValue() + m.GetCounter().GetValue()
		}
	}
	if !found {
		return -1
	}
	return total
}

// Decision 2: an invalid file on reload keeps the last known good snapshot,
// raises policy_reload_failed, and requests keep using the old policy. A
// valid reload then clears the flag.
func TestReloadInvalidKeepsLastKnownGood(t *testing.T) {
	e := newReloadEnv(t, acme)
	if err := e.reloader.Reload(); err != nil {
		t.Fatal(err)
	}
	good := e.store.Current()
	if good == nil {
		t.Fatal("no snapshot after a valid load")
	}

	e.write(t, strings.Replace(acme, "allowed_regions", "alowed_regions", 1))
	if err := e.reloader.Reload(); err == nil {
		t.Fatal("an invalid file reloaded without error")
	}
	if e.store.Current() != good {
		t.Fatal("an invalid reload replaced the last known good snapshot")
	}
	if !decide(t, e.store.Current(), "acme-jp").Allows("mock-jp", "jp") {
		t.Error("the old policy is no longer applied after a failed reload")
	}
	if v := metricValue(t, e.reg, "tollgate_policy_reload_failed", nil); v != 1 {
		t.Errorf("tollgate_policy_reload_failed = %v after a failed reload, want 1", v)
	}

	e.write(t, strings.Replace(acme, "[jp, local]", "[jp]", 1))
	if err := e.reloader.Reload(); err != nil {
		t.Fatal(err)
	}
	if e.store.Current() == good || e.store.Current().Version() == good.Version() {
		t.Error("a valid reload didn't install the new policy")
	}
	if decide(t, e.store.Current(), "acme-jp").Allows("ollama", "local") {
		t.Error("the new policy isn't applied")
	}
	if v := metricValue(t, e.reg, "tollgate_policy_reload_failed", nil); v != 0 {
		t.Errorf("tollgate_policy_reload_failed = %v after a good reload, want 0", v)
	}
}

// At startup there is no last known good: the store stays empty, which the
// API answers with 503 and /readyz reports as not ready.
func TestStartupWithInvalidPolicyLeavesStoreEmpty(t *testing.T) {
	e := newReloadEnv(t, acme+"limits: {}\n")
	if err := e.reloader.Reload(); err == nil {
		t.Fatal("an invalid policy loaded at startup")
	}
	if e.store.Current() != nil {
		t.Fatal("a snapshot was installed from an invalid policy")
	}
	if v := metricValue(t, e.reg, "tollgate_policy_reload_failed", nil); v != 1 {
		t.Errorf("tollgate_policy_reload_failed = %v, want 1", v)
	}
}

// Polling must not swap in a new snapshot when nothing changed: in-flight
// requests compare snapshots, and a needless swap is noise in the logs.
func TestReloadUnchangedKeepsSnapshot(t *testing.T) {
	e := newReloadEnv(t, acme)
	if err := e.reloader.Reload(); err != nil {
		t.Fatal(err)
	}
	first := e.store.Current()
	if err := e.reloader.Reload(); err != nil {
		t.Fatal(err)
	}
	if e.store.Current() != first {
		t.Error("an unchanged directory produced a new snapshot")
	}
}

func TestRunReloadsOnSignalAndOnPoll(t *testing.T) {
	for name, tc := range map[string]struct {
		interval time.Duration
		signal   bool
	}{
		"SIGHUP": {interval: time.Hour, signal: true},
		"poll":   {interval: 10 * time.Millisecond},
	} {
		t.Run(name, func(t *testing.T) {
			e := newReloadEnv(t, acme)
			if err := e.reloader.Reload(); err != nil {
				t.Fatal(err)
			}
			first := e.store.Current()
			trigger := make(chan os.Signal, 1)
			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan struct{})
			go func() { e.reloader.Run(ctx, tc.interval, trigger); close(done) }()
			defer func() { cancel(); <-done }() // Run must return when ctx ends

			e.write(t, strings.Replace(acme, "[jp, local]", "[jp]", 1))
			if tc.signal {
				trigger <- syscall.SIGHUP
			}
			deadline := time.Now().Add(2 * time.Second)
			for e.store.Current() == first && time.Now().Before(deadline) {
				time.Sleep(5 * time.Millisecond)
			}
			if e.store.Current() == first {
				t.Fatal("the changed policy was not reloaded")
			}
		})
	}
}
