package main

import (
	"maps"
	"testing"
)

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
