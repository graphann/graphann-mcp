package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	graphann "github.com/graphann/graphann-client-go"
)

// seedSharedID adds a document that has the integer id id, which other documents can have too.
func seedSharedID(f *fakeAPI, id int, ext string, chunks ...string) *fakeDoc {
	d := &fakeDoc{externalID: ext, chunks: chunks, intID: &id}
	pos := 0
	for _, c := range chunks {
		d.offsets = append(d.offsets, [2]int{pos, pos + len(c)})
		pos += len(c)
	}
	f.docs = append(f.docs, d)
	return d
}

func toolFailure(t *testing.T, h *harness, tool string, args map[string]any) string {
	t.Helper()
	res, err := h.call(t, tool, args)
	if err != nil {
		t.Fatalf("%s: %v", tool, err)
	}
	text := resultText(t, res)
	if !res.IsError {
		t.Fatalf("%s: want an error result, got %q", tool, text)
	}
	return text
}

func wantParts(t *testing.T, text string, parts ...string) {
	t.Helper()
	for _, p := range parts {
		if !strings.Contains(text, p) {
			t.Errorf("text lacks %q:\n%s", p, text)
		}
	}
}

func wantNoDelete(t *testing.T, f *fakeAPI) {
	t.Helper()
	if n := f.callCount("DeleteDocument") + f.callCount("BulkDeleteByExternalIDs"); n != 0 {
		t.Errorf("delete requests = %d, want 0", n)
	}
	for i, d := range f.docs {
		if d.deleted {
			t.Errorf("document at position %d (%q) was deleted", i, d.externalID)
		}
	}
}

func TestForgetDeletesByExternalID(t *testing.T) {
	h := newHarness(t, func(f *fakeAPI) {
		seedSharedID(f, 3, "mem_a", "alpha rule")
		seedSharedID(f, 4, "mem_b", "beta rule")
	})
	wantParts(t, toolText(t, h, toolForget, map[string]any{"id": 3}), "Forgot memory", "#3", "alpha rule")
	if !h.fake.docs[0].deleted || h.fake.docs[1].deleted {
		t.Errorf("deleted = %v, %v, want true, false", h.fake.docs[0].deleted, h.fake.docs[1].deleted)
	}
	if d, b := h.fake.callCount("DeleteDocument"), h.fake.callCount("BulkDeleteByExternalIDs"); d != 0 || b != 1 {
		t.Errorf("integer deletes = %d, external id deletes = %d, want 0 and 1", d, b)
	}
}

func TestForgetWithoutExternalID(t *testing.T) {
	h := newHarness(t, func(f *fakeAPI) {
		seedSharedID(f, 3, "", "alpha part one ", "alpha part two")
		seedSharedID(f, 4, "", "beta rule")
	})
	wantParts(t, toolText(t, h, toolForget, map[string]any{"id": 3}), "Forgot memory", "2 chunk(s)")
	if !h.fake.docs[0].deleted || h.fake.docs[1].deleted {
		t.Errorf("deleted = %v, %v, want true, false", h.fake.docs[0].deleted, h.fake.docs[1].deleted)
	}
}

// sharedIDShapes are the ways in which one integer id names two documents.
var sharedIDShapes = []struct {
	seed func(*fakeAPI)
	name string
}{
	{func(f *fakeAPI) { seedSharedID(f, 3, "", "alpha rule"); seedSharedID(f, 3, "", "beta rule") }, "no external ids"},
	{func(f *fakeAPI) { seedSharedID(f, 3, "mem_a", "alpha rule"); seedSharedID(f, 3, "mem_b", "beta rule") }, "two external ids"},
	{func(f *fakeAPI) { seedSharedID(f, 3, "", "alpha rule"); seedSharedID(f, 3, "mem_b", "beta rule") }, "external id on the second only"},
	{func(f *fakeAPI) {
		seedSharedID(f, 3, "mem_a", "alpha one ", "alpha two")
		seedSharedID(f, 3, "mem_b", "beta rule")
	}, "different chunk counts"},
}

func TestForgetRefusesAnIDThatNamesTwoDocuments(t *testing.T) {
	for _, s := range sharedIDShapes {
		t.Run(s.name, func(t *testing.T) {
			h := newHarness(t, s.seed)
			wantParts(t, toolFailure(t, h, toolForget, map[string]any{"id": 3}), "document id 3", "more than one", "Nothing was changed")
			wantNoDelete(t, h.fake)
		})
	}
}

func TestOneDocument(t *testing.T) {
	const text = "First sentence. Second one. Third."
	slice := func(index, start, end int) graphann.DocumentChunk {
		return graphann.DocumentChunk{Text: text[start:end], ChunkIndex: index, Start: start, End: end}
	}
	other := graphann.DocumentChunk{Text: "Another text", ChunkIndex: 1, End: 12}
	cases := []struct {
		name   string
		chunks []graphann.DocumentChunk
		want   bool
	}{
		{"one chunk without offsets", []graphann.DocumentChunk{{Text: "x"}}, true},
		{"overlap", []graphann.DocumentChunk{slice(0, 0, 20), slice(1, 16, 34)}, true},
		{"a whole chunk is the overlap", []graphann.DocumentChunk{slice(0, 0, 15), slice(1, 0, 27)}, true},
		{"a chunk starts before the one ahead of it", []graphann.DocumentChunk{slice(0, 0, 15), slice(1, 16, 27), slice(2, 0, 34)}, true},
		{"indexes of a batch do not start at 0", []graphann.DocumentChunk{slice(4, 0, 15), slice(5, 16, 34)}, true},
		{"repeated index", []graphann.DocumentChunk{slice(0, 0, 15), slice(0, 16, 34)}, false},
		{"other text at the same offsets", []graphann.DocumentChunk{slice(0, 0, 15), other}, false},
		{"no offsets", []graphann.DocumentChunk{{Text: "a"}, {Text: "b", ChunkIndex: 1}}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := oneDocument(c.chunks); got != c.want {
				t.Errorf("oneDocument = %v, want %v", got, c.want)
			}
		})
	}
}

func TestReplaceRefusesAnIDThatNamesTwoDocuments(t *testing.T) {
	for _, s := range sharedIDShapes {
		t.Run(s.name, func(t *testing.T) {
			h := newHarness(t, s.seed)
			wantParts(t, toolFailure(t, h, toolStore, map[string]any{"text": newFact, "replaces": 3}), "document id 3", "more than one", "Nothing was changed")
			wantNoDelete(t, h.fake)
			if len(h.fake.adds) != 0 {
				t.Errorf("writes = %d, want 0", len(h.fake.adds))
			}
		})
	}
}

func TestReplaceDeletesTheOriginalByExternalID(t *testing.T) {
	h := storeHarness(t, func(f *fakeAPI) {
		seedSharedID(f, 3, "mem_a", oldFact)
		seedSharedID(f, 4, "mem_b", "beta rule")
	}, false)
	toolText(t, h, toolStore, map[string]any{"text": newFact, "replaces": 3})
	if !h.fake.docs[0].deleted || h.fake.docs[1].deleted || h.fake.callCount("DeleteDocument") != 0 {
		t.Errorf("deleted = %v, %v, integer deletes = %d, want true, false and 0",
			h.fake.docs[0].deleted, h.fake.docs[1].deleted, h.fake.callCount("DeleteDocument"))
	}
}

// The writes of a replace can give the integer id of the original to a second document.
func TestReplaceKeepsADocumentThatTookTheSameID(t *testing.T) {
	h := newFailingHarness(t, func(f *fakeAPI) {
		f.scores[newFact] = 0.9
		seedSharedID(f, 3, "", oldFact)
	}, func(a *failingAPI) {
		a.failAdd = func(graphann.AddDocumentsRequest) error {
			if len(a.docs) == 2 {
				seedSharedID(a.fakeAPI, 3, "", "a different memory")
			}
			return nil
		}
	})
	text := toolFailure(t, h, toolStore, map[string]any{"text": newFact, "replaces": 3})
	wantParts(t, text, "new memory is stored", "document id 3", "still active")
	if strings.Contains(text, "Call "+forgetToolName) {
		t.Errorf("the error must not name a delete that is refused:\n%s", text)
	}
	wantNoDelete(t, h.fake)
}

// countAPI answers a delete with fixed counts.
type countAPI struct {
	*fakeAPI
	docs, chunks int
}

func (c countAPI) DeleteDocument(context.Context, string, string, int) (*graphann.DeleteDocumentResponse, error) {
	return &graphann.DeleteDocumentResponse{DeletedChunks: c.chunks}, nil
}

func (c countAPI) BulkDeleteByExternalIDs(context.Context, string, string, graphann.BulkDeleteByExternalIDsRequest) (*graphann.BulkDeleteByExternalIDsResponse, error) {
	return &graphann.BulkDeleteByExternalIDsResponse{DocumentsDeleted: c.docs, ChunksDeleted: c.chunks}, nil
}

func TestForgetChecksWhatTheServerRemoved(t *testing.T) {
	cases := []struct {
		name, ext, want string
		docs, chunks    int
	}{
		{"external id, nothing removed", "mem_a", "removed nothing", 0, 0},
		{"external id, two documents", "mem_a", "more than one", 2, 2},
		{"external id, more chunks than the memory has", "mem_a", "more than one", 1, 3},
		{"integer id, nothing removed", "", "removed nothing", 0, 0},
		{"integer id, more chunks than the memory has", "", "more than one", 0, 3},
		// A compacted document can count as one chunk.
		{"external id, fewer chunks", "mem_a", "", 1, 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFake()
			seedSharedID(f, 0, c.ext, "part one ", "part two")
			id := 0
			_, err := readyMemoryOver(t, countAPI{fakeAPI: f, docs: c.docs, chunks: c.chunks}).Forget(context.Background(), "", &id)
			if c.want == "" {
				if err != nil {
					t.Fatalf("Forget: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err = %v, want %q", err, c.want)
			}
		})
	}
}

func readyMemoryOver(t *testing.T, api graphAPI) *Memory {
	t.Helper()
	m := NewMemory(api, testTenant, testIndex)
	if err := m.Ensure(context.Background()); err != nil {
		t.Fatal(err)
	}
	return m
}

func TestIntegerIDOnAShardedIndex(t *testing.T) {
	cases := []struct {
		args map[string]any
		name string
		tool string
	}{
		{map[string]any{"id": 0}, "forget", toolForget},
		{map[string]any{"id": 0}, "get", toolGet},
		{map[string]any{"id": 0}, "related", toolRelated},
		{map[string]any{"text": newFact, "replaces": 0}, "replace", toolStore},
		{nil, "list recent", toolListRecent},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := newHarness(t, func(f *fakeAPI) { seedDoc(f, "mem_a", "alpha rule"); f.sharded = true })
			wantParts(t, toolFailure(t, h, c.tool, c.args), "more than one shard")
			wantNoDelete(t, h.fake)
			if len(h.fake.adds) != 0 {
				t.Errorf("writes = %d, want 0", len(h.fake.adds))
			}
		})
	}
}

func TestForgetAndReplaceALongMemory(t *testing.T) {
	long := strings.TrimSpace(strings.Repeat("A long fact about the build żółć. ", 60))
	for _, ext := range []string{"mem_long", ""} {
		for _, c := range []struct {
			args map[string]any
			tool string
		}{
			{map[string]any{"id": 0}, toolForget},
			{map[string]any{"text": newFact, "replaces": 0}, toolStore},
		} {
			h := newHarness(t, func(f *fakeAPI) {
				seedDoc(f, ext, long)
				f.docs[0].chunks, f.docs[0].offsets = splitLikeLive(long)
			})
			toolText(t, h, c.tool, c.args)
			if !h.fake.docs[0].deleted {
				t.Errorf("%s of a long memory with external id %q did not delete it", c.tool, ext)
			}
		}
	}
}

func TestForgetV029Records(t *testing.T) {
	for id := range v029Records {
		h := newHarness(t, func(f *fakeAPI) {
			for _, r := range v029Records {
				seedDoc(f, r.ext, r.text)
			}
		})
		toolText(t, h, toolForget, map[string]any{"id": id})
		for i, d := range h.fake.docs {
			if d.deleted != (i == id) {
				t.Errorf("forget %d: record %d deleted = %v", id, i, d.deleted)
			}
		}
	}
}

// TestForgetOverHTTP pins the route, the body and the 409 mapping of the real client.
func TestForgetOverHTTP(t *testing.T) {
	const docPath = "/v1/tenants/t/indexes/i/documents"
	run := func(t *testing.T, getStatus int) (deletes []string, err error) {
		t.Helper()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.Method == http.MethodDelete {
				body, _ := io.ReadAll(r.Body)
				deletes = append(deletes, r.URL.Path+" "+strings.TrimSpace(string(body)))
				_, _ = io.WriteString(w, `{"documents_deleted":1,"chunks_deleted":1,"deleted_per_id":{"mem_a":1}}`)
				return
			}
			w.WriteHeader(getStatus)
			if getStatus == http.StatusConflict {
				_, _ = io.WriteString(w, `{"error":{"code":"conflict","message":"several shards"}}`)
				return
			}
			_ = json.NewEncoder(w).Encode(graphann.DocumentResponse{DocumentID: 7, ExternalID: "mem_a", Chunks: []graphann.DocumentChunk{{Text: "alpha", End: 5}}})
		}))
		t.Cleanup(srv.Close)
		api, closer, _, err := buildAPI(clientSettings{URL: srv.URL, Tenant: "x", Retry: fastRetry()})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = closer() })
		m := &Memory{Client: api, TenantID: "t", IndexID: "i"}
		_, err = m.forgetByID(context.Background(), 7)
		return deletes, err
	}
	t.Run("deletes by external id", func(t *testing.T) {
		deletes, err := run(t, http.StatusOK)
		if want := docPath + `/by-external-id {"external_ids":["mem_a"]}`; err != nil || len(deletes) != 1 || deletes[0] != want {
			t.Errorf("deletes = %q, err = %v, want %q", deletes, err, want)
		}
	})
	t.Run("a 409 deletes nothing", func(t *testing.T) {
		deletes, err := run(t, http.StatusConflict)
		if err == nil || !strings.Contains(err.Error(), "more than one shard") || len(deletes) != 0 {
			t.Errorf("deletes = %q, err = %v, want none and the shard text", deletes, err)
		}
	})
}
