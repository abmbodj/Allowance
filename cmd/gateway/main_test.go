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
