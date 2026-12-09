package policy_test

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kesharibhai84/tollgate/internal/policy"
)

const acme = `
tenant: acme-jp
mode: enforce
residency:
  allowed_regions: [jp, local]
  deny_providers: [mock-jp-2]
`

func parse(t *testing.T, yml string) (*policy.Policy, error) {
	t.Helper()
	return policy.Parse(strings.NewReader(yml))
}

func mustSnapshot(t *testing.T, ymls ...string) *policy.Snapshot {
	t.Helper()
	var ps []*policy.Policy
	for _, y := range ymls {
		p, err := parse(t, y)
		if err != nil {
			t.Fatal(err)
		}
		ps = append(ps, p)
	}
	s, err := policy.NewSnapshot(ps...)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func decide(t *testing.T, s *policy.Snapshot, tenant string) policy.Decision {
	t.Helper()
	d, err := s.Evaluate(tenant)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// Strict parsing (DESIGN §6.4): a typo must not turn into "no restriction".
// Fields that later stages will enforce are refused until then (decision 17).
func TestPolicyFileRejected(t *testing.T) {
	cases := map[string]struct{ yml, wantErr string }{
		"typo in allowed_regions": {strings.Replace(acme, "allowed_regions", "alowed_regions", 1), "alowed_regions"},
		"unknown top-level field": {acme + "owner: me\n", "owner"},
		"cache typo":              {acme + "cache:\n  exackt: true\n", "exackt"},
		"sampled without a cache": {acme + "cache:\n  sampled: true\n", "sampled needs"},
		"limits without burst":    {acme + "limits:\n  requests_per_minute: 600\n", "burst"},
		"limits typo":             {acme + "limits:\n  request_per_minute: 600\n  burst: 5\n", "request_per_minute"},
		"budget without max":      {acme + "budget:\n  monthly_usd: 20\n", "default_max_tokens"},
		"budget float price":      {acme + "budget:\n  monthly_usd: 1e3\n  default_max_tokens: 10\n", "invalid price"},
		"no tenant":               {strings.Replace(acme, "tenant: acme-jp\n", "", 1), "tenant is required"},
		"bad tenant name":         {strings.Replace(acme, "acme-jp", "Acme JP", 1), "tenant"},
		"bad mode":                {strings.Replace(acme, "mode: enforce", "mode: audit", 1), "mode"},
		"empty region name":       {strings.Replace(acme, "[jp, local]", `[jp, ""]`, 1), "allowed_regions"},
		"two documents":           {acme + "---\n" + acme, "single YAML document"},
		"empty file":              {"", "empty"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := parse(t, tc.yml)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("err = %v, want one mentioning %q", err, tc.wantErr)
			}
		})
	}
}

// A missing mode is the safe one: enforce, not record.
func TestModeDefaultsToEnforce(t *testing.T) {
	d := decide(t, mustSnapshot(t, strings.Replace(acme, "mode: enforce\n", "", 1)), "acme-jp")
	if d.Mode() != policy.ModeEnforce {
		t.Errorf("mode = %q, want enforce", d.Mode())
	}
}

// Default deny: an empty or missing allowed_regions allows nothing.
func TestEmptyAllowedRegionsDeniesEverything(t *testing.T) {
	for name, yml := range map[string]string{
		"empty list":    strings.Replace(acme, "[jp, local]", "[]", 1),
		"field missing": strings.Replace(acme, "  allowed_regions: [jp, local]\n", "", 1),
		"no residency":  "tenant: acme-jp\n",
	} {
		t.Run(name, func(t *testing.T) {
			d := decide(t, mustSnapshot(t, yml), "acme-jp")
			for _, region := range []string{"jp", "local", "us", "global", ""} {
				if d.Allows("any-provider", region) {
					t.Errorf("region %q allowed with no allowed_regions", region)
				}
			}
		})
	}
}

func TestAllowedRegions(t *testing.T) {
	d := decide(t, mustSnapshot(t, acme), "acme-jp")
	if !d.Allows("mock-jp", "jp") || !d.Allows("ollama", "local") {
		t.Error("a provider in an allowed region was refused")
	}
	if d.Allows("mock-us", "us") || d.Allows("gemini", "global") {
		t.Error("a provider outside the allowed regions was allowed")
	}
}

// deny_providers beats allowed_regions: mock-jp-2 is in jp but denied.
func TestDenyProviderBeatsAllowedRegion(t *testing.T) {
	d := decide(t, mustSnapshot(t, acme), "acme-jp")
	if d.Allows("mock-jp-2", "jp") {
		t.Error("a denied provider was allowed because its region is allowed")
	}
}

// A tenant with a valid key but no policy file is refused.
func TestTenantWithoutPolicy(t *testing.T) {
	_, err := mustSnapshot(t, acme).Evaluate("globex")
	if !errors.Is(err, policy.ErrNoPolicy) {
		t.Fatalf("err = %v, want ErrNoPolicy", err)
	}
}

// A Decision can't be changed after it is made, not even through the
// slices of the Policy it came from.
func TestDecisionIsImmutable(t *testing.T) {
	p, err := parse(t, acme)
	if err != nil {
		t.Fatal(err)
	}
	s, err := policy.NewSnapshot(p)
	if err != nil {
		t.Fatal(err)
	}
	d := decide(t, s, "acme-jp")
	p.Residency.AllowedRegions[0] = "us"
	p.Residency.DenyProviders[0] = "nothing"
	if !d.Allows("mock-jp", "jp") || d.Allows("mock-us", "us") || d.Allows("mock-jp-2", "jp") {
		t.Error("changing the Policy after NewSnapshot changed an existing Decision")
	}
	if d2 := decide(t, s, "acme-jp"); d2.Allows("mock-us", "us") {
		t.Error("changing the Policy after NewSnapshot changed the snapshot")
	}
}

func TestDecisionCarriesTenantAndVersion(t *testing.T) {
	s := mustSnapshot(t, acme)
	d := decide(t, s, "acme-jp")
	if d.Tenant() != "acme-jp" || d.Version() == "" || d.Version() != s.Version() {
		t.Errorf("decision tenant=%q version=%q, snapshot version %q", d.Tenant(), d.Version(), s.Version())
	}
	if other := mustSnapshot(t, strings.Replace(acme, "local", "eu", 1)); other.Version() == s.Version() {
		t.Error("two different policies have the same version")
	}
	if same := mustSnapshot(t, acme); same.Version() != s.Version() {
		t.Error("the same policy got two versions")
	}
}

func TestDuplicateTenantRejected(t *testing.T) {
	p1, _ := parse(t, acme)
	p2, _ := parse(t, acme)
	if _, err := policy.NewSnapshot(p1, p2); err == nil || !strings.Contains(err.Error(), "acme-jp") {
		t.Fatalf("err = %v, want a duplicate tenant error", err)
	}
}

// --- loading a directory (decision 16) ---

func writeDir(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

const globex = "tenant: globex\nresidency:\n  allowed_regions: [us]\n"

func TestLoadDir(t *testing.T) {
	dir := writeDir(t, map[string]string{"acme-jp.yaml": acme, "globex.yml": globex, "README.md": "not a policy"})
	s, err := policy.LoadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if !decide(t, s, "acme-jp").Allows("mock-jp", "jp") || !decide(t, s, "globex").Allows("mock-us", "us") {
		t.Error("policies not loaded from the directory")
	}
}

// One bad file fails the whole load: a snapshot is all or nothing.
func TestLoadDirRejected(t *testing.T) {
	cases := map[string]struct {
		files   map[string]string
		wantErr string
	}{
		"one invalid file":         {map[string]string{"acme-jp.yaml": acme, "globex.yaml": globex + "limits: {}\n"}, "globex.yaml"},
		"file name is not tenant":  {map[string]string{"acme.yaml": acme}, "acme.yaml"},
		"no policy files":          {map[string]string{"README.md": "x"}, "no policy files"},
		"same tenant in two files": {map[string]string{"acme-jp.yaml": acme, "acme-jp.yml": acme}, "acme-jp"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := policy.LoadDir(writeDir(t, tc.files))
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("err = %v, want one mentioning %q", err, tc.wantErr)
			}
		})
	}
	if _, err := policy.LoadDir(filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Error("a missing directory loaded")
	}
}

func TestLimitsAndBudget(t *testing.T) {
	d := decide(t, mustSnapshot(t, acme+"limits:\n  requests_per_minute: 600\n  burst: 50\nbudget:\n  monthly_usd: 20.50\n  default_max_tokens: 1024\n"), "acme-jp")
	l, ok := d.Limits()
	if !ok || l.RequestsPerMinute != 600 || l.Burst != 50 {
		t.Errorf("limits = %+v, %v", l, ok)
	}
	b, ok := d.Budget()
	if !ok || b.MonthlyUSD != 20_500_000 || b.DefaultMaxTokens != 1024 {
		t.Errorf("budget = %+v, %v", b, ok)
	}
	// Without the sections: no limit and no budget (decision 23).
	none := decide(t, mustSnapshot(t, acme), "acme-jp")
	if _, ok := none.Limits(); ok {
		t.Error("a policy without limits has a limit")
	}
	if _, ok := none.Budget(); ok {
		t.Error("a policy without budget has a budget")
	}
	// A different limit is a different policy version.
	if mustSnapshot(t, acme+"limits:\n  requests_per_minute: 1\n  burst: 1\n").Version() == mustSnapshot(t, acme).Version() {
		t.Error("adding limits didn't change the version")
	}
}

func TestCacheSettings(t *testing.T) {
	d := decide(t, mustSnapshot(t, acme+"cache:\n  exact: true\n  semantic: true\n"), "acme-jp")
	if c := d.Cache(); !c.Exact || !c.Semantic || c.Sampled {
		t.Errorf("cache = %+v", c)
	}
	// Absent: everything off (decision 31).
	if c := decide(t, mustSnapshot(t, acme), "acme-jp").Cache(); c != (policy.Cache{}) {
		t.Errorf("cache without a section = %+v, want all off", c)
	}
	if mustSnapshot(t, acme+"cache:\n  exact: true\n").Version() == mustSnapshot(t, acme).Version() {
		t.Error("switching the cache on didn't change the version")
	}
	// An all-false section is the same policy as no section.
	if mustSnapshot(t, acme+"cache:\n  exact: false\n").Version() != mustSnapshot(t, acme).Version() {
		t.Error("an all-off cache section changed the version")
	}
}
