package main

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	graphann "github.com/graphann/graphann-client-go"
)

func readyMemory(t *testing.T, f *fakeAPI) *Memory {
	t.Helper()
	m := NewMemory(f, "u-claude", "proj")
	if err := m.Ensure(context.Background()); err != nil {
		t.Fatal(err)
	}
	return m
}

func TestEnsureRetriesAfterFailure(t *testing.T) {
	f := newFake()
	f.failTimes = 1
	m := NewMemory(f, "u-claude", "proj")
	if err := m.Ensure(context.Background()); err == nil {
		t.Fatal("first Ensure: want error")
	}
	if err := m.Ensure(context.Background()); err != nil {
		t.Fatalf("second Ensure: %v", err)
	}
	if m.IndexID != "i_proj" {
		t.Errorf("IndexID = %q, want i_proj", m.IndexID)
	}
}

func TestEnsureIndexCollision(t *testing.T) {
	f := newFake()
	f.tenants["t_other"] = true
	f.indexes["i_proj"] = "t_other" // another tenant owns the plain id

	m := NewMemory(f, "u-claude", "proj")
	if err := m.Ensure(context.Background()); err != nil {
		t.Fatal(err)
	}
	if m.IndexID != "i_u-claude-proj" {
		t.Fatalf("IndexID = %q, want i_u-claude-proj", m.IndexID)
	}
	m2 := NewMemory(f, "u-claude", "proj")
	if err := m2.Ensure(context.Background()); err != nil || m2.IndexID != m.IndexID {
		t.Fatalf("re-resolve: id=%q err=%v, want %q", m2.IndexID, err, m.IndexID)
	}
}

func TestEnsureExistingPlainIndexKept(t *testing.T) {
	f := newFake()
	f.tenants["t_u-claude"] = true
	f.indexes["i_proj"] = "t_u-claude"
	m := NewMemory(f, "u-claude", "proj")
	if err := m.Ensure(context.Background()); err != nil || m.IndexID != "i_proj" {
		t.Fatalf("id=%q err=%v, want i_proj", m.IndexID, err)
	}
}

func TestSameStatement(t *testing.T) {
	cases := []struct {
		name, a, b string
		want       bool
	}{
		{"identical", "The user prefers tabs over spaces in Go code.", "The user prefers tabs over spaces in Go code.", true},
		{"punctuation and case", "The user prefers tabs over spaces in Go code.", "the user prefers TABS over spaces in go code", true},
		{"swapped terms", "The user prefers tabs over spaces in Go code.", "The user prefers spaces over tabs in Go code.", false},
		{"negation", "Deploys run through ArgoCD on the home cluster", "Deploys do not run through ArgoCD on the home cluster", false},
		{"unrelated", "tabs over spaces", "postgres for billing", false},
		{"empty", "", "anything", false},
		{"unicode", "Café résumé naïve", "café résumé NAÏVE!", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := sameStatement(c.a, c.b); got != c.want {
				t.Errorf("sameStatement = %v, want %v", got, c.want)
			}
		})
	}
}

func TestStoreDedup(t *testing.T) {
	f := newFake()
	m := readyMemory(t, f)
	ctx := context.Background()
	const tabs = "The user prefers tabs over spaces in Go code."
	f.scores[tabs] = 0.97
	f.scores["The user prefers spaces over tabs in Go code."] = 0.95

	if r, err := m.Store(ctx, StoreArgs{Text: tabs}); err != nil || r.Duplicate != nil {
		t.Fatalf("first store: %+v %v", r, err)
	}
	r, err := m.Store(ctx, StoreArgs{Text: "the user prefers tabs over spaces in Go code", Kind: "preference"})
	if err != nil || r.Duplicate == nil {
		t.Fatalf("equivalent text must be skipped: %+v %v", r, err)
	}
	r, err = m.Store(ctx, StoreArgs{Text: "The user prefers spaces over tabs in Go code."})
	if err != nil || r.Duplicate != nil {
		t.Fatalf("contradicting text must be stored: %+v %v", r, err)
	}
	if len(f.docs) != 2 {
		t.Errorf("docs = %d, want 2", len(f.docs))
	}
}

func TestStoreDedupTaggedShortMemory(t *testing.T) {
	f := newFake()
	m := readyMemory(t, f)
	ctx := context.Background()
	const text = "Deploy uses ArgoCD"
	if _, err := m.Store(ctx, StoreArgs{Text: text, Kind: "fact"}); err != nil {
		t.Fatal(err)
	}
	stored := encodeMemoryText("fact", nil, "", text)
	f.scores[stored] = 0.86 // prefix dilution lowers the live score of exact duplicates
	r, err := m.Store(ctx, StoreArgs{Text: text})
	if err != nil || r.Duplicate == nil {
		t.Fatalf("tagged duplicate must be skipped: %+v %v", r, err)
	}
}

func TestStoreValidation(t *testing.T) {
	m := readyMemory(t, newFake())
	if _, err := m.Store(context.Background(), StoreArgs{Text: "   "}); err == nil {
		t.Error("blank text: want error")
	}
}

func TestQueryCollapsesChunksPerDocument(t *testing.T) {
	f := newFake()
	m := readyMemory(t, f)
	f.docs = []*fakeDoc{
		{chunks: []string{"alpha retry one", "alpha retry two", "alpha retry three"}},
		{chunks: []string{"beta unrelated alpha"}},
	}
	raw, _ := m.Query(context.Background(), "alpha retry", 2, queryOpts{})
	if len(raw) != 2 || raw[0].DocID != raw[1].DocID {
		t.Fatalf("raw search should be flooded by one doc: %+v", raw)
	}
	got, _ := m.Query(context.Background(), "alpha retry", 2, queryOpts{Collapse: true})
	if len(got) != 2 || got[0].DocID == got[1].DocID {
		t.Fatalf("collapsed search must return distinct docs: %+v", got)
	}
}

func TestQueryMinScoreAndHybridPassthrough(t *testing.T) {
	f := newFake()
	m := readyMemory(t, f)
	f.docs = []*fakeDoc{{chunks: []string{"alpha beta"}}, {chunks: []string{"zzz yyy"}}}
	got, err := m.Query(context.Background(), "alpha beta", 5, queryOpts{MinScore: 0.5, Hybrid: true})
	if err != nil || len(got) != 1 || got[0].DocID != 0 {
		t.Fatalf("got %+v err=%v", got, err)
	}
	if !f.searches[len(f.searches)-1].Hybrid {
		t.Error("Hybrid flag not forwarded")
	}
}

func TestForget(t *testing.T) {
	const (
		tabs   = "prefers tabs"
		spaces = "prefers spaces"
		pg     = "uses postgres"
	)
	seed := func(f *fakeAPI, tabsScore, spacesScore float32) {
		f.docs = []*fakeDoc{
			{externalID: memoryIDPrefix + "a", chunks: []string{tabs}},
			{externalID: memoryIDPrefix + "b", chunks: []string{spaces}},
			{externalID: memoryIDPrefix + "c", chunks: []string{pg}},
		}
		f.scores[tabs], f.scores[spaces], f.scores[pg] = tabsScore, spacesScore, 0.2
	}
	intPtr := func(i int) *int { return &i }
	cases := []struct {
		id          *int
		name        string
		query       string
		wantErr     string
		tabsScore   float32
		spacesScore float32
		wantGone    int // doc id expected deleted, -1 for none
		wantCands   int
	}{
		{name: "id found deletes that memory", id: intPtr(2), tabsScore: 0.9, spacesScore: 0.5, wantGone: 2},
		{name: "id zero is valid", id: intPtr(0), tabsScore: 0.9, spacesScore: 0.5, wantGone: 0},
		{name: "id not found is an error", id: intPtr(99), tabsScore: 0.9, spacesScore: 0.5, wantErr: "no memory with document id 99", wantGone: -1},
		{name: "negative id is an error", id: intPtr(-1), tabsScore: 0.9, spacesScore: 0.5, wantErr: "no memory with document id -1", wantGone: -1},
		{name: "id and query together is an error", id: intPtr(2), query: "indentation", tabsScore: 0.99, spacesScore: 0.5, wantErr: "pass id or query, not both", wantGone: -1},
		{name: "id zero with a query deletes nothing", id: intPtr(0), query: "old db choice", tabsScore: 0.9, spacesScore: 0.5, wantErr: "pass id or query, not both", wantGone: -1},
		{name: "query with one candidate deletes nothing", query: "indentation", tabsScore: 0.99, spacesScore: 0.1, wantGone: -1, wantCands: 1},
		{name: "close candidates delete nothing", query: "indentation", tabsScore: 0.90, spacesScore: 0.88, wantGone: -1, wantCands: 2},
		{name: "candidate above the old threshold deletes nothing", query: "indentation", tabsScore: 0.97, spacesScore: 0.5, wantGone: -1, wantCands: 2},
		{name: "query with no candidate deletes nothing", query: "indentation", tabsScore: 0.1, spacesScore: 0.1, wantGone: -1, wantCands: 0},
		{name: "neither id nor query is an error", wantErr: "query or id is required", wantGone: -1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFake()
			m := readyMemory(t, f)
			seed(f, c.tabsScore, c.spacesScore)
			before := liveDocs(f)
			r, err := m.Forget(context.Background(), c.query, c.id)
			if c.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), c.wantErr) {
					t.Fatalf("err = %v, want it to contain %q", err, c.wantErr)
				}
			} else if err != nil {
				t.Fatalf("Forget: %v", err)
			}
			wantLive := before
			if c.wantGone >= 0 {
				wantLive--
				if !f.docs[c.wantGone].deleted || !r.Removed || r.Deleted.DocID != c.wantGone {
					t.Errorf("doc %d must be deleted and named in the result: %+v", c.wantGone, r)
				}
			} else if r.Removed {
				t.Errorf("nothing may be deleted: %+v", r)
			}
			if got := liveDocs(f); got != wantLive {
				t.Errorf("live docs = %d, want %d", got, wantLive)
			}
			if c.wantErr == "" && len(r.Candidates) != c.wantCands {
				t.Errorf("candidates = %d, want %d", len(r.Candidates), c.wantCands)
			}
		})
	}
}

func TestForgetQueryCapsCandidates(t *testing.T) {
	f := newFake()
	m := readyMemory(t, f)
	for i := range 2 * maxForgetCandidates {
		text := fmt.Sprintf("memory number %d", i)
		f.docs = append(f.docs, &fakeDoc{externalID: fmt.Sprintf("%s%d", memoryIDPrefix, i), chunks: []string{text}})
		f.scores[text] = 0.9
	}
	r, err := m.Forget(context.Background(), "memory", nil)
	if err != nil || r.Removed || len(r.Candidates) != maxForgetCandidates {
		t.Fatalf("candidates = %d removed = %v err = %v, want %d, false, nil", len(r.Candidates), r.Removed, err, maxForgetCandidates)
	}
}

func TestListRecentSkipsDeleted(t *testing.T) {
	f := newFake()
	m := readyMemory(t, f)
	for _, s := range []string{"[kind:fact] one", "two", "three"} {
		f.docs = append(f.docs, &fakeDoc{chunks: []string{s}})
	}
	f.docs[2].deleted = true
	items, total, err := m.ListRecent(context.Background(), 5)
	if err != nil || total != 3 || len(items) != 2 || items[0].Text != "two" || items[1].Text != "[kind:fact] one" {
		t.Fatalf("items=%+v total=%d err=%v", items, total, err)
	}
}

func TestClampK(t *testing.T) {
	for _, c := range []struct{ k, def, max, want int }{{0, 5, 20, 5}, {-1, 5, 20, 5}, {7, 5, 20, 7}, {99, 5, 20, 20}} {
		if got := clampK(c.k, c.def, c.max); got != c.want {
			t.Errorf("clampK(%d)=%d want %d", c.k, got, c.want)
		}
	}
}

var _ graphAPI = (*graphann.Client)(nil)

// New memories carry an external id, so the server can group their chunks and search from them.
func TestStoreGivesEachMemoryAnExternalID(t *testing.T) {
	f := newFake()
	m := readyMemory(t, f)
	for _, text := range []string{"The billing service uses Postgres.", "Deploys go through ArgoCD."} {
		if _, err := m.Store(context.Background(), StoreArgs{Text: text}); err != nil {
			t.Fatal(err)
		}
	}
	a, b := f.docs[0].externalID, f.docs[1].externalID
	if !strings.HasPrefix(a, memoryIDPrefix) || !strings.HasPrefix(b, memoryIDPrefix) || a == b {
		t.Fatalf("external ids = %q, %q; want distinct %q ids", a, b, memoryIDPrefix)
	}
}

func TestQueryAsksTheServerToGroupByDocument(t *testing.T) {
	f := newFake()
	m := readyMemory(t, f)
	if _, err := m.Query(context.Background(), "x", 3, queryOpts{Collapse: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Query(context.Background(), "x", 3, queryOpts{}); err != nil {
		t.Fatal(err)
	}
	grouped, raw := f.searches[len(f.searches)-2], f.searches[len(f.searches)-1]
	if grouped.GroupBy != graphann.SearchGroupByDocument || grouped.MaxPerDoc != 1 {
		t.Fatalf("collapsing query = %+v, want group_by document, max_per_doc 1", grouped)
	}
	if raw.GroupBy != "" {
		t.Fatalf("raw query groups: %+v", raw)
	}
}

func storeAll(t *testing.T, m *Memory, texts ...string) {
	t.Helper()
	for _, text := range texts {
		if _, err := m.Store(context.Background(), StoreArgs{Text: text}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestRelatedSearchesFromTheMemory(t *testing.T) {
	f := newFake()
	m := readyMemory(t, f)
	storeAll(t, m, "billing service postgres database", "billing service invoices postgres", "home cluster argocd deploys")
	res, err := m.Related(context.Background(), 0, 2, 1)
	if err != nil || res.Refused != "" || res.Legacy {
		t.Fatalf("related = %+v err = %v", res, err)
	}
	last := f.searches[len(f.searches)-1]
	if last.RelatedTo != f.docs[0].externalID || last.Query != "" || last.Hops != 0 || last.NovelOnly {
		t.Fatalf("request = %+v, want a one-hop related search from %q", last, f.docs[0].externalID)
	}
	if len(res.Hits) == 0 || res.Hits[0].DocID != 1 {
		t.Fatalf("hits = %+v, want #1 first", res.Hits)
	}
	for _, h := range res.Hits {
		if h.DocID == 0 {
			t.Fatal("the source memory must not be its own relative")
		}
	}
}

func TestRelatedWalkNamesTheMemoryItGoesThrough(t *testing.T) {
	f := newFake()
	m := readyMemory(t, f)
	storeAll(t, m, "billing service postgres database", "billing service invoices postgres", "postgres database backups nightly")
	res, err := m.Related(context.Background(), 0, 5, 2)
	if err != nil || res.Refused != "" {
		t.Fatalf("related = %+v err = %v", res, err)
	}
	walk := f.searches[len(f.searches)-2]
	if walk.Hops != 2 || !walk.NovelOnly || walk.Diversity != relatedDiversity {
		t.Fatalf("walk request = %+v", walk)
	}
	var walked *RelatedHit
	for i := range res.Hits {
		if len(res.Hits[i].Via) > 0 {
			walked = &res.Hits[i]
		}
	}
	if walked == nil || walked.Support != 2 {
		t.Fatalf("no walked hit with a path: %+v", res.Hits)
	}
	if walked.Via[0] != 1 {
		t.Fatalf("via = %v, want #1, the direct neighbour the walk went through", walked.Via)
	}
	if lookup := f.searches[len(f.searches)-1]; lookup.RelatedTo != f.docs[0].externalID || lookup.Hops != 0 || lookup.K != relatedFrontierK {
		t.Fatalf("hop lookup = %+v, want a one-hop related search of the frontier", lookup)
	}
}

// A memory stored before external ids has nothing to search from, so it is matched by its text.
func TestRelatedLegacyMemoryFallsBackToItsText(t *testing.T) {
	f := newFake()
	m := readyMemory(t, f)
	f.docs = append(f.docs, &fakeDoc{chunks: []string{"billing service postgres database"}})
	storeAll(t, m, "billing service invoices postgres")
	res, err := m.Related(context.Background(), 0, 3, 2)
	if err != nil || !res.Legacy {
		t.Fatalf("related = %+v err = %v, want the legacy path", res, err)
	}
	last := f.searches[len(f.searches)-1]
	if last.RelatedTo != "" || last.Query != "billing service postgres database" {
		t.Fatalf("legacy request = %+v, want a text query of the memory", last)
	}
	if len(res.Hits) != 1 || res.Hits[0].DocID != 1 {
		t.Fatalf("hits = %+v", res.Hits)
	}
}

func TestRelatedUnknownMemoryIsRefused(t *testing.T) {
	f := newFake()
	m := readyMemory(t, f)
	res, err := m.Related(context.Background(), 42, 3, 1)
	if err != nil || !strings.Contains(res.Refused, "42") {
		t.Fatalf("related = %+v err = %v", res, err)
	}
}

// In a small index every memory is a direct neighbour, so novel_only leaves nothing; the walk
// then runs once more without it.
func TestRelatedWalkRetriesWithoutNoveltyOnASmallIndex(t *testing.T) {
	f := newFake()
	f.novelEmpty = true
	m := readyMemory(t, f)
	storeAll(t, m, "billing service postgres database", "billing service invoices postgres", "postgres database backups nightly")
	before := len(f.searches)
	res, err := m.Related(context.Background(), 0, 5, 2)
	if err != nil || len(res.Hits) == 0 {
		t.Fatalf("related = %+v err = %v, want hits from the second walk", res, err)
	}
	walks := f.searches[before:]
	if len(walks) < 2 || !walks[0].NovelOnly || walks[1].NovelOnly || walks[1].Hops != relatedWalkHops {
		t.Fatalf("walks = %+v, want a novel_only walk then a plain walk", walks)
	}
}

func TestFormatRelated(t *testing.T) {
	hit := func(doc int, text string) Hit { return Hit{DocID: doc, HasDoc: true, Text: text, Score: 0.8} }
	f := newFormatter("proj", counterNonce())
	walked, err := f.related(3, RelatedResult{Hits: []RelatedHit{{Hit: hit(7, "backups run nightly"), Via: []int{5}, Support: 2}}})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"related to #3", "(#7)", "backups run nightly", "via #5", "(2 paths)"} {
		if !strings.Contains(walked, want) {
			t.Fatalf("walk output %q lacks %q", walked, want)
		}
	}
	legacy, err := f.related(3, RelatedResult{Legacy: true})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(legacy, "predates memory ids") || !strings.Contains(legacy, "nothing related to #3") {
		t.Fatalf("legacy output = %q", legacy)
	}
}

func recallResult(id string, score float32, rerank *float32) graphann.SearchResult {
	return graphann.SearchResult{
		ID: id, Score: score, RerankScore: rerank,
		Metadata: map[string]any{"document_id": float64(len(id))},
	}
}

func TestSelectHitsRecallRule(t *testing.T) {
	c := defaultRecallConfig()
	f32 := func(v float64) *float32 { x := float32(v); return &x }
	tests := []struct {
		name string
		in   []graphann.SearchResult
		want []string
	}{
		{"dense below the floor is dropped", []graphann.SearchResult{recallResult("a", float32(c.MinScore)-0.01, f32(5))}, nil},
		{"rerank below the threshold is dropped", []graphann.SearchResult{recallResult("a", 0.9, f32(c.MinRerank-0.5))}, nil},
		{"both pass", []graphann.SearchResult{recallResult("a", 0.9, f32(0))}, []string{"a"}},
		{"missing rerank falls back to the dense rule", []graphann.SearchResult{recallResult("a", 0.9, nil)}, []string{"a"}},
		{"missing rerank never rescues a low dense score", []graphann.SearchResult{recallResult("a", 0.4, nil)}, nil},
		{"dense exactly at the floor passes", []graphann.SearchResult{recallResult("a", float32(c.MinScore), f32(0))}, []string{"a"}},
		{"rerank exactly at the threshold passes", []graphann.SearchResult{recallResult("a", 0.9, f32(c.MinRerank))}, []string{"a"}},
		{"dense order wins over rerank order", []graphann.SearchResult{
			recallResult("bb", 0.8, f32(4)), recallResult("a", 0.9, f32(1)),
		}, []string{"a", "bb"}},
		{"a mix keeps only the passing results", []graphann.SearchResult{
			recallResult("a", 0.9, f32(1)), recallResult("bb", 0.9, f32(c.MinRerank-1)), recallResult("ccc", 0.5, f32(1)), recallResult("dddd", 0.85, nil),
		}, []string{"a", "dddd"}},
		{"no results", nil, nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var got []string
			for _, h := range selectHits(&graphann.SearchResponse{Results: tc.in}, recallMaxK, c.opts()) {
				got = append(got, h.ChunkID)
			}
			if fmt.Sprint(got) != fmt.Sprint(tc.want) {
				t.Errorf("kept %v, want %v", got, tc.want)
			}
		})
	}
}

func TestSelectHitsIgnoresRerankWithoutRequest(t *testing.T) {
	low := float32(-20)
	hits := selectHits(&graphann.SearchResponse{Results: []graphann.SearchResult{recallResult("a", 0.9, &low)}}, 5, defaultQueryOpts)
	if len(hits) != 1 {
		t.Errorf("hits = %d, want 1: a rerank score must not drop a result when none was requested", len(hits))
	}
}

// storedDocs returns the documents of every AddDocuments call, in order.
func storedDocs(f *fakeAPI) []graphann.Document {
	var out []graphann.Document
	for _, r := range f.adds {
		out = append(out, r.Documents...)
	}
	return out
}

var fixedNow = time.Date(2026, 12, 14, 9, 30, 15, 0, time.UTC)

// metadataMemory returns a ready Memory in metadata mode with a fixed clock.
func metadataMemory(t *testing.T, f *fakeAPI) *Memory {
	t.Helper()
	m := readyMemory(t, f).WithMetadataMode(true)
	m.now = func() time.Time { return fixedNow }
	return m
}

func TestStoreFlagOffWritesPrefixText(t *testing.T) {
	f := newFake()
	m := readyMemory(t, f)
	args := StoreArgs{Text: "Prefer tabs", Kind: "Preference", Tags: []string{"Go", "Infra"}, Source: "chat"}
	if _, err := m.Store(context.Background(), args); err != nil {
		t.Fatal(err)
	}
	docs := storedDocs(f)
	if len(docs) != 1 {
		t.Fatalf("documents = %d, want 1", len(docs))
	}
	d := docs[0]
	if want := "[kind:preference tags:go,infra source:chat] Prefer tabs"; d.Text != want {
		t.Errorf("text = %q, want %q", d.Text, want)
	}
	if d.Metadata != nil || d.Upsert {
		t.Errorf("metadata = %v, upsert = %v, want none", d.Metadata, d.Upsert)
	}
	if !regexp.MustCompile(`^mem_[0-9a-f]{32}$`).MatchString(d.ID) {
		t.Errorf("id = %q, want mem_ and 32 hex characters", d.ID)
	}
	if _, err := m.Store(context.Background(), StoreArgs{Text: "Another fact entirely"}); err != nil {
		t.Fatal(err)
	}
	if ids := storedDocs(f); ids[0].ID == ids[1].ID {
		t.Errorf("flag off must give each write a random id, got %q twice", ids[0].ID)
	}
	if f.lookups != 0 {
		t.Errorf("lookups = %d, want 0 with the flag off", f.lookups)
	}
}

func TestStoreMetadataModeDocument(t *testing.T) {
	cases := []struct {
		want map[string]any
		name string
		args StoreArgs
	}{
		{map[string]any{"kind": "preference", "tags": []string{"go", "infra"}, "source": "chat"}, "all fields",
			StoreArgs{Text: "Prefer tabs", Kind: "Preference", Tags: []string{"Go", "Infra"}, Source: " chat "}},
		{map[string]any{}, "no fields", StoreArgs{Text: "Prefer tabs"}},
		{map[string]any{"kind": "fact"}, "kind only", StoreArgs{Text: "Prefer tabs", Kind: "fact"}},
		{map[string]any{}, "blank fields are left out", StoreArgs{Text: "Prefer tabs", Kind: "  ", Tags: []string{"", "  "}, Source: "\n"}},
		{map[string]any{"source": "a b"}, "source stays one line", StoreArgs{Text: "Prefer tabs", Source: "a\nb"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFake()
			m := metadataMemory(t, f)
			if _, err := m.Store(context.Background(), c.args); err != nil {
				t.Fatal(err)
			}
			docs := storedDocs(f)
			if len(docs) != 1 {
				t.Fatalf("documents = %d, want 1", len(docs))
			}
			d := docs[0]
			if d.Text != "Prefer tabs" {
				t.Errorf("text = %q, want the clean text", d.Text)
			}
			if !d.Upsert || d.ID != stableMemoryID("Prefer tabs") {
				t.Errorf("id = %q upsert = %v, want the stable id with upsert", d.ID, d.Upsert)
			}
			want := map[string]any{"mem_format": metadataFormat, "created_at": "2026-12-14T09:30:15Z"}
			maps.Copy(want, c.want)
			if !reflect.DeepEqual(d.Metadata, want) {
				t.Errorf("metadata = %#v, want %#v", d.Metadata, want)
			}
		})
	}
}

func TestStableMemoryID(t *testing.T) {
	const base = "Deploys use ArgoCD"
	cases := []struct {
		name, text string
		same       bool
	}{
		{"identical", base, true},
		{"outer white space", "  Deploys use ArgoCD\n", true},
		{"inner runs of white space", "Deploys   use\tArgoCD", true},
		{"newline between words", "Deploys use\nArgoCD", true},
		{"different case", "deploys use argocd", false},
		{"different words", "Deploys use Flux", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := stableMemoryID(c.text) == stableMemoryID(base); got != c.same {
				t.Errorf("same id = %v, want %v", got, c.same)
			}
		})
	}
	if got, want := stableMemoryID(base), "mem2_77758b4b170b7e115db6c3ccfb46f021"; got != want {
		t.Errorf("id = %q, want %q", got, want)
	}
}

func TestStoreMetadataModeSkipsDuplicate(t *testing.T) {
	f := newFake()
	m := metadataMemory(t, f)
	ctx := context.Background()
	const text = "The user prefers tabs over spaces in Go code."
	// The live scores of an exact duplicate: 0.9675 for clean text, 0.96 with a prefix.
	f.scores[text] = 0.9675
	if r, err := m.Store(ctx, StoreArgs{Text: text, Kind: "preference"}); err != nil || r.Duplicate != nil {
		t.Fatalf("first store: %+v %v", r, err)
	}
	r, err := m.Store(ctx, StoreArgs{Text: "the user prefers tabs over spaces in Go code"})
	if err != nil || r.Duplicate == nil {
		t.Fatalf("second store must skip: %+v %v", r, err)
	}
	if r.Duplicate.Meta == nil || r.Duplicate.Meta.Kind != "preference" || r.Duplicate.Text != text {
		t.Errorf("duplicate = %+v, want the existing metadata-mode memory", r.Duplicate)
	}
	if liveDocs(f) != 1 || len(storedDocs(f)) != 1 {
		t.Errorf("live = %d, writes = %d, want 1 and 1", liveDocs(f), len(storedDocs(f)))
	}
}

func TestStoreMetadataModeConcurrentSameText(t *testing.T) {
	const writers = 8
	f := newFake()
	f.blindSearch = true // every writer passes the duplicate check
	m := metadataMemory(t, f)
	var wg sync.WaitGroup
	errs := make(chan error, writers)
	for range writers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := m.Store(context.Background(), StoreArgs{Text: "Deploys use ArgoCD", Kind: "decision"})
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Errorf("store: %v", err)
		}
	}
	if got := liveDocs(f); got != 1 {
		t.Fatalf("live documents = %d, want 1", got)
	}
	if got := len(storedDocs(f)); got != writers {
		t.Errorf("writes = %d, want %d (every writer reached the write)", got, writers)
	}
	if f.lookups != 1 {
		t.Errorf("capability checks = %d, want 1", f.lookups)
	}
}

func TestStoreReportsTheChunkOfThisWrite(t *testing.T) {
	f := newFake()
	f.blindSearch = true
	m := metadataMemory(t, f)
	var got []string
	for range 2 {
		r, err := m.Store(context.Background(), StoreArgs{Text: "Deploys use ArgoCD"})
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, r.ChunkID)
	}
	if want := []string{"chunk-0", "chunk-1"}; !slices.Equal(got, want) {
		t.Errorf("chunk ids = %v, want %v: the second upsert gets a new id", got, want)
	}
}

func TestStoreCapabilityFallback(t *testing.T) {
	const writers = 8
	logs := captureLog(t)
	f := newFake()
	f.dropMetadata = true
	m := metadataMemory(t, f)
	secret := make([]string, writers)
	var wg sync.WaitGroup
	for i := range writers {
		secret[i] = fmt.Sprintf("Confidential fact number %d", i)
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := m.Store(context.Background(), StoreArgs{Text: secret[i], Kind: "fact", Tags: []string{"x"}, Source: "chat"}); err != nil {
				t.Errorf("store: %v", err)
			}
		}()
	}
	wg.Wait()
	if f.lookups != 1 {
		t.Errorf("capability checks = %d, want 1", f.lookups)
	}
	if got := liveDocs(f); got != writers {
		t.Fatalf("live documents = %d, want %d", got, writers)
	}
	for _, d := range f.docs {
		if d.deleted {
			continue
		}
		if !strings.HasPrefix(d.chunks[0], "[kind:fact tags:x source:chat] Confidential fact number ") {
			t.Errorf("stored text = %q, want the prefix format", d.chunks[0])
		}
	}
	// One write in metadata mode, then the rewrite; every other write goes straight to the prefix.
	var metaWrites int
	for _, d := range storedDocs(f) {
		if d.Metadata != nil {
			metaWrites++
		}
		if !d.Upsert || !strings.HasPrefix(d.ID, metadataIDPrefix) {
			t.Errorf("document %+v: want a stable id with upsert", d)
		}
	}
	if metaWrites != 1 {
		t.Errorf("metadata-mode writes = %d, want 1", metaWrites)
	}
	if n := strings.Count(logs.String(), "prefix format"); n != 1 {
		t.Errorf("fallback log lines = %d, want 1\n%s", n, logs.String())
	}
	for _, s := range append(secret, "chat") {
		if strings.Contains(logs.String(), s) {
			t.Errorf("log shows memory data %q:\n%s", s, logs.String())
		}
	}
	// Later stores stay in the prefix format and do not check again.
	before := f.lookups
	if _, err := m.Store(context.Background(), StoreArgs{Text: "A later fact", Kind: "fact"}); err != nil {
		t.Fatal(err)
	}
	last := storedDocs(f)[len(storedDocs(f))-1]
	if last.Metadata != nil || last.Text != "[kind:fact] A later fact" || f.lookups != before {
		t.Errorf("later store = %+v (lookups %d -> %d), want the prefix format and no check", last, before, f.lookups)
	}
}

func TestStoreCapabilityKept(t *testing.T) {
	f := newFake()
	m := metadataMemory(t, f)
	for _, text := range []string{"first fact", "second fact"} {
		if _, err := m.Store(context.Background(), StoreArgs{Text: text}); err != nil {
			t.Fatal(err)
		}
	}
	if f.lookups != 1 {
		t.Errorf("capability checks = %d, want 1", f.lookups)
	}
	for _, d := range storedDocs(f) {
		if d.Metadata == nil {
			t.Errorf("document %+v lost its metadata", d)
		}
	}
}

func TestStoreCapabilityCheckErrorRetries(t *testing.T) {
	logs := captureLog(t)
	f := newFake()
	api := &failingAPI{fakeAPI: f, lookupErr: errors.New("boom")}
	m := NewMemory(api, "u-claude", "proj").WithMetadataMode(true)
	if _, err := m.Store(context.Background(), StoreArgs{Text: "first fact"}); err != nil {
		t.Fatalf("a failed check must not fail the store: %v", err)
	}
	if !strings.Contains(logs.String(), "metadata check failed") {
		t.Errorf("want a log line for the failed check:\n%s", logs.String())
	}
	api.lookupErr = nil
	if _, err := m.Store(context.Background(), StoreArgs{Text: "second fact"}); err != nil {
		t.Fatal(err)
	}
	if f.lookups != 1 {
		t.Errorf("lookups = %d, want the check to run again and pass once", f.lookups)
	}
	for _, d := range storedDocs(f) {
		if d.Metadata == nil || d.Text != strings.TrimSpace(d.Text) {
			t.Errorf("document %+v: want metadata mode", d)
		}
	}
}

func TestMetadataModeRoundTripThroughTools(t *testing.T) {
	cases := []struct {
		name string
		text string
	}{
		{"plain text", "Deploys use ArgoCD"},
		{"text that looks like a prefix", "[source:foo] bar"},
		{"text that looks like a full prefix", "[kind:fact tags:a source:b] body"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := newHarness(t, nil)
			h.mem.WithMetadataMode(true).now = func() time.Time { return fixedNow }
			res, err := h.call(t, toolStore, map[string]any{"text": c.text, "kind": "decision", "tags": []string{"ci"}, "source": "chat"})
			if err != nil || res.IsError {
				t.Fatalf("store: err=%v res=%+v", err, res)
			}
			meta := fmt.Sprintf("scope:project date:2026-12-14 kind:decision tags:ci source:chat] %s\n", c.text)
			calls := []struct {
				args map[string]any
				tool string
				want string
			}{
				{map[string]any{"id": 0}, toolGet, "(#0) [" + meta},
				{map[string]any{"query": c.text}, toolSearch, "(#0) [score:1.000 " + meta},
				{nil, toolListRecent, "(#0) [" + meta},
			}
			for _, call := range calls {
				res, err := h.call(t, call.tool, call.args)
				if err != nil || res.IsError {
					t.Fatalf("%s: err=%v res=%+v", call.tool, err, res)
				}
				if text := resultText(t, res); !strings.Contains(text, call.want) {
					t.Errorf("%s: missing %q\n%s", call.tool, call.want, text)
				}
			}
		})
	}
}
