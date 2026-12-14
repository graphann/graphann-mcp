package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sync"
	"time"

	graphann "github.com/graphann/graphann-client-go"
)

// graphAPI is the subset of the GraphANN client this server consumes.
// *graphann.Client satisfies it; tests substitute a fake.
type graphAPI interface {
	GetTenant(ctx context.Context, id string) (*graphann.Tenant, error)
	CreateTenant(ctx context.Context, req graphann.CreateTenantRequest) (*graphann.Tenant, error)
	GetIndex(ctx context.Context, tenantID, indexID string) (*graphann.Index, error)
	ListIndexes(ctx context.Context, tenantID string) (*graphann.ListIndexesResponse, error)
	CreateIndex(ctx context.Context, tenantID string, req graphann.CreateIndexRequest) (*graphann.Index, error)
	Search(ctx context.Context, tenantID, indexID string, req graphann.SearchRequest) (*graphann.SearchResponse, error)
	AddDocuments(ctx context.Context, tenantID, indexID string, req graphann.AddDocumentsRequest) (*graphann.AddDocumentsResponse, error)
	GetDocument(ctx context.Context, tenantID, indexID string, docID int) (*graphann.DocumentResponse, error)
	DeleteDocument(ctx context.Context, tenantID, indexID string, docID int) (*graphann.DeleteDocumentResponse, error)
	GetLiveStats(ctx context.Context, tenantID, indexID string) (*graphann.LiveStatsResponse, error)
}

// entryLookup reads one document with its metadata by external id. A document read by numeric id
// returns no metadata, so this is the only way to get it for one memory.
type entryLookup interface {
	LookupEntry(ctx context.Context, tenantID, indexID, externalID string) (*graphann.ListDocumentEntry, error)
}

// sdkLookup serves entryLookup from the client, through a document list with the external id as
// the prefix. It returns the entry whose id equals the prefix, or nil.
type sdkLookup struct{ c *graphann.Client }

func (l sdkLookup) LookupEntry(ctx context.Context, tenantID, indexID, ext string) (*graphann.ListDocumentEntry, error) {
	it := l.c.ListDocuments(ctx, tenantID, indexID, graphann.ListDocumentsRequest{Prefix: ext, Limit: lookupPageSize})
	for it.Next(ctx) {
		if e := it.Item(); e.ID == ext {
			return &e, nil
		}
	}
	return nil, it.Err()
}

// lookupPageSize is how many entries one lookup page asks for. An external id is a full prefix, so
// one page holds the match.
const lookupPageSize = 5

// Memory holds the API client plus the resolved server-side tenant/index
// IDs for the current process. Bootstrap runs lazily under a mutex and is
// retried on the next call after a failure.
type Memory struct {
	Client     graphAPI
	lookup     entryLookup
	now        func() time.Time
	resolve    func(context.Context) (projectIndex, error)
	TenantSlug string
	IndexSlug  string
	TenantID   string
	IndexID    string
	indexDesc  string
	legacySlug string
	oldDirSlug string
	resolution string
	mu         sync.Mutex
	// formatMu guards format, and is held across the first metadata-mode write and its check.
	formatMu     sync.Mutex
	format       storeFormat
	metadataMode bool
	ready        bool
}

// WithMetadataMode turns metadata mode for memory_store on or off. Call it before the first use.
func (m *Memory) WithMetadataMode(on bool) *Memory {
	m.metadataMode = on
	return m
}

// NewMemory builds a Memory scoped to the given friendly slugs. IDs are
// resolved on the first Ensure call.
func NewMemory(api graphAPI, tenantSlug, indexSlug string) *Memory {
	return &Memory{
		Client:     api,
		lookup:     lookupFor(api),
		now:        time.Now,
		TenantSlug: tenantSlug,
		IndexSlug:  indexSlug,
		indexDesc:  "per-project Claude Code memory index",
	}
}

// lookupFor returns the metadata lookup of api: its own, or the client's list call. It returns nil
// when api has neither, and a metadata read then leaves the fields out.
func lookupFor(api graphAPI) entryLookup {
	switch a := api.(type) {
	case entryLookup:
		return a
	case *graphann.Client:
		return sdkLookup{a}
	}
	return nil
}

// NewProjectMemory builds a Memory for an already resolved project.
func NewProjectMemory(api graphAPI, tenantSlug string, p projectIndex) *Memory {
	m := NewMemory(api, tenantSlug, p.Slug)
	m.legacySlug, m.oldDirSlug, m.resolution = p.Legacy, p.OldDir, p.Resolution
	return m
}

// NewResolvingMemory builds a Memory that resolves the project on each Ensure
// attempt until one succeeds. A resolution error is returned, never cached.
func NewResolvingMemory(api graphAPI, tenantSlug string, resolve func(context.Context) (projectIndex, error)) *Memory {
	m := NewMemory(api, tenantSlug, "")
	m.resolve = resolve
	return m
}

// indexSlug returns the index slug that the next tool output names.
func (m *Memory) indexSlug() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.IndexSlug
}

// bootstrapLine describes the chosen tenant and index for the startup log.
// It holds only slugs and ids: never a remote URL.
func (m *Memory) bootstrapLine() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return fmt.Sprintf("tenant=%s index=%s resolution=%s", m.TenantID, m.IndexID, m.resolution)
}

// Ensure runs the tenant + index lookup-or-create dance until it succeeds
// once, then caches the result. Failures are not cached, so a transient
// outage at startup does not poison the process. Safe for concurrent use.
func (m *Memory) Ensure(ctx context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.ready {
		return nil
	}
	if m.resolve != nil {
		p, err := m.resolve(ctx)
		if err != nil {
			return err
		}
		m.IndexSlug, m.legacySlug, m.oldDirSlug, m.resolution = p.Slug, p.Legacy, p.OldDir, p.Resolution
	}
	p := projectIndex{Slug: m.IndexSlug, Legacy: m.legacySlug, OldDir: m.oldDirSlug, Resolution: m.resolution}
	res, err := bootstrapProject(ctx, m.Client, m.TenantSlug, p, m.indexDesc)
	if err != nil {
		return err
	}
	if res.resolution == resLegacy {
		m.IndexSlug = m.legacySlug
	}
	if res.staleSlug != "" {
		log.Printf("note: index %q holds %d memories from an earlier release; set GRAPHANN_INDEX=%s to use it", res.staleSlug, res.staleDocs, res.staleSlug)
	}
	m.TenantID, m.IndexID, m.resolution, m.ready = res.tenantID, res.indexID, res.resolution, true
	return nil
}

// bootstrap ensures the friendly tenant + index exist and returns the
// server-side IDs. GraphANN identifies tenants/indexes by their friendly
// slug via prefixed IDs ("t_<slug>", "i_<slug>"); CreateTenant is
// idempotent on ID, CreateIndex is not, so we GET-then-POST for both.
//
// It does not wait for the index to become "ready": an empty index stays
// "pending" until the first ingest, and the SDK retry policy absorbs the
// later transition.
func bootstrap(ctx context.Context, api graphAPI, tenantSlug, indexSlug, indexDesc string) (string, string, error) {
	res, err := bootstrapProject(ctx, api, tenantSlug, projectIndex{Slug: indexSlug}, indexDesc)
	return res.tenantID, res.indexID, err
}

// bootstrapResult is the outcome of bootstrapProject. staleSlug names an index
// with memories of an earlier release that was not chosen.
type bootstrapResult struct {
	tenantID   string
	indexID    string
	resolution string
	staleSlug  string
	staleDocs  int
}

// bootstrapProject is bootstrap for a resolved project. When git names the
// project it picks the first of: the identity index, a legacy index that
// holds documents, a new identity index. One index listing serves all lookups.
func bootstrapProject(ctx context.Context, api graphAPI, tenantSlug string, p projectIndex, indexDesc string) (bootstrapResult, error) {
	tenantID, err := ensureTenant(ctx, api, "t_"+tenantSlug, tenantSlug)
	if err != nil {
		return bootstrapResult{}, err
	}
	res := bootstrapResult{tenantID: tenantID, resolution: p.Resolution}
	if p.Legacy == "" || p.Legacy == p.Slug {
		res.indexID, err = ensureIndex(ctx, api, tenantID, tenantSlug, p.Slug, indexDesc)
		return res, err
	}

	list, err := api.ListIndexes(ctx, tenantID)
	if err != nil {
		return bootstrapResult{}, fmt.Errorf("list indexes: %w", err)
	}
	byID := map[string]graphann.Index{}
	if list != nil {
		for _, ix := range list.Indexes {
			byID[ix.ID] = ix
		}
	}
	find := func(slug string) (graphann.Index, bool) {
		for _, cand := range []string{slug, slugify(tenantSlug + "-" + slug)} {
			if ix, ok := byID["i_"+cand]; ok {
				return ix, true
			}
		}
		return graphann.Index{}, false
	}

	// An empty legacy index never wins: a start that stored nothing creates one.
	if ix, ok := find(p.Slug); ok {
		res.indexID = ix.ID
	} else if ix, ok := find(p.Legacy); ok && ix.NumDocs > 0 {
		res.indexID, res.resolution = ix.ID, resLegacy
	} else if res.indexID, err = ensureIndex(ctx, api, tenantID, tenantSlug, p.Slug, indexDesc); err != nil {
		return bootstrapResult{}, err
	}
	if p.OldDir != "" {
		if ix, ok := find(p.OldDir); ok && ix.NumDocs > 0 && ix.ID != res.indexID {
			res.staleSlug, res.staleDocs = p.OldDir, ix.NumDocs
		}
	}
	return res, nil
}

func ensureTenant(ctx context.Context, api graphAPI, expectedID, slug string) (string, error) {
	t, err := api.GetTenant(ctx, expectedID)
	switch {
	case err == nil && t != nil && t.ID != "":
		return t.ID, nil
	case errors.Is(err, graphann.ErrNotFound):
		created, cerr := api.CreateTenant(ctx, graphann.CreateTenantRequest{ID: slug, Name: slug})
		if cerr != nil {
			return "", fmt.Errorf("create tenant %q: %w", slug, cerr)
		}
		if created == nil || created.ID == "" {
			return "", fmt.Errorf("create tenant %q: empty id in response", slug)
		}
		return created.ID, nil
	default:
		return "", fmt.Errorf("lookup tenant %q: %w", expectedID, err)
	}
}

// ensureIndex resolves the project index. Index IDs are global on the
// server, so the plain "<slug>" ID can already belong to another tenant.
// Lookup order keeps existing data reachable: plain ID first, then the
// tenant-qualified ID. Creation tries the plain ID and falls back to the
// qualified one on a conflict.
func ensureIndex(ctx context.Context, api graphAPI, tenantID, tenantSlug, slug, desc string) (string, error) {
	qualified := slugify(tenantSlug + "-" + slug)
	id, found, err := findIndex(ctx, api, tenantID, tenantSlug, slug)
	if err != nil || found {
		return id, err
	}
	for _, cand := range []string{slug, qualified} {
		created, err := api.CreateIndex(ctx, tenantID, graphann.CreateIndexRequest{ID: cand, Name: slug, Description: desc})
		if errors.Is(err, graphann.ErrConflict) {
			// A parallel process of this tenant can have created the index first.
			id, found, lerr := lookupIndex(ctx, api, tenantID, cand)
			if lerr != nil {
				return "", lerr
			}
			if found {
				return id, nil
			}
			if cand != qualified {
				continue
			}
		}
		if err != nil {
			return "", fmt.Errorf("create index %q: %w", cand, err)
		}
		if created == nil || created.ID == "" {
			return "", fmt.Errorf("create index %q: empty id in response", cand)
		}
		return created.ID, nil
	}
	return "", fmt.Errorf("create index %q: no free id", slug)
}

// findIndex looks for an existing index: plain id first, then tenant-qualified.
func findIndex(ctx context.Context, api graphAPI, tenantID, tenantSlug, slug string) (string, bool, error) {
	for _, cand := range []string{slug, slugify(tenantSlug + "-" + slug)} {
		id, found, err := lookupIndex(ctx, api, tenantID, cand)
		if err != nil || found {
			return id, found, err
		}
	}
	return "", false, nil
}

func lookupIndex(ctx context.Context, api graphAPI, tenantID, slug string) (string, bool, error) {
	idx, err := api.GetIndex(ctx, tenantID, "i_"+slug)
	switch {
	case err == nil && idx != nil && idx.ID != "":
		return idx.ID, true, nil
	case err == nil || errors.Is(err, graphann.ErrNotFound):
		return "", false, nil
	default:
		return "", false, fmt.Errorf("lookup index %q: %w", "i_"+slug, err)
	}
}
