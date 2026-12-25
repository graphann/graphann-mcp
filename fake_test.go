package main

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
	"unicode/utf8"

	graphann "github.com/graphann/graphann-client-go"
)

// fakeAPI is an in-memory graphAPI. Search ranks stored chunks by word
// overlap with the query; fixed scores can be injected through scores.
type fakeAPI struct {
	tenants map[string]bool
	indexes map[string]string  // index id -> owning tenant
	scores  map[string]float32 // chunk text -> forced score
	numDocs map[string]int     // index id -> documents the index reports
	calls   map[string]int     // requests by method name
	docs    []*fakeDoc
	// separate holds the documents of every index that does not use docs: a shared index, or a
	// project index that a test registers with own.
	separate map[string]*[]*fakeDoc
	// searchIndexes lists the index id of each search, in order.
	searchIndexes []string
	searches      []graphann.SearchRequest
	adds          []graphann.AddDocumentsRequest
	mu            sync.Mutex
	failTimes     int // GetTenant failures before success
	lookups       int // LookupEntry calls
	// novelEmpty answers a novel_only walk with nothing, as the server does when every
	// memory is a direct neighbour of the source.
	novelEmpty bool
	// dropMetadata models a server that keeps no user metadata.
	dropMetadata bool
	// splitLong makes AddDocuments split a long text into chunks, as the live instance does.
	splitLong bool
	// blindSearch makes every plain text search return nothing, so a duplicate check misses.
	blindSearch bool
	// sharded models an index with several shards: a read or delete by integer id answers 409.
	sharded bool
}

type fakeDoc struct {
	meta       map[string]any
	externalID string
	chunks     []string
	// offsets holds the byte range of each chunk in the stored text. It is nil for a document that
	// was not split, and GetDocument then reports no offsets.
	offsets [][2]int
	deleted bool
	// intID, when set, is the integer id that the server reports. Several documents can share one.
	intID *int
}

// id returns the integer id of the document at position pos.
func (d *fakeDoc) id(pos int) int {
	if d.intID != nil {
		return *d.intID
	}
	return pos
}

// Chunk sizes of the live instance, measured on 2026-12-14: chunks of about 400 bytes that overlap by
// 49 bytes and carry byte offsets that point into the stored text.
const (
	fakeChunkBytes   = 400
	fakeChunkOverlap = 49
)

// splitLikeLive splits text into overlapping chunks, never inside a character.
func splitLikeLive(text string) (chunks []string, offsets [][2]int) {
	if len(text) <= fakeChunkBytes {
		return []string{text}, nil
	}
	for start := 0; start < len(text); {
		end := min(start+fakeChunkBytes, len(text))
		for end < len(text) && !utf8.RuneStart(text[end]) {
			end--
		}
		chunks = append(chunks, text[start:end])
		offsets = append(offsets, [2]int{start, end})
		if end == len(text) {
			break
		}
		start = end - fakeChunkOverlap
		for start < len(text) && !utf8.RuneStart(text[start]) {
			start++
		}
	}
	return chunks, offsets
}

// docsOf returns the documents of index ix. The shared index always has its own list.
func (f *fakeAPI) docsOf(ix string) *[]*fakeDoc {
	if f.separate == nil {
		f.separate = map[string]*[]*fakeDoc{}
	}
	if d, ok := f.separate[ix]; ok {
		return d
	}
	if strings.HasPrefix(ix, "i_"+sharedIndexName) {
		d := &[]*fakeDoc{}
		f.separate[ix] = d
		return d
	}
	return &f.docs
}

// own gives index ix a document list of its own, so one fake can hold many projects.
func (f *fakeAPI) own(ix string) *[]*fakeDoc {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.separate == nil {
		f.separate = map[string]*[]*fakeDoc{}
	}
	d := &[]*fakeDoc{}
	f.separate[ix] = d
	return d
}

func newFake() *fakeAPI {
	return &fakeAPI{tenants: map[string]bool{}, indexes: map[string]string{}, numDocs: map[string]int{}, scores: map[string]float32{}}
}

func (f *fakeAPI) GetTenant(_ context.Context, id string) (*graphann.Tenant, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.tally("GetTenant")
	if f.failTimes > 0 {
		f.failTimes--
		return nil, graphann.ErrNetwork
	}
	if f.tenants[id] {
		return &graphann.Tenant{ID: id}, nil
	}
	return nil, graphann.ErrNotFound
}

func (f *fakeAPI) CreateTenant(_ context.Context, r graphann.CreateTenantRequest) (*graphann.Tenant, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	id := "t_" + r.ID
	f.tenants[id] = true
	return &graphann.Tenant{ID: id}, nil
}

func (f *fakeAPI) GetIndex(_ context.Context, tenantID, indexID string) (*graphann.Index, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.tally("GetIndex")
	f.tally("GetIndex " + indexID)
	if owner, ok := f.indexes[indexID]; ok && owner == tenantID {
		return &graphann.Index{ID: indexID, NumDocs: f.numDocs[indexID]}, nil
	}
	return nil, graphann.ErrNotFound
}

func (f *fakeAPI) ListIndexes(_ context.Context, tenantID string) (*graphann.ListIndexesResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.tally("ListIndexes")
	out := &graphann.ListIndexesResponse{}
	for id, owner := range f.indexes {
		if owner == tenantID {
			out.Indexes = append(out.Indexes, graphann.Index{ID: id, NumDocs: f.numDocs[id]})
		}
	}
	out.Total = len(out.Indexes)
	return out, nil
}

func (f *fakeAPI) CreateIndex(_ context.Context, tenantID string, r graphann.CreateIndexRequest) (*graphann.Index, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	id := "i_" + r.ID
	if _, taken := f.indexes[id]; taken {
		return nil, graphann.ErrConflict
	}
	f.indexes[id] = tenantID
	return &graphann.Index{ID: id}, nil
}

// AddDocuments keeps one live document per external id when a document sets Upsert, and gives
// each write a new numeric id, as the live server does.
func (f *fakeAPI) AddDocuments(_ context.Context, _, ix string, r graphann.AddDocumentsRequest) (*graphann.AddDocumentsResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.adds = append(f.adds, r)
	dp := f.docsOf(ix)
	resp := &graphann.AddDocumentsResponse{}
	for _, d := range r.Documents {
		if d.Upsert && d.ID != "" {
			for _, old := range *dp {
				if !old.deleted && old.externalID == d.ID {
					old.deleted = true
				}
			}
		}
		doc := &fakeDoc{externalID: d.ID, chunks: []string{d.Text}}
		if f.splitLong {
			doc.chunks, doc.offsets = splitLikeLive(d.Text)
		}
		if d.Metadata != nil && !f.dropMetadata {
			doc.meta = jsonRoundTrip(d.Metadata)
		}
		*dp = append(*dp, doc)
		resp.Added++
		resp.ChunkIDs = append(resp.ChunkIDs, fmt.Sprintf("chunk-%d", len(*dp)-1))
	}
	return resp, nil
}

// tally counts one request. The caller holds mu.
func (f *fakeAPI) tally(method string) {
	if f.calls == nil {
		f.calls = map[string]int{}
	}
	f.calls[method]++
}

// jsonRoundTrip returns v as the server stores and returns it: numbers become float64 and lists
// become []any.
func jsonRoundTrip(v any) map[string]any {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	var out map[string]any
	if err := json.Unmarshal(b, &out); err != nil {
		panic(err)
	}
	return out
}

// LookupEntry returns the live document with external id ext and its metadata, or nil.
func (f *fakeAPI) LookupEntry(_ context.Context, _, ix, ext string) (*graphann.ListDocumentEntry, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lookups++
	f.tally("LookupEntry")
	for _, d := range *f.docsOf(ix) {
		if !d.deleted && d.externalID == ext {
			return &graphann.ListDocumentEntry{ID: ext, Text: strings.Join(d.chunks, " "), Metadata: d.meta}, nil
		}
	}
	return nil, nil
}

// Search ranks by word overlap with the query. A related search ranks by overlap with the
// source document's text, leaves the source out, and answers ErrNotFound for an unknown
// external id, as the server does. A walk puts the source's best other match on each path.
func (f *fakeAPI) Search(_ context.Context, _, ix string, r graphann.SearchRequest) (*graphann.SearchResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.searches = append(f.searches, r)
	f.searchIndexes = append(f.searchIndexes, ix)
	docs := *f.docsOf(ix)
	if f.blindSearch && r.RelatedTo == "" {
		return &graphann.SearchResponse{}, nil
	}
	if r.NovelOnly && f.novelEmpty {
		return &graphann.SearchResponse{}, nil
	}
	if r.ContextBudget != nil && r.GroupBy != "" {
		return nil, fmt.Errorf("context_budget cannot be combined with group_by: %w", graphann.ErrValidation)
	}
	query, source := r.Query, -1
	if r.RelatedTo != "" {
		for id, d := range docs {
			if !d.deleted && d.externalID == r.RelatedTo {
				source, query = id, strings.Join(d.chunks, " ")
			}
		}
		if source < 0 {
			return nil, graphann.ErrNotFound
		}
	}
	var all []graphann.SearchResult
	for id, d := range docs {
		if d.deleted || id == source {
			continue
		}
		for ci, c := range d.chunks {
			sc, ok := f.scores[c]
			if !ok {
				sc = overlap(query, c)
			}
			rid := d.externalID
			if rid == "" {
				rid = fmt.Sprintf("c%d-%d", id, ci)
			}
			if !matchesFilter(d.meta, r.Filter.MetadataFilter) {
				continue
			}
			md := map[string]any{"document_id": float64(d.id(id)), "chunk_index": float64(ci)}
			for k, v := range d.meta {
				md[k] = v
			}
			all = append(all, graphann.SearchResult{ID: rid, Text: c, Score: sc, Metadata: md})
		}
	}
	for i := range all {
		for j := i + 1; j < len(all); j++ {
			if all[j].Score > all[i].Score {
				all[i], all[j] = all[j], all[i]
			}
		}
	}
	if len(all) > r.K {
		all = all[:r.K]
	}
	if r.ContextBudget != nil {
		all = spendBudget(all, r.ContextBudget.Tokens)
	}
	if r.Hops >= 2 && len(all) > 1 {
		via := all[0]
		for i := 1; i < len(all); i++ {
			all[i].Path = []graphann.RelatedHop{{ID: via.ID, Score: via.Score}, {ID: all[i].ID, Score: all[i].Score}}
			all[i].Support = 2
		}
		if r.NovelOnly {
			all = all[1:] // the first hop is a direct neighbour, which novel_only leaves out
		}
	}
	return &graphann.SearchResponse{Results: all, Total: len(all)}, nil
}

// GetDocument returns the chunks of every live document with integer id id, ordered by chunk index,
// and the external id of the first chunk, as the live server does.
func (f *fakeAPI) GetDocument(_ context.Context, _, ix string, id int) (*graphann.DocumentResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.tally("GetDocument")
	if f.sharded {
		return nil, graphann.ErrConflict
	}
	out := &graphann.DocumentResponse{DocumentID: id}
	for pos, d := range *f.docsOf(ix) {
		if d.deleted || d.id(pos) != id {
			continue
		}
		if len(out.Chunks) == 0 {
			out.ExternalID = d.externalID
		}
		for i, c := range d.chunks {
			ch := graphann.DocumentChunk{Text: c, ChunkIndex: i}
			if d.offsets != nil {
				ch.Start, ch.End = d.offsets[i][0], d.offsets[i][1]
			}
			out.Chunks = append(out.Chunks, ch)
		}
	}
	if len(out.Chunks) == 0 {
		return nil, graphann.ErrNotFound
	}
	sort.SliceStable(out.Chunks, func(i, j int) bool { return out.Chunks[i].ChunkIndex < out.Chunks[j].ChunkIndex })
	return out, nil
}

// DeleteDocument deletes every document with integer id id. An unknown id is a success with 0
// chunks, as on the live server.
func (f *fakeAPI) DeleteDocument(_ context.Context, _, ix string, id int) (*graphann.DeleteDocumentResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.tally("DeleteDocument")
	if f.sharded {
		return nil, graphann.ErrConflict
	}
	out := &graphann.DeleteDocumentResponse{DocumentID: id}
	for pos, d := range *f.docsOf(ix) {
		if !d.deleted && d.id(pos) == id {
			d.deleted = true
			out.DeletedChunks += len(d.chunks)
		}
	}
	return out, nil
}

// BulkDeleteByExternalIDs counts the external ids that lost a chunk, not the documents, as the live
// server does.
func (f *fakeAPI) BulkDeleteByExternalIDs(_ context.Context, _, ix string, r graphann.BulkDeleteByExternalIDsRequest) (*graphann.BulkDeleteByExternalIDsResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.tally("BulkDeleteByExternalIDs")
	out := &graphann.BulkDeleteByExternalIDsResponse{IndexID: ix, DeletedPerID: map[string]int{}}
	for _, ext := range r.ExternalIDs {
		n := 0
		for _, d := range *f.docsOf(ix) {
			if !d.deleted && d.externalID == ext {
				d.deleted = true
				n += len(d.chunks)
			}
		}
		out.DeletedPerID[ext] = n
		out.ChunksDeleted += n
		if n > 0 {
			out.DocumentsDeleted++
		}
	}
	return out, nil
}

func (f *fakeAPI) GetLiveStats(_ context.Context, _, ix string) (*graphann.LiveStatsResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.tally("GetLiveStats")
	return &graphann.LiveStatsResponse{Documents: len(*f.docsOf(ix))}, nil
}

func overlap(q, c string) float32 {
	qs := map[string]bool{}
	for _, w := range words(q) {
		qs[w] = true
	}
	cw := words(strings.ToLower(c))
	if len(qs) == 0 || len(cw) == 0 {
		return 0
	}
	hit := 0
	for _, w := range cw {
		if qs[w] {
			hit++
		}
	}
	return float32(hit) / float32(len(cw))
}

// gatedAPI blocks every call until the gate is closed, or until the context of the call ends. It
// models a GraphANN that does not answer.
type gatedAPI struct {
	*fakeAPI
	gate chan struct{}
}

func newGated() *gatedAPI { return &gatedAPI{fakeAPI: newFake(), gate: make(chan struct{})} }

// release lets every blocked and later call through.
func (g *gatedAPI) release() { close(g.gate) }

func (g *gatedAPI) wait(ctx context.Context) error {
	select {
	case <-g.gate:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (g *gatedAPI) GetTenant(ctx context.Context, id string) (*graphann.Tenant, error) {
	if err := g.wait(ctx); err != nil {
		return nil, err
	}
	return g.fakeAPI.GetTenant(ctx, id)
}

func (g *gatedAPI) CreateTenant(ctx context.Context, r graphann.CreateTenantRequest) (*graphann.Tenant, error) {
	if err := g.wait(ctx); err != nil {
		return nil, err
	}
	return g.fakeAPI.CreateTenant(ctx, r)
}

func (g *gatedAPI) GetIndex(ctx context.Context, t, i string) (*graphann.Index, error) {
	if err := g.wait(ctx); err != nil {
		return nil, err
	}
	return g.fakeAPI.GetIndex(ctx, t, i)
}

func (g *gatedAPI) ListIndexes(ctx context.Context, t string) (*graphann.ListIndexesResponse, error) {
	if err := g.wait(ctx); err != nil {
		return nil, err
	}
	return g.fakeAPI.ListIndexes(ctx, t)
}

func (g *gatedAPI) CreateIndex(ctx context.Context, t string, r graphann.CreateIndexRequest) (*graphann.Index, error) {
	if err := g.wait(ctx); err != nil {
		return nil, err
	}
	return g.fakeAPI.CreateIndex(ctx, t, r)
}

func (g *gatedAPI) Search(ctx context.Context, t, i string, r graphann.SearchRequest) (*graphann.SearchResponse, error) {
	if err := g.wait(ctx); err != nil {
		return nil, err
	}
	return g.fakeAPI.Search(ctx, t, i, r)
}

func (g *gatedAPI) GetLiveStats(ctx context.Context, t, i string) (*graphann.LiveStatsResponse, error) {
	if err := g.wait(ctx); err != nil {
		return nil, err
	}
	return g.fakeAPI.GetLiveStats(ctx, t, i)
}

// callCount returns how many times a method ran.
func (f *fakeAPI) callCount(method string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[method]
}
