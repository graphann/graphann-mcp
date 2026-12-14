package main

import (
	"errors"
	"os"
	"os/user"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// sharedIndexName is the reserved name of the shared memory. It holds an underscore, which slugify
// never produces, so no project index resolved from a name or an identity can equal it. The server
// accepts it: an index id segment matches ^[a-zA-Z0-9_-]{1,128}$ (internal/tenant/types.go).
const sharedIndexName = "graphann_shared"

// errReservedIndex means a project index name falls in the reserved shared name.
var errReservedIndex = errors.New("the index name is reserved for the shared memory")

// sharedIndexID returns the index id of the shared memory of a tenant. It carries the tenant, so
// two users of one server never meet, and it needs no slugify, which would drop the underscore.
func sharedIndexID(tenantSlug string) string { return sharedIndexName + "_" + tenantSlug }

// reservedProject reports whether a project index slug falls in the reserved shared name. A
// slug from slugify never does. An explicit -index value can.
func reservedProject(slug string) bool { return strings.HasPrefix(slug, sharedIndexName) }

// Metadata keys of a memory written in metadata mode. The marker value tells the reader that
// the text is clean and the metadata holds the fields.
const (
	metaKeyKind    = "kind"
	metaKeyTags    = "tags"
	metaKeySource  = "source"
	metaKeyCreated = "created_at"
	metaKeyFormat  = "mem_format"
	// metaKeySupersededBy and metaKeySupersededAt mark a replaced memory. They can sit on a record
	// of either format, so they do not depend on mem_format.
	metaKeySupersededBy = "superseded_by"
	metaKeySupersededAt = "superseded_at"
	// metadataFormat is the value of mem_format. Format 1 is the text prefix, which has no marker.
	metadataFormat = 2
)

// memoryMeta holds the fields of a metadata-mode memory.
type memoryMeta struct {
	Created time.Time
	Kind    string
	Source  string
	Tags    []string
}

// replacedMark says that a memory was replaced. By is the external id of the replacement. ByDoc is
// its document id, known only when the replacement is in the same result.
type replacedMark struct {
	At       time.Time
	By       string
	ByDoc    int
	HasByDoc bool
}

// decodeReplaced reads the replaced marker of a record, or returns nil when it has none.
func decodeReplaced(md any) *replacedMark {
	m, ok := md.(map[string]any)
	if !ok {
		return nil
	}
	by, _ := m[metaKeySupersededBy].(string)
	if by == "" {
		return nil
	}
	mark := &replacedMark{By: by}
	if s, ok := m[metaKeySupersededAt].(string); ok {
		if t, err := time.Parse(time.RFC3339, s); err == nil {
			mark.At = t.UTC()
		}
	}
	return mark
}

// decodeMemoryMeta reads the metadata a server returned for a memory. It reports false when the
// marker is absent, so the caller falls back to the text prefix.
func decodeMemoryMeta(md any) (*memoryMeta, bool) {
	m, ok := md.(map[string]any)
	if !ok {
		return nil, false
	}
	if v, ok := m[metaKeyFormat].(float64); !ok || v != metadataFormat {
		return nil, false
	}
	out := &memoryMeta{}
	out.Kind, _ = m[metaKeyKind].(string)
	if s, ok := m[metaKeySource].(string); ok {
		out.Source = oneLine(s)
	}
	if raw, ok := m[metaKeyTags].([]any); ok {
		for _, t := range raw {
			if s, ok := t.(string); ok {
				out.Tags = append(out.Tags, s)
			}
		}
	}
	if s, ok := m[metaKeyCreated].(string); ok {
		if t, err := time.Parse(time.RFC3339, s); err == nil {
			out.Created = t.UTC()
		}
	}
	return out, true
}

// oneLine keeps a metadata value on a single output line.
func oneLine(s string) string {
	return strings.TrimSpace(strings.NewReplacer("\r", " ", "\n", " ").Replace(s))
}

// nonSlugRe matches any run of characters that are not safe for a GraphANN
// tenant/index identifier. Anything matching is collapsed to a single '-'.
var nonSlugRe = regexp.MustCompile(`[^a-z0-9]+`)

// slugify converts an arbitrary string to a GraphANN-safe identifier:
// lowercase, alphanumerics with '-' separators, trimmed, capped at 64 chars.
// Returns "default" for empty input so callers can pass it through safely.
func slugify(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	s = nonSlugRe.ReplaceAllString(s, "-")
	s = strings.Trim(s, "-")
	if len(s) > 64 {
		s = strings.TrimRight(s[:64], "-")
	}
	if s == "" {
		return "default"
	}
	return s
}

// resolveTenant returns the slugified tenant name. Override precedence:
//  1. explicit GRAPHANN_TENANT env var
//  2. $USER / os/user.Current() + "-claude" suffix
//  3. "default-claude"
func resolveTenant() string {
	if v := strings.TrimSpace(os.Getenv("GRAPHANN_TENANT")); v != "" {
		return slugify(v)
	}
	name := os.Getenv("USER")
	if name == "" {
		if u, err := user.Current(); err == nil {
			name = u.Username
		}
	}
	if name == "" {
		return "default-claude"
	}
	return slugify(name + "-claude")
}

// resolveIndex returns the slugified per-project index name. Precedence:
//  1. GRAPHANN_INDEX env var
//  2. basename of CLAUDE_PROJECT_DIR
//  3. basename of PWD
//  4. basename of os.Getwd()
//  5. "default"
func resolveIndex() string {
	if v := strings.TrimSpace(os.Getenv("GRAPHANN_INDEX")); v != "" {
		return slugify(v)
	}
	if dir := projectDir(); dir != "" {
		return slugify(filepath.Base(dir))
	}
	return "default"
}

// encodeMemoryText wraps the user-supplied text with a compact tag prefix, the format of
// memories written without metadata mode. The server keeps user metadata on this instance, but
// the prefix keeps kind/tags/source in the embedded text and stays readable by older releases.
// The format is machine-reversible:
//
//	[kind:preference tags:go,infra source:chat] <text>
//
// Each segment is only emitted when the corresponding field is non-empty. If
// all three are empty the original text is returned unchanged.
func encodeMemoryText(kind string, tags []string, source, text string) string {
	var prefix strings.Builder
	segs := make([]string, 0, 3)
	if k := normKind(kind); k != "" {
		segs = append(segs, "kind:"+k)
	}
	if cleaned := normTags(tags); len(cleaned) > 0 {
		segs = append(segs, "tags:"+strings.Join(cleaned, ","))
	}
	if s := strings.TrimSpace(source); s != "" {
		segs = append(segs, "source:"+strings.NewReplacer("]", ")", "\n", " ").Replace(s))
	}
	if len(segs) == 0 {
		return text
	}
	prefix.WriteString("[")
	prefix.WriteString(strings.Join(segs, " "))
	prefix.WriteString("] ")
	prefix.WriteString(text)
	return prefix.String()
}

// normKind returns the slug of kind, or "" when kind is blank.
func normKind(kind string) string {
	if k := strings.TrimSpace(kind); k != "" {
		return slugify(k)
	}
	return ""
}

// normTags returns the slug of each tag, without blank tags.
func normTags(tags []string) []string {
	var out []string
	for _, t := range tags {
		if s := slugify(t); s != "" && s != "default" {
			out = append(out, s)
		}
	}
	return out
}

// encodeMemoryMeta returns the metadata of a memory in metadata mode. Empty fields are left out,
// and every key is a constant, so caller text is only ever a value.
func encodeMemoryMeta(kind string, tags []string, source string, created time.Time) map[string]any {
	md := map[string]any{
		metaKeyFormat:  metadataFormat,
		metaKeyCreated: created.UTC().Format(time.RFC3339),
	}
	if k := normKind(kind); k != "" {
		md[metaKeyKind] = k
	}
	if t := normTags(tags); len(t) > 0 {
		md[metaKeyTags] = t
	}
	if s := oneLine(source); s != "" {
		md[metaKeySource] = s
	}
	return md
}

// tagPrefixRe matches only the tag block produced by encodeMemoryText, so
// user text that starts with its own bracket ("[WIP] ...") is left intact.
var tagPrefixRe = regexp.MustCompile(`^\[(?:kind:[^\s\]]+|tags:[^\s\]]+|source:[^\]]*)(?: (?:kind:[^\s\]]+|tags:[^\s\]]+|source:[^\]]*))*\] `)

// stripTagPrefix removes the encoded tag prefix from stored text for
// human-friendly display. The full text including prefix is still retained
// elsewhere for debug purposes.
func stripTagPrefix(s string) string {
	return tagPrefixRe.ReplaceAllString(s, "")
}

// parseMemoryText splits stored text into the kind, tags and source that
// encodeMemoryText put in its prefix, and the body that follows it.
func parseMemoryText(s string) (kind string, tags []string, source, body string) {
	prefix := tagPrefixRe.FindString(s)
	body = s[len(prefix):]
	rest := strings.TrimSuffix(strings.TrimPrefix(prefix, "["), "] ")
	for rest != "" {
		key, val, _ := strings.Cut(rest, ":")
		if key == "source" {
			// Source is the last segment and may contain spaces.
			source = val
			break
		}
		field, tail, _ := strings.Cut(val, " ")
		rest = tail
		switch key {
		case "kind":
			if kind == "" {
				kind = field
			}
		case "tags":
			tags = append(tags, strings.Split(field, ",")...)
		}
	}
	return kind, tags, source, body
}
