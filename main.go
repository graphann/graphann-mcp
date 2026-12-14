// Command graphann-mcp is a Model Context Protocol stdio server that exposes
// a small set of long-term memory tools backed by a remote GraphANN instance.
//
// Intended shape:
//
//	Claude Code  <--stdio JSON-RPC-->  graphann-mcp  <--HTTP-->  GraphANN
//
// At launch the binary resolves a tenant (from $GRAPHANN_TENANT or
// $USER-claude) and a per-project index (from $GRAPHANN_INDEX, otherwise
// the basename of $CLAUDE_PROJECT_DIR or $PWD). Tenant and index are
// auto-created on first use if missing. No other external state is kept.
package main

import (
	"context"
	"flag"
	"log"
	"os"
	"strings"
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
		"index friendly name (or $GRAPHANN_INDEX; defaults to basename of $CLAUDE_PROJECT_DIR / $PWD)")
	showVersion := flag.Bool("version", false, "print version and exit")
	flag.Parse()

	if *showVersion {
		// stdout is safe here: we're exiting before the MCP loop starts.
		_, _ = os.Stdout.WriteString(versionLine() + "\n")
		return
	}

	log.Printf("start: url=%s tenant=%s index=%s", *url, *tenant, *index)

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

	mem := NewMemory(sdk, *tenant, *index)

	// Best-effort eager bootstrap so we surface connectivity / auth issues at
	// startup rather than on the first tool call. Failures are logged but do
	// not abort — tool handlers will retry and return a readable error.
	if err := mem.Ensure(context.Background()); err != nil {
		log.Printf("warning: initial bootstrap failed (will retry on first tool call): %v", err)
	} else {
		log.Printf("bootstrap ok: tenant=%s index=%s", mem.TenantID, mem.IndexID)
	}

	server := newServer(mem, randomNonce)

	if err := server.Run(context.Background(), &mcp.StdioTransport{}); err != nil {
		log.Fatalf("server exited: %v", err)
	}
}

// newServer builds the MCP server with its instructions and all seven tools.
func newServer(mem *Memory, nonce func() (string, error)) *mcp.Server {
	server := mcp.NewServer(&mcp.Implementation{
		Name:    "graphann-memory",
		Version: version,
	}, &mcp.ServerOptions{Instructions: serverInstructions})

	f := newFormatter(mem.IndexSlug, nonce)
	registerStore(server, mem, f)
	registerSearch(server, mem, f)
	registerRecall(server, mem, f)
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
