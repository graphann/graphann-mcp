package main

import (
	"bufio"
	"context"
	"encoding/json"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	graphann "github.com/graphann/graphann-client-go"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"golang.org/x/time/rate"
)

// tenantedAPI is one GraphANN that all users of a test share. Like the server, it gives each index its
// own documents and refuses a tenant that does not own the index.
type tenantedAPI struct{ *fakeAPI }

func (a tenantedAPI) CreateIndex(ctx context.Context, tn string, r graphann.CreateIndexRequest) (*graphann.Index, error) {
	ix, err := a.fakeAPI.CreateIndex(ctx, tn, r)
	if err == nil {
		a.own(ix.ID)
	}
	return ix, err
}

func (a tenantedAPI) owns(tn, ix string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.indexes[ix] != tn {
		return graphann.ErrForbidden
	}
	return nil
}

func (a tenantedAPI) Search(ctx context.Context, tn, ix string, r graphann.SearchRequest) (*graphann.SearchResponse, error) {
	if err := a.owns(tn, ix); err != nil {
		return nil, err
	}
	return a.fakeAPI.Search(ctx, tn, ix, r)
}

func (a tenantedAPI) AddDocuments(ctx context.Context, tn, ix string, r graphann.AddDocumentsRequest) (*graphann.AddDocumentsResponse, error) {
	if err := a.owns(tn, ix); err != nil {
		return nil, err
	}
	return a.fakeAPI.AddDocuments(ctx, tn, ix, r)
}

func (a tenantedAPI) GetDocument(ctx context.Context, tn, ix string, id int) (*graphann.DocumentResponse, error) {
	if err := a.owns(tn, ix); err != nil {
		return nil, err
	}
	return a.fakeAPI.GetDocument(ctx, tn, ix, id)
}

const (
	aliceTenant = "alice"
	bobTenant   = "bob"
)

// testCredentials gives alice two indexes and bob one. Alice and bob use the same index name.
func testCredentials() credentialsFile {
	return credentialsFile{Users: []remoteUser{
		{Tenant: aliceTenant, Credentials: []remoteCredential{
			{TokenSHA256: hashOf(aliceToken), Index: "notes"}, {TokenSHA256: hashOf(aliceOtherToken), Index: "other"}, {TokenSHA256: hashOf(shortToken), Index: "notes"},
		}},
		{Tenant: bobTenant, Credentials: []remoteCredential{{TokenSHA256: hashOf(bobToken), Index: "notes"}}},
	}}
}

// startRemote serves the remote handler over TLS on a real port.
func startRemote(t *testing.T, api graphAPI, lim remoteLimits, origins ...string) *httptest.Server {
	t.Helper()
	ring, err := buildKeyring(testCredentials(), lim, func(remoteUser) (graphAPI, error) { return api, nil },
		func(api graphAPI, tenant, index string) *mcp.Server {
			mem := NewProjectMemory(api, tenant, projectIndex{Slug: index}).WithMetadataMode(true)
			return newServer(mem, randomNonce, defaultRecallConfig())
		})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewTLSServer(newRemoteHandler(ring, origins, lim, false))
	// A request that never ends must fail its test, not hang it.
	srv.Client().Timeout = callBound
	t.Cleanup(srv.Close)
	return srv
}

// headerTransport adds fixed headers to every request.
type headerTransport struct {
	base http.RoundTripper
	h    http.Header
}

func (h headerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	for k, v := range h.h {
		r.Header[k] = v
	}
	return h.base.RoundTrip(r)
}

func bearer(token string) http.Header { return http.Header{"Authorization": {"Bearer " + token}} }

// dialRemote connects an MCP client over HTTPS with the given headers.
func dialRemote(base string, client *http.Client, h http.Header, protocolVersion string) (*mcp.ClientSession, error) {
	hc := &http.Client{Transport: headerTransport{base: client.Transport, h: h}}
	return mcp.NewClient(&mcp.Implementation{Name: "hosted-agent", Version: "0"}, nil).Connect(context.Background(),
		&mcp.StreamableClientTransport{Endpoint: base + mcpPath, HTTPClient: hc}, &mcp.ClientSessionOptions{ProtocolVersion: protocolVersion})
}

func mustDial(t *testing.T, srv *httptest.Server, h http.Header, protocolVersion string) *harness {
	t.Helper()
	cs, err := dialRemote(srv.URL, srv.Client(), h, protocolVersion)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	return &harness{cs: cs}
}

func TestRemoteServesTheSevenTools(t *testing.T) {
	for _, version := range []string{"2025-06-18", "2025-11-25", "2026-07-28"} {
		t.Run(version, func(t *testing.T) {
			api := tenantedAPI{newFake()}
			h := mustDial(t, startRemote(t, api, defaultRemoteLimits()), bearer(aliceToken), version)
			if got := h.cs.InitializeResult().ProtocolVersion; got != version {
				t.Errorf("version = %q", got)
			}
			checkToolList(t, listTools(t, h.cs))
			const fact = "Billing uses Postgres sixteen"
			steps := []struct {
				tool string
				want string
				args map[string]any
			}{
				{toolStore, "Stored memory", map[string]any{"text": fact, "kind": "decision"}},
				{toolSearch, fact, map[string]any{"query": fact}},
				{toolRecall, fact, map[string]any{"query": fact, "filter": map[string]any{"kind": []string{"decision"}}, "max_tokens": 100}},
				{toolListRecent, fact, nil},
				{toolGet, fact, map[string]any{"id": 0}},
				{toolRelated, "nothing related", map[string]any{"id": 0}},
				{toolForget, "Forgot memory #0", map[string]any{"id": 0}},
			}
			for _, s := range steps {
				if got := toolText(t, h, s.tool, s.args); !strings.Contains(got, s.want) {
					t.Errorf("%s = %q, want %q", s.tool, got, s.want)
				}
			}
			if !api.tenants["t_"+aliceTenant] || len(api.tenants) != 1 {
				t.Errorf("tenants = %v, want only that of the credential", api.tenants)
			}
		})
	}
}

// post sends one raw request to the endpoint and returns the status, the headers and the body.
func post(t *testing.T, srv *httptest.Server, path string, h http.Header, body string) (int, http.Header, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, srv.URL+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	for k, v := range h {
		req.Header[k] = v
	}
	res, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	b, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	return res.StatusCode, res.Header, string(b)
}

const recentCall = `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"memory_list_recent","arguments":{}}}`

func TestRemoteRefusesARequestWithoutAValidCredential(t *testing.T) {
	cases := []struct {
		name   string
		header http.Header
		path   string
		want   int
	}{
		{"valid", bearer(aliceToken), mcpPath, http.StatusOK},
		{"none", nil, mcpPath, http.StatusUnauthorized},
		{"wrong", bearer(strings.Repeat("w", 40)), mcpPath, http.StatusUnauthorized},
		{"one character short", bearer(aliceToken[1:]), mcpPath, http.StatusUnauthorized},
		{"the hash of a token", bearer(hashOf(aliceToken)), mcpPath, http.StatusUnauthorized},
		{"listed but too short", bearer(shortToken), mcpPath, http.StatusUnauthorized},
		{"basic", http.Header{"Authorization": {"Basic " + aliceToken}}, mcpPath, http.StatusUnauthorized},
		{"two headers", http.Header{"Authorization": {"Bearer " + aliceToken, "Bearer " + bobToken}}, mcpPath, http.StatusUnauthorized},
		{"token in the query", nil, mcpPath + "?access_token=" + aliceToken, http.StatusUnauthorized},
		{"token in another header", http.Header{"X-Api-Key": {aliceToken}}, mcpPath, http.StatusUnauthorized},
		{"tenant header only", http.Header{"X-Tenant-Id": {"t_alice"}}, mcpPath, http.StatusUnauthorized},
		{"other path", bearer(aliceToken), "/", http.StatusNotFound},
	}
	logs := captureSyncLog(t)
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			api := tenantedAPI{newFake()}
			status, h, body := post(t, startRemote(t, api, defaultRemoteLimits()), c.path, c.header, recentCall)
			if status != c.want {
				t.Fatalf("status = %d, want %d: %s", status, c.want, body)
			}
			if c.want == http.StatusUnauthorized && !strings.HasPrefix(h.Get("WWW-Authenticate"), "Bearer ") {
				t.Errorf("WWW-Authenticate = %q", h.Get("WWW-Authenticate"))
			}
			if n := api.callCount("GetTenant"); c.want != http.StatusOK && n != 0 {
				t.Errorf("a refused request reached GraphANN %d times", n)
			}
			if strings.Contains(body, aliceToken) || strings.Contains(body, hashOf(aliceToken)) {
				t.Errorf("the reply shows a secret: %s", body)
			}
		})
	}
	for _, secret := range []string{aliceToken, bobToken, shortToken, hashOf(aliceToken), hashOf(bobToken)} {
		if strings.Contains(logs.String(), secret) {
			t.Errorf("the log shows a secret:\n%s", logs)
		}
	}
	if !strings.Contains(logs.String(), "without a valid credential") {
		t.Error("the log has no line about a refusal")
	}
}

// TestRemoteSeparatesTenants stores through one user and reads through others, on one GraphANN.
func TestRemoteSeparatesTenants(t *testing.T) {
	const secret, common = "Alice plans the zebra launch", "Alice always writes zebra tests"
	reads := []struct {
		tool string
		args map[string]any
	}{
		{toolSearch, map[string]any{"query": "zebra", "scope": "all"}},
		{toolSearch, map[string]any{"query": secret}},
		{toolRecall, map[string]any{"query": secret}},
		{toolListRecent, map[string]any{}},
		{toolGet, map[string]any{"id": 0}},
		{toolGet, map[string]any{"id": 0, "scope": "shared"}},
		{toolRelated, map[string]any{"id": 0}},
		{toolForget, map[string]any{"query": "zebra"}},
		{toolForget, map[string]any{"id": 0}},
		{toolForget, map[string]any{"id": 0, "scope": "shared"}},
	}
	claim := func(token string) http.Header {
		h := bearer(token)
		h["X-Tenant-Id"], h["X-Tenant"], h["Mcp-Session-Id"] = []string{"t_alice"}, []string{"alice"}, []string{"alice"}
		return h
	}
	cases := []struct {
		name       string
		header     http.Header
		seesShared bool
	}{
		{"another tenant", bearer(bobToken), false},
		{"another tenant that claims to be alice", claim(bobToken), false},
		{"another index of the same tenant", bearer(aliceOtherToken), true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			api := tenantedAPI{newFake()}
			srv := startRemote(t, api, defaultRemoteLimits())
			alice := mustDial(t, srv, bearer(aliceToken), "")
			toolText(t, alice, toolStore, map[string]any{"text": secret})
			toolText(t, alice, toolStore, map[string]any{"text": common, "scope": "shared"})
			other := mustDial(t, srv, c.header, "")
			sawShared := false
			for _, r := range reads {
				if c.seesShared && r.tool == toolForget {
					continue // the same user can delete the shared memory
				}
				res, err := other.call(t, r.tool, r.args)
				if err != nil {
					t.Fatalf("%s: %v", r.tool, err)
				}
				got := resultText(t, res)
				// The reply repeats the query, so only text inside a data block counts.
				_, block, _ := strings.Cut(got, "<memory-data-")
				if strings.Contains(block, secret) {
					t.Errorf("%s %v shows a memory of another index: %s", r.tool, r.args, got)
				}
				sawShared = sawShared || strings.Contains(block, common)
			}
			if sawShared != c.seesShared {
				t.Errorf("saw the shared memory of alice: %v, want %v", sawShared, c.seesShared)
			}
			if got := toolText(t, alice, toolGet, map[string]any{"id": 0}); !strings.Contains(got, secret) {
				t.Errorf("alice lost the memory: %s", got)
			}
			if got := toolText(t, alice, toolGet, map[string]any{"id": 0, "scope": "shared"}); !strings.Contains(got, common) {
				t.Errorf("alice lost the shared memory: %s", got)
			}
		})
	}
}

func TestRemoteRefusesATenantArgument(t *testing.T) {
	h := mustDial(t, startRemote(t, tenantedAPI{newFake()}, defaultRemoteLimits()), bearer(bobToken), "")
	for _, arg := range []string{"tenant", "tenant_id", "index"} {
		res, err := h.call(t, toolSearch, map[string]any{"query": "x", arg: aliceTenant})
		if err == nil && !res.IsError {
			t.Errorf("the argument %q was accepted", arg)
		}
	}
}

func TestEachTenantGetsItsOwnClient(t *testing.T) {
	var asked []string
	ring, err := buildKeyring(testCredentials(), defaultRemoteLimits(),
		func(u remoteUser) (graphAPI, error) { asked = append(asked, u.Tenant); return newFake(), nil },
		func(graphAPI, string, string) *mcp.Server { return mcp.NewServer(&mcp.Implementation{Name: "x"}, nil) })
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(asked, []string{aliceTenant, bobTenant}) {
		t.Errorf("clients were made for %v", asked)
	}
	a, a2, b := ring.lookup(aliceToken), ring.lookup(aliceOtherToken), ring.lookup(bobToken)
	if a.usage != a2.usage || a.usage == b.usage {
		t.Error("the limits must follow the tenant, not the credential")
	}
	if a.server == a2.server || a.server == b.server {
		t.Error("two indexes share one MCP server")
	}
	_, err = buildKeyring(testCredentials(), defaultRemoteLimits(), func(remoteUser) (graphAPI, error) { return nil, errBackend }, nil)
	if !errors.Is(err, errBackend) {
		t.Errorf("err = %v, want that of the client", err)
	}
}

func TestRemoteChecksTheOrigin(t *testing.T) {
	const ok = "https://app.example.com"
	cases := []struct {
		name    string
		origins []string
		want    int
	}{
		{"no origin", nil, http.StatusOK},
		{"allowed", []string{ok}, http.StatusOK},
		{"allowed in another case", []string{"https://APP.example.com"}, http.StatusOK},
		{"other host", []string{"https://evil.example.com"}, http.StatusForbidden},
		{"other scheme", []string{"http://app.example.com"}, http.StatusForbidden},
		{"other port", []string{ok + ":8443"}, http.StatusForbidden},
		{"suffix", []string{ok + ".evil.com"}, http.StatusForbidden},
		{"null", []string{"null"}, http.StatusForbidden},
		{"empty", []string{""}, http.StatusForbidden},
		{"allowed and not allowed", []string{ok, "https://evil.example.com"}, http.StatusForbidden},
	}
	srv := startRemote(t, tenantedAPI{newFake()}, defaultRemoteLimits(), ok)
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := bearer(aliceToken)
			if c.origins != nil {
				h["Origin"] = c.origins
			}
			if status, _, body := post(t, srv, mcpPath, h, recentCall); status != c.want {
				t.Errorf("status = %d, want %d: %s", status, c.want, body)
			}
		})
	}
	h := bearer(aliceToken)
	h["Origin"] = []string{"https://" + strings.TrimPrefix(srv.URL, "https://")}
	if status, _, _ := post(t, startRemote(t, tenantedAPI{newFake()}, defaultRemoteLimits()), mcpPath, h, recentCall); status != http.StatusForbidden {
		t.Errorf("status = %d: with no list, every origin must be refused", status)
	}
}

func TestLoopbackListenerRefusesAForeignHost(t *testing.T) {
	for _, c := range []struct {
		behindProxy bool
		want        int
	}{{false, http.StatusForbidden}, {true, http.StatusOK}} {
		ring, err := buildKeyring(testCredentials(), defaultRemoteLimits(), func(remoteUser) (graphAPI, error) { return newFake(), nil },
			func(api graphAPI, tenant, index string) *mcp.Server {
				return newServer(NewMemory(api, tenant, index), randomNonce, defaultRecallConfig())
			})
		if err != nil {
			t.Fatal(err)
		}
		srv := httptest.NewServer(newRemoteHandler(ring, nil, defaultRemoteLimits(), c.behindProxy))
		req, err := http.NewRequest(http.MethodPost, srv.URL+mcpPath, strings.NewReader(recentCall))
		if err != nil {
			t.Fatal(err)
		}
		req.Host = "mcp.example.com"
		req.Header = bearer(aliceToken)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		res, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		srv.Close()
		if res.StatusCode != c.want {
			t.Errorf("behindProxy=%v: status = %d, want %d", c.behindProxy, res.StatusCode, c.want)
		}
	}
}

func TestRemoteBoundsTheBody(t *testing.T) {
	lim := defaultRemoteLimits()
	lim.body = 2048
	srv := startRemote(t, tenantedAPI{newFake()}, lim)
	call := func(n int) string {
		return `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"memory_search","arguments":{"query":"` + strings.Repeat("q", n) + `"}}}`
	}
	for _, c := range []struct{ n, want int }{{1000, http.StatusOK}, {4000, http.StatusRequestEntityTooLarge}} {
		if status, _, body := post(t, srv, mcpPath, bearer(aliceToken), call(c.n)); status != c.want {
			t.Errorf("%d bytes: status = %d, want %d: %s", c.n, status, c.want, body)
		}
	}
}

func TestRemoteBoundsTheRateOfEachTenant(t *testing.T) {
	lim := defaultRemoteLimits()
	lim.perUserRate, lim.perUserBurst = rate.Every(time.Hour), 2
	srv := startRemote(t, tenantedAPI{newFake()}, lim)
	steps := []struct {
		name, token string
		want        int
	}{
		{"first", aliceToken, http.StatusOK},
		{"second, on another index", aliceOtherToken, http.StatusOK},
		{"third", aliceToken, http.StatusTooManyRequests},
		{"a new credential does not help", aliceOtherToken, http.StatusTooManyRequests},
		{"another tenant", bobToken, http.StatusOK},
	}
	for _, s := range steps {
		status, h, _ := post(t, srv, mcpPath, bearer(s.token), recentCall)
		if status != s.want {
			t.Errorf("%s: status = %d, want %d", s.name, status, s.want)
		}
		if s.want == http.StatusTooManyRequests && h.Get("Retry-After") == "" {
			t.Errorf("%s: no Retry-After", s.name)
		}
	}
}

func TestRemoteBoundsTheRequestsInProgress(t *testing.T) {
	cases := []struct {
		name           string
		perUser, total int
		same, other    int // status of a second request of the same and of another tenant
	}{
		{"for each tenant", 1, 2, http.StatusTooManyRequests, http.StatusOK},
		{"in total", 2, 1, http.StatusServiceUnavailable, http.StatusServiceUnavailable},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			lim := defaultRemoteLimits()
			lim.perUser, lim.total = c.perUser, c.total
			entered, release := make(chan struct{}), make(chan struct{})
			var once sync.Once
			api := newFake()
			ring, err := buildKeyring(testCredentials(), lim, func(remoteUser) (graphAPI, error) { return api, nil },
				func(graphAPI, string, string) *mcp.Server { return mcp.NewServer(&mcp.Implementation{Name: "x"}, nil) })
			if err != nil {
				t.Fatal(err)
			}
			h := authenticate(ring, limitUse(lim.total, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
				first := false
				once.Do(func() { first = true })
				if first {
					close(entered)
					<-release
				}
			})))
			do := func(token string) int {
				r := httptest.NewRequest(http.MethodPost, mcpPath, nil)
				r.Header = bearer(token)
				w := httptest.NewRecorder()
				h.ServeHTTP(w, r)
				return w.Code
			}
			done := make(chan int, 1)
			go func() { done <- do(aliceToken) }()
			<-entered
			if got := do(aliceOtherToken); got != c.same {
				t.Errorf("same tenant: %d, want %d", got, c.same)
			}
			if got := do(bobToken); got != c.other {
				t.Errorf("other tenant: %d, want %d", got, c.other)
			}
			close(release)
			<-done
			if got := do(aliceToken); got != http.StatusOK {
				t.Errorf("after the first request ended: %d", got)
			}
		})
	}
}

func TestRemoteEndsALongRequest(t *testing.T) {
	const listen = `{"jsonrpc":"2.0","id":1,"method":"subscriptions/listen","params":{"notifications":{"toolsListChanged":true},"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientInfo":{"name":"t","version":"0"},"io.modelcontextprotocol/clientCapabilities":{}}}}`
	modern := bearer(aliceToken)
	modern["Mcp-Protocol-Version"], modern["Mcp-Method"] = []string{"2026-07-28"}, []string{"subscriptions/listen"}
	cases := []struct {
		name, body, want string
		header           http.Header
	}{
		{"a tool call that waits for GraphANN", recentCall, "deadline exceeded", bearer(aliceToken)},
		{"a subscription stream", listen, "acknowledged", modern},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			gated := newGated()
			lim := defaultRemoteLimits()
			lim.call = 200 * time.Millisecond
			srv := startRemote(t, gated, lim)
			t.Cleanup(gated.release) // it runs before the server closes, which waits for its requests
			began := time.Now()
			status, _, body := post(t, srv, mcpPath, c.header, c.body)
			if status != http.StatusOK || !strings.Contains(body, c.want) {
				t.Errorf("status = %d, body = %q, want %q", status, body, c.want)
			}
			if d := time.Since(began); d < lim.call || d > callBound {
				t.Errorf("the request took %v, want about %v", d, lim.call)
			}
		})
	}
}

func TestRemoteSettingsCheck(t *testing.T) {
	const loop, open = "127.0.0.1:8080", "0.0.0.0:8080"
	cases := []struct {
		name string
		err  string
		s    remoteSettings
		n    int
	}{
		{name: "loopback", s: remoteSettings{Addr: loop, Credentials: "c"}},
		{name: "localhost", s: remoteSettings{Addr: "localhost:1", Credentials: "c"}},
		{name: "IPv6 loopback", s: remoteSettings{Addr: "[::1]:1", Credentials: "c"}},
		{name: "open with TLS", s: remoteSettings{Addr: open, Credentials: "c", CertFile: "a", KeyFile: "b"}},
		{name: "open behind a proxy", s: remoteSettings{Addr: open, Credentials: "c", BehindProxy: true}},
		{name: "origins", s: remoteSettings{Addr: loop, Credentials: "c", Origins: "https://a.example, http://localhost:3000,"}, n: 2},

		{name: "open", s: remoteSettings{Addr: open, Credentials: "c"}, err: "clear text"},
		{name: "every address", s: remoteSettings{Addr: ":8080", Credentials: "c"}, err: "clear text"},
		{name: "IPv6 every address", s: remoteSettings{Addr: "[::]:8080", Credentials: "c"}, err: "clear text"},
		{name: "host name", s: remoteSettings{Addr: "localhost.example.com:1", Credentials: "c"}, err: "clear text"},
		{name: "no port", s: remoteSettings{Addr: "127.0.0.1", Credentials: "c"}, err: "host:port"},
		{name: "no credentials", s: remoteSettings{Addr: loop}, err: "-http-credentials"},
		{name: "certificate without a key", s: remoteSettings{Addr: open, Credentials: "c", CertFile: "a"}, err: "go together"},
		{name: "key without a certificate", s: remoteSettings{Addr: loop, Credentials: "c", KeyFile: "a"}, err: "go together"},
		{name: "wildcard origin", s: remoteSettings{Addr: loop, Credentials: "c", Origins: "*"}, err: "allowed-origins"},
		{name: "null origin", s: remoteSettings{Addr: loop, Credentials: "c", Origins: "null"}, err: "allowed-origins"},
		{name: "origin with a path", s: remoteSettings{Addr: loop, Credentials: "c", Origins: "https://a.example/x"}, err: "allowed-origins"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			origins, err := c.s.check()
			if c.err == "" && (err != nil || len(origins) != c.n) {
				t.Errorf("origins = %v, err = %v", origins, err)
			}
			if c.err != "" && (err == nil || !strings.Contains(err.Error(), c.err)) {
				t.Errorf("err = %v, want %q", err, c.err)
			}
		})
	}
}

func TestRemoteFlags(t *testing.T) {
	cases := []struct {
		name string
		env  map[string]string
		args []string
		want remoteSettings
		err  bool
	}{
		{name: "off by default"},
		{name: "environment", env: map[string]string{httpAddrEnv: " a:1 ", httpCredentialsEnv: "c", httpProxyEnv: "1"}, want: remoteSettings{Addr: "a:1", Credentials: "c", BehindProxy: true}},
		{name: "a flag wins", env: map[string]string{httpAddrEnv: "a:1", httpProxyEnv: "true"}, args: []string{"-http", "b:2", "-http-behind-tls-proxy=false"}, want: remoteSettings{Addr: "b:2"}},
		{name: "a bad proxy value", env: map[string]string{httpProxyEnv: "maybe"}, err: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			fs := flag.NewFlagSet("t", flag.ContinueOnError)
			read, err := registerRemoteFlags(fs, func(k string) string { return c.env[k] })
			if (err != nil) != c.err {
				t.Fatalf("err = %v", err)
			}
			if err != nil {
				return
			}
			if err := fs.Parse(c.args); err != nil {
				t.Fatal(err)
			}
			if got := read(); got != c.want {
				t.Errorf("got %+v, want %+v", got, c.want)
			}
		})
	}
}

func TestSingleUserSettingsAreRefused(t *testing.T) {
	for _, c := range []struct{ env, flag, want string }{
		{"", "", ""}, {apiKeyEnv, "", apiKeyEnv}, {apiKeyFileEnv, "", apiKeyFileEnv}, {"GRAPHANN_TENANT", "", "GRAPHANN_TENANT"},
		{"GRAPHANN_INDEX", "", "GRAPHANN_INDEX"}, {"", "tenant", "-tenant"}, {"", "index", "-index"},
	} {
		fs := flag.NewFlagSet("t", flag.ContinueOnError)
		fs.String("tenant", "", "")
		fs.String("index", "", "")
		if c.flag != "" {
			if err := fs.Set(c.flag, "x"); err != nil {
				t.Fatal(err)
			}
		}
		err := singleUserSettings(func(k string) string {
			if k == c.env {
				return testKey
			}
			return ""
		}, fs)
		if (err != nil) != (c.want != "") || (err != nil && (!strings.Contains(err.Error(), c.want) || strings.Contains(err.Error(), testKey))) {
			t.Errorf("%+v: err = %v", c, err)
		}
	}
}

// writeRemoteFiles writes a credentials file for one user with a GraphANN key, and a TLS key pair.
func writeRemoteFiles(t *testing.T) (creds, cert, key string, client *http.Client) {
	t.Helper()
	dir := t.TempDir()
	write := func(name string, b []byte) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, b, 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	srv := httptest.NewUnstartedServer(nil)
	srv.StartTLS()
	pair, hc := srv.TLS.Certificates[0], srv.Client()
	srv.Close()
	der, err := marshalKey(pair.PrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	cert = write("cert.pem", pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: pair.Certificate[0]}))
	key = write("key.pem", pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
	f := testCredentials()
	f.Users[0].APIKeyFile = write("api-key", []byte(testKey+"\n"))
	raw, err := json.Marshal(f)
	if err != nil {
		t.Fatal(err)
	}
	return write("credentials.json", raw), cert, key, hc
}

// TestBinaryServesHTTPS runs the built binary as an operator does: TLS, a credentials file, and a
// GraphANN that checks the key and the tenant of each request.
func TestBinaryServesHTTPS(t *testing.T) {
	bin := buildBinary(t)
	creds, cert, key, client := writeRemoteFiles(t)
	var mu sync.Mutex
	seen := map[string]bool{}
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen[r.Header.Get("X-Tenant-ID")+" "+r.Header.Get("X-API-Key")+" "+r.URL.Path] = true
		mu.Unlock()
		w.WriteHeader(http.StatusForbidden)
	}))
	t.Cleanup(backend.Close)
	cmd := exec.Command(bin, "-http", "127.0.0.1:0", "-http-credentials", creds, "-http-tls-cert", cert, "-http-tls-key", key)
	cmd.Env = append(os.Environ(), "GRAPHANN_URL="+backend.URL)
	stderr, err := cmd.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	kill := time.AfterFunc(20*time.Second, func() { _ = cmd.Process.Kill() })
	defer kill.Stop()
	logs := &syncBuffer{}
	addr, drained := make(chan string, 1), make(chan struct{})
	go func() {
		defer close(drained)
		re := regexp.MustCompile(`serving /mcp on (\S+) tls=true`)
		sc := bufio.NewScanner(stderr)
		for sc.Scan() {
			_, _ = logs.Write([]byte(sc.Text() + "\n"))
			if m := re.FindStringSubmatch(sc.Text()); m != nil {
				addr <- m[1]
			}
		}
	}()
	var base string
	select {
	case a := <-addr:
		base = "https://" + a
	case <-drained:
		t.Fatalf("the server stopped:\n%s", logs)
	}

	if _, err := dialRemote(base, client, nil, ""); err == nil {
		t.Error("a client without a credential connected")
	}
	cs, err := dialRemote(base, client, bearer(aliceToken), "")
	if err != nil {
		t.Fatalf("connect: %v\n%s", err, logs)
	}
	checkToolList(t, listTools(t, cs))
	res, err := (&harness{cs: cs}).call(t, toolListRecent, nil)
	if err != nil || !res.IsError {
		t.Errorf("res = %+v, err = %v, want the refusal of GraphANN", res, err)
	}
	_ = cs.Close()
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	<-drained
	if err := cmd.Wait(); err != nil {
		t.Errorf("the server did not stop cleanly: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if want := fmt.Sprintf("t_%s %s /v1/tenants/t_%s", aliceTenant, testKey, aliceTenant); len(seen) != 1 || !seen[want] {
		t.Errorf("GraphANN saw %v, want only %q", seen, want)
	}
	for _, secret := range []string{aliceToken, bobToken, testKey, hashOf(aliceToken)} {
		if strings.Contains(logs.String(), secret) {
			t.Errorf("the log shows a secret:\n%s", logs)
		}
	}
}

func TestBinaryRefusesAnUnsafeHTTPStart(t *testing.T) {
	bin := buildBinary(t)
	creds, _, _, _ := writeRemoteFiles(t)
	missing := filepath.Join(t.TempDir(), "missing")
	cases := []struct {
		name, want string
		args, env  []string
	}{
		{"open address without TLS", "clear text", []string{"-http", "0.0.0.0:0", "-http-credentials", creds}, nil},
		{"no credentials", "-http-credentials", []string{"-http", "127.0.0.1:0"}, nil},
		{"no credentials file", "credentials file", []string{"-http", "127.0.0.1:0", "-http-credentials", missing}, nil},
		{"key of one user", apiKeyEnv, []string{"-http", "127.0.0.1:0", "-http-credentials", creds}, []string{apiKeyEnv + "=" + testKey}},
		{"GraphANN keys over plain http", "clear text", []string{"-http", "127.0.0.1:0", "-http-credentials", creds}, []string{"GRAPHANN_URL=http://192.0.2.1"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), callBound)
			defer cancel()
			cmd := exec.CommandContext(ctx, bin, c.args...)
			cmd.Env = append(append(os.Environ(), "GRAPHANN_URL=http://127.0.0.1:9"), c.env...)
			out, err := cmd.CombinedOutput()
			if err == nil || ctx.Err() != nil || !strings.Contains(string(out), c.want) {
				t.Errorf("err = %v, output = %q, want %q", err, out, c.want)
			}
			if strings.Contains(string(out), testKey) {
				t.Errorf("the output shows the key: %s", out)
			}
		})
	}
}
