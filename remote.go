package main

import (
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	graphann "github.com/graphann/graphann-client-go"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"golang.org/x/time/rate"
)

// Environment variables of the HTTP mode. A flag overrides its variable.
const (
	httpAddrEnv        = "GRAPHANN_HTTP_ADDR"
	httpCredentialsEnv = "GRAPHANN_HTTP_CREDENTIALS_FILE" // #nosec G101 -- the name of an environment variable, not a credential
	httpCertEnv        = "GRAPHANN_HTTP_TLS_CERT"
	httpKeyEnv         = "GRAPHANN_HTTP_TLS_KEY"
	httpProxyEnv       = "GRAPHANN_HTTP_BEHIND_TLS_PROXY"
	httpOriginsEnv     = "GRAPHANN_HTTP_ALLOWED_ORIGINS"
)

// mcpPath is the one MCP endpoint.
const mcpPath = "/mcp"

// remoteLimits bounds what clients can use. A request in progress is the only session there is,
// because the transport is stateless.
type remoteLimits struct {
	body         int64         // bytes of a request body
	perUserRate  rate.Limit    // requests in a second for one tenant
	perUserBurst int           // requests at once for one tenant
	perUser      int           // requests in progress for one tenant
	total        int           // requests in progress for all tenants
	call         time.Duration // one MCP request, a subscription stream included
}

func defaultRemoteLimits() remoteLimits {
	return remoteLimits{body: 1 << 20, perUserRate: 5, perUserBurst: 50, perUser: 16, total: 128, call: 2 * time.Minute}
}

const (
	maxHeaderBytes    = 16 << 10
	readHeaderTimeout = 10 * time.Second
	readTimeout       = 30 * time.Second
	idleTimeout       = 60 * time.Second
	// writeSlack is what a response can take beyond the limit of the call.
	writeSlack = 30 * time.Second
	// remoteShutdownWait is how long a stop waits for requests in progress.
	remoteShutdownWait = 10 * time.Second
	// refusalLogEvery spaces the log lines of refused requests, so a client cannot fill the log.
	refusalLogEvery = 10 * time.Second
)

// remoteSettings holds the settings of the HTTP mode. An empty Addr means that the mode is off.
type remoteSettings struct {
	Addr        string
	Credentials string
	CertFile    string
	KeyFile     string
	Origins     string
	BehindProxy bool
}

// registerRemoteFlags defines the flags of the HTTP mode on fs. The returned function reads them.
func registerRemoteFlags(fs *flag.FlagSet, getenv func(string) string) (func() remoteSettings, error) {
	env := func(name string) string { return strings.TrimSpace(getenv(name)) }
	proxy := false
	if raw := env(httpProxyEnv); raw != "" {
		var err error
		if proxy, err = strconv.ParseBool(raw); err != nil {
			return nil, fmt.Errorf("%s: want 1, true, 0 or false", httpProxyEnv)
		}
	}
	var s remoteSettings
	fs.StringVar(&s.Addr, "http", env(httpAddrEnv), "serve MCP over HTTP on this address, for example 127.0.0.1:8080, instead of stdio (or $"+httpAddrEnv+"; off by default)")
	fs.StringVar(&s.Credentials, "http-credentials", env(httpCredentialsEnv), "HTTP mode: JSON file that maps token hashes to tenants (or $"+httpCredentialsEnv+")")
	fs.StringVar(&s.CertFile, "http-tls-cert", env(httpCertEnv), "HTTP mode: PEM certificate file (or $"+httpCertEnv+")")
	fs.StringVar(&s.KeyFile, "http-tls-key", env(httpKeyEnv), "HTTP mode: PEM private key file (or $"+httpKeyEnv+")")
	fs.BoolVar(&s.BehindProxy, "http-behind-tls-proxy", proxy, "HTTP mode: state that a proxy in front ends TLS (or $"+httpProxyEnv+")")
	fs.StringVar(&s.Origins, "http-allowed-origins", env(httpOriginsEnv), "HTTP mode: comma-separated Origin values to accept; none by default (or $"+httpOriginsEnv+")")
	return func() remoteSettings { return s }, nil
}

// check refuses settings that would expose the service, and returns the allowed origins.
func (s remoteSettings) check() (origins []string, err error) {
	host, _, err := net.SplitHostPort(s.Addr)
	if err != nil {
		return nil, errors.New("-http must be host:port, for example 127.0.0.1:8080")
	}
	if s.Credentials == "" {
		return nil, errors.New("HTTP mode needs -http-credentials: every request must carry a credential")
	}
	if (s.CertFile == "") != (s.KeyFile == "") {
		return nil, errors.New("-http-tls-cert and -http-tls-key go together")
	}
	if !isLoopbackHost(host) && s.CertFile == "" && !s.BehindProxy {
		return nil, errors.New("-http on an address that is not loopback would carry tokens in clear text: set -http-tls-cert and -http-tls-key, or -http-behind-tls-proxy when a proxy in front ends TLS")
	}
	for _, raw := range strings.Split(s.Origins, ",") {
		o := strings.ToLower(strings.TrimSpace(raw))
		if o == "" {
			continue
		}
		u, perr := url.Parse(o)
		if perr != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.Scheme+"://"+u.Host != o {
			return nil, errors.New("-http-allowed-origins takes origins such as https://app.example.com, with no path and no wildcard")
		}
		origins = append(origins, o)
	}
	return origins, nil
}

// singleUserSettings names the settings of one user that are in use. The HTTP mode takes them from the
// credentials file, so it refuses them rather than ignore them.
func singleUserSettings(getenv func(string) string, fs *flag.FlagSet) error {
	var used []string
	for _, name := range []string{apiKeyEnv, apiKeyFileEnv, "GRAPHANN_TENANT", "GRAPHANN_INDEX"} {
		if strings.TrimSpace(getenv(name)) != "" {
			used = append(used, name)
		}
	}
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "tenant" || f.Name == "index" {
			used = append(used, "-"+f.Name)
		}
	})
	if len(used) > 0 {
		return fmt.Errorf("HTTP mode takes the tenant, the index and the GraphANN key of each user from the credentials file: remove %s", strings.Join(used, ", "))
	}
	return nil
}

// principal is what a credential opens: the MCP server of one index of one tenant.
type principal struct {
	server *mcp.Server
	usage  *tenantUsage
}

// tenantUsage counts the requests of one tenant over all its credentials.
type tenantUsage struct {
	rate  *rate.Limiter
	slots chan struct{}
}

type principalKey struct{}

// principalFrom returns the principal that authenticate put in the context.
func principalFrom(ctx context.Context) *principal {
	p, _ := ctx.Value(principalKey{}).(*principal)
	return p
}

// serverFactory builds the MCP server of one index of one tenant over the GraphANN client of the tenant.
type serverFactory func(api graphAPI, tenant, index string) *mcp.Server

// buildKeyring makes the principals of the credentials file. connect returns the GraphANN client of a
// tenant, and runs once for each tenant, so no two tenants share a client.
func buildKeyring(f credentialsFile, lim remoteLimits, connect func(remoteUser) (graphAPI, error), newServer serverFactory) (keyring, error) {
	var ring keyring
	for i, u := range f.Users {
		api, err := connect(u)
		if err != nil {
			return nil, fmt.Errorf("users[%d]: %w", i, err)
		}
		usage := &tenantUsage{rate: rate.NewLimiter(lim.perUserRate, lim.perUserBurst), slots: make(chan struct{}, lim.perUser)}
		byIndex := map[string]*principal{}
		for _, c := range u.Credentials {
			p := byIndex[c.Index]
			if p == nil {
				p = &principal{server: newServer(api, u.Tenant, c.Index), usage: usage}
				p.server.AddReceivingMiddleware(limitCallTime(lim.call))
				byIndex[c.Index] = p
			}
			h, err := decodeTokenHash(c.TokenSHA256)
			if err != nil {
				return nil, err
			}
			ring = append(ring, keyringEntry{hash: h, who: p})
		}
	}
	return ring, nil
}

// limitCallTime ends the context of each MCP request after d.
func limitCallTime(d time.Duration) mcp.Middleware {
	return func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			ctx, cancel := context.WithTimeout(ctx, d)
			defer cancel()
			return next(ctx, method, req)
		}
	}
}

// newRemoteHandler returns the HTTP handler of the MCP endpoint. A request passes the Origin check, the
// credential check and the limits, in this order, before its body is read.
func newRemoteHandler(ring keyring, origins []string, lim remoteLimits, behindProxy bool) http.Handler {
	stream := mcp.NewStreamableHTTPHandler(func(r *http.Request) *mcp.Server {
		if p := principalFrom(r.Context()); p != nil {
			return p.server
		}
		return nil
	}, &mcp.StreamableHTTPOptions{
		// The SDK serves protocol 2026-07-28 only in stateless mode, and that revision has no sessions.
		Stateless:                    true,
		MaxRequestBodyBytes:          lim.body,
		PropagateRequestCancellation: true,
		// A proxy on this machine connects over loopback with the public Host, which the check refuses.
		DisableLocalhostProtection: behindProxy,
	})
	mux := http.NewServeMux()
	mux.Handle(mcpPath, checkOrigin(origins, authenticate(ring, limitUse(lim.total, stream))))
	return mux
}

// checkOrigin refuses a request with an Origin header that is not allowed. A client that is not a
// browser sends none.
func checkOrigin(allowed []string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for _, o := range r.Header.Values("Origin") {
			if !slices.Contains(allowed, strings.ToLower(o)) {
				http.Error(w, "origin not allowed", http.StatusForbidden)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// authenticate refuses a request without a valid credential, and puts the principal in the context.
func authenticate(ring keyring, next http.Handler) http.Handler {
	refusals := rate.Sometimes{First: 1, Interval: refusalLogEvery}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		challenge := `Bearer realm="graphann-mcp"`
		var p *principal
		if token, ok := bearerToken(r.Header.Values("Authorization")); ok {
			if p = ring.lookup(token); p == nil {
				challenge += `, error="invalid_token"`
			}
		}
		if p == nil {
			refusals.Do(func() { log.Printf("http: refused a request without a valid credential from %s", r.RemoteAddr) })
			w.Header().Set("WWW-Authenticate", challenge)
			http.Error(w, "a valid bearer token is required", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), principalKey{}, p)))
	})
}

// limitUse bounds the rate and the requests in progress of a tenant, and the requests in progress of
// all tenants. It never queues a request.
func limitUse(total int, next http.Handler) http.Handler {
	all := make(chan struct{}, total)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := principalFrom(r.Context())
		if p == nil {
			http.Error(w, "a valid bearer token is required", http.StatusUnauthorized)
			return
		}
		busy := func(status int, msg string) {
			w.Header().Set("Retry-After", "1")
			http.Error(w, msg, status)
		}
		if !p.usage.rate.Allow() {
			busy(http.StatusTooManyRequests, "too many requests")
			return
		}
		select {
		case p.usage.slots <- struct{}{}:
			defer func() { <-p.usage.slots }()
		default:
			busy(http.StatusTooManyRequests, "too many requests in progress")
			return
		}
		select {
		case all <- struct{}{}:
			defer func() { <-all }()
		default:
			busy(http.StatusServiceUnavailable, "the server is busy")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// remoteConfig is what runRemote needs from the common settings.
type remoteConfig struct {
	settings remoteSettings
	url      string
	caFile   string
	retry    graphann.RetryPolicy
	recall   recallConfig
	metadata bool
}

// runRemote serves the HTTP mode until ctx ends.
func runRemote(ctx context.Context, c remoteConfig, tasks ...func(context.Context)) error {
	origins, err := c.settings.check()
	if err != nil {
		return err
	}
	raw, err := os.ReadFile(c.settings.Credentials)
	if err != nil {
		return fmt.Errorf("the credentials file: %w", err)
	}
	creds, err := parseCredentials(raw)
	if err != nil {
		return err
	}
	var tlsCfg *tls.Config
	if c.settings.CertFile != "" {
		cert, err := tls.LoadX509KeyPair(c.settings.CertFile, c.settings.KeyFile)
		if err != nil {
			return fmt.Errorf("the TLS certificate: %w", err)
		}
		tlsCfg = &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{cert}}
	}
	var closers []func() error
	defer func() {
		for _, closeAPI := range closers {
			_ = closeAPI()
		}
	}()
	warned := false
	connect := func(u remoteUser) (graphAPI, error) {
		getenv := func(name string) string {
			if name == apiKeyFileEnv {
				return u.APIKeyFile
			}
			return ""
		}
		key, err := apiKeyFromEnv(getenv, os.ReadFile)
		if err != nil {
			return nil, errors.New("graphann_api_key_file cannot be read or is empty")
		}
		api, closeAPI, warning, err := buildAPI(clientSettings{URL: c.url, Tenant: u.Tenant, APIKey: key, CAFile: c.caFile, Retry: c.retry})
		if err != nil {
			return nil, err
		}
		closers = append(closers, closeAPI)
		if warning != "" && !warned {
			warned = true
			log.Print(warning)
		}
		return api, nil
	}
	lim := defaultRemoteLimits()
	ring, err := buildKeyring(creds, lim, connect, func(api graphAPI, tenant, index string) *mcp.Server {
		mem := NewProjectMemory(api, tenant, projectIndex{Slug: index, Resolution: resCredential}).WithMetadataMode(c.metadata)
		return newServer(mem, randomNonce, c.recall)
	})
	if err != nil {
		return err
	}
	ln, err := net.Listen("tcp", c.settings.Addr)
	if err != nil {
		return err
	}
	log.Printf("http: serving %s on %s tls=%t behind-tls-proxy=%t users=%d", mcpPath, ln.Addr(), tlsCfg != nil, c.settings.BehindProxy, len(creds.Users))
	for _, task := range tasks {
		go task(ctx)
	}
	return serveHTTP(ctx, ln, newRemoteHandler(ring, origins, lim, c.settings.BehindProxy), tlsCfg, lim.call)
}

// serveHTTP serves h on ln until ctx ends, then waits for the requests in progress for a short time.
func serveHTTP(ctx context.Context, ln net.Listener, h http.Handler, tlsCfg *tls.Config, call time.Duration) error {
	srv := &http.Server{
		Handler: h, TLSConfig: tlsCfg, MaxHeaderBytes: maxHeaderBytes,
		ReadHeaderTimeout: readHeaderTimeout, ReadTimeout: readTimeout, WriteTimeout: call + writeSlack, IdleTimeout: idleTimeout,
	}
	done := make(chan error, 1)
	go func() {
		if tlsCfg != nil {
			done <- srv.ServeTLS(ln, "", "")
			return
		}
		done <- srv.Serve(ln)
	}()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
	}
	sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), remoteShutdownWait)
	defer cancel()
	if err := srv.Shutdown(sctx); err != nil {
		_ = srv.Close()
	}
	return nil
}
