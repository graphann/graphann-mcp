package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"log"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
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

// serveBounds keep the tests from waiting long when something is wrong. The answers that the tests
// time depend on no network and no sleep, so a bound of one second leaves room for a slow -race run.
const (
	answerBound   = time.Second
	callBound     = 5 * time.Second
	notYetBound   = 150 * time.Millisecond
	testBootstrap = 10 * time.Second
)

// syncBuffer is a log sink that a test can read while the server still logs.
type syncBuffer struct {
	b  strings.Builder
	mu sync.Mutex
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// captureSyncLog sends the log to a buffer that is safe to read during a test.
func captureSyncLog(t *testing.T) *syncBuffer {
	t.Helper()
	buf := &syncBuffer{}
	old := log.Writer()
	log.SetOutput(buf)
	t.Cleanup(func() { log.SetOutput(old) })
	return buf
}

// startedServer is a server that serve runs over an in-memory transport.
type startedServer struct {
	cs   *mcp.ClientSession
	mem  *Memory
	done chan error
	took time.Duration
}

// startServe runs serve for mem and connects a client. took is the time that initialize and
// tools/list needed.
func startServe(t *testing.T, mem *Memory, boot time.Duration) *startedServer {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	server := newServer(mem, counterNonce(), defaultRecallConfig())
	serverT, clientT := mcp.NewInMemoryTransports()
	done := make(chan error, 1)
	began := time.Now()
	go func() { done <- serve(ctx, server, serverT, mem, boot) }()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "0"}, nil).Connect(ctx, clientT, nil)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	tools, err := cs.ListTools(ctx, nil)
	if err != nil || len(tools.Tools) != len(allToolNames) {
		t.Fatalf("list tools: %v, %v", tools, err)
	}
	return &startedServer{cs: cs, mem: mem, done: done, took: time.Since(began)}
}

func (s *startedServer) call(t *testing.T, tool string, args map[string]any) (*mcp.CallToolResult, error) {
	t.Helper()
	return s.cs.CallTool(context.Background(), &mcp.CallToolParams{Name: tool, Arguments: args})
}

// stop ends the session and waits for serve, which waits for the bootstrap goroutine.
func (s *startedServer) stop(t *testing.T) {
	t.Helper()
	_ = s.cs.Close()
	select {
	case err := <-s.done:
		if err != nil {
			t.Logf("serve returned %v", err)
		}
	case <-time.After(callBound):
		t.Fatal("serve did not return after the client closed")
	}
}

func TestServerAnswersWhileTheBootstrapIsBlocked(t *testing.T) {
	logs := captureSyncLog(t)
	api := newGated()
	s := startServe(t, NewMemory(api, testTenant, testIndex), testBootstrap)
	if s.took > answerBound {
		t.Errorf("initialize and tools/list took %v, want under %v", s.took, answerBound)
	}
	type result struct {
		res *mcp.CallToolResult
		err error
	}
	got := make(chan result, 1)
	go func() {
		res, err := s.call(t, toolRecall, map[string]any{"query": "anything"})
		got <- result{res, err}
	}()
	select {
	case <-got:
		t.Fatal("a tool call returned while the backend was blocked")
	case <-time.After(notYetBound):
	}
	api.release()
	select {
	case r := <-got:
		if r.err != nil || r.res.IsError {
			t.Fatalf("tool call after the release: err=%v res=%+v", r.err, r.res)
		}
	case <-time.After(callBound):
		t.Fatal("the tool call did not finish after the release")
	}
	s.stop(t)
	if n := strings.Count(logs.String(), "bootstrap ok:"); n != 1 {
		t.Errorf("bootstrap ok lines = %d, want 1\n%s", n, logs.String())
	}
	if n := api.callCount("GetTenant"); n != 1 {
		t.Errorf("GetTenant calls = %d, want one bootstrap", n)
	}
}

func TestUnreachableBackend(t *testing.T) {
	logs := captureSyncLog(t)
	f := newFake()
	f.failTimes = 2 // the background bootstrap and the first tool call fail
	s := startServe(t, NewMemory(f, testTenant, testIndex), testBootstrap)
	if s.took > answerBound {
		t.Errorf("initialize and tools/list took %v, want under %v", s.took, answerBound)
	}
	// Wait for the background bootstrap, which takes the first failure.
	deadline := time.Now().Add(callBound)
	for !strings.Contains(logs.String(), "initial bootstrap failed") && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	res, err := s.call(t, toolRecall, map[string]any{"query": "anything"})
	if err != nil || !res.IsError || !strings.Contains(textOf(res), "bootstrap:") {
		t.Fatalf("first call: err=%v res=%+v, want a readable error result", err, res)
	}
	res, err = s.call(t, toolRecall, map[string]any{"query": "anything"})
	if err != nil || res.IsError {
		t.Fatalf("second call must try again and succeed: err=%v res=%+v", err, res)
	}
	s.stop(t)
	if n := strings.Count(logs.String(), "initial bootstrap failed"); n != 1 {
		t.Errorf("failure lines = %d, want 1\n%s", n, logs.String())
	}
	if strings.Contains(logs.String(), "bootstrap ok:") {
		t.Errorf("the failed background bootstrap must not log ok:\n%s", logs.String())
	}
}

func textOf(res *mcp.CallToolResult) string {
	var b strings.Builder
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			b.WriteString(tc.Text)
		}
	}
	return b.String()
}

func TestAReservedNameFoundByTheBootstrapFailsEveryToolCall(t *testing.T) {
	logs := captureSyncLog(t)
	f := newFake()
	mem := NewProjectMemory(f, testTenant, projectIndex{Slug: "proj-0123abcd", Legacy: sharedIndexName, Resolution: resGitRemote})
	s := startServe(t, mem, testBootstrap)
	for range 2 {
		res, err := s.call(t, toolRecall, map[string]any{"query": "anything"})
		if err != nil || !res.IsError || !strings.Contains(textOf(res), "reserved for the shared memory") {
			t.Fatalf("err=%v res=%+v, want the reserved-name error", err, res)
		}
	}
	s.stop(t)
	if !strings.Contains(logs.String(), "every tool call returns this error") {
		t.Errorf("the log must say that every call fails:\n%s", logs.String())
	}
	if len(f.tenants) != 0 {
		t.Error("a refused name must create nothing")
	}
}

func TestServeEndsPromptlyWhileTheBootstrapIsBlocked(t *testing.T) {
	logs := captureSyncLog(t)
	api := newGated()
	s := startServe(t, NewMemory(api, testTenant, testIndex), testBootstrap)
	began := time.Now()
	s.stop(t)
	if d := time.Since(began); d > 2*time.Second {
		t.Errorf("serve took %v to end", d)
	}
	if strings.Contains(logs.String(), "did not stop") {
		t.Errorf("the bootstrap goroutine did not end:\n%s", logs.String())
	}
	if n := strings.Count(logs.String(), "initial bootstrap failed"); n != 1 {
		t.Errorf("result lines = %d, want 1 (the cancelled bootstrap)\n%s", n, logs.String())
	}
}

func TestBootstrapTimeoutEndsTheBackgroundBootstrap(t *testing.T) {
	logs := captureSyncLog(t)
	api := newGated()
	s := startServe(t, NewMemory(api, testTenant, testIndex), 50*time.Millisecond)
	deadline := time.Now().Add(callBound)
	for !strings.Contains(logs.String(), "initial bootstrap failed") && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if !strings.Contains(logs.String(), "deadline exceeded") {
		t.Errorf("want the timeout in the log:\n%s", logs.String())
	}
	s.stop(t)
}

func TestNormalStartMakesOneBootstrap(t *testing.T) {
	logs := captureSyncLog(t)
	f := newFake()
	s := startServe(t, NewMemory(f, testTenant, testIndex), testBootstrap)
	if res, err := s.call(t, toolRecall, map[string]any{"query": "anything"}); err != nil || res.IsError {
		t.Fatalf("err=%v res=%+v", err, res)
	}
	s.stop(t)
	if f.callCount("GetTenant") != 1 || f.callCount("GetIndex") != 3 {
		t.Errorf("GetTenant = %d, GetIndex = %d, want 1 and 3: one bootstrap", f.callCount("GetTenant"), f.callCount("GetIndex"))
	}
	if !strings.Contains(logs.String(), "bootstrap ok: tenant=") {
		t.Errorf("the ok line keeps its text:\n%s", logs.String())
	}
}

// buildBinary builds the server into a temporary directory.
func buildBinary(t *testing.T) string {
	t.Helper()
	if testing.Short() {
		t.Skip("builds the binary")
	}
	bin := filepath.Join(t.TempDir(), "graphann-mcp")
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	return bin
}

func TestRefusalsWithoutNetworkStopTheStart(t *testing.T) {
	bin := buildBinary(t)
	cases := []struct {
		name string
		want string
		env  []string
		args []string
	}{
		{"invalid store format variable", "store format", []string{"GRAPHANN_STORE_METADATA=maybe"}, nil},
		{"invalid recall variable", "recall thresholds", []string{"GRAPHANN_RECALL_MIN_SCORE=high"}, nil},
		{"unknown flag value", "invalid value", nil, []string{"-recall-min-score=high"}},
		{"reserved explicit index", "reserved for the shared memory", nil, []string{"-index", sharedIndexName}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cmd := exec.Command(bin, c.args...)
			cmd.Env = append(os.Environ(), append([]string{"GRAPHANN_URL=http://127.0.0.1:9"}, c.env...)...)
			cmd.Stdin = strings.NewReader("")
			began := time.Now()
			out, err := cmd.CombinedOutput()
			var exit *exec.ExitError
			if !errors.As(err, &exit) {
				t.Fatalf("err = %v, want a non-zero exit\n%s", err, out)
			}
			if !strings.Contains(string(out), c.want) {
				t.Errorf("output lacks %q:\n%s", c.want, out)
			}
			if d := time.Since(began); d > 5*time.Second {
				t.Errorf("the refusal took %v: it must not wait for the network", d)
			}
		})
	}
}

func TestBinaryAnswersInitializeWithoutAReachableGraphANN(t *testing.T) {
	bin := buildBinary(t)
	cmd := exec.Command(bin)
	// Port 9 refuses the connection, so the client retries. The index is explicit so that no git runs.
	cmd.Env = append(os.Environ(), "GRAPHANN_URL=http://127.0.0.1:9", "GRAPHANN_INDEX=proj")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = stdin.Close(); _ = cmd.Wait() })
	line := make(chan string, 1)
	go func() {
		s, _ := bufio.NewReader(stdout).ReadString('\n')
		line <- s
	}()
	began := time.Now()
	const initialize = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"t","version":"0"}}}` + "\n"
	if _, err := stdin.Write([]byte(initialize)); err != nil {
		t.Fatal(err)
	}
	select {
	case s := <-line:
		if !strings.Contains(s, `"serverInfo"`) {
			t.Errorf("first line = %q, want the initialize answer", s)
		}
		if d := time.Since(began); d > 5*time.Second {
			t.Errorf("initialize took %v", d)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("no answer to initialize")
	}
}
