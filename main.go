// Command graphann-mcp is a Model Context Protocol server that exposes a small
// set of long-term memory tools backed by a remote GraphANN instance. It speaks
// stdio, and with -http it serves several users over streamable HTTP instead.
//
//	Claude Code  <--stdio JSON-RPC-->  graphann-mcp  <--HTTP-->  GraphANN
//
// At launch the binary resolves a tenant (from $GRAPHANN_TENANT or
// $USER-claude) and a per-project index (from $GRAPHANN_INDEX, otherwise
// a name derived from the git repository of $CLAUDE_PROJECT_DIR or $PWD).
// With -http, a credentials file names them for each user (remote.go).
// Tenant and index are auto-created on first use if missing. The only local
// state is the time stamp of the update check.
package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"flag"
	"fmt"
	"log"
	"math"
	"net"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	graphann "github.com/graphann/graphann-client-go"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// version is set at link time by GoReleaser; a local build reports "dev".
var version = devVersion

// devVersion marks a build without a release version.
const devVersion = "dev"

// defaultGraphANNURL is the fallback GraphANN base URL if $GRAPHANN_URL is
// not set. Matches the production instance on the internal network.
const defaultGraphANNURL = "http://10.0.1.21:38888"

// Environment variables that set the recall threshold. A flag overrides its variable.
const (
	recallMinScoreEnv = "GRAPHANN_RECALL_MIN_SCORE"
	// recallMinRerankEnv and recallMinRerankFlag name the retired rerank floor. They only trigger a warning.
	recallMinRerankEnv  = "GRAPHANN_RECALL_MIN_RERANK"
	recallMinRerankFlag = "recall-min-rerank"
)

// storeMetadataEnv turns metadata mode for memory_store off with 0 or false. A flag overrides it.
const storeMetadataEnv = "GRAPHANN_STORE_METADATA"

// storeMetadataFromEnv reads storeMetadataEnv. An unset or blank value is on; a value other than
// 1, true, 0 or false is an error.
func storeMetadataFromEnv(getenv func(string) string) (bool, error) {
	raw := strings.TrimSpace(getenv(storeMetadataEnv))
	switch strings.ToLower(raw) {
	case "0", "false":
		return false, nil
	case "", "1", "true":
		return true, nil
	}
	return false, fmt.Errorf("%s=%q: want 1, true, 0 or false", storeMetadataEnv, raw)
}

// registerStoreFlag defines -store-metadata on fs with the default env, so a flag wins over its
// environment variable. The returned function reads the parsed value.
func registerStoreFlag(fs *flag.FlagSet, env bool) func() bool {
	on := fs.Bool("store-metadata", env, "store memories as clean text with metadata; =false stores the text prefix (or $"+storeMetadataEnv+")")
	return func() bool { return *on }
}

// recallConfigFromEnv returns the recall thresholds with the environment overrides applied. A
// value that is not a finite number is an error.
func recallConfigFromEnv(getenv func(string) string) (recallConfig, error) {
	rc := defaultRecallConfig()
	raw := strings.TrimSpace(getenv(recallMinScoreEnv))
	if raw == "" {
		return rc, nil
	}
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil || !isFinite(v) {
		return recallConfig{}, fmt.Errorf("%s=%q: want a finite number", recallMinScoreEnv, raw)
	}
	rc.MinScore = v
	return rc, nil
}

// registerRecallFlags defines the recall flags on fs with defaults from env, so a flag wins over
// its environment variable. The returned function reads the parsed values.
func registerRecallFlags(fs *flag.FlagSet, env recallConfig) func() recallConfig {
	score := fs.Float64("recall-min-score", env.MinScore, "memory_recall dense score floor (or $"+recallMinScoreEnv+")")
	// The rerank floor is retired. The flag stays so that an old command line still starts.
	fs.String(recallMinRerankFlag, "", "retired: memory_recall no longer uses a rerank floor, so this is ignored")
	return func() recallConfig { return recallConfig{MinScore: *score} }
}

// retiredRecallWarning returns one log line when the retired rerank environment variable or flag
// is set, and "" otherwise. A set value is not an error, so an existing config still starts.
func retiredRecallWarning(getenv func(string) string, fs *flag.FlagSet) string {
	var used []string
	if strings.TrimSpace(getenv(recallMinRerankEnv)) != "" {
		used = append(used, recallMinRerankEnv)
	}
	fs.Visit(func(f *flag.Flag) {
		if f.Name == recallMinRerankFlag {
			used = append(used, "-"+recallMinRerankFlag)
		}
	})
	if len(used) == 0 {
		return ""
	}
	return strings.Join(used, " and ") + " ignored: memory_recall no longer uses a rerank floor"
}

func isFinite(v float64) bool { return !math.IsNaN(v) && !math.IsInf(v, 0) }

// validate rejects a threshold that is not a finite number, which no score can satisfy or fail.
func (c recallConfig) validate() error {
	if !isFinite(c.MinScore) {
		return fmt.Errorf("-recall-min-score=%v: want a finite number", c.MinScore)
	}
	return nil
}

const (
	// bootstrapTimeout bounds the bootstrap that runs beside the server at start. The retry waits of
	// one request add up to less than 14 seconds, so this leaves room for them.
	bootstrapTimeout = 30 * time.Second
	// shutdownWait is how long serve waits for the bootstrap goroutine after the server ended. The
	// bootstrap context is cancelled first, so the wait is short.
	shutdownWait = 5 * time.Second
)

// bootstrapAtStart is the eager bootstrap. It surfaces connectivity and auth problems in the log at
// start rather than at the first tool call. A failure is not an error here: the next tool call
// tries again, and a reserved index name fails every call with the same message.
func bootstrapAtStart(ctx context.Context, mem *Memory) {
	switch err := mem.Ensure(ctx); {
	case errors.Is(err, errReservedIndex):
		log.Printf("error: %v: the server answers, and every tool call returns this error until you change the index", err)
	case err != nil:
		log.Printf("warning: initial bootstrap failed (will retry on first tool call): %v", err)
	default:
		log.Printf("bootstrap ok: %s", mem.bootstrapLine())
	}
}

// serve runs the server on t at once and bootstraps in the background, so the agent gets the answer
// to initialize without waiting for GraphANN. A tool call that arrives during the bootstrap waits
// on the lock of Ensure. When the server ends, serve cancels the bootstrap and waits for it.
func serve(ctx context.Context, server *mcp.Server, t mcp.Transport, mem *Memory, timeout time.Duration, tasks ...func(context.Context)) error {
	sctx, stop := context.WithCancel(ctx)
	defer stop()
	bctx, cancel := context.WithTimeout(sctx, timeout)
	defer cancel()
	var wg sync.WaitGroup
	wg.Add(1 + len(tasks))
	go func() {
		defer wg.Done()
		bootstrapAtStart(bctx, mem)
	}()
	// A background task, such as the update check, ends with the server and never delays it.
	for _, task := range tasks {
		go func() {
			defer wg.Done()
			task(sctx)
		}()
	}
	err := server.Run(ctx, t)
	stop()
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(shutdownWait):
		log.Printf("warning: the bootstrap did not stop within %s", shutdownWait)
	}
	return err
}

// checkIndexName refuses an explicit index name in the reserved shared name. A name that slugify
// made cannot fall in it, so only the -index flag can.
func checkIndexName(slug string) error {
	if reservedProject(slug) {
		return fmt.Errorf("%w: %q is reserved for the shared memory, so choose another -index", errReservedIndex, sharedIndexName)
	}
	return nil
}

const (
	// apiKeyEnv and apiKeyFileEnv name the API key. There is no flag: a flag shows in the process list.
	apiKeyEnv     = "GRAPHANN_API_KEY"      // #nosec G101 -- the name of an environment variable, not a credential
	apiKeyFileEnv = "GRAPHANN_API_KEY_FILE" // #nosec G101 -- the name of an environment variable, not a credential
	// caFileEnv names a PEM file of extra certificate authorities, for a private CA.
	caFileEnv = "GRAPHANN_CA_FILE"
	// plainHTTPWarning is logged once when the URL is plain http to a host that is not this machine.
	plainHTTPWarning = "warning: GRAPHANN_URL is plain http to a host that is not this machine: the data is not encrypted and no API key is used. Use https."
)

// apiKeyFromEnv returns the API key from GRAPHANN_API_KEY or from the file that GRAPHANN_API_KEY_FILE
// names, or "" when neither is set. Setting both is an error. No error text holds the key.
func apiKeyFromEnv(getenv func(string) string, readFile func(string) ([]byte, error)) (string, error) {
	direct := strings.TrimSpace(getenv(apiKeyEnv))
	path := strings.TrimSpace(getenv(apiKeyFileEnv))
	switch {
	case direct != "" && path != "":
		return "", fmt.Errorf("%s and %s are both set: use one", apiKeyEnv, apiKeyFileEnv)
	case path != "":
		raw, err := readFile(path)
		if err != nil {
			return "", fmt.Errorf("%s: cannot read the key file: %w", apiKeyFileEnv, err)
		}
		key := strings.TrimSpace(string(raw))
		if key == "" {
			return "", fmt.Errorf("%s: the key file is empty", apiKeyFileEnv)
		}
		return key, nil
	}
	return direct, nil
}

// isLoopbackHost judges the literal host of a URL and resolves nothing.
func isLoopbackHost(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// transportCheck judges the URL of GraphANN. A key over plain http to a host that is not loopback is
// an error. Plain http to such a host without a key is a warning.
func transportCheck(rawURL string, haveKey bool) (warning string, err error) {
	u, perr := url.Parse(rawURL)
	if perr != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return "", errors.New("GRAPHANN_URL must be an http or https URL")
	}
	if u.Scheme == "https" || isLoopbackHost(u.Hostname()) {
		return "", nil
	}
	if haveKey {
		return "", fmt.Errorf("an API key over plain http to %s would travel in clear text: use https, or a loopback address for a local proxy", u.Hostname())
	}
	return plainHTTPWarning, nil
}

// tlsConfigFor returns the TLS settings: TLS 1.2 or later, the system roots, and the certificates
// of the PEM file when caFile is set. There is no way to skip verification.
func tlsConfigFor(caFile string, readFile func(string) ([]byte, error)) (*tls.Config, error) {
	cfg := &tls.Config{MinVersion: tls.VersionTLS12}
	if caFile == "" {
		return cfg, nil
	}
	pemBytes, err := readFile(caFile)
	if err != nil {
		return nil, fmt.Errorf("%s: cannot read the file: %w", caFileEnv, err)
	}
	pool, err := x509.SystemCertPool()
	if err != nil || pool == nil {
		pool = x509.NewCertPool()
	}
	if !pool.AppendCertsFromPEM(pemBytes) {
		return nil, fmt.Errorf("%s: the file holds no PEM certificate", caFileEnv)
	}
	cfg.RootCAs = pool
	return cfg, nil
}

// clientSettings holds what the GraphANN client needs from the environment.
type clientSettings struct {
	Retry  graphann.RetryPolicy
	URL    string
	Tenant string
	APIKey string
	CAFile string
}

// keyedAPI adds a hint to a refusal of the API key at bootstrap. The server checks a key against the
// tenant in the header, so a key of another tenant is refused with 401 or 403.
type keyedAPI struct {
	*graphann.Client
	tenant string
}

func (k keyedAPI) hint(err error) error {
	if errors.Is(err, graphann.ErrUnauthorized) || errors.Is(err, graphann.ErrForbidden) {
		return fmt.Errorf("%w: GraphANN refused the API key for tenant t_%s. The key must belong to that tenant: set GRAPHANN_TENANT to the tenant of the key", err, k.tenant)
	}
	return err
}

func (k keyedAPI) GetTenant(ctx context.Context, id string) (*graphann.Tenant, error) {
	t, err := k.Client.GetTenant(ctx, id)
	return t, k.hint(err)
}

func (k keyedAPI) CreateTenant(ctx context.Context, r graphann.CreateTenantRequest) (*graphann.Tenant, error) {
	t, err := k.Client.CreateTenant(ctx, r)
	return t, k.hint(err)
}

func (k keyedAPI) GetIndex(ctx context.Context, tenantID, indexID string) (*graphann.Index, error) {
	ix, err := k.Client.GetIndex(ctx, tenantID, indexID)
	return ix, k.hint(err)
}

func (k keyedAPI) ListIndexes(ctx context.Context, tenantID string) (*graphann.ListIndexesResponse, error) {
	l, err := k.Client.ListIndexes(ctx, tenantID)
	return l, k.hint(err)
}

func (k keyedAPI) CreateIndex(ctx context.Context, tenantID string, r graphann.CreateIndexRequest) (*graphann.Index, error) {
	ix, err := k.Client.CreateIndex(ctx, tenantID, r)
	return ix, k.hint(err)
}

// LookupEntry keeps the metadata lookup of the plain client.
func (k keyedAPI) LookupEntry(ctx context.Context, tenantID, indexID, ext string) (*graphann.ListDocumentEntry, error) {
	return sdkLookup{k.Client}.LookupEntry(ctx, tenantID, indexID, ext)
}

// buildAPI builds the GraphANN client from the settings. It returns the API for Memory, a closer, and
// a warning line to log, or an error that stops the start.
func buildAPI(s clientSettings) (api graphAPI, closer func() error, warning string, err error) {
	warning, err = transportCheck(s.URL, s.APIKey != "")
	if err != nil {
		return nil, nil, "", err
	}
	tlsCfg, err := tlsConfigFor(s.CAFile, os.ReadFile)
	if err != nil {
		return nil, nil, "", err
	}
	opts := []graphann.Option{graphann.WithBaseURL(s.URL), graphann.WithRetryPolicy(s.Retry), graphann.WithTLSConfig(tlsCfg)}
	if s.APIKey != "" {
		// The server expects the id of the tenant, which is "t_" and the tenant name.
		opts = append(opts, graphann.WithAPIKey("t_"+s.Tenant, s.APIKey))
	}
	sdk, err := graphann.NewClient(opts...)
	if err != nil {
		return nil, nil, "", fmt.Errorf("graphann client: %w", err)
	}
	if s.APIKey != "" {
		return keyedAPI{Client: sdk, tenant: s.Tenant}, sdk.Close, warning, nil
	}
	return sdk, sdk.Close, warning, nil
}

// versionLine returns the -version output without a trailing newline.
func versionLine() string {
	if version == devVersion {
		return "graphann-mcp " + devVersion
	}
	return "graphann-mcp v" + strings.TrimPrefix(version, "v")
}

func main() {
	// Route all log output to stderr. stdio MCP uses stdout exclusively for
	// JSON-RPC framing — any stray stdout write corrupts the protocol.
	log.SetOutput(os.Stderr)
	log.SetPrefix("graphann-mcp ")
	log.SetFlags(log.LstdFlags | log.Lmsgprefix)

	url := flag.String("url", envOr("GRAPHANN_URL", defaultGraphANNURL),
		"GraphANN base URL (or $GRAPHANN_URL)")
	tenant := flag.String("tenant", resolveTenant(),
		"tenant friendly name (or $GRAPHANN_TENANT; defaults to $USER-claude)")
	index := flag.String("index", resolveIndex(),
		"index friendly name (or $GRAPHANN_INDEX; defaults to an identity derived from the git repository)")
	envRecall, err := recallConfigFromEnv(os.Getenv)
	if err != nil {
		log.Fatalf("recall thresholds: %v", err)
	}
	recallFrom := registerRecallFlags(flag.CommandLine, envRecall)
	envStore, err := storeMetadataFromEnv(os.Getenv)
	if err != nil {
		log.Fatalf("store format: %v", err)
	}
	storeFrom := registerStoreFlag(flag.CommandLine, envStore)
	apiKey, err := apiKeyFromEnv(os.Getenv, os.ReadFile)
	if err != nil {
		log.Fatalf("start refused: %v", err)
	}
	remoteFrom, err := registerRemoteFlags(flag.CommandLine, os.Getenv)
	if err != nil {
		log.Fatalf("start refused: %v", err)
	}
	noUpdateCheck := flag.Bool("no-update-check", false, "do not look for a newer release (or $"+updateCheckEnv+"=0)")
	showVersion := flag.Bool("version", false, "print version and exit")
	flag.Parse()

	rc := recallFrom()
	if err := rc.validate(); err != nil {
		log.Fatalf("recall thresholds: %v", err)
	}
	if w := retiredRecallWarning(os.Getenv, flag.CommandLine); w != "" {
		log.Printf("warning: %s", w)
	}

	if *showVersion {
		// stdout is safe here: we're exiting before the MCP loop starts.
		_, _ = os.Stdout.WriteString(versionLine() + "\n")
		return
	}

	checkUpdates, updateWarning := updateCheckSetting(os.Getenv, *noUpdateCheck)
	if updateWarning != "" {
		log.Printf("warning: %s", updateWarning)
	}

	// Extend the SDK's default retry budget so the post-create
	// "index_not_ready" window (live server typically settles within ~10s)
	// is absorbed transparently by Search/AddDocuments rather than surfaced
	// to the model. 8 attempts wait about 11s in total, plus up to 20% jitter.
	retry := graphann.DefaultRetryPolicy()
	retry.MaxAttempts = 8
	retry.MaxBackoff = 5 * time.Second

	var tasks []func(context.Context)
	if checkUpdates && version != devVersion {
		if checker := newUpdateChecker(version); checker != nil {
			tasks = append(tasks, checker.Run)
		}
	}

	ctx := context.Background()
	caFile := strings.TrimSpace(os.Getenv(caFileEnv))
	if remote := remoteFrom(); remote.Addr != "" {
		if err := singleUserSettings(os.Getenv, flag.CommandLine); err != nil {
			log.Fatalf("start refused: %v", err)
		}
		sctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
		err := runRemote(sctx, remoteConfig{settings: remote, url: *url, caFile: caFile, retry: retry, recall: rc, metadata: storeFrom()}, tasks...)
		stop()
		if err != nil {
			log.Fatalf("http: %v", err)
		}
		return
	}
	explicit := false
	flag.Visit(func(f *flag.Flag) { explicit = explicit || f.Name == "index" })
	if explicit {
		if err := checkIndexName(*index); err != nil {
			log.Fatalf("start refused: %v", err)
		}
	}
	resolve := func(ctx context.Context) (projectIndex, error) {
		if explicit {
			return projectIndex{Slug: *index, Resolution: resEnv}, nil
		}
		return resolveProject(ctx, execGit{})
	}

	log.Printf("start: url=%s tenant=%s", *url, *tenant)

	api, closeAPI, transportWarning, err := buildAPI(clientSettings{
		URL: *url, Tenant: *tenant, APIKey: apiKey, CAFile: caFile, Retry: retry,
	})
	if err != nil {
		log.Fatalf("start refused: %v", err)
	}
	defer func() { _ = closeAPI() }()
	if transportWarning != "" {
		log.Print(transportWarning)
	}

	mem := NewResolvingMemory(api, *tenant, resolve).WithMetadataMode(storeFrom())

	server := newServer(mem, randomNonce, rc)

	if err := serve(ctx, server, &mcp.StdioTransport{}, mem, bootstrapTimeout, tasks...); err != nil {
		log.Fatalf("server exited: %v", err)
	}
}

// newServer builds the MCP server with its instructions and all seven tools.
func newServer(mem *Memory, nonce func() (string, error), rc recallConfig) *mcp.Server {
	server := mcp.NewServer(&mcp.Implementation{
		Name:    "graphann-memory",
		Version: version,
	}, &mcp.ServerOptions{Instructions: serverInstructions})

	f := newMemoryFormatter(mem, nonce)
	registerStore(server, mem, f)
	registerSearch(server, mem, f)
	registerRecall(server, mem, f, rc)
	registerForget(server, mem, f)
	registerListRecent(server, mem, f)
	registerRelated(server, mem, f)
	registerGet(server, mem, f)
	return server
}

// envOr returns the environment variable value or def if unset/empty after
// trimming whitespace.
func envOr(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}
