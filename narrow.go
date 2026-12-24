package main

import (
	"errors"
	"fmt"
	"strings"
	"time"
)

const (
	// maxFilterKinds is the most values that the $in operator of GraphANN takes.
	maxFilterKinds = 64
	// maxFilterValueLen bounds one filter value, in bytes.
	maxFilterValueLen = 1024
	// maxBudgetTokens is the largest context_budget.tokens that GraphANN accepts.
	maxBudgetTokens = 32768
	// narrowedNote follows an empty result of a call with a filter, a time window or a budget.
	narrowedNote = "The call set a filter, a time window or max_tokens, which can hide matches. A memory stored without metadata never matches a filter or a time window."
)

// FilterArgs is the metadata filter of memory_search and memory_recall. It has no tags field:
// GraphANN has no operator that finds one entry in a list.
type FilterArgs struct {
	Source string   `json:"source,omitempty" jsonschema:"return only memories with exactly this source"`
	Kind   []string `json:"kind,omitempty" jsonschema:"return only memories of one of these kinds, for example decision or preference (at most 64)"`
}

// NarrowArgs holds the optional arguments that narrow a search or a recall.
type NarrowArgs struct {
	Filter    *FilterArgs `json:"filter,omitempty" jsonschema:"optional metadata filter. All given fields must match."`
	Since     string      `json:"since,omitempty" jsonschema:"optional start of a time window on the store time, inclusive: a date (2026-12-01, UTC) or an RFC 3339 time"`
	Until     string      `json:"until,omitempty" jsonschema:"optional end of a time window on the store time, inclusive: a date (2026-12-31, the whole day in UTC) or an RFC 3339 time"`
	MaxTokens int         `json:"max_tokens,omitempty" jsonschema:"optional budget for the memory text of the result, in tokens as GraphANN counts them (1 to 32768). A memory that does not fit is left out."`
}

// narrowing is a validated NarrowArgs in the terms of the GraphANN API.
type narrowing struct {
	// metadata is the metadata_filter of the request, nil without a filter and a window.
	metadata map[string]any
	// maxTokens is the context budget, 0 without one.
	maxTokens int
}

// active reports whether the call narrows its result.
func (n narrowing) active() bool { return n.metadata != nil || n.maxTokens > 0 }

// narrow validates the arguments and maps them to the GraphANN API. A max_tokens of 0 is the same
// as none, because models often fill an optional integer with 0.
func (a NarrowArgs) narrow() (narrowing, error) {
	if a.MaxTokens < 0 || a.MaxTokens > maxBudgetTokens {
		return narrowing{}, fmt.Errorf("max_tokens must be between 1 and %d", maxBudgetTokens)
	}
	md := map[string]any{}
	if a.Filter != nil {
		if err := a.Filter.addTo(md); err != nil {
			return narrowing{}, err
		}
	}
	window, err := timeWindow(a.Since, a.Until)
	if err != nil {
		return narrowing{}, err
	}
	if len(window) > 0 {
		md[metaKeyCreated] = window
	}
	n := narrowing{maxTokens: a.MaxTokens}
	if len(md) > 0 {
		n.metadata = md
	}
	return n, nil
}

// addTo writes the filter operators to md. The values get the form that memory_store gave them.
func (f FilterArgs) addTo(md map[string]any) error {
	if len(f.Kind) > maxFilterKinds {
		return fmt.Errorf("filter.kind takes at most %d values", maxFilterKinds)
	}
	kinds := make([]string, 0, len(f.Kind))
	for _, raw := range f.Kind {
		k := normKind(raw)
		if k == "" || len(raw) > maxFilterValueLen {
			return fmt.Errorf("a value of filter.kind must hold 1 to %d bytes", maxFilterValueLen)
		}
		kinds = append(kinds, k)
	}
	if len(kinds) > 0 {
		md[metaKeyKind] = map[string]any{"$in": kinds}
	}
	if len(f.Source) > maxFilterValueLen {
		return fmt.Errorf("filter.source must hold at most %d bytes", maxFilterValueLen)
	}
	if s := oneLine(f.Source); s != "" {
		md[metaKeySource] = map[string]any{"$eq": s}
	}
	return nil
}

// timeWindow returns the operators on the store time, empty without a window.
func timeWindow(since, until string) (map[string]any, error) {
	ops := map[string]any{}
	from, _, err := parseMoment("since", since)
	if err != nil {
		return nil, err
	}
	to, wholeDay, err := parseMoment("until", until)
	if err != nil {
		return nil, err
	}
	if from != nil {
		ops["$gte"] = from.Format(time.RFC3339Nano)
	}
	if to == nil {
		return ops, nil
	}
	op, end := "$lte", *to
	if wholeDay {
		op, end = "$lt", to.AddDate(0, 0, 1)
	}
	if from != nil && (from.After(end) || (wholeDay && from.Equal(end))) {
		return nil, errors.New("since must not be later than until")
	}
	ops[op] = end.Format(time.RFC3339Nano)
	return ops, nil
}

// parseMoment reads a date or an RFC 3339 time as UTC. A blank value gives nil.
func parseMoment(name, raw string) (t *time.Time, isDate bool, err error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, false, nil
	}
	if d, derr := time.Parse(dateLayout, raw); derr == nil {
		return &d, true, nil
	}
	if m, merr := time.Parse(time.RFC3339, raw); merr == nil {
		m = m.UTC()
		return &m, false, nil
	}
	return nil, false, fmt.Errorf("%s must be a date such as 2026-12-31 or an RFC 3339 time such as 2026-12-31T18:00:00Z", name)
}

// fitTokens keeps the hits, in rank order, whose text fits a budget of limit tokens. A hit that does
// not fit is skipped and the scan goes on, as in GraphANN. A limit of 0 keeps all. It bounds a merged
// result of two indexes, because GraphANN applies the budget to each index.
func fitTokens(hits []Hit, limit int) []Hit {
	if limit == 0 {
		return hits
	}
	out := make([]Hit, 0, len(hits))
	left := limit
	for _, h := range hits {
		cost := h.Tokens
		if cost <= 0 {
			// The byte length is an upper bound of the token count.
			cost = len(h.Text)
		}
		if cost <= left {
			left -= cost
			out = append(out, h)
		}
	}
	return out
}
