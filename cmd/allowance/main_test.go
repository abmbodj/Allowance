package main

import (
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadBudgetEnv(t *testing.T) {
	for _, tc := range []struct {
		redis, policy string
		ok            bool
	}{
		{"", "", true},
		{"redis://localhost:6379", "policy.yaml", true},
		{"redis://localhost:6379", "", false},
		{"", "policy.yaml", false},
	} {
		env := map[string]string{"REDIS_URL": tc.redis, "ALLOWANCE_POLICY": tc.policy}
		if _, _, err := loadBudgetEnv(func(k string) string { return env[k] }); (err == nil) != tc.ok {
			t.Errorf("REDIS_URL=%q ALLOWANCE_POLICY=%q: err = %v, want accepted = %v", tc.redis, tc.policy, err, tc.ok)
		}
	}
}

func TestOpenBudgetFailsFast(t *testing.T) {
	const example = "../../config/policy.example.yaml"
	bad := filepath.Join(t.TempDir(), "bad.yaml")
	if err := os.WriteFile(bad, []byte("models: {}\napps: {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, policy string
		apps         map[string]string
		want         string
	}{
		{"missing policy file", "nope.yaml", map[string]string{"k": "riven"}, "ALLOWANCE_POLICY"},
		{"invalid policy", bad, map[string]string{"k": "riven"}, "at least one app"},
		{"app without a policy", example, map[string]string{"k": "riven", "k2": "locy"}, `"locy"`},
		{"Redis unreachable", example, map[string]string{"k": "riven"}, "unreachable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := openBudget(t.Context(), "redis://127.0.0.1:1", tc.policy, tc.apps)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want one mentioning %s", err, tc.want)
			}
		})
	}
}

func TestParseAppKeys(t *testing.T) {
	got, err := parseAppKeys("riven:k1, locy:k:2")
	if err != nil {
		t.Fatal(err)
	}
	if want := map[string]string{"k1": "riven", "k:2": "locy"}; !maps.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}

	for _, bad := range []string{"", "riven", "riven:", ":k1", "riven:k1,", "riven:k1,locy:k1"} {
		if _, err := parseAppKeys(bad); err == nil {
			t.Errorf("parseAppKeys(%q) accepted bad input", bad)
		}
	}
}

func TestLoadConfigBaseURL(t *testing.T) {
	cases := []struct {
		url string
		ok  bool
	}{
		{"https://api.openai.com", true},
		{"https://api.openai.com/", true},
		{"http://127.0.0.1:9090", true},
		{"https://api.openai.com/v1", false},
		{"http://127.0.0.1:9090/v1/", false},
		{"https://api.openai.com/?beta=1", false},
		{"https://api.openai.com/#frag", false},
		{"ftp://api.openai.com", false},
	}
	for _, tc := range cases {
		env := map[string]string{"OPENAI_BASE_URL": tc.url, "OPENAI_API_KEY": "sk", "GATEWAY_APP_KEYS": "riven:k1"}
		_, _, err := loadConfig(func(k string) string { return env[k] })
		if (err == nil) != tc.ok {
			t.Errorf("OPENAI_BASE_URL=%q: err = %v, want accepted = %v", tc.url, err, tc.ok)
		}
	}
}
