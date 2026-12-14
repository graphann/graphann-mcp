package main

import (
	"flag"
	"math"
	"testing"
)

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

func TestRecallConfigFromEnv(t *testing.T) {
	def := defaultRecallConfig()
	tests := []struct {
		name    string
		env     map[string]string
		want    recallConfig
		wantErr bool
	}{
		{"unset keeps the built-in values", nil, def, false},
		{"blank is unset", map[string]string{recallMinScoreEnv: "  ", recallMinRerankEnv: ""}, def, false},
		{"both set", map[string]string{recallMinScoreEnv: "0.9", recallMinRerankEnv: "-3.5"}, recallConfig{MinScore: 0.9, MinRerank: -3.5}, false},
		{"only the score set", map[string]string{recallMinScoreEnv: " 0.5 "}, recallConfig{MinScore: 0.5, MinRerank: def.MinRerank}, false},
		{"zero is a value", map[string]string{recallMinRerankEnv: "0"}, recallConfig{MinScore: def.MinScore, MinRerank: 0}, false},
		{"text is an error", map[string]string{recallMinScoreEnv: "high"}, recallConfig{}, true},
		{"nan is an error", map[string]string{recallMinRerankEnv: "NaN"}, recallConfig{}, true},
		{"infinity is an error", map[string]string{recallMinScoreEnv: "+Inf"}, recallConfig{}, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := recallConfigFromEnv(func(k string) string { return tc.env[k] })
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tc.wantErr)
			}
			if err == nil && got != tc.want {
				t.Errorf("config = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestRecallFlagsOverrideEnv(t *testing.T) {
	env := recallConfig{MinScore: 0.9, MinRerank: -3}
	tests := []struct {
		name    string
		args    []string
		want    recallConfig
		wantErr bool
	}{
		{"no flag keeps the environment value", nil, env, false},
		{"flag wins over the environment", []string{"-recall-min-score", "0.6", "-recall-min-rerank=-7"}, recallConfig{MinScore: 0.6, MinRerank: -7}, false},
		{"one flag leaves the other from the environment", []string{"-recall-min-rerank=-1"}, recallConfig{MinScore: 0.9, MinRerank: -1}, false},
		{"text is a parse error", []string{"-recall-min-score=high"}, recallConfig{}, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fs := flag.NewFlagSet("test", flag.ContinueOnError)
			fs.SetOutput(discard{})
			read := registerRecallFlags(fs, env)
			err := fs.Parse(tc.args)
			if (err != nil) != tc.wantErr {
				t.Fatalf("parse err = %v, wantErr %v", err, tc.wantErr)
			}
			if err == nil && read() != tc.want {
				t.Errorf("config = %+v, want %+v", read(), tc.want)
			}
		})
	}
}

// discard drops the usage text of a failed flag parse.
type discard struct{}

func (discard) Write(p []byte) (int, error) { return len(p), nil }

func TestRecallConfigValidate(t *testing.T) {
	tests := []struct {
		name    string
		c       recallConfig
		wantErr bool
	}{
		{"built-in values", defaultRecallConfig(), false},
		{"negative values", recallConfig{MinScore: -1, MinRerank: -20}, false},
		{"nan score", recallConfig{MinScore: nan(), MinRerank: 0}, true},
		{"infinite rerank", recallConfig{MinScore: 0.5, MinRerank: posInf()}, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.c.validate(); (err != nil) != tc.wantErr {
				t.Errorf("validate() = %v, wantErr %v", err, tc.wantErr)
			}
		})
	}
}

func nan() float64    { return math.NaN() }
func posInf() float64 { return math.Inf(1) }
