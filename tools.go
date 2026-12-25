package main

import (
	"context"
	"fmt"
	"log"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	searchDefaultK  = 10
	searchMaxK      = 100
	recallDefaultK  = 5
	recallMaxK      = 20
	recentDefaultK  = 10
	recentMaxK      = 50
	relatedDefaultK = 5
	relatedMaxK     = 20
)

// ---- memory_store -------------------------------------------------------

// StoreArgs is the schema for the memory_store tool. Struct tags drive
// both JSON decoding and the auto-generated MCP input schema via
// github.com/google/jsonschema-go.
type StoreArgs struct {
	Scope string `json:"scope,omitempty" jsonschema:"project (default) or shared. Use shared only for a fact that holds for every project of this user, such as a general preference or a tool convention, never for a fact about one project and never for a secret. replaces refers to a memory of the same scope."`
	// Replaces is a pointer so that document id 0 is not the same as an omitted argument.
	Replaces *int     `json:"replaces,omitempty" jsonschema:"optional document id (the #N shown by memory_search, memory_recall and memory_list_recent) of an outdated memory that this one replaces, because the fact changed. The old memory stays in the index with a replaced marker, and memory_recall stops returning it. Leave it out unless the new memory replaces an existing one; 0 is a valid id."`
	Text     string   `json:"text" jsonschema:"the fact, preference, decision, or note to remember. Keep it self-contained. memory_recall shows the matching part of a memory, cut at 300 characters; memory_get returns the full text."`
	Kind     string   `json:"kind,omitempty" jsonschema:"optional category such as fact, preference, decision, event, todo, or reference. Stored with the memory."`
	Source   string   `json:"source,omitempty" jsonschema:"optional source hint: file path, URL, or a short conversational marker."`
	Tags     []string `json:"tags,omitempty" jsonschema:"optional free-form tags for filtering and future retrieval. Short lowercase words are best."`
}

func registerStore(server *mcp.Server, mem *Memory, f *formatter) {
	mcp.AddTool(server, &mcp.Tool{
		Name: "memory_store",
		Description: "Call this when you learn a durable fact: a decision and its reason, a non-obvious constraint, " +
			"a fix for a recurring failure, or a user preference. " +
			"Store one fact per call, and never a secret, personal data, or something the code or git history already records. " +
			"The tool refuses text that holds a credential, such as a key, token or password, and stores nothing. " +
			"Writes are deduplicated: a memory that states the same thing as an existing one is skipped. " +
			"When a fact changed, set replaces to the id of the outdated memory: it stays in the index with a replaced marker, " +
			"and memory_recall stops returning it. If similar memories exist, the reply lists them: check whether the new one replaces one of them. " +
			"Without replaces, a changed or contradicting statement is stored beside the old one.",
		Annotations: writeAnnotations(false),
	}, func(ctx context.Context, req *mcp.CallToolRequest, args StoreArgs) (*mcp.CallToolResult, any, error) {
		// The check comes before the scope, so a refused text never creates the shared index.
		if field, kind, found := credentialIn(args); found {
			return errorResult(credentialRefusal(field, kind).Error()), nil, nil
		}
		target, err := mem.forScope(ctx, args.Scope, true)
		if err != nil {
			return errorResult(err.Error()), nil, nil
		}
		res, err := target.Store(ctx, args)
		if err != nil {
			return errorResult(err.Error()), nil, nil
		}
		return formatted(f.stored(res, target.IndexID))
	})
}

// ---- memory_search ------------------------------------------------------

// SearchArgs is the schema for the memory_search tool.
type SearchArgs struct {
	Query string `json:"query" jsonschema:"natural-language query describing what to find in memory"`
	Scope string `json:"scope,omitempty" jsonschema:"project (default), shared, or all for both merged. The shared index holds facts that hold for every project of this user."`

	NarrowArgs

	K int `json:"k,omitempty" jsonschema:"maximum number of results (default 10, max 100)"`
}

func registerSearch(server *mcp.Server, mem *Memory, f *formatter) {
	mcp.AddTool(server, &mcp.Tool{
		Name: "memory_search",
		Description: "Call this during the work to answer a specific question from memory, or to check whether a fact is stored. " +
			"Returns ranked results with similarity scores and ids, and has no score floor, so weak matches show too. " +
			"Set scope to shared or all to read the shared memory. " +
			"filter, since, until and max_tokens narrow the result. " +
			"At the start of a task, call memory_recall instead.",
		Annotations: readAnnotations(),
	}, func(ctx context.Context, req *mcp.CallToolRequest, args SearchArgs) (*mcp.CallToolResult, any, error) {
		q, res := requireQuery(args.Query)
		if res != nil {
			return res, nil, nil
		}
		narrow, err := args.narrow()
		if err != nil {
			return errorResult(err.Error()), nil, nil
		}
		if err := mem.Ensure(ctx); err != nil {
			return errorResult(fmt.Sprintf("bootstrap: %v", err)), nil, nil
		}
		k, o := clampK(args.K, searchDefaultK, searchMaxK), queryOpts{Collapse: true, Narrow: narrow}
		var hits []Hit
		var failed bool
		switch args.Scope {
		case "", scopeProject:
			hits, err = mem.Query(ctx, q, k, o)
		case scopeAll:
			hits, failed, err = mem.QueryAcross(ctx, q, k, o)
		case scopeShared:
			var target *Memory
			if target, err = mem.forScope(ctx, scopeShared, false); err == nil {
				hits, err = target.Query(ctx, q, k, o)
			}
		default:
			return errorResult(errBadSearchScope.Error()), nil, nil
		}
		if err != nil {
			return errorResult(fmt.Sprintf("search: %v", err)), nil, nil
		}
		return withNotes(f.search(q, hits))(failed, narrow.active() && len(hits) == 0)
	})
}

// ---- memory_recall ------------------------------------------------------

// RecallArgs is the schema for the memory_recall tool.
type RecallArgs struct {
	Query string `json:"query" jsonschema:"what context to pull from memory for the current task"`
	NarrowArgs
	K int `json:"k,omitempty" jsonschema:"maximum number of items to return (default 5, max 20)"`
}

func registerRecall(server *mcp.Server, mem *Memory, f *formatter, rc recallConfig) {
	mcp.AddTool(server, &mcp.Tool{
		Name: "memory_recall",
		Description: "Call this at the start of a task, before you read code or plan, to load what earlier sessions stored about it. " +
			"Returns the memories most relevant to the task description, best match first. " +
			"It hides matches below its score thresholds, and shows the score of each result. " +
			"It also reads the shared memory of this user, when one exists. " +
			"filter, since, until and max_tokens narrow the result. " +
			"For a specific question during the work, call memory_search instead.",
		Annotations: readAnnotations(),
	}, func(ctx context.Context, req *mcp.CallToolRequest, args RecallArgs) (*mcp.CallToolResult, any, error) {
		q, res := requireQuery(args.Query)
		if res != nil {
			return res, nil, nil
		}
		narrow, err := args.narrow()
		if err != nil {
			return errorResult(err.Error()), nil, nil
		}
		if err := mem.Ensure(ctx); err != nil {
			return errorResult(fmt.Sprintf("bootstrap: %v", err)), nil, nil
		}
		o := rc.opts()
		o.Narrow = narrow
		hits, failed, err := mem.QueryAcross(ctx, q, clampK(args.K, recallDefaultK, recallMaxK), o)
		if err != nil {
			return errorResult(fmt.Sprintf("recall: %v", err)), nil, nil
		}
		return withNotes(f.recall(q, hits))(failed, narrow.active() && len(hits) == 0)
	})
}

// ---- memory_forget ------------------------------------------------------

// ForgetArgs is the schema for the memory_forget tool.
type ForgetArgs struct {
	ID    *int   `json:"id,omitempty" jsonschema:"document id of the memory to delete (the #N shown by memory_search, memory_recall and memory_list_recent). The only way to delete. Pass id or query, not both."`
	Query string `json:"query,omitempty" jsonschema:"natural-language description of the memory to forget. Deletes nothing: lists candidate memories with their ids. Call again with id to delete one. Pass id or query, not both."`
	Scope string `json:"scope,omitempty" jsonschema:"project (default) or shared: the index that the id belongs to. Ids are per index, so #3 can exist in both. A result marked scope:shared needs scope shared."`
}

func registerForget(server *mcp.Server, mem *Memory, f *formatter) {
	mcp.AddTool(server, &mcp.Tool{
		Name: "memory_forget",
		Description: "Call this only when the user asks you to forget something, or when a memory is proven wrong. " +
			"A delete is permanent and cannot be undone. " +
			"Pass id to delete that memory. " +
			"Pass query to list candidate memories without deleting anything. " +
			"Pass id or query, not both: a call with both fails and deletes nothing. " +
			"A shared memory is deleted only with scope shared and an id, and every project of the user loses it.",
		Annotations: writeAnnotations(true),
	}, func(ctx context.Context, req *mcp.CallToolRequest, args ForgetArgs) (*mcp.CallToolResult, any, error) {
		q := strings.TrimSpace(args.Query)
		if q == "" && args.ID == nil {
			return errorResult("query or id is required"), nil, nil
		}
		target, err := mem.forScope(ctx, args.Scope, false)
		if err != nil {
			return errorResult(err.Error()), nil, nil
		}
		res, err := target.Forget(ctx, q, args.ID)
		if err != nil {
			return errorResult(err.Error()), nil, nil
		}
		if !res.Removed {
			return formatted(f.forgetCandidates(q, res.Candidates))
		}
		return formatted(f.forgot(res.Deleted, res.Chunks))
	})
}

// ---- memory_related -----------------------------------------------------

// RelatedArgs is the schema for the memory_related tool.
type RelatedArgs struct {
	Scope string `json:"scope,omitempty" jsonschema:"project (default) or shared: the index that the id belongs to. Ids are per index, so #3 can exist in both. A result marked scope:shared needs scope shared."`
	ID    int    `json:"id" jsonschema:"document id of the source memory (the #N shown by memory_search, memory_recall and memory_list_recent)"`
	K     int    `json:"k,omitempty" jsonschema:"maximum number of related memories (default 5, max 20)"`
	Hops  int    `json:"hops,omitempty" jsonschema:"1 (default) for memories similar to the source; 2 to walk through another memory and surface connections a direct search does not show"`
}

func registerRelated(server *mcp.Server, mem *Memory, f *formatter) {
	mcp.AddTool(server, &mcp.Tool{
		Name: "memory_related",
		Description: "Call this to find memories linked to one memory you already know, by its document id, without writing a query. " +
			"hops=1 returns the memories most similar to it. hops=2 walks through another memory and returns memories " +
			"outside its direct neighbours, each with the memory it was reached through: use it to find non-obvious links. " +
			"Memories stored before this tool existed are matched by their text, one hop only.",
		Annotations: readAnnotations(),
	}, func(ctx context.Context, req *mcp.CallToolRequest, args RelatedArgs) (*mcp.CallToolResult, any, error) {
		target, err := mem.forScope(ctx, args.Scope, false)
		if err != nil {
			return errorResult(err.Error()), nil, nil
		}
		res, err := target.Related(ctx, args.ID, clampK(args.K, relatedDefaultK, relatedMaxK), args.Hops)
		if err != nil {
			return errorResult(err.Error()), nil, nil
		}
		if res.Refused != "" {
			return textResult("Nothing related — " + res.Refused + "."), nil, nil
		}
		return formatted(f.related(args.ID, res))
	})
}

// ---- memory_get ---------------------------------------------------------

// GetArgs is the schema for the memory_get tool.
type GetArgs struct {
	Scope string `json:"scope,omitempty" jsonschema:"project (default) or shared: the index that the id belongs to. Ids are per index, so #3 can exist in both. A result marked scope:shared needs scope shared."`
	ID    int    `json:"id" jsonschema:"document id of the memory (the #N shown by memory_search, memory_recall and memory_list_recent)"`
}

func registerGet(server *mcp.Server, mem *Memory, f *formatter) {
	mcp.AddTool(server, &mcp.Tool{
		Name: getToolName,
		Description: "Call this to read the full text of one memory by its document id, for example when a result is marked cut. " +
			"Returns the whole memory, never cut, with its scope, date, kind, tags and source.",
		Annotations: readAnnotations(),
	}, func(ctx context.Context, req *mcp.CallToolRequest, args GetArgs) (*mcp.CallToolResult, any, error) {
		target, err := mem.forScope(ctx, args.Scope, false)
		if err != nil {
			return errorResult(err.Error()), nil, nil
		}
		h, err := target.Get(ctx, args.ID)
		if err != nil {
			return errorResult(err.Error()), nil, nil
		}
		return formatted(f.get(h))
	})
}

// ---- memory_list_recent -------------------------------------------------

// ListRecentArgs is the schema for the memory_list_recent tool.
type ListRecentArgs struct {
	Scope string `json:"scope,omitempty" jsonschema:"project (default) or shared: the index to list."`
	K     int    `json:"k,omitempty" jsonschema:"maximum number of recent items to return (default 10, max 50)"`
}

func registerListRecent(server *mcp.Server, mem *Memory, f *formatter) {
	mcp.AddTool(server, &mcp.Tool{
		Name: "memory_list_recent",
		Description: "Call this when the user asks what was stored lately, or to see the newest memories without a query. " +
			"Returns at most k memories of this project, newest first, skipping forgotten ones.",
		Annotations: readAnnotations(),
	}, func(ctx context.Context, req *mcp.CallToolRequest, args ListRecentArgs) (*mcp.CallToolResult, any, error) {
		target, err := mem.forScope(ctx, args.Scope, false)
		if err != nil {
			return errorResult(err.Error()), nil, nil
		}
		items, total, err := target.ListRecent(ctx, clampK(args.K, recentDefaultK, recentMaxK))
		if err != nil {
			return errorResult(err.Error()), nil, nil
		}
		if total == 0 {
			return textResult("No memories stored in this project yet."), nil, nil
		}
		if len(items) == 0 {
			return textResult("No live memories found in the most recent document range."), nil, nil
		}
		return formatted(f.recent(items, total))
	})
}

// ---- helpers ------------------------------------------------------------

// withNotes returns a function that adds the fixed lines of a search: the shared search failed, or a
// narrowed call found nothing. The lines hold no memory text, so they sit outside the data block.
func withNotes(text string, err error) func(failed, narrowedOut bool) (*mcp.CallToolResult, any, error) {
	return func(failed, narrowedOut bool) (*mcp.CallToolResult, any, error) {
		if err == nil && narrowedOut {
			text += "\n" + narrowedNote
		}
		if err == nil && failed {
			text += "\n" + sharedUnreadable
		}
		return formatted(text, err)
	}
}

// ptr returns a pointer to v, for the optional fields of the SDK types.
func ptr[T any](v T) *T { return &v }

// readAnnotations marks a tool that only reads from the configured GraphANN instance.
func readAnnotations() *mcp.ToolAnnotations {
	return &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: ptr(false)}
}

// writeAnnotations marks a tool that changes the configured GraphANN instance.
func writeAnnotations(destructive bool) *mcp.ToolAnnotations {
	return &mcp.ToolAnnotations{DestructiveHint: ptr(destructive), OpenWorldHint: ptr(false)}
}

// clampK normalises a caller-supplied k to [1, max], falling back to def
// when the input is non-positive.
func clampK(k, def, max int) int {
	if k <= 0 {
		return def
	}
	return min(k, max)
}

// requireQuery trims the query and returns an error result when it is empty.
func requireQuery(raw string) (string, *mcp.CallToolResult) {
	q := strings.TrimSpace(raw)
	if q == "" {
		return "", errorResult("query is required and must be non-empty")
	}
	return q, nil
}

// docIDFromMetadata extracts the integer document_id from a search
// result's metadata. The SDK types Metadata as `any`; under JSON decoding
// the live server returns map[string]any with document_id as float64.
func docIDFromMetadata(md any) (int, bool) {
	m, ok := md.(map[string]any)
	if !ok {
		return 0, false
	}
	switch v := m["document_id"].(type) {
	case float64:
		return int(v), true
	case int:
		return v, true
	case int64:
		return int(v), true
	}
	return 0, false
}

// hitLabel renders the stable handle of a memory: its document id, falling
// back to the chunk id when the server sent no document metadata.
func hitLabel(h Hit) string {
	if h.HasDoc {
		return fmt.Sprintf("#%d", h.DocID)
	}
	return h.ChunkID
}

// formatted turns formatter output into a tool result. A formatting failure is a tool error.
func formatted(text string, err error) (*mcp.CallToolResult, any, error) {
	if err != nil {
		return errorResult(err.Error()), nil, nil
	}
	return textResult(text), nil, nil
}

// textResult wraps a plain-text response into an MCP CallToolResult.
func textResult(s string) *mcp.CallToolResult {
	return &mcp.CallToolResult{
		Content: []mcp.Content{&mcp.TextContent{Text: s}},
	}
}

// errorResult wraps a plain-text error into an MCP CallToolResult with
// IsError set so the client can distinguish tool-level failures from
// transport errors. Handlers do not return err for tool-level failures:
// that surfaces as a protocol error instead of a readable message.
func errorResult(msg string) *mcp.CallToolResult {
	log.Printf("tool error: %s", msg)
	return &mcp.CallToolResult{
		IsError: true,
		Content: []mcp.Content{&mcp.TextContent{Text: msg}},
	}
}
