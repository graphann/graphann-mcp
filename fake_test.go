package main

import (
	"context"
	"fmt"
	"math"
	"sort"
	"strings"

	graphann "github.com/graphann/graphann-client-go"
)

// fakeAPI is an in-memory graphAPI. Search ranks stored chunks by word
// overlap with the query; fixed scores can be injected through scores.
type fakeAPI struct {
	tenants   map[string]bool
	indexes   map[string]string  // index id -> owning tenant
	scores    map[string]float32 // chunk text -> forced score
	reranks   map[string]float32 // chunk text -> rerank score, given only to a rerank request
	numDocs   map[string]int     // index id -> documents the index reports
	docs      []*fakeDoc
	searches  []graphann.SearchRequest
	failTimes int // GetTenant failures before success
	// novelEmpty answers a novel_only walk with nothing, as the server does when every
	// memory is a direct neighbour of the source.
	novelEmpty bool
}

type fakeDoc struct {
	externalID string
	chunks     []string
	deleted    bool
}

func newFake() *fakeAPI {
	return &fakeAPI{tenants: map[string]bool{}, indexes: map[string]string{}, numDocs: map[string]int{}, scores: map[string]float32{}, reranks: map[string]float32{}}
}

func (f *fakeAPI) GetTenant(_ context.Context, id string) (*graphann.Tenant, error) {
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
	id := "t_" + r.ID
	f.tenants[id] = true
	return &graphann.Tenant{ID: id}, nil
}

func (f *fakeAPI) GetIndex(_ context.Context, tenantID, indexID string) (*graphann.Index, error) {
	if owner, ok := f.indexes[indexID]; ok && owner == tenantID {
		return &graphann.Index{ID: indexID, NumDocs: f.numDocs[indexID]}, nil
	}
	return nil, graphann.ErrNotFound
}

func (f *fakeAPI) ListIndexes(_ context.Context, tenantID string) (*graphann.ListIndexesResponse, error) {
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
	id := "i_" + r.ID
	if _, taken := f.indexes[id]; taken {
		return nil, graphann.ErrConflict
	}
	f.indexes[id] = tenantID
	return &graphann.Index{ID: id}, nil
}

func (f *fakeAPI) AddDocuments(_ context.Context, _, _ string, r graphann.AddDocumentsRequest) (*graphann.AddDocumentsResponse, error) {
	resp := &graphann.AddDocumentsResponse{}
	for _, d := range r.Documents {
		f.docs = append(f.docs, &fakeDoc{externalID: d.ID, chunks: []string{d.Text}})
		resp.Added++
		resp.ChunkIDs = append(resp.ChunkIDs, fmt.Sprintf("chunk-%d", len(f.docs)-1))
	}
	return resp, nil
}

// Search ranks by word overlap with the query. A related search ranks by overlap with the
// source document's text, leaves the source out, and answers ErrNotFound for an unknown
// external id, as the server does. A walk puts the source's best other match on each path.
func (f *fakeAPI) Search(_ context.Context, _, _ string, r graphann.SearchRequest) (*graphann.SearchResponse, error) {
	f.searches = append(f.searches, r)
	if r.NovelOnly && f.novelEmpty {
		return &graphann.SearchResponse{}, nil
	}
	query, source := r.Query, -1
	if r.RelatedTo != "" {
		for id, d := range f.docs {
			if !d.deleted && d.externalID == r.RelatedTo {
				source, query = id, strings.Join(d.chunks, " ")
			}
		}
		if source < 0 {
			return nil, graphann.ErrNotFound
		}
	}
	var all []graphann.SearchResult
	for id, d := range f.docs {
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
			all = append(all, graphann.SearchResult{
				ID: rid, Text: c, Score: sc,
				Metadata: map[string]any{"document_id": float64(id), "chunk_index": float64(ci)},
			})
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
	if r.Rerank && len(f.reranks) > 0 {
		// A server that reranks puts the results in rerank order and adds the score.
		for i := range all {
			if v, ok := f.reranks[all[i].Text]; ok {
				all[i].RerankScore = &v
			}
		}
		sort.SliceStable(all, func(i, j int) bool { return rerankOf(all[i]) > rerankOf(all[j]) })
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

func (f *fakeAPI) GetDocument(_ context.Context, _, _ string, id int) (*graphann.DocumentResponse, error) {
	if id < 0 || id >= len(f.docs) || f.docs[id].deleted {
		return nil, graphann.ErrNotFound
	}
	out := &graphann.DocumentResponse{DocumentID: id, ExternalID: f.docs[id].externalID}
	for i, c := range f.docs[id].chunks {
		out.Chunks = append(out.Chunks, graphann.DocumentChunk{Text: c, ChunkIndex: i})
	}
	return out, nil
}

func (f *fakeAPI) DeleteDocument(_ context.Context, _, _ string, id int) (*graphann.DeleteDocumentResponse, error) {
	if id < 0 || id >= len(f.docs) || f.docs[id].deleted {
		return nil, graphann.ErrNotFound
	}
	f.docs[id].deleted = true
	return &graphann.DeleteDocumentResponse{DocumentID: id, DeletedChunks: len(f.docs[id].chunks)}, nil
}

func (f *fakeAPI) GetLiveStats(context.Context, string, string) (*graphann.LiveStatsResponse, error) {
	return &graphann.LiveStatsResponse{Documents: len(f.docs)}, nil
}

// rerankOf returns the rerank score of r, or the lowest score when it has none.
func rerankOf(r graphann.SearchResult) float32 {
	if r.RerankScore == nil {
		return -math.MaxFloat32
	}
	return *r.RerankScore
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
