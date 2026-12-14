package main

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/pem"
	"errors"
	"flag"
	"io"
	"log"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	graphann "github.com/graphann/graphann-client-go"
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

// testKey is a recognisable value that must never appear in a log line, an error or a tool result.
// It is built from parts so that no scanner takes the source for a credential.
var testKey = "KEY" + "-" + "7f3a9c1e5b2d4086"

type fileData struct {
	err  error
	body string
}

func readerOf(files map[string]fileData) func(string) ([]byte, error) {
	return func(path string) ([]byte, error) {
		f, ok := files[path]
		if !ok {
			return nil, os.ErrNotExist
		}
		return []byte(f.body), f.err
	}
}

func TestAPIKeyFromEnv(t *testing.T) {
	files := map[string]fileData{
		"/k/key":     {body: "  " + testKey + "\n"},
		"/k/empty":   {body: " \n"},
		"/k/unreads": {err: errors.New("permission denied")},
	}
	tests := []struct {
		name    string
		env     map[string]string
		want    string
		wantErr bool
	}{
		{"none", nil, "", false},
		{"blank is none", map[string]string{apiKeyEnv: "   "}, "", false},
		{"key in the variable", map[string]string{apiKeyEnv: " " + testKey + " "}, testKey, false},
		{"key in a file, white space trimmed", map[string]string{apiKeyFileEnv: "/k/key"}, testKey, false},
		{"both set", map[string]string{apiKeyEnv: testKey, apiKeyFileEnv: "/k/key"}, "", true},
		{"missing file", map[string]string{apiKeyFileEnv: "/k/none"}, "", true},
		{"unreadable file", map[string]string{apiKeyFileEnv: "/k/unreads"}, "", true},
		{"empty file", map[string]string{apiKeyFileEnv: "/k/empty"}, "", true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := apiKeyFromEnv(func(k string) string { return tc.env[k] }, readerOf(files))
			if (err != nil) != tc.wantErr || got != tc.want {
				t.Fatalf("got (%q, %v), want (%q, wantErr %v)", got, err, tc.want, tc.wantErr)
			}
			if err != nil && strings.Contains(err.Error(), testKey) {
				t.Errorf("error %q shows the key", err)
			}
		})
	}
}

func TestTransportCheck(t *testing.T) {
	tests := []struct {
		name     string
		url      string
		key      bool
		wantWarn bool
		wantErr  bool
	}{
		{"https with a key", "https://graphann.example.com:38888", true, false, false},
		{"https without a key", "https://graphann.example.com", false, false, false},
		{"http with a key to a remote host", "http://10.0.1.21:38888", true, false, true},
		{"http with a key to a named remote host", "http://graphann.example.com", true, false, true},
		{"http with a key to 127.0.0.1", "http://127.0.0.1:38899", true, false, false},
		{"http with a key to another 127 address", "http://127.5.6.7:1", true, false, false},
		{"http with a key to localhost", "http://localhost:38888", true, false, false},
		{"http with a key to [::1]", "http://[::1]:38888", true, false, false},
		{"http with a key to a name that only starts with localhost", "http://localhost.evil.example", true, false, true},
		{"http without a key to a remote host", "http://10.0.1.21:38888", false, true, false},
		{"http without a key to loopback", "http://127.0.0.1:38899", false, false, false},
		{"not a URL", "://bad", false, false, true},
		{"another scheme", "ftp://example.com", false, false, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			warn, err := transportCheck(tc.url, tc.key)
			if (err != nil) != tc.wantErr || (warn != "") != tc.wantWarn {
				t.Fatalf("warning = %q, err = %v, want warn %v, err %v", warn, err, tc.wantWarn, tc.wantErr)
			}
			if tc.wantWarn && warn != plainHTTPWarning {
				t.Errorf("warning = %q, want the fixed line", warn)
			}
		})
	}
	t.Run("the error says why and does not echo user info", func(t *testing.T) {
		_, err := transportCheck("http://user:pw@example.com", true)
		if err == nil || !strings.Contains(err.Error(), "plain http") || strings.Contains(err.Error(), "pw") {
			t.Errorf("err = %v", err)
		}
	})
}

func TestPlainHTTPWarningText(t *testing.T) {
	const want = "warning: GRAPHANN_URL is plain http to a host that is not this machine: the data is not encrypted and no API key is used. Use https."
	if plainHTTPWarning != want || strings.Contains(plainHTTPWarning, "\n") {
		t.Errorf("plainHTTPWarning = %q", plainHTTPWarning)
	}
}

func fastRetry() graphann.RetryPolicy {
	p := graphann.DefaultRetryPolicy()
	p.MaxAttempts = 1
	return p
}

func TestKeyIsSentWithTheTenant(t *testing.T) {
	var mu sync.Mutex
	var seen []http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Header.Clone())
		mu.Unlock()
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(srv.Close)
	for _, tc := range []struct {
		name string
		key  string
		want bool
	}{{"with a key", testKey, true}, {"without a key", "", false}} {
		t.Run(tc.name, func(t *testing.T) {
			mu.Lock()
			seen = nil
			mu.Unlock()
			api, closer, _, err := buildAPI(clientSettings{URL: srv.URL, Tenant: "nvm-claude", APIKey: tc.key, Retry: fastRetry()})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = closer() }()
			_, _ = api.GetTenant(context.Background(), "t_nvm-claude")
			mu.Lock()
			defer mu.Unlock()
			if len(seen) == 0 {
				t.Fatal("the server saw no request")
			}
			h := seen[0]
			if tc.want && (h.Get("X-API-Key") != testKey || h.Get("X-Tenant-ID") != "t_nvm-claude") {
				t.Errorf("headers = %v, want the key and the server tenant id", h)
			}
			if !tc.want && (h.Get("X-API-Key") != "" || h.Get("X-Tenant-ID") != "") {
				t.Errorf("headers = %v, want no auth header without a key", h)
			}
		})
	}
}

func TestACertificateAuthorityFile(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"t_nvm-claude"}`)
	}))
	t.Cleanup(srv.Close)
	caPath := filepath.Join(t.TempDir(), "ca.pem")
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	if err := os.WriteFile(caPath, pemBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Run("with the CA the call works", func(t *testing.T) {
		api, closer, _, err := buildAPI(clientSettings{URL: srv.URL, Tenant: "nvm-claude", APIKey: testKey, CAFile: caPath, Retry: fastRetry()})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = closer() }()
		if tn, err := api.GetTenant(context.Background(), "t_nvm-claude"); err != nil || tn.ID != "t_nvm-claude" {
			t.Errorf("tenant = %+v, err = %v", tn, err)
		}
	})
	t.Run("without the CA the first call fails with a readable TLS error and no key", func(t *testing.T) {
		api, closer, _, err := buildAPI(clientSettings{URL: srv.URL, Tenant: "nvm-claude", APIKey: testKey, Retry: fastRetry()})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = closer() }()
		_, err = api.GetTenant(context.Background(), "t_nvm-claude")
		if err == nil || !strings.Contains(err.Error(), "certificate") {
			t.Fatalf("err = %v, want a certificate error", err)
		}
		if strings.Contains(err.Error(), testKey) {
			t.Errorf("error %q shows the key", err)
		}
	})
	t.Run("an invalid CA file is a start error", func(t *testing.T) {
		bad := filepath.Join(t.TempDir(), "bad.pem")
		if err := os.WriteFile(bad, []byte("not a certificate"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, _, _, err := buildAPI(clientSettings{URL: srv.URL, Tenant: "x", CAFile: bad}); err == nil {
			t.Error("want an error for a file without a certificate")
		}
		if _, _, _, err := buildAPI(clientSettings{URL: srv.URL, Tenant: "x", CAFile: filepath.Join(t.TempDir(), "none")}); err == nil {
			t.Error("want an error for a missing file")
		}
	})
	t.Run("the TLS floor is 1.2", func(t *testing.T) {
		cfg, err := tlsConfigFor("", os.ReadFile)
		if err != nil || cfg.MinVersion != tls.VersionTLS12 || cfg.InsecureSkipVerify {
			t.Errorf("config = %+v, err = %v", cfg, err)
		}
	})
}

func TestBuildAPIRefusesAKeyOverRemotePlainHTTP(t *testing.T) {
	_, _, _, err := buildAPI(clientSettings{URL: "http://10.0.1.21:38888", Tenant: "x", APIKey: testKey})
	if err == nil || strings.Contains(err.Error(), testKey) {
		t.Errorf("err = %v, want a refusal that does not show the key", err)
	}
}

func TestARefusedKeyGivesAClearError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusUnauthorized) }))
	t.Cleanup(srv.Close)
	api, closer, _, err := buildAPI(clientSettings{URL: srv.URL, Tenant: "nvm-claude", APIKey: testKey, Retry: fastRetry()})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = closer() }()
	done := make(chan error, 1)
	go func() {
		done <- NewMemory(api, "nvm-claude", "proj").Ensure(context.Background())
	}()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "must belong to") || !strings.Contains(err.Error(), "GRAPHANN_TENANT") {
			t.Fatalf("err = %v, want a hint about the tenant of the key", err)
		}
		if strings.Contains(err.Error(), testKey) {
			t.Errorf("error %q shows the key", err)
		}
	case <-time.After(callBound):
		t.Fatal("the first call hung")
	}
}

func TestTheKeyNeverShowsInLogsOrTools(t *testing.T) {
	logs := captureSyncLog(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusUnauthorized) }))
	t.Cleanup(srv.Close)
	api, closer, warn, err := buildAPI(clientSettings{URL: srv.URL, Tenant: "nvm-claude", APIKey: testKey, Retry: fastRetry()})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = closer() }()
	if warn != "" {
		log.Print(warn)
	}
	s := startServe(t, NewMemory(api, "nvm-claude", "proj"), testBootstrap)
	var texts []string
	for range 2 {
		res, err := s.call(t, toolRecall, map[string]any{"query": "anything"})
		if err != nil || !res.IsError {
			t.Fatalf("err = %v, res = %+v, want an error result", err, res)
		}
		texts = append(texts, textOf(res))
	}
	s.stop(t)
	all := logs.String() + strings.Join(texts, "\n")
	if strings.Contains(all, testKey) {
		t.Errorf("the key shows in a log line or a tool result:\n%s", all)
	}
	if !strings.Contains(logs.String(), "initial bootstrap failed") {
		t.Errorf("the failing bootstrap must be logged, so the test sees it:\n%s", logs.String())
	}
}

func TestVersionAndHelpNeverShowTheKey(t *testing.T) {
	bin := buildBinary(t)
	for _, args := range [][]string{{"-version"}, {"-h"}} {
		cmd := exec.Command(bin, args...)
		cmd.Env = append(os.Environ(), apiKeyEnv+"="+testKey)
		out, _ := cmd.CombinedOutput()
		if strings.Contains(string(out), testKey) {
			t.Errorf("%v shows the key:\n%s", args, out)
		}
	}
}

func TestStartRefusalsOfTheTransport(t *testing.T) {
	bin := buildBinary(t)
	keyFile := filepath.Join(t.TempDir(), "key")
	if err := os.WriteFile(keyFile, []byte(testKey+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name string
		want string
		env  []string
	}{
		{"a key over remote plain http", "plain http", []string{"GRAPHANN_URL=http://10.0.1.21:38888", apiKeyEnv + "=" + testKey}},
		{"the key variable and the key file", apiKeyFileEnv, []string{apiKeyEnv + "=" + testKey, apiKeyFileEnv + "=" + keyFile}},
		{"an unreadable key file", apiKeyFileEnv, []string{apiKeyFileEnv + "=/nonexistent/key"}},
		{"a bad CA file", caFileEnv, []string{"GRAPHANN_URL=https://127.0.0.1:9", caFileEnv + "=/nonexistent/ca.pem"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cmd := exec.Command(bin)
			cmd.Env = append(os.Environ(), c.env...)
			cmd.Stdin = strings.NewReader("")
			out, err := cmd.CombinedOutput()
			var exit *exec.ExitError
			if !errors.As(err, &exit) {
				t.Fatalf("err = %v, want a non-zero exit\n%s", err, out)
			}
			if !strings.Contains(string(out), c.want) || strings.Contains(string(out), testKey) {
				t.Errorf("output must name %q and not show the key:\n%s", c.want, out)
			}
		})
	}
	t.Run("plain http without a key warns once and starts", func(t *testing.T) {
		cmd := exec.Command(bin)
		cmd.Env = append(os.Environ(), "GRAPHANN_URL=http://10.255.255.1:1", "GRAPHANN_INDEX=proj")
		stdin, _ := cmd.StdinPipe()
		var stderr syncBuffer
		cmd.Stderr = &stderr
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		time.Sleep(500 * time.Millisecond)
		_ = stdin.Close()
		_ = cmd.Wait()
		if n := strings.Count(stderr.String(), plainHTTPWarning); n != 1 {
			t.Errorf("warning lines = %d, want 1\n%s", n, stderr.String())
		}
	})
}
