package main

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"os"
	"sort"
	"strings"
	"testing"
	"time"

	graphann "github.com/graphann/graphann-client-go"
)

// Live feature probe against a real GraphANN. Runs only with GRAPHANN_PROBE=1.
// It writes only into the tenant it creates and deletes that tenant at the end.

const (
	probeTenantPrefix = "mcp-probe-"
	probeIndexWait    = 45 * time.Second
	probePollEvery    = 500 * time.Millisecond
	probeCallLimit    = 60 * time.Second
	probeSameScore    = 0.01
	probeBudgetTokens = 200
	probeMinScore     = 0.95
	probeRecencyWt    = 0.5
	probeRecencyLife  = "24h"
	probeBroadQuery   = "database cache ingress routing"
	probeResultLimit  = 10
	probeMaxAttempts  = 2
	probeRequestLimit = 15 * time.Second
	probeHealthLimit  = 5 * time.Second
)

const (
	resYes = "yes"
	resNo  = "no"
	resNA  = "n/a"
)

// probeDoc is one seed document in index A.
type probeDoc struct {
	meta   map[string]any
	extID  string
	text   string
	marker string
}

var probeDocs = []probeDoc{
	{extID: "p-1", marker: "Postgres", text: "Postgres is the database for the billing service.",
		meta: map[string]any{"kind": "fact", "tags": []string{"go", "infra"}, "source": "probe", "created": "2026-12-14T09:00:00Z"}},
	{extID: "p-2", marker: "Redis", text: "Redis is the cache for the session store.",
		meta: map[string]any{"kind": "preference", "tags": []string{"cache"}, "source": "probe", "created": "2026-12-01T09:00:00Z", "superseded_by": "p-1"}},
	{extID: "p-3", marker: "Traefik", text: "Traefik routes ingress traffic into the cluster.",
		meta: map[string]any{"kind": "decision", "tags": []string{"net"}, "source": "probe", "created": "2026-11-01T09:00:00Z"}},
}

// probeUserKeys are the metadata keys the probe writes itself.
var probeUserKeys = map[string]bool{"kind": true, "tags": true, "source": true, "created": true, "superseded_by": true}

type prober struct {
	t      *testing.T
	sdk    *graphann.Client
	tenant string
	idxA   string
	idxB   string
	docIDs map[string]int // external id -> numeric document id, filled by item 2
	lines  []string
}

type probeItem struct {
	name string
	run  func(p *prober, ctx context.Context) (string, string)
}

func TestProbeLiveFeatures(t *testing.T) {
	if os.Getenv("GRAPHANN_PROBE") == "" {
		t.Skip("set GRAPHANN_PROBE=1 to run the live feature probe")
	}
	ctx := context.Background()
	sdk, err := graphann.NewClient(graphann.WithBaseURL(envOr("GRAPHANN_URL", defaultGraphANNURL)),
		graphann.WithRetryPolicy(probeRetry()), graphann.WithHTTPClient(&http.Client{Timeout: probeRequestLimit}))
	if err != nil {
		t.Fatal(err)
	}
	stamp := time.Now().UnixNano()
	slug := fmt.Sprintf("%s%d", probeTenantPrefix, stamp)
	canaryHealth(ctx, t, sdk, "before create")
	start := time.Now()
	tenant, err := sdk.CreateTenant(ctx, graphann.CreateTenantRequest{ID: slug, Name: slug})
	fmt.Printf("CANARY create tenant: %s (err=%v)\n", time.Since(start).Round(time.Millisecond), err)
	if err != nil || tenant == nil || tenant.ID == "" {
		// The create may have succeeded server-side; the guarded cleanup deletes only this run's slug.
		deleteTenantOnCleanup(t, sdk, slug, slug, probeTenantPrefix)
		t.Fatalf("canary: create tenant %q failed: %v", slug, err)
	}
	p := &prober{t: t, sdk: sdk, tenant: tenant.ID, docIDs: map[string]int{}}
	// Cleanups run last-in first-out: register the item 13 report first so it runs after the delete.
	p.reportDeleteOnCleanup(tenant.ID, slug)
	deleteTenantOnCleanup(t, sdk, slug, tenant.ID, probeTenantPrefix)
	canaryHealth(ctx, t, sdk, "after create")
	p.idxA = p.createIndex(ctx, fmt.Sprintf("probe-a-%d", stamp))
	p.idxB = p.createIndex(ctx, fmt.Sprintf("probe-b-%d", stamp))
	p.seed(ctx)

	items := []probeItem{
		{"1 server version", (*prober).itemVersion},
		{"2 metadata write and read", (*prober).itemMetadata},
		{"3 metadata_filter equality", (*prober).itemFilterEquals},
		{"4 metadata_filter $exists", (*prober).itemFilterExists},
		{"5 upsert by external id", (*prober).itemUpsert},
		{"6 read by external id and numeric id", (*prober).itemReadByID},
		{"7 hybrid search", (*prober).itemHybrid},
		{"8 rerank", (*prober).itemRerank},
		{"9 recency, min score, context budget, citations", (*prober).itemV013},
		{"10 dedup score clean vs prefixed", (*prober).itemDedupScore},
		{"11 two indexes, model and scores", (*prober).itemTwoIndexes},
		{"12 creation time", (*prober).itemCreationTime},
	}
	for _, it := range items {
		res, ev := it.run(p, ctx)
		p.emit(it.name, res, ev)
	}
	p.reportLeftovers(ctx, tenant.ID)
	if got, want := len(p.lines), len(items); got != want {
		t.Errorf("logged %d item lines, want %d", got, want)
	}
}

func probeRetry() graphann.RetryPolicy {
	p := graphann.DefaultRetryPolicy()
	p.MaxAttempts = probeMaxAttempts
	return p
}

// canaryHealth fails the test at once if /health errors or answers slower than probeHealthLimit.
func canaryHealth(ctx context.Context, t *testing.T, sdk *graphann.Client, label string) {
	t.Helper()
	start := time.Now()
	h, err := sdk.Health(ctx)
	d := time.Since(start)
	fmt.Printf("CANARY health %s: %s (err=%v)\n", label, d.Round(time.Millisecond), err)
	if err != nil || h == nil {
		t.Fatalf("canary: health %s failed: %v", label, err)
	}
	if d > probeHealthLimit {
		t.Fatalf("canary: health %s took %s, limit %s", label, d, probeHealthLimit)
	}
}

func (p *prober) emit(item, res, evidence string) {
	line := fmt.Sprintf("PROBE %s: %s | %s", item, res, evidence)
	p.lines = append(p.lines, line)
	fmt.Println(line)
}

func (p *prober) createIndex(ctx context.Context, id string) string {
	p.t.Helper()
	idx, err := p.sdk.CreateIndex(ctx, p.tenant, graphann.CreateIndexRequest{ID: id, Name: id, Description: "feature probe index"})
	if err != nil || idx == nil || idx.ID == "" {
		p.t.Fatalf("create index %q: %v", id, err)
	}
	return idx.ID
}

func (p *prober) add(ctx context.Context, idx string, docs ...graphann.Document) (*graphann.AddDocumentsResponse, error) {
	p.t.Helper()
	return p.sdk.AddDocuments(ctx, p.tenant, idx, graphann.AddDocumentsRequest{Documents: docs})
}

// seed stores probeDocs in index A and waits until a broad search sees all of them.
func (p *prober) seed(ctx context.Context) {
	p.t.Helper()
	docs := make([]graphann.Document, 0, len(probeDocs))
	for _, d := range probeDocs {
		docs = append(docs, graphann.Document{ID: d.extID, Text: d.text, Metadata: d.meta})
	}
	if _, err := p.add(ctx, p.idxA, docs...); err != nil {
		p.t.Fatalf("seed add: %v", err)
	}
	_, err := p.waitSearch(ctx, p.idxA, graphann.SearchRequest{Query: probeBroadQuery, K: probeResultLimit}, func(r *graphann.SearchResponse) bool {
		return len(r.Results) >= len(probeDocs)
	})
	if err != nil {
		p.t.Fatalf("seed not searchable: %v", err)
	}
}

// waitSearch repeats a search until ok accepts the response or probeIndexWait passes.
func (p *prober) waitSearch(ctx context.Context, idx string, req graphann.SearchRequest, ok func(*graphann.SearchResponse) bool) (*graphann.SearchResponse, error) {
	p.t.Helper()
	deadline := time.Now().Add(probeIndexWait)
	var last *graphann.SearchResponse
	var lastErr error
	for {
		cctx, cancel := context.WithTimeout(ctx, probeCallLimit)
		last, lastErr = p.sdk.Search(cctx, p.tenant, idx, req)
		cancel()
		if lastErr == nil && ok(last) {
			return last, nil
		}
		if time.Now().After(deadline) {
			if lastErr == nil {
				lastErr = errors.New("condition not met before the wait bound")
			}
			return last, fmt.Errorf("wait %s: %w", probeIndexWait, lastErr)
		}
		time.Sleep(probePollEvery)
	}
}

func (p *prober) search(ctx context.Context, idx string, req graphann.SearchRequest) (*graphann.SearchResponse, error) {
	p.t.Helper()
	cctx, cancel := context.WithTimeout(ctx, probeCallLimit)
	defer cancel()
	return p.sdk.Search(cctx, p.tenant, idx, req)
}

func broad(opts ...func(*graphann.SearchRequest)) graphann.SearchRequest {
	r := graphann.SearchRequest{Query: probeBroadQuery, K: probeResultLimit}
	for _, o := range opts {
		o(&r)
	}
	return r
}

// markers returns the seed-document markers found in the results, in rank order.
func markers(r *graphann.SearchResponse) []string {
	var out []string
	for _, res := range r.Results {
		out = append(out, markerOf(res.Text))
	}
	return out
}

func markerOf(text string) string {
	for _, d := range probeDocs {
		if strings.Contains(text, d.marker) {
			return d.marker
		}
	}
	return "?"
}

func scoreList(r *graphann.SearchResponse) string {
	parts := make([]string, 0, len(r.Results))
	for _, res := range r.Results {
		parts = append(parts, fmt.Sprintf("%s=%.4f", markerOf(res.Text), res.Score))
	}
	return strings.Join(parts, ",")
}

func sortedKeys(md any) []string {
	m, ok := md.(map[string]any)
	if !ok {
		return nil
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func errEvidence(what string, err error) (string, string) {
	return resNo, fmt.Sprintf("%s failed: %v", what, err)
}

func (p *prober) itemVersion(ctx context.Context) (string, string) {
	h, err := p.sdk.Health(ctx)
	if err != nil {
		return resNo, fmt.Sprintf("version unknown; health failed: %v", err)
	}
	return resNo, fmt.Sprintf("version=unknown; /health returns status=%q only, the client has no version method, and the server routes list no version endpoint", h.Status)
}

func (p *prober) itemMetadata(ctx context.Context) (string, string) {
	resp, err := p.search(ctx, p.idxA, broad())
	if err != nil || len(resp.Results) == 0 {
		return errEvidence("search", err)
	}
	var hitKeys []string
	for _, r := range resp.Results {
		if markerOf(r.Text) == "Postgres" {
			hitKeys = sortedKeys(r.Metadata)
		}
		if id, ok := docIDFromMetadata(r.Metadata); ok {
			p.docIDs[extIDOf(markerOf(r.Text))] = id
		}
	}
	id := p.docIDs["p-1"]
	doc, derr := p.sdk.GetDocument(ctx, p.tenant, p.idxA, id)
	if derr != nil {
		return errEvidence("get document", derr)
	}
	listed, lerr := p.listEntries(ctx, p.idxA, "p-1")
	if lerr != nil {
		return errEvidence("list documents", lerr)
	}
	var listKeys []string
	if len(listed) > 0 {
		for k := range listed[0].Metadata {
			listKeys = append(listKeys, k)
		}
		sort.Strings(listKeys)
	}
	userBack := 0
	for _, k := range hitKeys {
		if probeUserKeys[k] {
			userBack++
		}
	}
	res := resNo
	if userBack > 0 {
		res = resYes
	}
	return res, fmt.Sprintf("search hit keys=%v; list entry keys=%v; GetDocument(id=%d) returns external_id=%q and %d chunks, no metadata field in the response type",
		hitKeys, listKeys, id, doc.ExternalID, doc.TotalChunks)
}

func extIDOf(marker string) string {
	for _, d := range probeDocs {
		if d.marker == marker {
			return d.extID
		}
	}
	return ""
}

func (p *prober) listEntries(ctx context.Context, idx, prefix string) ([]graphann.ListDocumentEntry, error) {
	p.t.Helper()
	cctx, cancel := context.WithTimeout(ctx, probeCallLimit)
	defer cancel()
	return p.sdk.ListDocuments(cctx, p.tenant, idx, graphann.ListDocumentsRequest{Prefix: prefix, Limit: probeResultLimit}).All(cctx)
}

func (p *prober) itemFilterEquals(ctx context.Context) (string, string) {
	req := broad(func(r *graphann.SearchRequest) {
		r.Filter.MetadataFilter = map[string]any{"kind": "fact"}
	})
	resp, err := p.search(ctx, p.idxA, req)
	if err != nil {
		return errEvidence("filtered search", err)
	}
	got := markers(resp)
	res := resNo
	if len(got) == 1 && got[0] == "Postgres" {
		res = resYes
	}
	return res, fmt.Sprintf("kind=fact over 3 documents returned %v", got)
}

func (p *prober) itemFilterExists(ctx context.Context) (string, string) {
	run := func(want bool) ([]string, error) {
		resp, err := p.search(ctx, p.idxA, broad(func(r *graphann.SearchRequest) {
			r.Filter.MetadataFilter = map[string]any{"superseded_by": map[string]any{"$exists": want}}
		}))
		if err != nil {
			return nil, err
		}
		m := markers(resp)
		sort.Strings(m)
		return m, nil
	}
	yes, yerr := run(true)
	no, nerr := run(false)
	if yerr != nil || nerr != nil {
		return resNo, fmt.Sprintf("$exists:true err=%v; $exists:false err=%v", yerr, nerr)
	}
	res := resNo
	if fmt.Sprint(yes) == "[Redis]" && fmt.Sprint(no) == "[Postgres Traefik]" {
		res = resYes
	}
	return res, fmt.Sprintf("superseded_by $exists:true -> %v; $exists:false -> %v", yes, no)
}

func (p *prober) itemUpsert(ctx context.Context) (string, string) {
	const extID, first, second = "p-up", "Upsert probe alpha: the pager rotation changes every Monday morning.", "Upsert probe beta: the pager rotation now changes every Thursday evening."
	if _, err := p.add(ctx, p.idxA, graphann.Document{ID: extID, Text: first, Upsert: true}); err != nil {
		return errEvidence("first add", err)
	}
	r1, err := p.waitSearch(ctx, p.idxA, graphann.SearchRequest{Query: first, K: probeResultLimit}, func(r *graphann.SearchResponse) bool {
		return topText(r) == first
	})
	if err != nil {
		return errEvidence("first search", err)
	}
	id1, _ := docIDFromMetadata(r1.Results[0].Metadata)
	if _, err := p.add(ctx, p.idxA, graphann.Document{ID: extID, Text: second, Upsert: true}); err != nil {
		return errEvidence("second add", err)
	}
	r2, err := p.waitSearch(ctx, p.idxA, graphann.SearchRequest{Query: second, K: probeResultLimit}, func(r *graphann.SearchResponse) bool {
		return topText(r) == second
	})
	if err != nil {
		return errEvidence("second search", err)
	}
	id2, _ := docIDFromMetadata(r2.Results[0].Metadata)
	entries, lerr := p.listEntries(ctx, p.idxA, extID)
	if lerr != nil {
		return errEvidence("list documents", lerr)
	}
	oldLeft := 0
	for _, r := range r2.Results {
		if r.Text == first {
			oldLeft++
		}
	}
	replaced := len(entries) == 1 && entries[0].Text == second && oldLeft == 0
	res := resNo
	if replaced {
		res = resYes
	}
	return res, fmt.Sprintf("entries with id %q after 2 adds=%d; text replaced=%t; old text still searchable=%t; numeric id %d -> %d (changed=%t)",
		extID, len(entries), len(entries) == 1 && entries[0].Text == second, oldLeft > 0, id1, id2, id1 != id2)
}

func topText(r *graphann.SearchResponse) string {
	if len(r.Results) == 0 {
		return ""
	}
	return r.Results[0].Text
}

func (p *prober) itemReadByID(ctx context.Context) (string, string) {
	id := p.docIDs["p-1"]
	byNum, nerr := p.sdk.GetDocument(ctx, p.tenant, p.idxA, id)
	entries, lerr := p.listEntries(ctx, p.idxA, "p-1")
	if nerr != nil {
		return errEvidence("get by numeric id", nerr)
	}
	if lerr != nil {
		return errEvidence("list by prefix", lerr)
	}
	return resNo, fmt.Sprintf("numeric id %d: GetDocument ok, external_id=%q; external id: the client has no GET-by-external-id and the server route takes an integer only; ListDocuments prefix %q returned %d entry",
		id, byNum.ExternalID, "p-1", len(entries))
}

func scoresDiffer(a, b *graphann.SearchResponse) bool {
	if len(a.Results) != len(b.Results) {
		return true
	}
	for i := range a.Results {
		if markerOf(a.Results[i].Text) != markerOf(b.Results[i].Text) || a.Results[i].Score != b.Results[i].Score {
			return true
		}
	}
	return false
}

func (p *prober) itemHybrid(ctx context.Context) (string, string) {
	const q = "Traefik"
	off, err1 := p.search(ctx, p.idxA, graphann.SearchRequest{Query: q, K: probeResultLimit})
	on, err2 := p.search(ctx, p.idxA, graphann.SearchRequest{Query: q, K: probeResultLimit, Hybrid: true})
	if err1 != nil || err2 != nil {
		return resNo, fmt.Sprintf("search errors: %v / %v", err1, err2)
	}
	res := resNo
	if scoresDiffer(off, on) {
		res = resYes
	}
	return res, fmt.Sprintf("dense %s | hybrid %s", scoreList(off), scoreList(on))
}

func (p *prober) itemRerank(ctx context.Context) (string, string) {
	off, err1 := p.search(ctx, p.idxA, broad())
	on, err2 := p.search(ctx, p.idxA, broad(func(r *graphann.SearchRequest) { r.Rerank = true }))
	if err1 != nil || err2 != nil {
		return resNo, fmt.Sprintf("search errors: %v / %v", err1, err2)
	}
	scored := 0
	for _, r := range on.Results {
		if r.RerankScore != nil {
			scored++
		}
	}
	applied := "unreported"
	if on.RerankApplied != nil {
		applied = fmt.Sprint(*on.RerankApplied)
	}
	res := resNo
	if scored > 0 || scoresDiffer(off, on) {
		res = resYes
	}
	return res, fmt.Sprintf("rerank_applied=%s; results with rerank_score=%d of %d; order or scores differ=%t", applied, scored, len(on.Results), scoresDiffer(off, on))
}

func (p *prober) itemV013(ctx context.Context) (string, string) {
	base, err := p.search(ctx, p.idxA, broad())
	if err != nil {
		return errEvidence("baseline search", err)
	}
	var notes []string
	effects := 0

	rec, rerr := p.search(ctx, p.idxA, broad(func(r *graphann.SearchRequest) {
		r.Recency = &graphann.RecencyBoost{Field: "created", HalfLife: probeRecencyLife, Weight: probeRecencyWt}
	}))
	switch {
	case rerr != nil:
		notes = append(notes, fmt.Sprintf("recency: error %v", rerr))
	default:
		applied := rec.RecencyApplied != nil && *rec.RecencyApplied
		changed := scoresDiffer(base, rec)
		if applied || changed {
			effects++
		}
		notes = append(notes, fmt.Sprintf("recency: recency_applied=%t scores changed=%t", applied, changed))
	}

	floor := float32(probeMinScore)
	ms, merr := p.search(ctx, p.idxA, broad(func(r *graphann.SearchRequest) {
		r.MinScore, r.MinScoreOn = &floor, graphann.MinScoreOnScore
	}))
	switch {
	case merr != nil:
		notes = append(notes, fmt.Sprintf("min_score: error %v", merr))
	default:
		changed := len(ms.Results) != len(base.Results) || ms.Answerable != nil
		if changed {
			effects++
		}
		ans := "unreported"
		if ms.Answerable != nil {
			ans = fmt.Sprint(*ms.Answerable)
		}
		notes = append(notes, fmt.Sprintf("min_score=%.2f: results %d -> %d, answerable=%s", floor, len(base.Results), len(ms.Results), ans))
	}

	cb, cerr := p.search(ctx, p.idxA, broad(func(r *graphann.SearchRequest) {
		r.ContextBudget = &graphann.ContextBudget{Tokens: probeBudgetTokens}
	}))
	switch {
	case cerr != nil:
		notes = append(notes, fmt.Sprintf("context_budget: error %v", cerr), "citations: not testable")
	default:
		if cb.Context != nil {
			effects++
			notes = append(notes, fmt.Sprintf("context_budget: used %d of %d tokens", cb.Context.TokensUsed, cb.Context.Budget))
		} else {
			notes = append(notes, "context_budget: no context block in response")
		}
		cites := 0
		for _, r := range cb.Results {
			cites += len(r.Cite)
		}
		if cites > 0 {
			effects++
		}
		notes = append(notes, fmt.Sprintf("citations: %d cite entries (the query is a topic list, not a sentence)", cites))
	}
	res := resNo
	if effects == 4 {
		res = resYes
	}
	return res, fmt.Sprintf("request fields exist in client v%s; %d of 4 had an effect: %s", graphann.Version, effects, strings.Join(notes, "; "))
}

func (p *prober) topScore(ctx context.Context, idx, query, wantText string) (float32, error) {
	p.t.Helper()
	resp, err := p.waitSearch(ctx, idx, graphann.SearchRequest{Query: query, K: probeResultLimit}, func(r *graphann.SearchResponse) bool {
		for _, res := range r.Results {
			if strings.HasSuffix(res.Text, wantText) {
				return true
			}
		}
		return false
	})
	if err != nil {
		return 0, err
	}
	for _, res := range resp.Results {
		if strings.HasSuffix(res.Text, wantText) {
			return res.Score, nil
		}
	}
	return 0, errors.New("stored text not in results")
}

func (p *prober) itemDedupScore(ctx context.Context) (string, string) {
	const clean = "Nightly regression tests run against the staging cluster before every release."
	const prefixed = "Weekly load tests run against the sandbox environment before every launch."
	if _, err := p.add(ctx, p.idxA,
		graphann.Document{ID: "p-clean", Text: clean},
		graphann.Document{ID: "p-prefix", Text: encodeMemoryText("fact", []string{"ci", "release"}, "chat", prefixed)},
	); err != nil {
		return errEvidence("add", err)
	}
	cs, cerr := p.topScore(ctx, p.idxA, clean, clean)
	ps, perr := p.topScore(ctx, p.idxA, prefixed, prefixed)
	if cerr != nil || perr != nil {
		return resNo, fmt.Sprintf("search errors: clean=%v prefixed=%v", cerr, perr)
	}
	res := resNo
	if cs >= dedupThreshold {
		res = resYes
	}
	return res, fmt.Sprintf("exact duplicate top score: clean text=%.4f, with [kind:.. tags:.. source:..] prefix=%.4f (dedupThreshold=%.2f)", cs, ps, dedupThreshold)
}

func (p *prober) itemTwoIndexes(ctx context.Context) (string, string) {
	const text = "Backups of the billing database run nightly at 02:00 UTC."
	const query = "when do billing database backups run"
	for _, idx := range []string{p.idxA, p.idxB} {
		if _, err := p.add(ctx, idx, graphann.Document{ID: "p-two", Text: text}); err != nil {
			return errEvidence("add to "+idx, err)
		}
	}
	sa, aerr := p.topScore(ctx, p.idxA, query, text)
	sb, berr := p.topScore(ctx, p.idxB, query, text)
	ia, e1 := p.sdk.GetIndex(ctx, p.tenant, p.idxA)
	ib, e2 := p.sdk.GetIndex(ctx, p.tenant, p.idxB)
	if aerr != nil || berr != nil || e1 != nil || e2 != nil {
		return resNo, fmt.Sprintf("errors: searchA=%v searchB=%v getA=%v getB=%v", aerr, berr, e1, e2)
	}
	stA, _ := p.sdk.GetIndexStatus(ctx, p.tenant, p.idxA)
	state := "unreported"
	if stA != nil && stA.EmbedSpaceState != "" {
		state = string(stA.EmbedSpaceState)
	}
	same := ia.EmbeddingModel == ib.EmbeddingModel && ia.Dimension == ib.Dimension && math.Abs(float64(sa-sb)) <= probeSameScore
	res := resNo
	if same {
		res = resYes
	}
	return res, fmt.Sprintf("A model=%q dim=%d (embedding_dimension=%d), B model=%q dim=%d; top score A=%.4f B=%.4f; A embed_space_state=%s",
		ia.EmbeddingModel, ia.Dimension, ia.EmbeddingDimension, ib.EmbeddingModel, ib.Dimension, sa, sb, state)
}

func (p *prober) itemCreationTime(ctx context.Context) (string, string) {
	resp, err := p.search(ctx, p.idxA, broad())
	if err != nil || len(resp.Results) == 0 {
		return errEvidence("search", err)
	}
	var sysKeys []string
	for _, k := range sortedKeys(resp.Results[0].Metadata) {
		if !probeUserKeys[k] {
			sysKeys = append(sysKeys, k)
		}
	}
	var timeKeys []string
	m, _ := resp.Results[0].Metadata.(map[string]any)
	for _, k := range sysKeys {
		lk := strings.ToLower(k)
		if strings.Contains(lk, "creat") || strings.Contains(lk, "time") || strings.HasSuffix(lk, "_at") {
			timeKeys = append(timeKeys, fmt.Sprintf("%s=%v", k, m[k]))
		}
	}
	res := resNo
	if len(timeKeys) > 0 {
		res = resYes
	}
	return res, fmt.Sprintf("system keys on a search hit=%v; time-like keys=%v; GetDocument response type has no time field", sysKeys, timeKeys)
}

// reportDeleteOnCleanup logs item 13 after the delete cleanup ran, from a read of the tenant.
func (p *prober) reportDeleteOnCleanup(tenantID, slug string) {
	p.t.Helper()
	p.t.Cleanup(func() {
		cctx, cancel := context.WithTimeout(context.Background(), tenantCleanupLimit)
		defer cancel()
		_, err := p.sdk.GetTenant(cctx, tenantID)
		res := resNo
		if errors.Is(err, graphann.ErrNotFound) {
			res = resYes
		}
		p.emit("13 tenant delete", res, fmt.Sprintf("tenant %q (slug %q) read after delete returned: %v", tenantID, slug, err))
	})
}

// reportLeftovers lists tenants this run did not create. It never deletes them.
func (p *prober) reportLeftovers(ctx context.Context, own string) {
	p.t.Helper()
	list, err := p.sdk.ListTenants(ctx)
	if err != nil {
		fmt.Printf("LEFTOVERS list failed: %v\n", err)
		return
	}
	var ids []string
	for _, tn := range list.Tenants {
		id := strings.TrimPrefix(tn.ID, serverTenantPrefix)
		if tn.ID != own && (strings.HasPrefix(id, evalTenantPrefix) || strings.HasPrefix(id, probeTenantPrefix)) {
			ids = append(ids, tn.ID)
		}
	}
	fmt.Printf("LEFTOVERS pre-existing eval-/mcp-probe- tenants (not deleted): %d %v (total tenants: %d)\n", len(ids), ids, list.Total)
}
