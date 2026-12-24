package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	graphann "github.com/graphann/graphann-client-go"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// matchesFilter applies a metadata_filter as the GraphANN API file describes it: all keys and all
// operators AND, an absent key fails except under $exists false, and RFC 3339 strings compare as
// instants. An operator that this server does not use panics.
func matchesFilter(md, filter map[string]any) bool {
	for key, want := range filter {
		got, present := md[key]
		ops, ok := want.(map[string]any)
		if !ok {
			panic(fmt.Sprintf("filter %s is not an operator object", key))
		}
		for op, operand := range ops {
			if op == "$exists" {
				if present != operand.(bool) {
					return false
				}
				continue
			}
			if !present || !matchesOp(got, op, operand) {
				return false
			}
		}
	}
	return true
}

func matchesOp(got any, op string, operand any) bool {
	switch op {
	case "$eq":
		return reflect.DeepEqual(got, operand)
	case "$in":
		s, ok := got.(string)
		return ok && slices.Contains(operand.([]string), s)
	}
	a, errA := time.Parse(time.RFC3339, got.(string))
	b, errB := time.Parse(time.RFC3339, operand.(string))
	if errA != nil || errB != nil {
		return false
	}
	switch op {
	case "$gte":
		return !a.Before(b)
	case "$lte":
		return !a.After(b)
	case "$lt":
		return a.Before(b)
	}
	panic("unknown operator " + op)
}

// spendBudget keeps the passages that fit, in rank order, and counts one token for each word.
func spendBudget(all []graphann.SearchResult, budget int) []graphann.SearchResult {
	var out []graphann.SearchResult
	for _, r := range all {
		r.Tokens = len(strings.Fields(r.Text))
		if r.Tokens <= budget {
			budget -= r.Tokens
			out = append(out, r)
		}
	}
	return out
}

func TestNarrowValidation(t *testing.T) {
	long := strings.Repeat("x", maxFilterValueLen+1)
	cases := []struct {
		name string
		args NarrowArgs
		meta map[string]any
		max  int
		err  string
	}{
		{name: "nothing set"},
		{name: "empty filter object", args: NarrowArgs{Filter: &FilterArgs{}}},
		{name: "kind gets the stored form", args: NarrowArgs{Filter: &FilterArgs{Kind: []string{"Decision", "to do"}}},
			meta: map[string]any{"kind": map[string]any{"$in": []string{"decision", "to-do"}}}},
		{name: "source gets the stored form", args: NarrowArgs{Filter: &FilterArgs{Source: " docs/a.md\n"}},
			meta: map[string]any{"source": map[string]any{"$eq": "docs/a.md"}}},
		{name: "a source that looks like an operator is a value", args: NarrowArgs{Filter: &FilterArgs{Source: `{"$ne":""}`}},
			meta: map[string]any{"source": map[string]any{"$eq": `{"$ne":""}`}}},
		{name: "dates cover whole days", args: NarrowArgs{Since: "2026-12-01", Until: "2026-12-01"},
			meta: map[string]any{"created_at": map[string]any{"$gte": "2026-12-01T00:00:00Z", "$lt": "2026-12-02T00:00:00Z"}}},
		{name: "times are inclusive and in UTC", args: NarrowArgs{Since: "2026-12-01T10:00:00+02:00", Until: "2026-12-01T08:00:00Z"},
			meta: map[string]any{"created_at": map[string]any{"$gte": "2026-12-01T08:00:00Z", "$lte": "2026-12-01T08:00:00Z"}}},
		{name: "only until", args: NarrowArgs{Until: "2026-12-31"},
			meta: map[string]any{"created_at": map[string]any{"$lt": "2027-01-01T00:00:00Z"}}},
		{name: "largest budget", args: NarrowArgs{MaxTokens: 32768}, max: 32768},
		{name: "zero budget is none", args: NarrowArgs{MaxTokens: 0}},

		{name: "negative budget", args: NarrowArgs{MaxTokens: -1}, err: "max_tokens must be between"},
		{name: "budget too large", args: NarrowArgs{MaxTokens: 32769}, err: "max_tokens must be between"},
		{name: "blank kind", args: NarrowArgs{Filter: &FilterArgs{Kind: []string{" "}}}, err: "filter.kind"},
		{name: "long kind", args: NarrowArgs{Filter: &FilterArgs{Kind: []string{long}}}, err: "filter.kind"},
		{name: "too many kinds", args: NarrowArgs{Filter: &FilterArgs{Kind: make([]string, 65)}}, err: "at most 64"},
		{name: "long source", args: NarrowArgs{Filter: &FilterArgs{Source: long}}, err: "filter.source"},
		{name: "since is not a time", args: NarrowArgs{Since: "yesterday"}, err: "since must be a date"},
		{name: "until has no zone", args: NarrowArgs{Until: "2026-12-01T10:00:00"}, err: "until must be a date"},
		{name: "impossible date", args: NarrowArgs{Since: "2026-02-30"}, err: "since must be a date"},
		{name: "reversed times", args: NarrowArgs{Since: "2026-12-02T00:00:01Z", Until: "2026-12-02T00:00:00Z"}, err: "not be later"},
		{name: "reversed dates", args: NarrowArgs{Since: "2026-12-02", Until: "2026-12-01"}, err: "not be later"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := c.args.narrow()
			if c.err != "" {
				if err == nil || !strings.Contains(err.Error(), c.err) {
					t.Fatalf("err = %v, want %q", err, c.err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got.metadata, c.meta) || got.maxTokens != c.max {
				t.Errorf("got %+v, want metadata %v and max %d", got, c.meta, c.max)
			}
			if got.active() != (c.meta != nil || c.max > 0) {
				t.Errorf("active = %v", got.active())
			}
		})
	}
}

// seedDated stores a memory in the metadata format with a high score.
func seedDated(f *fakeAPI, docs *[]*fakeDoc, ext, text, kind, source, day string) {
	at, err := time.Parse(time.RFC3339, day+"T12:00:00Z")
	if err != nil {
		panic(err)
	}
	f.scores[text] = scoreHigh
	*docs = append(*docs, &fakeDoc{externalID: ext, chunks: []string{text}, meta: jsonRoundTrip(encodeMemoryMeta(kind, []string{"db"}, source, at))})
}

func seedNarrow(f *fakeAPI) {
	seedDated(f, &f.docs, "mem2_a", "alpha one two three", "decision", "a.md", "2026-12-01")
	seedDated(f, &f.docs, "mem2_b", "beta one two three", "fact", "b.md", "2026-12-10")
	seedDated(f, &f.docs, "mem2_c", "gamma one two three", "decision", "b.md", "2026-12-20")
	seedScored(f, "mem_old", "legacy one two three", scoreHigh)
}

func TestNarrowedSearchAndRecall(t *testing.T) {
	cases := []struct {
		name string
		args map[string]any
		want []string
		n    int // results, when a budget makes the choice depend on the rank
	}{
		{name: "no narrowing", want: []string{"alpha", "beta", "gamma", "legacy"}},
		{name: "one kind", args: map[string]any{"filter": map[string]any{"kind": []string{"decision"}}}, want: []string{"alpha", "gamma"}},
		{name: "two kinds", args: map[string]any{"filter": map[string]any{"kind": []string{"decision", "fact"}}}, want: []string{"alpha", "beta", "gamma"}},
		{name: "kind and source", args: map[string]any{"filter": map[string]any{"kind": []string{"decision"}, "source": "b.md"}}, want: []string{"gamma"}},
		{name: "window", args: map[string]any{"since": "2026-12-02", "until": "2026-12-10"}, want: []string{"beta"}},
		{name: "filter and window", args: map[string]any{"filter": map[string]any{"source": "b.md"}, "since": "2026-12-11"}, want: []string{"gamma"}},
		{name: "no match", args: map[string]any{"filter": map[string]any{"kind": []string{"event"}}}},
		{name: "budget for two", args: map[string]any{"max_tokens": 11}, n: 2},
		{name: "budget for none", args: map[string]any{"max_tokens": 3}},
	}
	for _, tool := range []string{toolSearch, toolRecall} {
		for _, c := range cases {
			t.Run(tool+"/"+c.name, func(t *testing.T) {
				h := newHarness(t, seedNarrow)
				args := map[string]any{"query": "one"}
				for k, v := range c.args {
					args[k] = v
				}
				got := toolText(t, h, tool, args)
				var shown []string
				for _, w := range []string{"alpha", "beta", "gamma", "legacy"} {
					if strings.Contains(got, w) {
						shown = append(shown, w)
					}
				}
				if c.n > 0 {
					if len(shown) != c.n {
						t.Errorf("shown = %v, want %d memories", shown, c.n)
					}
				} else if !slices.Equal(shown, c.want) {
					t.Errorf("shown = %v, want %v", shown, c.want)
				}
				if empty := c.want == nil && c.n == 0; strings.Contains(got, narrowedNote) != empty {
					t.Errorf("the note about narrowing: want %v in %q", empty, got)
				}
			})
		}
	}
}

func TestNarrowedCallsRefuseBadArguments(t *testing.T) {
	cases := []struct {
		name string
		args map[string]any
		want string
	}{
		{"unknown filter field", map[string]any{"filter": map[string]any{"tags": []string{"db"}}}, "tags"},
		{"operator in the filter", map[string]any{"filter": map[string]any{"$or": []any{}}}, "$or"},
		{"operator as a source", map[string]any{"filter": map[string]any{"source": map[string]any{"$ne": ""}}}, "source"},
		{"bad since", map[string]any{"since": "last week"}, "since must be"},
		{"budget too large", map[string]any{"max_tokens": 40000}, "max_tokens must be"},
	}
	for _, tool := range []string{toolSearch, toolRecall} {
		for _, c := range cases {
			t.Run(tool+"/"+c.name, func(t *testing.T) {
				h := newHarness(t, seedNarrow)
				c.args["query"] = "one"
				res, err := h.call(t, tool, c.args)
				msg := ""
				if err != nil {
					msg = err.Error()
				} else if res.IsError {
					msg = resultText(t, res)
				}
				if !strings.Contains(msg, c.want) {
					t.Errorf("refusal = %q, want %q", msg, c.want)
				}
				if n := len(h.fake.searches); n != 0 {
					t.Errorf("a refused call made %d searches", n)
				}
			})
		}
	}
}

func TestBudgetBoundsTheMergedResultOfTwoIndexes(t *testing.T) {
	h := newHarness(t, func(f *fakeAPI) {
		f.tenants["t_"+testTenant] = true
		f.indexes[testIndexID], f.indexes[sharedIndexKey] = "t_"+testTenant, "t_"+testTenant
		seedDated(f, &f.docs, "mem2_p", "project one two three", "fact", "", "2026-12-01")
		seedDated(f, f.docsOf(sharedIndexKey), "mem2_s", "common four five six", "fact", "", "2026-12-01")
	})
	for _, c := range []struct{ budget, want int }{{8, 2}, {7, 1}, {4, 1}} {
		got := toolText(t, h, toolRecall, map[string]any{"query": "one", "max_tokens": c.budget})
		if n := strings.Count(got, "score:"); n != c.want {
			t.Errorf("budget %d shows %d memories, want %d:\n%s", c.budget, n, c.want, got)
		}
	}
}

func TestReplacedMemoryDoesNotUseTheBudgetOfRecall(t *testing.T) {
	h := newHarness(t, func(f *fakeAPI) {
		seedDated(f, &f.docs, "mem2_old", "outdated one two three", "fact", "", "2026-12-01")
		f.docs[0].meta[metaKeySupersededBy] = "mem2_new"
		seedDated(f, &f.docs, "mem2_new", "current one two three", "fact", "", "2026-12-02")
		f.scores["outdated one two three"] = 0.99
	})
	if got := toolText(t, h, toolRecall, map[string]any{"query": "one", "max_tokens": 4}); !strings.Contains(got, "current") {
		t.Errorf("recall = %q, want the current memory", got)
	}
}

// TestOldArgumentFormsSendTheOldRequest pins the GraphANN request of the calls that existed before
// the narrowing arguments.
func TestOldArgumentFormsSendTheOldRequest(t *testing.T) {
	grouped := func(q string, k int) graphann.SearchRequest {
		return graphann.SearchRequest{Query: q, K: k, GroupBy: "document", MaxPerDoc: 1}
	}
	cases := []struct {
		name string
		tool string
		args map[string]any
		want graphann.SearchRequest
	}{
		{"search query", toolSearch, map[string]any{"query": "one"}, grouped("one", 40)},
		{"search query and k", toolSearch, map[string]any{"query": "one", "k": 3}, grouped("one", 12)},
		{"search with a scope", toolSearch, map[string]any{"query": "one", "k": 3, "scope": "project"}, grouped("one", 12)},
		{"recall query", toolRecall, map[string]any{"query": "one"}, grouped("one", 20)},
		{"recall query and k", toolRecall, map[string]any{"query": "one", "k": 2}, grouped("one", 8)},
		{"zero values of the new arguments", toolRecall, map[string]any{"query": "one", "since": "", "until": "", "max_tokens": 0}, grouped("one", 20)},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := newHarness(t, seedNarrow)
			toolText(t, h, c.tool, c.args)
			if len(h.fake.searches) != 1 || !reflect.DeepEqual(h.fake.searches[0], c.want) {
				t.Errorf("searches = %+v, want %+v", h.fake.searches, c.want)
			}
		})
	}
}

// oldArguments lists the arguments of each tool before GRAPH-600, required ones first.
var oldArguments = map[string]struct{ required, optional []string }{
	toolStore:      {[]string{"text"}, []string{"scope", "replaces", "kind", "source", "tags"}},
	toolSearch:     {[]string{"query"}, []string{"scope", "k"}},
	toolRecall:     {[]string{"query"}, []string{"k"}},
	toolForget:     {nil, []string{"id", "query", "scope"}},
	toolRelated:    {[]string{"id"}, []string{"scope", "k", "hops"}},
	toolListRecent: {nil, []string{"scope", "k"}},
	toolGet:        {[]string{"id"}, []string{"scope"}},
}

// newArguments lists what GRAPH-600 added. All are optional.
var newArguments = map[string][]string{
	toolSearch: {"filter", "since", "until", "max_tokens"},
	toolRecall: {"filter", "since", "until", "max_tokens"},
}

func checkToolList(t *testing.T, tools []*mcp.Tool) {
	t.Helper()
	if len(tools) != len(oldArguments) {
		t.Errorf("%d tools, want %d", len(tools), len(oldArguments))
	}
	for _, tool := range tools {
		want, ok := oldArguments[tool.Name]
		if !ok {
			t.Errorf("unexpected tool %q", tool.Name)
			continue
		}
		raw, err := json.Marshal(tool.InputSchema)
		if err != nil {
			t.Fatal(err)
		}
		var schema struct {
			Properties map[string]any
			Required   []string
		}
		if err := json.Unmarshal(raw, &schema); err != nil {
			t.Fatal(err)
		}
		slices.Sort(schema.Required)
		if !slices.Equal(schema.Required, want.required) {
			t.Errorf("%s requires %v, want %v", tool.Name, schema.Required, want.required)
		}
		all := slices.Concat(want.required, want.optional, newArguments[tool.Name])
		if len(schema.Properties) != len(all) {
			t.Errorf("%s has %d arguments, want %v", tool.Name, len(schema.Properties), all)
		}
		for _, a := range all {
			if _, ok := schema.Properties[a]; !ok {
				t.Errorf("%s lost the argument %q", tool.Name, a)
			}
		}
	}
}

// TestStdioToolListWithoutConfiguration runs the built binary as an MCP client starts it, with no new
// setting, and pins the tool list on its standard output.
func TestStdioToolListWithoutConfiguration(t *testing.T) {
	cmd := exec.Command(buildBinary(t))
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
	kill := time.AfterFunc(20*time.Second, func() { _ = cmd.Process.Kill() })
	t.Cleanup(func() { _ = stdin.Close(); _ = cmd.Wait(); kill.Stop() })
	const session = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"t","version":"0"}}}
{"jsonrpc":"2.0","method":"notifications/initialized"}
{"jsonrpc":"2.0","id":2,"method":"tools/list"}
`
	if _, err := stdin.Write([]byte(session)); err != nil {
		t.Fatal(err)
	}
	r := bufio.NewReader(stdout)
	for {
		line, err := r.ReadBytes('\n')
		if err != nil {
			t.Fatalf("no tools/list answer: %v", err)
		}
		var msg struct {
			ID     int
			Result mcp.ListToolsResult
		}
		if err := json.Unmarshal(line, &msg); err != nil {
			t.Fatalf("stdout holds a line that is not JSON: %q", line)
		}
		if msg.ID == 2 {
			checkToolList(t, msg.Result.Tools)
			return
		}
	}
}
