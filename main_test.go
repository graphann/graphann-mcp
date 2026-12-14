package main

import (
	"flag"
	"math"
	"strings"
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
		env     map[string]string
		name    string
		want    recallConfig
		wantErr bool
	}{
		{nil, "unset keeps the built-in value", def, false},
		{map[string]string{recallMinScoreEnv: "  "}, "blank is unset", def, false},
		{map[string]string{recallMinScoreEnv: " 0.5 "}, "the score set", recallConfig{MinScore: 0.5}, false},
		{map[string]string{recallMinScoreEnv: "0"}, "zero is a value", recallConfig{MinScore: 0}, false},
		{map[string]string{recallMinRerankEnv: "-3.5"}, "the retired rerank variable is ignored here", def, false},
		{map[string]string{recallMinScoreEnv: "high"}, "text is an error", recallConfig{}, true},
		{map[string]string{recallMinScoreEnv: "NaN"}, "nan is an error", recallConfig{}, true},
		{map[string]string{recallMinScoreEnv: "+Inf"}, "infinity is an error", recallConfig{}, true},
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
	env := recallConfig{MinScore: 0.9}
	tests := []struct {
		name    string
		args    []string
		want    recallConfig
		wantErr bool
	}{
		{"no flag keeps the environment value", nil, env, false},
		{"flag wins over the environment", []string{"-recall-min-score", "0.6"}, recallConfig{MinScore: 0.6}, false},
		{"text is a parse error", []string{"-recall-min-score=high"}, recallConfig{}, true},
		{"the retired rerank flag is still accepted", []string{"-recall-min-rerank=-7"}, env, false},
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

func TestRetiredRecallSettingsWarn(t *testing.T) {
	tests := []struct {
		name string
		want string
		env  map[string]string
		args []string
	}{
		{"nothing set, no warning", "", nil, nil},
		{"a live setting is no warning", "", map[string]string{recallMinScoreEnv: "0.9"}, []string{"-recall-min-score=0.8"}},
		{"the variable", recallMinRerankEnv, map[string]string{recallMinRerankEnv: "-9"}, nil},
		{"the flag", "-recall-min-rerank", nil, []string{"-recall-min-rerank", "-9"}},
		{"both", recallMinRerankEnv + " and -recall-min-rerank", map[string]string{recallMinRerankEnv: "-9"}, []string{"-recall-min-rerank=-9"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fs := flag.NewFlagSet("test", flag.ContinueOnError)
			fs.SetOutput(discard{})
			registerRecallFlags(fs, defaultRecallConfig())
			if err := fs.Parse(tc.args); err != nil {
				t.Fatal(err)
			}
			got := retiredRecallWarning(func(k string) string { return tc.env[k] }, fs)
			if tc.want == "" {
				if got != "" {
					t.Errorf("warning = %q, want none", got)
				}
				return
			}
			if !strings.Contains(got, tc.want) || !strings.Contains(got, "ignored") {
				t.Errorf("warning = %q, want it to name %q and say ignored", got, tc.want)
			}
			if strings.Contains(got, "\n") {
				t.Errorf("warning %q must be one line", got)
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
		{"negative value", recallConfig{MinScore: -1}, false},
		{"nan score", recallConfig{MinScore: nan()}, true},
		{"infinite score", recallConfig{MinScore: posInf()}, true},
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

func TestStoreMetadataFromEnv(t *testing.T) {
	tests := []struct {
		name    string
		value   string
		want    bool
		wantErr bool
	}{
		{"unset is off", "", false, false},
		{"blank is off", "  ", false, false},
		{"1", "1", true, false},
		{"true", "true", true, false},
		{"upper case true", "TRUE", true, false},
		{"0", "0", false, false},
		{"false", "false", false, false},
		{"padded", " true ", true, false},
		{"yes is invalid", "yes", false, true},
		{"on is invalid", "on", false, true},
		{"2 is invalid", "2", false, true},
		{"t is invalid", "t", false, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := storeMetadataFromEnv(func(k string) string {
				if k != storeMetadataEnv {
					t.Errorf("read %q, want %q", k, storeMetadataEnv)
				}
				return tc.value
			})
			if (err != nil) != tc.wantErr || got != tc.want {
				t.Errorf("got (%v, %v), want (%v, wantErr %v)", got, err, tc.want, tc.wantErr)
			}
			if err != nil && !strings.Contains(err.Error(), storeMetadataEnv) {
				t.Errorf("error %q must name the variable", err)
			}
		})
	}
}

func TestStoreMetadataFlagOverridesEnv(t *testing.T) {
	tests := []struct {
		name string
		args []string
		env  bool
		want bool
	}{
		{"default is off", nil, false, false},
		{"env on", nil, true, true},
		{"flag on", []string{"-store-metadata"}, false, true},
		{"flag off wins over env on", []string{"-store-metadata=false"}, true, false},
		{"flag on with env on", []string{"-store-metadata=true"}, true, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fs := flag.NewFlagSet("test", flag.ContinueOnError)
			fs.SetOutput(discard{})
			read := registerStoreFlag(fs, tc.env)
			if err := fs.Parse(tc.args); err != nil {
				t.Fatal(err)
			}
			if got := read(); got != tc.want {
				t.Errorf("store metadata = %v, want %v", got, tc.want)
			}
		})
	}
	fs := flag.NewFlagSet("test", flag.ContinueOnError)
	fs.SetOutput(discard{})
	registerStoreFlag(fs, false)
	if err := fs.Parse([]string{"-store-metadata=maybe"}); err == nil {
		t.Error("an invalid flag value must be a parse error")
	}
}

func TestCheckIndexName(t *testing.T) {
	for in, wantErr := range map[string]bool{"proj": false, "graphann-shared": false, sharedIndexName: true, sharedIndexName + "_u-claude": true} {
		err := checkIndexName(in)
		if (err != nil) != wantErr {
			t.Errorf("checkIndexName(%q) = %v, want error %v", in, err, wantErr)
		}
		if err != nil && !strings.Contains(err.Error(), "reserved for the shared memory") {
			t.Errorf("error %q must name the reason", err)
		}
	}
}
