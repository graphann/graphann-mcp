package main

import (
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestSlugify(t *testing.T) {
	cases := []struct {
		in  string
		out string
	}{
		{"", "default"},
		{"   ", "default"},
		{"MemoryPalace", "memorypalace"},
		{"Memory Palace", "memory-palace"},
		{"my_project.v2", "my-project-v2"},
		{"--weird--name--", "weird-name"},
		{"lukasz-claude", "lukasz-claude"},
		{"/Users/nvm/Documents/projects/memory-palace", "users-nvm-documents-projects-memory-palace"},
	}
	for _, c := range cases {
		if got := slugify(c.in); got != c.out {
			t.Errorf("slugify(%q) = %q, want %q", c.in, got, c.out)
		}
	}
	// cap at 64 chars
	long := "abcdefghij" // 10 chars, repeat 10x = 100
	for i := 0; i < 9; i++ {
		long += "abcdefghij"
	}
	if got := slugify(long); len(got) > 64 {
		t.Errorf("slugify should cap at 64, got len %d", len(got))
	}
}

func TestEncodeMemoryText(t *testing.T) {
	cases := []struct {
		name   string
		kind   string
		tags   []string
		source string
		text   string
		want   string
	}{
		{"plain", "", nil, "", "hello world", "hello world"},
		{"kind only", "preference", nil, "", "likes Go", "[kind:preference] likes Go"},
		{"tags only", "", []string{"go", "infra"}, "", "uses Go", "[tags:go,infra] uses Go"},
		{"all", "fact", []string{"Go", "Network"}, "conversation", "port 38888", "[kind:fact tags:go,network source:conversation] port 38888"},
		{"empty tags filtered", "fact", []string{"", "   "}, "", "x", "[kind:fact] x"},
	}
	for _, c := range cases {
		if got := encodeMemoryText(c.kind, c.tags, c.source, c.text); got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}

func TestStripTagPrefix(t *testing.T) {
	cases := []struct{ in, out string }{
		{"[kind:x] hello", "hello"},
		{"[kind:x tags:a,b] hello world", "hello world"},
		{"no prefix", "no prefix"},
		{"[  ] body", "[  ] body"},
		{"[WIP] fix later", "[WIP] fix later"},
		{"[kind:x source:a b] hi", "hi"},
		{"[source:x)] hi", "hi"},
	}
	for _, c := range cases {
		if got := stripTagPrefix(c.in); got != c.out {
			t.Errorf("stripTagPrefix(%q) = %q, want %q", c.in, got, c.out)
		}
	}
}

func TestParseMemoryText(t *testing.T) {
	cases := []struct {
		name   string
		in     string
		kind   string
		source string
		body   string
		tags   []string
	}{
		{name: "kind tags source", in: "[kind:preference tags:go,infra source:chat] Prefer tabs", kind: "preference", tags: []string{"go", "infra"}, source: "chat", body: "Prefer tabs"},
		{name: "kind only", in: "[kind:decision] Use ArgoCD", kind: "decision", tags: nil, source: "", body: "Use ArgoCD"},
		{name: "tags only", in: "[tags:db] Postgres", kind: "", tags: []string{"db"}, source: "", body: "Postgres"},
		{name: "source with spaces", in: "[kind:note source:my notes file] body", kind: "note", tags: nil, source: "my notes file", body: "body"},
		{name: "no prefix", in: "plain note", kind: "", tags: nil, source: "", body: "plain note"},
		{name: "user bracket is body", in: "[WIP] finish", kind: "", tags: nil, source: "", body: "[WIP] finish"},
		{name: "multi-line body", in: "[kind:a] one\ntwo", kind: "a", tags: nil, source: "", body: "one\ntwo"},
		{name: "empty", in: "", kind: "", tags: nil, source: "", body: ""},
		// Looks wrong: unprefixed text that starts like a prefix is read as one.
		{name: "unprefixed text that looks like a prefix", in: "[source:foo] bar", kind: "", tags: nil, source: "foo", body: "bar"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			kind, tags, source, body := parseMemoryText(c.in)
			if kind != c.kind || source != c.source || body != c.body || !slices.Equal(tags, c.tags) {
				t.Errorf("parseMemoryText(%q) = (%q, %v, %q, %q), want (%q, %v, %q, %q)",
					c.in, kind, tags, source, body, c.kind, c.tags, c.source, c.body)
			}
			if want := stripTagPrefix(c.in); body != want {
				t.Errorf("body = %q, want stripTagPrefix %q", body, want)
			}
		})
	}
}

func TestDecodeMemoryMeta(t *testing.T) {
	created := time.Date(2026, 12, 10, 8, 30, 0, 0, time.UTC)
	full := map[string]any{"mem_format": float64(2), "kind": "fact", "tags": []any{"a", "b"}, "source": "chat", "created_at": "2026-12-10T08:30:00Z"}
	cases := []struct {
		want *memoryMeta
		in   any
		name string
	}{
		{&memoryMeta{Kind: "fact", Tags: []string{"a", "b"}, Source: "chat", Created: created}, full, "all keys"},
		{&memoryMeta{}, map[string]any{"mem_format": float64(2)}, "marker only"},
		{&memoryMeta{Created: created}, map[string]any{"mem_format": float64(2), "created_at": "2026-12-10T10:30:00+02:00"}, "offset date is read as UTC"},
		{&memoryMeta{}, map[string]any{"mem_format": float64(2), "created_at": "yesterday"}, "bad date leaves it unset"},
		{&memoryMeta{Tags: []string{"a"}}, map[string]any{"mem_format": float64(2), "tags": []any{"a", 3, nil}}, "non-string tags are skipped"},
		{&memoryMeta{Source: "a b"}, map[string]any{"mem_format": float64(2), "source": "a\nb"}, "newline in source becomes a space"},
		{nil, map[string]any{"kind": "fact", "created_at": "2026-12-10T08:30:00Z"}, "no marker"},
		{nil, map[string]any{"mem_format": float64(3), "kind": "fact"}, "other format"},
		{nil, map[string]any{"mem_format": "2"}, "marker of the wrong type"},
		{nil, "x", "not a map"},
		{nil, nil, "nil"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, ok := decodeMemoryMeta(c.in)
			if ok != (c.want != nil) {
				t.Fatalf("ok = %v, want %v", ok, c.want != nil)
			}
			if c.want != nil && !reflect.DeepEqual(got, c.want) {
				t.Errorf("meta = %+v, want %+v", got, c.want)
			}
		})
	}
}

// serverIDPattern is the pattern the GraphANN server applies to each index id after the "i_"
// prefix (internal/tenant/types.go, validIDSuffix).
var serverIDPattern = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,128}$`)

func TestSharedIndexNameIsReserved(t *testing.T) {
	const maxTenantSlug = 64 // slugify caps a slug at 64 characters
	tenant := strings.Repeat("t", maxTenantSlug)
	id := sharedIndexID(tenant)
	t.Run("the server accepts the shared index id", func(t *testing.T) {
		if !serverIDPattern.MatchString(id) || strings.HasPrefix(id, "i_") {
			t.Errorf("id %q does not match %s, or starts with the index prefix", id, serverIDPattern)
		}
	})
	t.Run("slugify never produces a name with the reserved characters", func(t *testing.T) {
		inputs := []string{sharedIndexName, id, "graphann shared", "graphann-shared", "GRAPHANN_SHARED", "graphann__shared",
			"_graphann_shared", sharedIndexName + "_" + tenant, "a_b", "x.y_z", "ünï_côde", "", "  ", "___"}
		for _, in := range inputs {
			got := slugify(in)
			if strings.ContainsRune(got, '_') || got == sharedIndexName || strings.HasPrefix(got, sharedIndexName) {
				t.Errorf("slugify(%q) = %q, want no underscore and not the reserved name", in, got)
			}
		}
	})
	t.Run("only a name with an underscore is reserved", func(t *testing.T) {
		if !strings.ContainsRune(sharedIndexName, '_') {
			t.Errorf("reserved name %q has no underscore, so slugify could produce it", sharedIndexName)
		}
	})
	t.Run("reservedProject", func(t *testing.T) {
		for slug, want := range map[string]bool{"proj": false, "graphann-shared": false, "shared": false,
			sharedIndexName: true, id: true, sharedIndexName + "_x": true, "": false} {
			if got := reservedProject(slug); got != want {
				t.Errorf("reservedProject(%q) = %v, want %v", slug, got, want)
			}
		}
	})
}
