package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"maps"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"

	graphann "github.com/graphann/graphann-client-go"
)

const (
	// dedupThreshold is the minimum dense score for a stored memory to count
	// as a duplicate candidate. The score only pre-filters: a negated or
	// swapped statement ("prefers spaces over tabs") scores ~0.95 against its
	// opposite, so candidates must also pass the lexical check.
	dedupThreshold = 0.75
	// dedupSimilarity is the minimum word-bigram Jaccard overlap for a
	// candidate to be a real duplicate.
	dedupSimilarity = 0.8
	// dedupProbeK is how many neighbours the duplicate check inspects.
	dedupProbeK = 3
	// maxNeighbours caps the near neighbours that a store reply lists.
	maxNeighbours = 3
	// maxForgetCandidates caps the memories a forget query lists.
	maxForgetCandidates = 5
	// defaultMinScore is the dense floor of forget candidates and related memories. It is loose:
	// an unrelated memory can score above it (experiments.md, "Live feature probe").
	defaultMinScore = 0.35
	// recallMinScore is the dense floor of memory_recall. It holds for one embedding model:
	// testdata/recall_floor.json records the measurement, and TestEvalRecallCanary detects a change.
	recallMinScore = 0.61
	// oversample multiplies k when fetching so per-document collapsing still
	// fills k results.
	oversample = 4
	// maxFetchK caps a single search request.
	maxFetchK = 100
	// recentLookupFactor bounds the document-ID walk in ListRecent.
	recentLookupFactor = 3
	recentMinLookups   = 20
	// memoryIDPrefix marks the external id each new memory gets. The id lets the server
	// group a memory's chunks and start a related search from it.
	memoryIDPrefix = "mem_"
	memoryIDBytes  = 16
	// metadataIDPrefix marks the external id of a metadata-mode memory. Only these ids cost a
	// metadata lookup, so a record with a mem_ id or none costs no extra request.
	metadataIDPrefix = "mem2_"
	// stableIDHexLen is the length of the hash in the external id of a metadata-mode memory.
	stableIDHexLen = 32
	// metaLookupParallel bounds the metadata lookups of one memory_list_recent call.
	metaLookupParallel = 8
	// relatedDiversity spreads a two-hop walk over different neighbours. On a GraphANN
	// index with near-duplicate documents, walks returned no new documents below 0.5.
	relatedDiversity = 0.5
	// relatedWalkHops is the walk depth that adds novel_only and diversity.
	relatedWalkHops = 2
	// relatedFrontierK covers the pool a walk picks its first hops from: the server's
	// default fanout of 10 times its diverse pool factor of 4.
	relatedFrontierK = 40
)

// queryOpts selects retrieval behaviour. The zero value is the raw dense
// search.
type queryOpts struct {
	MinScore float64
	Hybrid   bool
	Collapse bool
	// SkipReplaced leaves out records that carry the replaced marker. The filter runs on the
	// client, so it can leave fewer than k results.
	SkipReplaced bool
	// Narrow holds the metadata filter, the time window and the text budget of the call.
	Narrow narrowing
}

// defaultQueryOpts is the retrieval configuration used by the tools.
var defaultQueryOpts = queryOpts{Collapse: true, MinScore: defaultMinScore}

// recallConfig holds the thresholds of memory_recall.
type recallConfig struct {
	MinScore float64
}

// defaultRecallConfig returns the built-in thresholds of memory_recall.
func defaultRecallConfig() recallConfig {
	return recallConfig{MinScore: recallMinScore}
}

// opts returns the retrieval options of memory_recall.
func (c recallConfig) opts() queryOpts {
	return queryOpts{Collapse: true, MinScore: c.MinScore, SkipReplaced: true}
}

// Hit is one search result with its document coordinates decoded.
type Hit struct {
	Created time.Time
	// Meta is set when the memory was written in metadata mode.
	Meta *memoryMeta
	// Replaced is set when the memory carries the replaced marker, in either format.
	Replaced *replacedMark
	// AlsoShared is the document id of a shared memory that states the same as this project memory.
	AlsoShared *int
	ChunkID    string
	Text       string
	Scope      string
	Score      float64
	Rerank     float64
	DocID      int
	ChunkIndex int
	// Tokens is the token count of Text, set only when the search had a text budget.
	Tokens    int
	HasDoc    bool
	HasRerank bool
	// Rebuilt is set when Text was joined from chunks without usable offsets, so its white space can differ.
	Rebuilt bool
}

func toHit(r graphann.SearchResult) Hit {
	h := Hit{ChunkID: r.ID, Text: r.Text, Score: float64(r.Score), Tokens: r.Tokens}
	if r.RerankScore != nil {
		h.Rerank, h.HasRerank = float64(*r.RerankScore), true
	}
	h.DocID, h.HasDoc = docIDFromMetadata(r.Metadata)
	h.setMeta(decodeMemoryMeta(r.Metadata))
	h.Replaced = decodeReplaced(r.Metadata)
	if m, ok := r.Metadata.(map[string]any); ok {
		if ci, ok := m["chunk_index"].(float64); ok {
			h.ChunkIndex = int(ci)
		}
	}
	return h
}

// setMeta records the metadata of a metadata-mode memory. A missing one leaves the hit in prefix format.
func (h *Hit) setMeta(meta *memoryMeta, ok bool) {
	if ok {
		h.Meta, h.Created = meta, meta.Created
	}
}

// markReplacements names the document id of each replacement that is in hits too. It costs no
// request: a hit's chunk id is the external id of its memory.
func markReplacements(hits []Hit) {
	docs := make(map[string]int, len(hits))
	for _, h := range hits {
		if h.HasDoc {
			docs[h.ChunkID] = h.DocID
		}
	}
	for _, h := range hits {
		if h.Replaced == nil {
			continue
		}
		if d, ok := docs[h.Replaced.By]; ok {
			h.Replaced.ByDoc, h.Replaced.HasByDoc = d, true
		}
	}
}

// body returns the memory text without any storage prefix.
func (h Hit) body() string {
	if h.Meta != nil {
		return h.Text
	}
	return stripTagPrefix(h.Text)
}

// collapseByDoc keeps the best-scoring chunk of each document, preserving
// rank order. Hits without a document ID are kept as they are.
func collapseByDoc(hits []Hit) []Hit {
	seen := make(map[int]bool, len(hits))
	out := make([]Hit, 0, len(hits))
	for _, h := range hits {
		if h.HasDoc {
			if seen[h.DocID] {
				continue
			}
			seen[h.DocID] = true
		}
		out = append(out, h)
	}
	return out
}

// errBadScope is the error of a scope that is neither project nor shared.
var errBadScope = errors.New("scope must be project or shared")

// errBadSearchScope is the error of a search scope outside project, shared and all.
var errBadSearchScope = errors.New("scope must be project, shared or all")

// errNoShared means no shared index exists yet, so there is nothing to read.
var errNoShared = errors.New("no shared memory exists yet: store one with scope shared first")

// forScope returns the Memory of a scope: the project, or the shared index. Only a store creates
// the shared index; a read of a missing one is an error.
func (m *Memory) forScope(ctx context.Context, scope string, create bool) (*Memory, error) {
	switch scope {
	case "", scopeProject:
		return m, nil
	case scopeShared:
	default:
		return nil, errBadScope
	}
	if err := m.Ensure(ctx); err != nil {
		return nil, fmt.Errorf("bootstrap: %w", err)
	}
	if s := m.sharedMemory(); s != nil {
		return s, nil
	}
	if !create {
		return nil, errNoShared
	}
	return m.createShared(ctx)
}

// tag marks hits with the scope of this Memory. A project hit keeps an empty scope.
func (m *Memory) tag(hits []Hit) []Hit {
	if m.scopeName != "" {
		for i := range hits {
			hits[i].Scope = m.scopeName
		}
	}
	return hits
}

// QueryAcross searches the project and, when it exists, the shared index, at the same time. It
// merges the two lists by score and returns at most k hits. A shared hit that states the same as a
// project hit is dropped, and the project hit names it. A failed shared search is not an error: the
// project hits come back and shared is false. Call it after Ensure. Without a shared index it makes
// the one search that Query makes.
func (m *Memory) QueryAcross(ctx context.Context, q string, k int, o queryOpts) (hits []Hit, sharedFailed bool, err error) {
	s := m.sharedMemory()
	if s == nil {
		hits, err = m.Query(ctx, q, k, o)
		return hits, false, err
	}
	var (
		wg           sync.WaitGroup
		proj, shared []Hit
		projErr      error
		sharedErr    error
	)
	wg.Add(2)
	go func() { defer wg.Done(); proj, projErr = m.Query(ctx, q, k, o) }()
	go func() { defer wg.Done(); shared, sharedErr = s.Query(ctx, q, k, o) }()
	wg.Wait()
	if projErr != nil {
		return nil, false, projErr
	}
	if sharedErr != nil {
		log.Printf("shared search failed: %v", sharedErr)
		return proj, true, nil
	}
	return fitTokens(mergeScopes(proj, shared, k), o.Narrow.maxTokens), false, nil
}

// mergeScopes merges two ranked lists by score, project first on a tie, and keeps at most k. A
// shared hit with the same statement as a project hit is left out, and the project hit records the
// document id of the shared one.
func mergeScopes(proj, shared []Hit, k int) []Hit {
	merged := slices.Clone(proj)
	for _, sh := range shared {
		dup := false
		for i := range proj {
			if sameStatement(proj[i].body(), sh.body()) {
				if sh.HasDoc && merged[i].AlsoShared == nil {
					id := sh.DocID
					merged[i].AlsoShared = &id
				}
				dup = true
				break
			}
		}
		if !dup {
			merged = append(merged, sh)
		}
	}
	sort.SliceStable(merged, func(i, j int) bool { return merged[i].Score > merged[j].Score })
	if len(merged) > k {
		merged = merged[:k]
	}
	return merged
}

// Query searches memory and returns at most k hits.
func (m *Memory) Query(ctx context.Context, q string, k int, o queryOpts) ([]Hit, error) {
	fetch := k
	if o.Collapse {
		fetch = min(k*oversample, maxFetchK)
	}
	req := graphann.SearchRequest{Query: q, K: fetch, Hybrid: o.Hybrid}
	if o.Collapse {
		// The server groups memories that carry an external id; collapseByDoc still
		// merges the chunks of memories stored before external ids.
		req.GroupBy, req.MaxPerDoc = graphann.SearchGroupByDocument, 1
	}
	req.Filter.MetadataFilter = o.Narrow.metadata
	if o.Narrow.maxTokens > 0 {
		// GraphANN refuses group_by with a budget, so collapseByDoc alone merges the chunks.
		req.GroupBy, req.MaxPerDoc = "", 0
		req.ContextBudget = &graphann.ContextBudget{Tokens: o.Narrow.maxTokens}
		if o.SkipReplaced {
			// A replaced memory must not use the budget and then be dropped here.
			req.Filter.MetadataFilter = withoutReplaced(o.Narrow.metadata)
		}
	}
	resp, err := m.Client.Search(ctx, m.TenantID, m.IndexID, req)
	if err != nil {
		return nil, err
	}
	return m.tag(selectHits(resp, k, o)), nil
}

// withoutReplaced returns the filter md with a rule that leaves out replaced memories. It copies md,
// because two searches of one call share it.
func withoutReplaced(md map[string]any) map[string]any {
	out := maps.Clone(md)
	if out == nil {
		out = map[string]any{}
	}
	out[metaKeySupersededBy] = map[string]any{"$exists": false}
	return out
}

// selectHits keeps the results at or above o.MinScore, collapses them per document when
// o.Collapse is set, and returns at most k.
func selectHits(resp *graphann.SearchResponse, k int, o queryOpts) []Hit {
	if resp == nil {
		return nil
	}
	hits := make([]Hit, 0, len(resp.Results))
	for _, r := range resp.Results {
		if h := toHit(r); h.Score >= o.MinScore && (!o.SkipReplaced || h.Replaced == nil) {
			hits = append(hits, h)
		}
	}
	if o.Collapse {
		hits = collapseByDoc(hits)
	}
	if len(hits) > k {
		hits = hits[:k]
	}
	markReplacements(hits)
	return hits
}

// newRandomID returns a random external id with the given prefix.
func newRandomID(prefix string) (string, error) {
	b := make([]byte, memoryIDBytes)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("memory id: %w", err)
	}
	return prefix + hex.EncodeToString(b), nil
}

// StoreResult reports the outcome of Store. A duplicate with Retired set means the new text
// already existed and only the replaced memory changed.
type StoreResult struct {
	Duplicate  *Hit
	Retired    *Hit
	ChunkID    string
	ExternalID string
	Neighbours []Hit
	Chunks     int
	// Unlikely is set when the replaced memory did not score high against the new text.
	Unlikely bool
}

// storeFormat is how a process writes memories in metadata mode, once it has checked the server.
type storeFormat int

const (
	formatUnchecked storeFormat = iota
	formatMetadata
	formatPrefix
)

// Store persists a memory unless a lexically equivalent one already exists. With args.Replaces it
// also retires the memory with that document id, after the new one is stored.
func (m *Memory) Store(ctx context.Context, args StoreArgs) (StoreResult, error) {
	text := strings.TrimSpace(args.Text)
	if text == "" {
		return StoreResult{}, errors.New("text is required and must be non-empty")
	}
	if field, kind, found := credentialIn(args); found {
		return StoreResult{}, credentialRefusal(field, kind)
	}
	if err := m.Ensure(ctx); err != nil {
		return StoreResult{}, fmt.Errorf("bootstrap: %w", err)
	}
	var old *oldMemory
	if args.Replaces != nil {
		o, err := m.readOld(ctx, *args.Replaces)
		if err != nil {
			return StoreResult{}, err
		}
		if sameStatement(text, o.hit.body()) {
			return StoreResult{}, errors.New("the new memory says the same as the one it replaces")
		}
		old = &o
	}
	dup, near := m.probe(ctx, text)
	if dup != nil {
		if old == nil {
			return StoreResult{Duplicate: dup}, nil
		}
		if err := m.retire(ctx, *old, dup.ChunkID); err != nil {
			return StoreResult{}, retireError(old.hit.DocID, fmt.Sprintf("memory #%d already holds the new text", dup.DocID), err)
		}
		return StoreResult{Duplicate: dup, Retired: &old.hit, Unlikely: !isNear(near, old.hit.DocID)}, nil
	}
	res, err := m.write(ctx, args, text)
	if err != nil {
		return StoreResult{}, err
	}
	if old != nil {
		if err := m.retire(ctx, *old, res.ExternalID); err != nil {
			return StoreResult{}, retireError(old.hit.DocID, "the new memory is stored ("+res.ChunkID+")", err)
		}
		res.Retired, res.Unlikely = &old.hit, !isNear(near, old.hit.DocID)
		return res, nil
	}
	res.Neighbours = m.fullNeighbours(ctx, near)
	return res, nil
}

// retireError tells the agent that the new memory exists and the old one is still active.
func retireError(oldID int, lead string, cause error) error {
	switch {
	case errors.Is(cause, errRemovedMore):
		return fmt.Errorf("%s, but the delete of memory #%d went wrong: %w", lead, oldID, cause)
	case errors.Is(cause, errSharedID):
		return fmt.Errorf("%s, but memory #%d is still active: %w", lead, oldID, cause)
	}
	return fmt.Errorf("%s, but memory #%d is still active: %w. Call %s id=%d to remove it",
		lead, oldID, cause, forgetToolName, oldID)
}

// oldMemory is a memory that a store retires. meta is the raw metadata of a record in the
// metadata format, which the retire keeps.
type oldMemory struct {
	meta   map[string]any
	ext    string
	hit    Hit
	chunks int
}

// readOld reads the memory with document id id for a replace. It refuses an unknown id and a
// memory that is already replaced, and a record whose metadata cannot be read, because the
// retire rewrites it.
func (m *Memory) readOld(ctx context.Context, id int) (oldMemory, error) {
	notFound := fmt.Errorf("no memory with document id %d", id)
	if id < 0 {
		return oldMemory{}, notFound
	}
	doc, err := m.Client.GetDocument(ctx, m.TenantID, m.IndexID, id)
	if errors.Is(err, graphann.ErrNotFound) || (err == nil && (doc == nil || len(doc.Chunks) == 0)) {
		return oldMemory{}, notFound
	}
	if err != nil {
		return oldMemory{}, lookupError("replace", id, err)
	}
	if !oneDocument(doc.Chunks) {
		return oldMemory{}, sharedIDError("replace", id)
	}
	o := oldMemory{ext: doc.ExternalID, chunks: len(doc.Chunks), hit: Hit{DocID: id, HasDoc: true, Text: joinChunks(doc.Chunks), Scope: m.scopeName}}
	if strings.HasPrefix(o.ext, metadataIDPrefix) {
		if m.lookup == nil {
			return oldMemory{}, errNoLookup
		}
		e, err := m.lookup.LookupEntry(ctx, m.TenantID, m.IndexID, o.ext)
		if err != nil || e == nil {
			return oldMemory{}, fmt.Errorf("replace: cannot read the metadata of memory #%d, so nothing was written", id)
		}
		o.meta = e.Metadata
		o.hit.applyEntry(e)
	}
	if o.hit.Replaced != nil {
		return oldMemory{}, fmt.Errorf("memory #%d is already replaced", id)
	}
	return o, nil
}

// errMarkerLost means the server did not keep the replaced marker.
var errMarkerLost = errors.New("the server did not keep the replaced marker")

// retire rewrites old with its text unchanged and the replaced marker added to its metadata, then
// reads it back to check the marker. A record in the metadata format keeps its external id and is
// upserted in place. Any other record gets a marked copy under a new id, and the original is
// deleted only after the copy is checked. It never deletes anything when the marker is lost.
func (m *Memory) retire(ctx context.Context, old oldMemory, byExt string) error {
	md := maps.Clone(old.meta)
	if md == nil {
		md = map[string]any{}
	}
	md[metaKeySupersededBy] = byExt
	md[metaKeySupersededAt] = m.now().UTC().Format(time.RFC3339)
	doc := graphann.Document{ID: old.ext, Text: old.hit.Text, Metadata: md, Upsert: true}
	inPlace := strings.HasPrefix(old.ext, metadataIDPrefix)
	if !inPlace {
		id, err := newRandomID(metadataIDPrefix)
		if err != nil {
			return err
		}
		doc.ID = id
	}
	if _, err := m.put(ctx, doc); err != nil {
		return err
	}
	if m.lookup == nil {
		return errNoLookup
	}
	entry, err := m.lookup.LookupEntry(ctx, m.TenantID, m.IndexID, doc.ID)
	if err != nil {
		return fmt.Errorf("read back the marker: %w", err)
	}
	if entry == nil || decodeReplaced(entry.Metadata) == nil {
		return errMarkerLost
	}
	if inPlace {
		return nil
	}
	if old.ext == "" {
		if err := m.checkUnchanged(ctx, old); err != nil {
			return err
		}
	}
	if _, err := m.remove(ctx, old.hit.DocID, old.ext, old.chunks); err != nil {
		return fmt.Errorf("delete the original after the marked copy was written: %w", err)
	}
	return nil
}

// checkUnchanged reads old again before a delete by document id, because a write after the first
// read can give the id to a second document.
func (m *Memory) checkUnchanged(ctx context.Context, old oldMemory) error {
	doc, err := m.Client.GetDocument(ctx, m.TenantID, m.IndexID, old.hit.DocID)
	if err != nil {
		return fmt.Errorf("read the original again before its delete: %w", err)
	}
	if doc == nil || doc.ExternalID != "" || !oneDocument(doc.Chunks) || joinChunks(doc.Chunks) != old.hit.Text {
		return fmt.Errorf("document id %d no longer names only that memory, so it was not deleted: %w", old.hit.DocID, errSharedID)
	}
	return nil
}

var (
	// errSharedID means a document id names more than one document.
	errSharedID = errors.New("the id names more than one document")
	// errRemovedNothing means a delete succeeded without removing a chunk.
	errRemovedNothing = errors.New("the server removed nothing, so the memory can still exist, or it was already gone")
	// errRemovedMore means a delete removed more than the memory it was for.
	errRemovedMore = errors.New("the server removed more than one document")
)

func sharedIDError(op string, id int) error {
	return fmt.Errorf("%s: document id %d cannot be used: %w. Nothing was changed", op, id, errSharedID)
}

// lookupError explains a failed read by document id. The server answers 409 on an index with more
// than one shard.
func lookupError(op string, id int, err error) error {
	if errors.Is(err, graphann.ErrConflict) {
		return fmt.Errorf("%s: this index has more than one shard, where document id %d does not name one memory. Nothing was changed: %w", op, id, err)
	}
	return fmt.Errorf("%s: lookup failed: %w", op, err)
}

// oneDocument reports whether the chunks of a read by document id belong to one document. The server
// returns the chunks of every document with that id, ordered by chunk index. Inside one document no
// index repeats, and chunks whose byte ranges overlap hold the same bytes there. The order of the
// ranges proves nothing: a chunk can start before the one ahead of it. Documents that were added with
// their own vectors have no offsets and all share document id 0.
func oneDocument(chunks []graphann.DocumentChunk) bool {
	if len(chunks) == 1 {
		return true
	}
	for i, c := range chunks {
		if c.Text == "" || c.End-c.Start != len(c.Text) || (i > 0 && c.ChunkIndex <= chunks[i-1].ChunkIndex) {
			return false
		}
		for _, p := range chunks[:i] {
			from, to := max(p.Start, c.Start), min(p.End, c.End)
			if from < to && p.Text[from-p.Start:to-p.Start] != c.Text[from-c.Start:to-c.Start] {
				return false
			}
		}
	}
	return true
}

// remove deletes one memory by its external id, or by document id when it has none, and checks that
// the server removed that memory only. chunks is the chunk count of the memory. The server can report
// fewer for a compacted document, so only a larger count is an error. A caller without an external id
// must know that the document id names one document.
func (m *Memory) remove(ctx context.Context, id int, ext string, chunks int) (int, error) {
	docs, removed := 1, 0
	if ext == "" {
		del, err := m.Client.DeleteDocument(ctx, m.TenantID, m.IndexID, id)
		if err != nil {
			return 0, err
		}
		removed = del.DeletedChunks
	} else {
		del, err := m.Client.BulkDeleteByExternalIDs(ctx, m.TenantID, m.IndexID, graphann.BulkDeleteByExternalIDsRequest{ExternalIDs: []string{ext}})
		if err != nil {
			return 0, err
		}
		docs, removed = del.DocumentsDeleted, del.ChunksDeleted
	}
	switch {
	case docs > 1 || removed > chunks:
		return removed, fmt.Errorf("memory #%d has %d chunk(s), and %d were removed: %w", id, chunks, removed, errRemovedMore)
	case docs == 0 || removed == 0:
		return 0, fmt.Errorf("memory #%d: %w", id, errRemovedNothing)
	}
	return removed, nil
}

// write stores the new memory in the format of this process.
func (m *Memory) write(ctx context.Context, args StoreArgs, text string) (StoreResult, error) {
	if m.metadataMode {
		return m.storeStable(ctx, args, text)
	}
	id, err := newRandomID(memoryIDPrefix)
	if err != nil {
		return StoreResult{}, fmt.Errorf("store: %w", err)
	}
	return m.put(ctx, graphann.Document{ID: id, Text: encodeMemoryText(args.Kind, args.Tags, args.Source, text)})
}

// put writes one document and reports the chunks of this write.
func (m *Memory) put(ctx context.Context, doc graphann.Document) (StoreResult, error) {
	resp, err := m.Client.AddDocuments(ctx, m.TenantID, m.IndexID, graphann.AddDocumentsRequest{Documents: []graphann.Document{doc}})
	if err != nil {
		return StoreResult{}, fmt.Errorf("store: %w", err)
	}
	if resp.Added == 0 || len(resp.ChunkIDs) == 0 {
		return StoreResult{}, errors.New("store: GraphANN reported 0 documents added")
	}
	return StoreResult{ChunkID: resp.ChunkIDs[0], ExternalID: doc.ID, Chunks: len(resp.ChunkIDs)}, nil
}

// stableMemoryID returns the external id of a memory in metadata mode. It derives from the text
// with white space collapsed, so the same text always upserts one document.
func stableMemoryID(text string) string {
	sum := sha256.Sum256([]byte(strings.Join(strings.Fields(text), " ")))
	return metadataIDPrefix + hex.EncodeToString(sum[:])[:stableIDHexLen]
}

// storeStable writes under the stable id with upsert. Until a process has checked that the server
// keeps metadata, one store at a time writes, reads the record back and settles the format.
func (m *Memory) storeStable(ctx context.Context, args StoreArgs, text string) (StoreResult, error) {
	id := stableMemoryID(text)
	m.formatMu.Lock()
	if m.format != formatUnchecked {
		f := m.format
		m.formatMu.Unlock()
		return m.putStable(ctx, args, text, id, f)
	}
	defer m.formatMu.Unlock()
	res, err := m.putStable(ctx, args, text, id, formatMetadata)
	if err != nil {
		return StoreResult{}, err
	}
	kept, err := m.keptMetadata(ctx, id)
	if err != nil {
		log.Printf("store: metadata check failed, the next store checks again: %v", err)
		return res, nil
	}
	if kept {
		m.format = formatMetadata
		return res, nil
	}
	log.Printf("store: the server dropped the metadata, so this process stores the prefix format")
	res, err = m.putStable(ctx, args, text, id, formatPrefix)
	if err != nil {
		return StoreResult{}, fmt.Errorf("rewrite in prefix format: %w", err)
	}
	m.format = formatPrefix
	return res, nil
}

func (m *Memory) putStable(ctx context.Context, args StoreArgs, text, id string, f storeFormat) (StoreResult, error) {
	doc := graphann.Document{ID: id, Upsert: true}
	if f == formatMetadata {
		doc.Text, doc.Metadata = text, encodeMemoryMeta(args.Kind, args.Tags, args.Source, m.now())
	} else {
		doc.Text = encodeMemoryText(args.Kind, args.Tags, args.Source, text)
	}
	return m.put(ctx, doc)
}

// errNoLookup means the client cannot read metadata back.
var errNoLookup = errors.New("the client cannot look up a document by external id")

// keptMetadata reads the record with external id id back and reports whether the server kept its
// metadata. A lookup by id is exact, unlike a search by text, whose rank can hide the record.
func (m *Memory) keptMetadata(ctx context.Context, id string) (bool, error) {
	if m.lookup == nil {
		return false, errNoLookup
	}
	entry, err := m.lookup.LookupEntry(ctx, m.TenantID, m.IndexID, id)
	if err != nil {
		return false, err
	}
	if entry == nil {
		return false, errors.New("the stored record is not listed yet")
	}
	_, ok := decodeMemoryMeta(entry.Metadata)
	return ok, nil
}

// probe searches for memories close to text. It returns the stored memory that states the same
// thing, if any, and up to maxNeighbours others at or above dedupThreshold that do not. A replaced
// memory counts as neither, so its statement can be stored again. A failed probe is treated as
// "no duplicate": storing twice beats losing a memory.
func (m *Memory) probe(ctx context.Context, text string) (dup *Hit, near []Hit) {
	hits, err := m.Query(ctx, text, dedupProbeK, queryOpts{SkipReplaced: true})
	if err != nil {
		return nil, nil
	}
	seen := map[int]bool{}
	for _, h := range hits {
		if h.Score < dedupThreshold {
			continue
		}
		if dup == nil && sameStatement(text, h.body()) {
			dup = &h
			continue
		}
		if sameStatement(text, h.body()) || (h.HasDoc && seen[h.DocID]) {
			continue
		}
		seen[h.DocID] = true
		if len(near) < maxNeighbours {
			near = append(near, h)
		}
	}
	return dup, near
}

// isNear reports whether the memory with document id id is among the neighbours of the new text. A
// memory that the probe did not return, or that has no document id, is not.
func isNear(near []Hit, id int) bool {
	return slices.ContainsFunc(near, func(h Hit) bool { return h.HasDoc && h.DocID == id })
}

// fullNeighbours replaces the matching chunk of each neighbour with its whole text. A failed read
// keeps the chunk.
func (m *Memory) fullNeighbours(ctx context.Context, near []Hit) []Hit {
	for i, h := range near {
		if !h.HasDoc {
			continue
		}
		if doc, err := m.Client.GetDocument(ctx, m.TenantID, m.IndexID, h.DocID); err == nil && doc != nil && len(doc.Chunks) > 0 {
			near[i].Text = joinChunks(doc.Chunks)
		}
	}
	return near
}

// words lowercases s and splits it into letter/digit runs.
func words(s string) []string {
	return strings.FieldsFunc(strings.ToLower(s), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsNumber(r)
	})
}

// sameStatement reports whether a and b state the same thing: equal word
// sequences, or word-bigram Jaccard overlap of at least dedupSimilarity.
// Bigrams keep word order, so swapped or negated statements differ.
func sameStatement(a, b string) bool {
	wa, wb := words(a), words(b)
	if len(wa) == 0 || len(wb) == 0 {
		return false
	}
	if strings.Join(wa, " ") == strings.Join(wb, " ") {
		return true
	}
	ba, bb := bigrams(wa), bigrams(wb)
	inter := 0
	for g := range ba {
		if bb[g] {
			inter++
		}
	}
	union := len(ba) + len(bb) - inter
	return union > 0 && float64(inter)/float64(union) >= dedupSimilarity
}

func bigrams(w []string) map[string]bool {
	out := make(map[string]bool, len(w))
	for i := 0; i+1 < len(w); i++ {
		out[w[i]+" "+w[i+1]] = true
	}
	return out
}

// ForgetResult reports the outcome of Forget. A query only fills Candidates.
type ForgetResult struct {
	Candidates []Hit
	Deleted    Hit
	Chunks     int
	Removed    bool
}

// Forget deletes the memory with document id id. A query never deletes: it returns the
// candidates, so a similarity score cannot choose what is destroyed. Both together is an error.
func (m *Memory) Forget(ctx context.Context, q string, id *int) (ForgetResult, error) {
	if id == nil && q == "" {
		return ForgetResult{}, errors.New("query or id is required")
	}
	// Models often fill an optional integer with 0, so a delete needs an id that stands alone.
	if id != nil && q != "" {
		return ForgetResult{}, errors.New("pass id or query, not both")
	}
	if err := m.Ensure(ctx); err != nil {
		return ForgetResult{}, fmt.Errorf("bootstrap: %w", err)
	}
	if id != nil {
		return m.forgetByID(ctx, *id)
	}
	hits, err := m.Query(ctx, q, maxForgetCandidates, defaultQueryOpts)
	if err != nil {
		return ForgetResult{}, fmt.Errorf("forget: search failed: %w", err)
	}
	// A hit without a document id cannot be named in a delete call.
	cands := hits[:0]
	for _, h := range hits {
		if h.HasDoc {
			cands = append(cands, h)
		}
	}
	return ForgetResult{Candidates: cands}, nil
}

// Get returns the full text of the memory with document id id.
func (m *Memory) Get(ctx context.Context, id int) (Hit, error) {
	if err := m.Ensure(ctx); err != nil {
		return Hit{}, fmt.Errorf("bootstrap: %w", err)
	}
	if id < 0 {
		return Hit{}, fmt.Errorf("no memory with document id %d", id)
	}
	doc, err := m.Client.GetDocument(ctx, m.TenantID, m.IndexID, id)
	if errors.Is(err, graphann.ErrNotFound) || (err == nil && (doc == nil || len(doc.Chunks) == 0)) {
		return Hit{}, fmt.Errorf("no memory with document id %d", id)
	}
	if err != nil {
		return Hit{}, lookupError("get", id, err)
	}
	text, exact := rebuildChunks(doc.Chunks)
	h := Hit{DocID: id, HasDoc: true, Text: text, Rebuilt: !exact, Scope: m.scopeName}
	h.applyEntry(m.entryOf(ctx, doc.ExternalID))
	return h, nil
}

// entryOf returns the listed entry of the memory with external id ext, with its metadata. A document
// read returns none, so it takes one lookup by id, but only for a metadata-mode id. Any other
// memory is in prefix format and costs no request. A failed lookup returns nil and is logged
// without memory text. A record that the capability fallback rewrote keeps its id and has no
// format marker, so it reads as prefix text.
func (m *Memory) entryOf(ctx context.Context, ext string) *graphann.ListDocumentEntry {
	if !strings.HasPrefix(ext, metadataIDPrefix) || m.lookup == nil {
		return nil
	}
	entry, err := m.lookup.LookupEntry(ctx, m.TenantID, m.IndexID, ext)
	if err != nil {
		log.Printf("metadata lookup failed: %v", err)
		return nil
	}
	return entry
}

// applyEntry takes the format fields and the replaced marker from a listed entry, if there is one.
func (h *Hit) applyEntry(e *graphann.ListDocumentEntry) {
	if e == nil {
		return
	}
	h.setMeta(decodeMemoryMeta(e.Metadata))
	h.Replaced = decodeReplaced(e.Metadata)
}

func (m *Memory) forgetByID(ctx context.Context, id int) (ForgetResult, error) {
	if id < 0 {
		return ForgetResult{}, fmt.Errorf("no memory with document id %d", id)
	}
	doc, err := m.Client.GetDocument(ctx, m.TenantID, m.IndexID, id)
	if errors.Is(err, graphann.ErrNotFound) || (err == nil && (doc == nil || len(doc.Chunks) == 0)) {
		return ForgetResult{}, fmt.Errorf("no memory with document id %d", id)
	}
	if err != nil {
		return ForgetResult{}, lookupError("forget", id, err)
	}
	if !oneDocument(doc.Chunks) {
		return ForgetResult{}, sharedIDError("forget", id)
	}
	h := Hit{DocID: id, HasDoc: true, Text: joinChunks(doc.Chunks), Scope: m.scopeName}
	h.applyEntry(m.entryOf(ctx, doc.ExternalID))
	removed, err := m.remove(ctx, id, doc.ExternalID, len(doc.Chunks))
	if err != nil {
		return ForgetResult{}, fmt.Errorf("forget: delete failed: %w", err)
	}
	return ForgetResult{Removed: true, Deleted: h, Chunks: removed}, nil
}

// RecentItem is one memory returned by ListRecent.
type RecentItem struct {
	Meta     *memoryMeta
	Replaced *replacedMark
	Text     string
	Scope    string
	DocID    int
}

// ListRecent returns up to k live memories, newest first. GraphANN has no
// time-ordered browse endpoint, so it walks the monotonic document-ID
// space downward, skipping deleted documents. total is the number of
// document IDs ever issued.
func (m *Memory) ListRecent(ctx context.Context, k int) (items []RecentItem, total int, err error) {
	if err := m.Ensure(ctx); err != nil {
		return nil, 0, fmt.Errorf("bootstrap: %w", err)
	}
	stats, err := m.Client.GetLiveStats(ctx, m.TenantID, m.IndexID)
	if err != nil {
		return nil, 0, fmt.Errorf("list_recent: live-stats failed: %w", err)
	}
	maxLookups := max(k*recentLookupFactor, recentMinLookups)
	lookups := 0
	var exts []string
	for id := stats.Documents - 1; id >= 0 && len(items) < k && lookups < maxLookups; id-- {
		lookups++
		doc, derr := m.Client.GetDocument(ctx, m.TenantID, m.IndexID, id)
		if errors.Is(derr, graphann.ErrConflict) {
			return nil, 0, lookupError("list_recent", id, derr)
		}
		if derr != nil || doc == nil || len(doc.Chunks) == 0 {
			continue // deleted or transient: keep walking
		}
		items = append(items, RecentItem{DocID: id, Text: joinChunks(doc.Chunks), Scope: m.scopeName})
		exts = append(exts, doc.ExternalID)
	}
	m.attachMeta(ctx, items, exts)
	return items, stats.Documents, nil
}

// attachMeta looks up the metadata of items, whose external ids are exts, with a bounded number of
// parallel requests.
func (m *Memory) attachMeta(ctx context.Context, items []RecentItem, exts []string) {
	var wg sync.WaitGroup
	sem := make(chan struct{}, metaLookupParallel)
	for i := range items {
		if exts[i] == "" {
			continue
		}
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer func() { <-sem; wg.Done() }()
			if e := m.entryOf(ctx, exts[i]); e != nil {
				items[i].Meta, _ = decodeMemoryMeta(e.Metadata)
				items[i].Replaced = decodeReplaced(e.Metadata)
			}
		}()
	}
	wg.Wait()
}

// joinChunks returns the text of a document from its chunks.
func joinChunks(chunks []graphann.DocumentChunk) string {
	text, _ := rebuildChunks(chunks)
	return text
}

// rebuildChunks returns the text that was stored. GraphANN splits a long text into chunks that overlap
// and carry byte offsets into the stored text, so the server removes the overlap by offset and the
// result is the stored text exactly. A chunk list without usable offsets is joined with a space, and
// exact is then false because the white space at a border can differ.
func rebuildChunks(chunks []graphann.DocumentChunk) (text string, exact bool) {
	if len(chunks) == 0 {
		return "", true
	}
	if len(chunks) == 1 {
		return chunks[0].Text, true
	}
	var b strings.Builder
	pos := 0
	for i, c := range chunks {
		if c.End-c.Start != len(c.Text) || c.End <= 0 {
			return joinWithSpace(chunks), false
		}
		overlap := pos - c.Start
		if i == 0 {
			overlap = 0
			if c.Start != 0 {
				return joinWithSpace(chunks), false
			}
		}
		if overlap < 0 || overlap > len(c.Text) || (overlap > 0 && !strings.HasSuffix(b.String(), c.Text[:overlap])) {
			return joinWithSpace(chunks), false
		}
		b.WriteString(c.Text[overlap:])
		pos = c.End
	}
	return b.String(), true
}

func joinWithSpace(chunks []graphann.DocumentChunk) string {
	var b strings.Builder
	for i, ch := range chunks {
		if i > 0 {
			b.WriteString(" ")
		}
		b.WriteString(ch.Text)
	}
	return b.String()
}

// RelatedHit is a memory related to the source. Via lists the document ids a walk passed
// through, and Support counts the walk paths that reached it.
type RelatedHit struct {
	Via []int
	Hit
	Support int
}

// RelatedResult reports the outcome of Related. Refused is non-empty when the source was not
// found. Legacy means the source has no external id, so it was matched by its text, one hop only.
type RelatedResult struct {
	Refused string
	Hits    []RelatedHit
	Source  Hit
	Legacy  bool
}

// Related returns up to k memories related to the memory with document id id. With hops of
// 2 it walks through another memory and keeps only memories outside the direct neighbours,
// which surfaces connections a direct search does not show.
func (m *Memory) Related(ctx context.Context, id, k, hops int) (RelatedResult, error) {
	if err := m.Ensure(ctx); err != nil {
		return RelatedResult{}, fmt.Errorf("bootstrap: %w", err)
	}
	doc, err := m.Client.GetDocument(ctx, m.TenantID, m.IndexID, id)
	if errors.Is(err, graphann.ErrNotFound) {
		return RelatedResult{Refused: fmt.Sprintf("no memory with document id %d", id)}, nil
	}
	if err != nil {
		return RelatedResult{}, lookupError("related", id, err)
	}
	src := Hit{DocID: id, HasDoc: true, Text: stripTagPrefix(joinChunks(doc.Chunks)), Scope: m.scopeName}
	if doc.ExternalID == "" {
		hits, err := m.Query(ctx, src.Text, k+1, defaultQueryOpts)
		if err != nil {
			return RelatedResult{}, fmt.Errorf("related: %w", err)
		}
		return RelatedResult{Source: src, Legacy: true, Hits: withoutSource(hits, id, k)}, nil
	}
	req := graphann.SearchRequest{RelatedTo: doc.ExternalID, K: min(k*oversample, maxFetchK)}
	o := defaultQueryOpts
	if hops >= relatedWalkHops {
		// Walk scores multiply the hop scores, so the recall floor would drop every walked memory.
		req.Hops, req.NovelOnly, req.Diversity = relatedWalkHops, true, relatedDiversity
		o.MinScore = 0
	}
	resp, err := m.Client.Search(ctx, m.TenantID, m.IndexID, req)
	if err == nil && req.NovelOnly && resp != nil && len(resp.Results) == 0 {
		// Every memory is a direct neighbour of the source in a small index.
		req.NovelOnly = false
		resp, err = m.Client.Search(ctx, m.TenantID, m.IndexID, req)
	}
	if errors.Is(err, graphann.ErrNotFound) {
		return RelatedResult{Refused: fmt.Sprintf("memory #%d is not searchable yet", id)}, nil
	}
	if err != nil {
		return RelatedResult{}, fmt.Errorf("related: %w", err)
	}
	hits := withoutSource(selectHits(resp, k+1, o), id, k)
	for i := range hits {
		if m.scopeName != "" {
			hits[i].Scope = m.scopeName
		}
	}
	if req.Hops >= relatedWalkHops {
		hits = withPaths(resp.Results, m.hopDocs(ctx, req.RelatedTo, resp.Results), hits)
	}
	return RelatedResult{Source: src, Hits: hits}, nil
}

// hopDocs maps the external ids on walk paths to document ids. A hop is usually a direct
// neighbour of the source, which novel_only leaves out of the walk results, so one one-hop
// search of the walk's frontier pool names it. A failed lookup only leaves hops unnamed.
func (m *Memory) hopDocs(ctx context.Context, source string, walk []graphann.SearchResult) map[string]int {
	docs := map[string]int{}
	missing := false
	for _, r := range walk {
		if h := toHit(r); h.HasDoc {
			docs[r.ID] = h.DocID
		}
	}
	for _, r := range walk {
		for _, hop := range r.Path {
			if _, ok := docs[hop.ID]; !ok {
				missing = true
			}
		}
	}
	if !missing {
		return docs
	}
	resp, err := m.Client.Search(ctx, m.TenantID, m.IndexID, graphann.SearchRequest{RelatedTo: source, K: relatedFrontierK})
	if err != nil || resp == nil {
		return docs
	}
	for _, r := range resp.Results {
		if h := toHit(r); h.HasDoc {
			docs[r.ID] = h.DocID
		}
	}
	return docs
}

// withoutSource drops the source memory and returns at most k hits.
func withoutSource(hits []Hit, id, k int) []RelatedHit {
	out := make([]RelatedHit, 0, k)
	for _, h := range hits {
		if h.HasDoc && h.DocID == id {
			continue
		}
		if len(out) == k {
			break
		}
		out = append(out, RelatedHit{Hit: h})
	}
	return out
}

// withPaths adds the walk path and support of each hit. A path names memories by external
// id; docOf maps each one to a document id, and an unknown one is left out.
func withPaths(walk []graphann.SearchResult, docOf map[string]int, hits []RelatedHit) []RelatedHit {
	paths := make(map[string]graphann.SearchResult, len(walk))
	for _, r := range walk {
		paths[r.ID] = r
	}
	for i := range hits {
		r, ok := paths[hits[i].ChunkID]
		if !ok || len(r.Path) < relatedWalkHops {
			continue
		}
		hits[i].Support = r.Support
		for _, hop := range r.Path[:len(r.Path)-1] {
			if d, ok := docOf[hop.ID]; ok {
				hits[i].Via = append(hits[i].Via, d)
			}
		}
	}
	return hits
}
