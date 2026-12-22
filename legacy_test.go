package main

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"testing"
)

// Characterisation tests: they pin how documents written by release v0.2.9 and earlier
// are read today, so a storage-format change cannot break old data silently.

type legacyDoc struct {
	ext   string // empty for documents written before external ids
	text  string // stored chunk text, prefix included
	body  string // text an agent must see
	meta  string // kind, tags and source an agent must see
	score float32
}

// legacyCorpus is indexed by document id.
var legacyCorpus = []legacyDoc{
	{"mem_aaa", "[kind:preference tags:go,infra source:chat] Prefer tabs over spaces", "Prefer tabs over spaces", "kind:preference tags:go,infra source:chat", 0.90},
	{"mem_bbb", "[kind:decision] Use ArgoCD for deploys", "Use ArgoCD for deploys", "kind:decision", 0.80},
	{"mem_ccc", "[tags:db] Postgres for billing", "Postgres for billing", "tags:db", 0.70},
	{"mem_ddd", "[source:docs/readme.md] Docs live in the readme", "Docs live in the readme", "source:docs/readme.md", 0.60},
	{"", "[kind:fact tags:k8s source:chat] Cluster runs Talos", "Cluster runs Talos", "kind:fact tags:k8s source:chat", 0.50},
	{"", "plain note without prefix", "plain note without prefix", "", 0.40},
	{"", "[kind:todo] Rotate keys", "Rotate keys", "kind:todo", 0.38},
}

const (
	legacyDocFull   = 0 // modern id, kind + tags + source
	legacyDocKind   = 1 // modern id, kind only
	legacyDocNoExt  = 4 // no external id, kind + tags + source
	legacyDocPlain  = 5 // no external id, no prefix
	legacyDocLowest = 6
	legacyMarker    = "predates memory ids: matched by its text, one hop only"
)

// legacyLine is the line an agent sees for a legacy document; score is shown when scored is set.
func legacyLine(i int, scored bool) string {
	d := legacyCorpus[i]
	segs := ""
	if scored {
		segs = fmt.Sprintf("score:%.3f ", d.score)
	}
	segs += "scope:project date:undated"
	if d.meta != "" {
		segs += " " + d.meta
	}
	return fmt.Sprintf("(#%d) [%s] %s", i, segs, d.body)
}

// legacyRecallLine is the line recall shows: the score first, then the metadata.
func legacyRecallLine(i int) string { return legacyLine(i, true) }

func seedLegacy(f *fakeAPI) {
	for _, d := range legacyCorpus {
		seedScored(f, d.ext, d.text, d.score)
	}
}

func TestLegacyFixturesMatchEncoder(t *testing.T) {
	cases := []struct {
		name   string
		kind   string
		source string
		tags   []string
		doc    int
	}{
		{"kind tags source", "preference", "chat", []string{"go", "infra"}, legacyDocFull},
		{"kind only", "decision", "", nil, legacyDocKind},
		{"tags only", "", "", []string{"db"}, 2},
		{"source only", "", "docs/readme.md", nil, 3},
		{"no external id, all fields", "fact", "chat", []string{"k8s"}, legacyDocNoExt},
		{"kind only, no external id", "todo", "", nil, legacyDocLowest},
		{"no metadata", "", "", nil, legacyDocPlain},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			d := legacyCorpus[c.doc]
			if got := encodeMemoryText(c.kind, c.tags, c.source, d.body); got != d.text {
				t.Errorf("encodeMemoryText = %q, want stored %q", got, d.text)
			}
			if got := stripTagPrefix(d.text); got != d.body {
				t.Errorf("stripTagPrefix = %q, want %q", got, d.body)
			}
		})
	}
}

func TestLegacyStripTagPrefix(t *testing.T) {
	cases := []struct {
		name, in, want string
	}{
		{"user bracket is kept", "[WIP] finish the report", "[WIP] finish the report"},
		{"prefix only without trailing space is kept", "[kind:fact]", "[kind:fact]"},
		{"source with spaces", "[kind:note source:my notes file] body", "body"},
		{"only the first prefix is removed", "[kind:a] [kind:b] body", "[kind:b] body"},
		{"multi-line text keeps later lines", "[kind:a] line one\nline two", "line one\nline two"},
		// Looks wrong: unprefixed text that starts like a prefix loses it, because the format is ambiguous.
		{"unprefixed text that looks like a prefix", "[source:foo] bar", "bar"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := stripTagPrefix(c.in); got != c.want {
				t.Errorf("stripTagPrefix(%q) = %q, want %q", c.in, got, c.want)
			}
		})
	}
}

func TestLegacyQuery_KeepsRawPrefixAndStableIDs(t *testing.T) {
	f := newFake()
	seedLegacy(f)
	mem := readyMemory(t, f)

	first, err := mem.Query(context.Background(), "anything", len(legacyCorpus), queryOpts{Collapse: true})
	if err != nil {
		t.Fatal(err)
	}
	second, err := mem.Query(context.Background(), "anything", len(legacyCorpus), queryOpts{Collapse: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(first) != len(legacyCorpus) {
		t.Fatalf("hits = %d, want %d", len(first), len(legacyCorpus))
	}
	for i, h := range first {
		want := legacyCorpus[i]
		if !h.HasDoc || h.DocID != i {
			t.Errorf("hit %d: doc id = %d (has=%v), want %d", i, h.DocID, h.HasDoc, i)
		}
		// The raw text keeps kind/tags/source, so callers can still recover them.
		if h.Text != want.text {
			t.Errorf("hit %d: raw text = %q, want %q", i, h.Text, want.text)
		}
		if second[i].DocID != h.DocID || second[i].Text != h.Text {
			t.Errorf("hit %d: second query differs: %+v vs %+v", i, second[i], h)
		}
	}
	if want := legacyCorpus[legacyDocNoExt].ext; first[legacyDocNoExt].ChunkID == want || first[legacyDocNoExt].ChunkID == "" {
		t.Errorf("no-external-id hit chunk id = %q, want a non-empty server chunk id", first[legacyDocNoExt].ChunkID)
	}
	if got := first[legacyDocFull].ChunkID; got != legacyCorpus[legacyDocFull].ext {
		t.Errorf("modern hit chunk id = %q, want its external id %q", got, legacyCorpus[legacyDocFull].ext)
	}
}

func TestLegacyTools_ReadBackBothShapes(t *testing.T) {
	h := newHarness(t, seedLegacy)

	t.Run("recall shows undated and the kind, and honours the floor", func(t *testing.T) {
		res, err := h.call(t, toolRecall, map[string]any{"query": "anything", "k": len(legacyCorpus)})
		if err != nil || res.IsError {
			t.Fatalf("recall: err=%v res=%+v", err, res)
		}
		text := resultText(t, res)
		for i, d := range legacyCorpus {
			line := legacyRecallLine(i)
			present := d.score >= recallMinScore
			if got := strings.Contains(text, line); got != present {
				t.Errorf("doc %d line %q present = %v, want %v\n%s", i, line, got, present, text)
			}
		}
		for _, d := range legacyCorpus {
			if d.text != d.body && strings.Contains(text, d.text) {
				t.Errorf("recall shows the raw tag prefix of %q:\n%s", d.text, text)
			}
		}
	})

	t.Run("search labels every shape by document id", func(t *testing.T) {
		res, err := h.call(t, toolSearch, map[string]any{"query": "anything", "k": len(legacyCorpus)})
		if err != nil || res.IsError {
			t.Fatalf("search: err=%v res=%+v", err, res)
		}
		text := resultText(t, res)
		for i := range legacyCorpus {
			want := legacyLine(i, true) + "\n"
			if !strings.Contains(text, want) {
				t.Errorf("search output missing %q\n%s", want, text)
			}
		}
	})

	t.Run("list_recent walks ids downward and shows the kind", func(t *testing.T) {
		res, err := h.call(t, toolListRecent, nil)
		if err != nil || res.IsError {
			t.Fatalf("list_recent: err=%v res=%+v", err, res)
		}
		text := resultText(t, res)
		prev := -1
		for i := len(legacyCorpus) - 1; i >= 0; i-- {
			line := legacyLine(i, false) + "\n"
			pos := strings.Index(text, line)
			if pos < 0 || pos < prev {
				t.Errorf("line %q at %d, want after %d\n%s", line, pos, prev, text)
			}
			prev = pos
		}
		if strings.Contains(text, legacyCorpus[0].text) {
			t.Errorf("list_recent shows the raw tag prefix:\n%s", text)
		}
	})
}

func TestLegacyRelated(t *testing.T) {
	t.Run("document with external id uses related_to and no legacy note", func(t *testing.T) {
		h := newHarness(t, seedLegacy)
		res, err := h.call(t, toolRelated, map[string]any{"id": legacyDocFull})
		if err != nil || res.IsError {
			t.Fatalf("related: err=%v res=%+v", err, res)
		}
		text := resultText(t, res)
		if strings.Contains(text, legacyMarker) {
			t.Errorf("modern document flagged as legacy:\n%s", text)
		}
		if got := lastSearch(t, h.fake).RelatedTo; got != legacyCorpus[legacyDocFull].ext {
			t.Errorf("related_to = %q, want %q", got, legacyCorpus[legacyDocFull].ext)
		}
		if !strings.Contains(text, "(#1) [score:0.800 scope:project date:undated kind:decision] Use ArgoCD for deploys") || strings.Contains(text, "(#0)") {
			t.Errorf("want neighbours without the source:\n%s", text)
		}
	})

	t.Run("document without external id falls back to its text, one hop", func(t *testing.T) {
		h := newHarness(t, seedLegacy)
		res, err := h.call(t, toolRelated, map[string]any{"id": legacyDocNoExt, "hops": 2})
		if err != nil || res.IsError {
			t.Fatalf("related: err=%v res=%+v", err, res)
		}
		text := resultText(t, res)
		if !strings.HasPrefix(text, "(#4 "+legacyMarker+")\n") {
			t.Errorf("missing legacy note:\n%s", text)
		}
		req := lastSearch(t, h.fake)
		if req.RelatedTo != "" || req.Hops != 0 || req.NovelOnly {
			t.Errorf("search = %+v, want a plain text query with no walk", req)
		}
		if req.Query != legacyCorpus[legacyDocNoExt].body {
			t.Errorf("query = %q, want the stripped source text %q", req.Query, legacyCorpus[legacyDocNoExt].body)
		}
		if strings.Contains(text, "Cluster runs Talos") {
			t.Errorf("source memory returned as related to itself:\n%s", text)
		}
		if !strings.Contains(text, "(#0) [score:0.900 scope:project date:undated kind:preference tags:go,infra source:chat] Prefer tabs over spaces") || strings.Contains(text, "via") {
			t.Errorf("want one-hop neighbours without paths:\n%s", text)
		}
	})

	t.Run("plain unprefixed legacy document is matched by its whole text", func(t *testing.T) {
		h := newHarness(t, seedLegacy)
		res, err := h.call(t, toolRelated, map[string]any{"id": legacyDocPlain})
		if err != nil || res.IsError {
			t.Fatalf("related: err=%v res=%+v", err, res)
		}
		if got := lastSearch(t, h.fake).Query; got != legacyCorpus[legacyDocPlain].text {
			t.Errorf("query = %q, want %q", got, legacyCorpus[legacyDocPlain].text)
		}
		if !strings.HasPrefix(resultText(t, res), "(#5 ") {
			t.Errorf("missing legacy note: %q", resultText(t, res))
		}
	})
}

func TestLegacyForgetByID(t *testing.T) {
	for _, id := range []int{legacyDocFull, legacyDocNoExt} {
		t.Run(legacyCorpus[id].body, func(t *testing.T) {
			h := newHarness(t, seedLegacy)
			res, err := h.call(t, toolForget, map[string]any{"id": id})
			if err != nil || res.IsError {
				t.Fatalf("forget: err=%v res=%+v", err, res)
			}
			text := resultText(t, res)
			if !strings.Contains(text, "Forgot memory #"+strconv.Itoa(id)+" (1 chunk(s)):\n") || !strings.Contains(text, legacyLine(id, false)+"\n") {
				t.Errorf("forget output = %q", text)
			}
			if !h.fake.docs[id].deleted || liveDocs(h.fake) != len(legacyCorpus)-1 {
				t.Errorf("deleted=%v live=%d, want only doc %d removed", h.fake.docs[id].deleted, liveDocs(h.fake), id)
			}
		})
	}
}

func TestLegacyStoreDedupAgainstPrefixedDocument(t *testing.T) {
	h := newHarness(t, seedLegacy)
	// The stored text carries a prefix; the duplicate check compares the stripped body.
	h.fake.scores[legacyCorpus[legacyDocFull].text] = scoreHigh
	res, err := h.call(t, toolStore, map[string]any{"text": legacyCorpus[legacyDocFull].body})
	if err != nil || res.IsError {
		t.Fatalf("store: err=%v res=%+v", err, res)
	}
	if text := resultText(t, res); !strings.Contains(text, "Skipped — already stored as memory #0") {
		t.Errorf("store = %q, want a duplicate skip", text)
	}
	if len(h.fake.docs) != len(legacyCorpus) {
		t.Errorf("docs = %d, want %d", len(h.fake.docs), len(legacyCorpus))
	}
}

// v029Records are the records that the release v0.2.9 binary wrote to a live GraphANN server,
// copied from the server: external id and chunk text.
var v029Records = []struct{ ext, text, line string }{
	{
		"mem_935857326236ec76d4c0510b03318362",
		"[kind:decision tags:deploy,argocd source:docs/ops.md] Deploys of the billing service go through ArgoCD, never kubectl apply",
		"(#0) [scope:project date:undated kind:decision tags:deploy,argocd source:docs/ops.md] Deploys of the billing service go through ArgoCD, never kubectl apply",
	},
	{
		"mem_cba8dba656c2ad451bd93ff2e716f56b",
		"[kind:preference] The user prefers tabs over spaces in Go files",
		"(#1) [scope:project date:undated kind:preference] The user prefers tabs over spaces in Go files",
	},
	{
		"mem_e0cf600404a37bf09d218ffec705c680",
		"Zażółć gęślą jaźń: the staging database runs Postgres 17",
		"(#2) [scope:project date:undated] Zażółć gęślą jaźń: the staging database runs Postgres 17",
	},
}

func TestV029RecordsReadBack(t *testing.T) {
	h := newHarness(t, func(f *fakeAPI) {
		for _, r := range v029Records {
			seedDoc(f, r.ext, r.text)
		}
	})
	list, err := h.call(t, toolListRecent, nil)
	if err != nil || list.IsError {
		t.Fatalf("list_recent: err=%v res=%+v", err, list)
	}
	for id, r := range v029Records {
		if text := resultText(t, list); !strings.Contains(text, r.line+"\n") {
			t.Errorf("list_recent missing %q\n%s", r.line, text)
		}
		got, err := h.call(t, toolGet, map[string]any{"id": id})
		if err != nil || got.IsError {
			t.Fatalf("get %d: err=%v res=%+v", id, err, got)
		}
		if text := resultText(t, got); !strings.Contains(text, r.line+"\n") {
			t.Errorf("get missing %q\n%s", r.line, text)
		}
	}
}
