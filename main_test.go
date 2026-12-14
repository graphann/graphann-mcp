package main

import "testing"

func TestDefaultVersionIsDev(t *testing.T) {
	if version != "dev" {
		t.Fatalf("version = %q, want dev", version)
	}
}

func TestVersionLine(t *testing.T) {
	tests := []struct {
		name    string
		version string
		want    string
	}{
		{"dev build", "dev", "graphann-mcp dev"},
		{"release", "0.2.10", "graphann-mcp v0.2.10"},
		{"already prefixed", "v0.2.10", "graphann-mcp v0.2.10"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			old := version
			t.Cleanup(func() { version = old })
			version = tc.version
			if got := versionLine(); got != tc.want {
				t.Fatalf("versionLine() = %q, want %q", got, tc.want)
			}
		})
	}
}
