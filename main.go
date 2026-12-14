// Command graphann-mcp is a Model Context Protocol stdio server that exposes
// a small set of long-term memory tools backed by a remote GraphANN instance.
//
// Intended shape:
//
//	Claude Code  <--stdio JSON-RPC-->  graphann-mcp  <--HTTP-->  GraphANN
//
// At launch the binary resolves a tenant (from $GRAPHANN_TENANT or
// $USER-claude) and a per-project index (from $GRAPHANN_INDEX, otherwise
// a name derived from the git repository of $CLAUDE_PROJECT_DIR or $PWD).
// Tenant and index are auto-created on first use if missing. No other
// external state is kept.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"math"
	"os"
	"strconv"
	"strings"
	"sync"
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

// storeMetadataEnv turns on metadata mode for memory_store. A flag overrides it.
const storeMetadataEnv = "GRAPHANN_STORE_METADATA"

// storeMetadataFromEnv reads storeMetadataEnv. An unset or blank value is off; a value other than
// 1, true, 0 or false is an error.
func storeMetadataFromEnv(getenv func(string) string) (bool, error) {
	raw := strings.TrimSpace(getenv(storeMetadataEnv))
	switch strings.ToLower(raw) {
	case "", "0", "false":
		return false, nil
	case "1", "true":
		return true, nil
	}
	return false, fmt.Errorf("%s=%q: want 1, true, 0 or false", storeMetadataEnv, raw)
}

// registerStoreFlag defines -store-metadata on fs with the default env, so a flag wins over its
// environment variable. The returned function reads the parsed value.
func registerStoreFlag(fs *flag.FlagSet, env bool) func() bool {
	on := fs.Bool("store-metadata", env, "store memories as clean text with metadata (or $"+storeMetadataEnv+")")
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
	// bootstrapTimeout bounds the bootstrap that runs beside the server at start. The client retry
	// budget is about 16 seconds, so a bootstrap that is not done in this time has failed.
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

	ctx := context.Background()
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

	// Extend the SDK's default retry budget so the post-create
	// "index_not_ready" window (live server typically settles within ~10s)
	// is absorbed transparently by Search/AddDocuments rather than surfaced
	// to the model. 8 attempts × exponential 100ms→5s ≈ ~16s headroom.
	retry := graphann.DefaultRetryPolicy()
	retry.MaxAttempts = 8
	retry.MaxBackoff = 5 * time.Second

	sdk, err := graphann.NewClient(
		graphann.WithBaseURL(*url),
		graphann.WithRetryPolicy(retry),
	)
	if err != nil {
		log.Fatalf("graphann client: %v", err)
	}
	defer func() { _ = sdk.Close() }()

	mem := NewResolvingMemory(sdk, *tenant, resolve).WithMetadataMode(storeFrom())

	server := newServer(mem, randomNonce, rc)

	var tasks []func(context.Context)
	if checkUpdates && version != devVersion {
		if checker := newUpdateChecker(version); checker != nil {
			tasks = append(tasks, checker.Run)
		}
	}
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
