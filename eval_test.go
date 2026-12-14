package main

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"text/tabwriter"
	"time"

	graphann "github.com/graphann/graphann-client-go"
)

// Live retrieval eval against a real GraphANN. Runs only with
// GRAPHANN_EVAL=1; uses a throwaway tenant and index.

const (
	evalTenantPrefix = "eval-"
	// serverTenantPrefix is the prefix the server may put before a tenant slug.
	serverTenantPrefix = "t_"
	tenantCleanupLimit = 30 * time.Second
)

// tenantAdmin is the part of the client that deletes a throwaway tenant.
type tenantAdmin interface {
	GetTenant(ctx context.Context, id string) (*graphann.Tenant, error)
	DeleteTenant(ctx context.Context, id string) (*graphann.DeleteTenantResponse, error)
}

// deleteTenantOnCleanup deletes createdID after the test, but only if it carries the
// expected prefix and equals the id this run created from slug. It then checks that
// the tenant is gone.
func deleteTenantOnCleanup(t *testing.T, api tenantAdmin, slug, createdID, prefix string) {
	t.Helper()
	t.Cleanup(func() {
		if !strings.HasPrefix(slug, prefix) || (createdID != slug && createdID != serverTenantPrefix+slug) {
			t.Errorf("refusing to delete tenant %q: slug %q, expected prefix %q", createdID, slug, prefix)
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), tenantCleanupLimit)
		defer cancel()
		if _, err := api.DeleteTenant(ctx, createdID); err != nil {
			t.Errorf("delete tenant %q: %v", createdID, err)
			return
		}
		_, err := api.GetTenant(ctx, createdID)
		switch {
		case errors.Is(err, graphann.ErrNotFound):
			t.Logf("tenant %q deleted and confirmed gone", createdID)
		case err == nil:
			t.Errorf("tenant %q still exists after delete", createdID)
		default:
			t.Errorf("verify delete of tenant %q: %v", createdID, err)
		}
	})
}

type evalMemory struct {
	key  string
	args StoreArgs
}

var evalCorpus = []evalMemory{
	{"indent", StoreArgs{Text: "The user prefers tabs over spaces for indentation in Go code.", Kind: "preference"}},
	{"db", StoreArgs{Text: "We chose Postgres over MySQL for the billing service because of JSONB and row-level security.", Kind: "decision", Tags: []string{"db", "billing"}}},
	{"deploy", StoreArgs{Text: "Deployments go through ArgoCD on the home cluster; never kubectl apply by hand.", Kind: "fact", Source: "CLAUDE.md"}},
	{"ssh", StoreArgs{Text: "SSH and git signing only work while the 1Password app is unlocked.", Kind: "fact"}},
	{"proxmox", StoreArgs{Text: "Containers and VMs live on the Proxmox host at 10.0.0.100 and are reached through it.", Kind: "reference"}},
	{"commit", StoreArgs{Text: "Commit messages use conventional commits and must never carry attribution trailers.", Kind: "preference"}},
	{"push", StoreArgs{Text: "Do not push until the change is fully verified locally, because CI pipelines build one commit at a time and take about twenty minutes.", Kind: "decision"}},
	{"redis", StoreArgs{Text: "Shared Redis and Dragonfly instances run in the shared-resources namespace and must be reused instead of deploying new caches.", Kind: "fact"}},
	{"ingress", StoreArgs{Text: "Ingress on the home cluster is handled by Traefik in the traefik namespace.", Kind: "fact"}},
	{"port", StoreArgs{Text: "The GraphANN server listens on port 38888 at 10.0.1.21.", Kind: "reference", Source: "graphann-mcp"}},
	{"tz", StoreArgs{Text: "Standup is at 09:30 London time every weekday and the retro is on Fridays.", Kind: "event"}},
	{"semver", StoreArgs{Text: "Major releases are opt-in and require a Semver-Major trailer in the commit message.", Kind: "decision"}},
	{"lang", StoreArgs{Text: "The user writes British English in prose and documentation.", Kind: "preference"}},
	{"test", StoreArgs{Text: "Go tests must be table-driven, run with the race detector, and stay deterministic.", Kind: "preference"}},
	{"sandbox", StoreArgs{Text: "The macOS shell has no GNU timeout command, so use the Bash tool timeout parameter.", Kind: "fact"}},
	{"vue", StoreArgs{Text: "Frontends use Vue 3 with Vite, Tailwind, FontAwesome icons and shadcn-vue.", Kind: "decision", Tags: []string{"frontend"}}},
	{"secrets", StoreArgs{Text: "Secrets never go in git; use environment variables, vault or sealed secrets.", Kind: "preference"}},
	{"encore", StoreArgs{Text: "The notifications service is built on the Encore framework with Pub/Sub topics for fan-out.", Kind: "fact"}},
	{"backup", StoreArgs{Text: "Nightly database backups run at 02:00 and are kept for fourteen days.", Kind: "fact"}},
	{"oncall", StoreArgs{Text: "Dana owns the payments migration and is the first escalation contact for it.", Kind: "fact"}},
	{"unicode", StoreArgs{Text: "Zażółć gęślą jaźń: the Polish test string used to verify UTF-8 handling end to end.", Kind: "reference"}},
	{"long", StoreArgs{Text: strings.Repeat("The retry policy for service alpha uses exponential backoff with jitter and a cap of five seconds. ", 30) + "FINAL: the alpha circuit breaker opens after seven consecutive failures."}},
	{"opposite", StoreArgs{Text: "The user prefers spaces over tabs for indentation in Python code.", Kind: "preference"}},
	{"cache", StoreArgs{Text: "Cache invalidation on the catalogue API uses a five minute TTL plus explicit purge on write.", Kind: "decision"}},
}

type evalQuery struct {
	q    string
	want string // corpus key; empty means no memory should match
	also string // second key that must also surface (multi-answer query)
}

var evalQueries = []evalQuery{
	{"what indentation style does the user like in Go", "indent", ""},
	{"which database did we pick for invoicing and why", "db", ""},
	{"how do I roll out a change to the cluster", "deploy", ""},
	{"git push fails with agent refused operation", "ssh", ""},
	{"where do the virtual machines run", "proxmox", ""},
	{"rules for writing a commit message", "commit", ""},
	{"should I push right after fixing", "push", ""},
	{"is there an existing cache I can use", "redis", ""},
	{"what routes external traffic into kubernetes", "ingress", ""},
	{"what is the address of the vector search server", "port", ""},
	{"when is the daily team meeting", "tz", ""},
	{"how do I trigger a major version bump", "semver", ""},
	{"which spelling variant to use in docs", "lang", ""},
	{"testing conventions for Go packages", "test", ""},
	{"timeout command not found on mac", "sandbox", ""},
	{"what UI stack do we use", "vue", ""},
	{"where to keep api keys", "secrets", ""},
	{"which framework does the notifications service use", "encore", ""},
	{"how long are database backups retained", "backup", ""},
	{"who do I contact about the payments migration", "oncall", ""},
	{"polish diacritics test", "unicode", ""},
	{"when does the alpha circuit breaker open", "long", ""},
	{"what indentation style does the user like in Python", "opposite", ""},
	{"how does the catalogue cache expire", "cache", ""},
	{"retry backoff jitter and cache TTL purge", "long", "cache"},
	{"tabs versus spaces indentation preference", "indent", "opposite"},
	{"postgres billing decision and shared redis cache", "db", "redis"},
	{"retry policy exponential backoff jitter service alpha", "long", ""},
	{"favourite pizza topping", "", ""},
	{"weather forecast for tomorrow in Lisbon", "", ""},
	{"quantum chromodynamics lecture notes", "", ""},
	{"how to bake sourdough bread", "", ""},
}

type evalConfig struct {
	name string
	opts queryOpts
}

func TestEvalRetrieval(t *testing.T) {
	if os.Getenv("GRAPHANN_EVAL") == "" {
		t.Skip("set GRAPHANN_EVAL=1 to run the live retrieval eval")
	}
	ctx := context.Background()
	sdk, err := graphann.NewClient(graphann.WithBaseURL(envOr("GRAPHANN_URL", defaultGraphANNURL)), graphann.WithRetryPolicy(evalRetry()))
	if err != nil {
		t.Fatal(err)
	}
	stamp := time.Now().UnixNano()
	slug := fmt.Sprintf("%s%d", evalTenantPrefix, stamp)
	m := NewMemory(sdk, slug, "corpus")
	if err := m.Ensure(ctx); err != nil {
		t.Fatalf("%v (tenant %q may exist and needs a manual check)", err, slug)
	}
	deleteTenantOnCleanup(t, sdk, slug, m.TenantID, evalTenantPrefix)

	docKey := map[int]string{}
	for _, e := range evalCorpus {
		res, err := m.Store(ctx, e.args)
		if err != nil || res.Duplicate != nil {
			t.Fatalf("store %s: dup=%v err=%v", e.key, res.Duplicate, err)
		}
	}
	// Map doc ids to keys by store order: ids are issued sequentially.
	for i, e := range evalCorpus {
		docKey[i] = e.key
	}

	configs := []evalConfig{
		{"DEFAULT (tools)", defaultRecallConfig().opts()},
		{"baseline raw dense", queryOpts{}},
		{"collapse", queryOpts{Collapse: true}},
		{"collapse+hybrid", queryOpts{Collapse: true, Hybrid: true}},
		{"hybrid", queryOpts{Hybrid: true}},
	}
	for _, floor := range []float64{0.25, 0.3, 0.35, 0.4, 0.45, 0.5, 0.55, 0.6, 0.65, 0.7, 0.75, 0.8, 0.9} {
		configs = append(configs, evalConfig{fmt.Sprintf("collapse floor=%.2f", floor), queryOpts{Collapse: true, MinScore: floor}})
	}
	for _, floor := range []float64{0.70, 0.72, 0.74, 0.76, 0.77, 0.78, 0.79, 0.80, 0.82} {
		configs = append(configs, evalConfig{fmt.Sprintf("recall floor=%.2f", floor), queryOpts{Collapse: true, MinScore: floor, SkipReplaced: true}})
	}
	for _, c := range configs {
		mrr, r1, junk, multi, distinct, missed := scoreConfig(t, ctx, m, docKey, c.opts)
		fmt.Printf("EVAL %-24s MRR@5=%.4f R@1=%.3f junk=%.2f multi@5=%.3f distinct=%.3f missed=%v\n", c.name, mrr, r1, junk, multi, distinct, missed)
	}
}

func scoreConfig(t *testing.T, ctx context.Context, m *Memory, docKey map[int]string, o queryOpts) (mrr, r1, junk, multi, distinct float64, missed []string) {
	t.Helper()
	pos, neg, junkQ, multiN := 0, 0, 0, 0
	for _, q := range evalQueries {
		hits, err := m.Query(ctx, q.q, 5, o)
		if err != nil {
			t.Fatalf("query %q: %v", q.q, err)
		}
		if q.also != "" {
			multiN++
			got := map[string]bool{}
			for _, h := range hits {
				got[docKey[h.DocID]] = true
			}
			if got[q.want] {
				multi += 0.5
			}
			if got[q.also] {
				multi += 0.5
			}
			continue
		}
		if q.want == "" {
			neg++
			if len(hits) > 0 {
				junkQ++
			}
			continue
		}
		pos++
		seen := map[int]bool{}
		for _, h := range hits {
			seen[h.DocID] = true
		}
		if len(hits) > 0 {
			distinct += float64(len(seen)) / float64(len(hits))
		}
		found := false
		for rank, h := range hits {
			if h.HasDoc && docKey[h.DocID] == q.want {
				mrr += 1 / float64(rank+1)
				if rank == 0 {
					r1++
				}
				found = true
				break
			}
		}
		if !found {
			missed = append(missed, q.want)
		}
	}
	return mrr / float64(pos), r1 / float64(pos), float64(junkQ) / float64(neg), multi / float64(multiN), distinct / float64(pos), missed
}

func evalRetry() graphann.RetryPolicy {
	p := graphann.DefaultRetryPolicy()
	p.MaxAttempts = 8
	p.MaxBackoff = 5 * time.Second
	return p
}

// Evaluation set v2. Runs only with GRAPHANN_EVALSET=1. It measures; it never tunes.

const (
	evalSetEnv         = "GRAPHANN_EVALSET"
	evalSetPartEnv     = "GRAPHANN_EVALSET_PART"
	evalSetStoreEnv    = "GRAPHANN_EVALSET_STORE"
	evalSetReplaceEnv  = "GRAPHANN_EVALSET_REPLACE"
	evalSetSharedEnv   = "GRAPHANN_EVALSET_SHARED"
	sharedKeyPrefix    = "shared:"
	storePrefix        = "prefix"
	storeMetadata      = "metadata"
	partAll            = "all"
	evalSetK           = 5
	evalSetTimeout     = 10 * time.Minute
	evalSetIndexPrefix = "evalset-"
	// idCheckLen is how many leading characters of a memory the id mapping check compares.
	idCheckLen = 40
	// The dense floors are the candidates of the next ticket. The rerank scale is roughly
	// -10 to 10, so it gets its own grid.
	denseFloorLow, denseFloorHigh, denseFloorStep    = 0.30, 0.95, 0.05
	rerankFloorLow, rerankFloorHigh, rerankFloorStep = -6.0, 6.0, 1.0
)

var (
	evalSetClasses = []string{classParaphrase, classSuperseded, classContradicted, classMultiAnswer, classNoAnswer, classCrossProject}
	evalSetSubs    = []string{subNoAnswerDomain, subNoAnswerShort, subNoAnswerUnrelat}
)

// setHit is a search hit with the optional rerank score.
type setHit struct {
	Hit
	rerank    float64
	hasRerank bool
}

// setOutcome is what one query returned, reduced to memory keys and scores.
type setOutcome struct {
	keys      []string
	scores    []hitScore
	top       float64
	rerank    float64
	hasRerank bool
}

// hitScore is the dense and rerank score of one returned result.
type hitScore struct {
	dense, rerank float64
	hasRerank     bool
}

// setConfig is a named retrieval configuration. required configurations fail the test.
type setConfig struct {
	run      func(ctx context.Context, m *Memory, text string) ([]setHit, error)
	id, name string
	required bool
}

func plainHits(hits []Hit) []setHit {
	out := make([]setHit, len(hits))
	for i, h := range hits {
		out[i] = setHit{Hit: h, rerank: h.Rerank, hasRerank: h.HasRerank}
	}
	return out
}

// requestRun builds the request inside the test because queryOpts cannot express rerank or
// the server-side min_score. It uses the same oversample and per-document grouping as Query.
func requestRun(mut func(*graphann.SearchRequest)) func(context.Context, *Memory, string) ([]setHit, error) {
	return requestRunN(mut, evalSetK)
}

// requestRunN is requestRun that keeps up to n results.
func requestRunN(mut func(*graphann.SearchRequest), n int) func(context.Context, *Memory, string) ([]setHit, error) {
	return func(ctx context.Context, m *Memory, text string) ([]setHit, error) {
		req := graphann.SearchRequest{Query: text, K: min(evalSetK*oversample, maxFetchK), GroupBy: graphann.SearchGroupByDocument, MaxPerDoc: 1}
		mut(&req)
		resp, err := m.Client.Search(ctx, m.TenantID, m.IndexID, req)
		if err != nil {
			return nil, err
		}
		if resp == nil {
			return nil, nil
		}
		seen := map[int]bool{}
		var hits []setHit
		for _, r := range resp.Results {
			h := setHit{Hit: toHit(r)}
			if r.RerankScore != nil {
				h.rerank, h.hasRerank = float64(*r.RerankScore), true
			}
			if h.HasDoc {
				if seen[h.DocID] {
					continue
				}
				seen[h.DocID] = true
			}
			hits = append(hits, h)
		}
		return hits[:min(len(hits), n)], nil
	}
}

func evalSetConfigs() []setConfig {
	floor := float32(recallMinScore)
	return []setConfig{
		{id: "default-tools", name: "DEFAULT (tools)", required: true, run: func(ctx context.Context, m *Memory, text string) ([]setHit, error) {
			hits, err := m.Query(ctx, text, evalSetK, defaultQueryOpts)
			return plainHits(hits), err
		}},
		{id: "recall", name: "RECALL (tools)", required: true, run: func(ctx context.Context, m *Memory, text string) ([]setHit, error) {
			hits, _, err := m.QueryAcross(ctx, text, evalSetK, defaultRecallConfig().opts())
			return plainHits(hits), err
		}},
		{id: "dense-nofloor", name: "dense, no floor", required: true, run: func(ctx context.Context, m *Memory, text string) ([]setHit, error) {
			hits, err := m.Query(ctx, text, evalSetK, queryOpts{})
			return plainHits(hits), err
		}},
		{id: "rerank", name: "rerank, no floor", run: requestRun(func(r *graphann.SearchRequest) { r.Rerank = true })},
		{id: "server-min-score", name: fmt.Sprintf("server min_score %.2f", recallMinScore), run: requestRun(func(r *graphann.SearchRequest) {
			r.MinScore, r.MinScoreOn = &floor, graphann.MinScoreOnScore
		})},
	}
}

func toOutcome(hits []setHit, keyOf map[int]string) setOutcome {
	var o setOutcome
	for _, h := range hits {
		key := "unmapped"
		if h.HasDoc {
			if k, ok := keyOf[h.DocID]; ok {
				key = k
			}
		}
		o.keys = append(o.keys, key)
		o.scores = append(o.scores, hitScore{dense: h.Score, rerank: h.rerank, hasRerank: h.hasRerank})
	}
	if len(hits) > 0 {
		o.top, o.rerank, o.hasRerank = hits[0].Score, hits[0].rerank, hits[0].hasRerank
	}
	return o
}

func queriesForPart(part string) []setQuery {
	var out []setQuery
	for _, q := range evalSetQueries {
		if part == partAll || q.part == part {
			out = append(out, q)
		}
	}
	return out
}

// reportParts lists the parts a run prints. "all" prints dev and holdout apart, then both.
func reportParts(part string) []string {
	if part == partAll {
		return []string{partDev, partHoldout, partAll}
	}
	return []string{part}
}

func rankOf(keys []string, key string) int {
	for i, k := range keys {
		if k == key {
			return i + 1
		}
	}
	return 0
}

// groupScore holds the metrics of a group of queries. A metric is valid only when the
// group has queries it applies to (the n* fields).
type groupScore struct {
	mrr, recall, junk                     float64
	newerFirst, olderReturned, olderAbove float64
	n, nAnswered, nEmpty, nSuperseded     int
}

func scoreGroup(qs []setQuery, outs []setOutcome) groupScore {
	g := groupScore{n: len(qs)}
	var junk, newerFirst, olderReturned, olderAbove int
	for i, q := range qs {
		keys := outs[i].keys
		if len(q.want) == 0 {
			g.nEmpty++
			if len(keys) > 0 {
				junk++
			}
			continue
		}
		g.nAnswered++
		first, found := 0, 0
		for _, w := range q.want {
			if r := rankOf(keys, w); r > 0 {
				found++
				if first == 0 || r < first {
					first = r
				}
			}
		}
		if first > 0 {
			g.mrr += 1 / float64(first)
		}
		g.recall += float64(found) / float64(len(q.want))
		if q.older == "" {
			continue
		}
		g.nSuperseded++
		newer, older := rankOf(keys, q.want[0]), rankOf(keys, q.older)
		if newer == 1 {
			newerFirst++
		}
		if older > 0 {
			olderReturned++
			if newer == 0 || older < newer {
				olderAbove++
			}
		}
	}
	g.mrr, g.recall = ratio(g.mrr, g.nAnswered), ratio(g.recall, g.nAnswered)
	g.junk = ratio(float64(junk), g.nEmpty)
	g.newerFirst = ratio(float64(newerFirst), g.nSuperseded)
	g.olderReturned = ratio(float64(olderReturned), g.nSuperseded)
	g.olderAbove = ratio(float64(olderAbove), g.nSuperseded)
	return g
}

func ratio(sum float64, n int) float64 {
	if n == 0 {
		return 0
	}
	return sum / float64(n)
}

func (g groupScore) fields() string {
	parts := []string{fmt.Sprintf("n=%d", g.n)}
	if g.nAnswered > 0 {
		parts = append(parts, fmt.Sprintf("mrr5=%.3f recall5=%.3f", g.mrr, g.recall))
	}
	if g.nEmpty > 0 {
		parts = append(parts, fmt.Sprintf("junk=%.3f", g.junk))
	}
	if g.nSuperseded > 0 {
		parts = append(parts, fmt.Sprintf("newer_first=%.3f older_returned=%.3f older_above_newer=%.3f", g.newerFirst, g.olderReturned, g.olderAbove))
	}
	return strings.Join(parts, " ")
}

type labelled struct {
	label string
	qs    []setQuery
	outs  []setOutcome
}

// groupsOf splits queries by class, then the no-answer sub-kinds, then all of them.
func groupsOf(qs []setQuery, outs []setOutcome) []labelled {
	var gs []labelled
	add := func(label string, match func(setQuery) bool) {
		g := labelled{label: label}
		for i, q := range qs {
			if match(q) {
				g.qs, g.outs = append(g.qs, q), append(g.outs, outs[i])
			}
		}
		if len(g.qs) > 0 {
			gs = append(gs, g)
		}
	}
	for _, c := range evalSetClasses {
		add(c, func(q setQuery) bool { return q.class == c })
		if c != classNoAnswer {
			continue
		}
		for _, s := range evalSetSubs {
			add(c+":"+s, func(q setQuery) bool { return q.class == c && q.sub == s })
		}
	}
	add("overall", func(setQuery) bool { return true })
	return gs
}

func scoreLines(part, cfg string, qs []setQuery, outs []setOutcome) []string {
	var lines []string
	for _, g := range groupsOf(qs, outs) {
		lines = append(lines, fmt.Sprintf("EVALSET %s %s %s %s", part, cfg, g.label, scoreGroup(g.qs, g.outs).fields()))
	}
	return lines
}

// gapPoint is the top score of one query. empty marks a query that has no answer.
type gapPoint struct {
	top   float64
	empty bool
}

type gapRow struct {
	floor         float64
	emptyAbove    int
	answeredBelow int
}

type gapSummary struct {
	rows                  []gapRow
	maxEmpty, minAnswered float64
	nEmpty, nAnswered     int
}

// summariseGap counts, for each floor, the queries on the wrong side of it. The server keeps
// a result with score >= floor.
func summariseGap(pts []gapPoint, floors []float64) gapSummary {
	g := gapSummary{maxEmpty: math.Inf(-1), minAnswered: math.Inf(1)}
	for _, p := range pts {
		if p.empty {
			g.nEmpty++
			g.maxEmpty = math.Max(g.maxEmpty, p.top)
		} else {
			g.nAnswered++
			g.minAnswered = math.Min(g.minAnswered, p.top)
		}
	}
	for _, f := range floors {
		row := gapRow{floor: f}
		for _, p := range pts {
			switch {
			case p.empty && p.top >= f:
				row.emptyAbove++
			case !p.empty && p.top < f:
				row.answeredBelow++
			}
		}
		g.rows = append(g.rows, row)
	}
	return g
}

// separates reports whether any single floor keeps every answered query and drops every
// empty one.
func (g gapSummary) separates() bool {
	return g.nEmpty > 0 && g.nAnswered > 0 && g.maxEmpty < g.minAnswered
}

func floorGrid(lo, hi, step float64) []float64 {
	n := int(math.Round((hi - lo) / step))
	out := make([]float64, 0, n+1)
	for i := 0; i <= n; i++ {
		out = append(out, math.Round((lo+step*float64(i))*1000)/1000)
	}
	return out
}

// gapPoints collects the top score of each query. With useRerank it takes the rerank score
// and counts the queries that carry none in missing.
func gapPoints(qs []setQuery, outs []setOutcome, useRerank bool) (pts []gapPoint, missing int) {
	for i, q := range qs {
		o := outs[i]
		switch {
		case len(o.keys) == 0:
			missing++
		case useRerank && !o.hasRerank:
			missing++
		case useRerank:
			pts = append(pts, gapPoint{top: o.rerank, empty: len(q.want) == 0})
		default:
			pts = append(pts, gapPoint{top: o.top, empty: len(q.want) == 0})
		}
	}
	return pts, missing
}

func gapLines(part, cfg, label string, qs []setQuery, outs []setOutcome, useRerank bool, floors []float64) []string {
	var lines []string
	for i, q := range qs {
		o := outs[i]
		score := fmt.Sprintf("top=%.4f", o.top)
		if useRerank {
			score = "rerank=none"
			if o.hasRerank {
				score = fmt.Sprintf("rerank=%.4f", o.rerank)
			}
			score += fmt.Sprintf(" top=%.4f", o.top)
		}
		lines = append(lines, fmt.Sprintf("EVALSET %s %s %s-query id=%s class=%s project=%s %s text=%q", part, cfg, label, q.id, q.class, q.project, score, q.text))
	}
	for _, g := range groupsOf(qs, outs) {
		pts, _ := gapPoints(g.qs, g.outs, useRerank)
		if len(pts) == 0 {
			continue
		}
		lo, hi := math.Inf(1), math.Inf(-1)
		for _, p := range pts {
			lo, hi = math.Min(lo, p.top), math.Max(hi, p.top)
		}
		lines = append(lines, fmt.Sprintf("EVALSET %s %s %s-group group=%s n=%d min=%.4f max=%.4f", part, cfg, label, g.label, len(pts), lo, hi))
	}
	pts, missing := gapPoints(qs, outs, useRerank)
	sum := summariseGap(pts, floors)
	lines = append(lines, fmt.Sprintf("EVALSET %s %s %s-summary empty_n=%d empty_max=%.4f answered_n=%d answered_min=%.4f missing=%d separates_any_floor=%t",
		part, cfg, label, sum.nEmpty, sum.maxEmpty, sum.nAnswered, sum.minAnswered, missing, sum.separates()))
	for _, r := range sum.rows {
		lines = append(lines, fmt.Sprintf("EVALSET %s %s %s-floor floor=%.2f empty_above=%d/%d answered_below=%d/%d", part, cfg, label, r.floor, r.emptyAbove, sum.nEmpty, r.answeredBelow, sum.nAnswered))
	}
	return lines
}

type summaryRow struct {
	part, config string
	overall      groupScore
	noAnswer     groupScore
	cross        groupScore
}

func summaryTable(rows []summaryRow) string {
	var b strings.Builder
	w := tabwriter.NewWriter(&b, 0, 0, 2, ' ', 0)
	row := func(format string, a ...any) { _, _ = fmt.Fprintf(w, format, a...) } // a strings.Builder never fails
	row("part\tconfig\tMRR@5\tR@5\tjunk(no-answer)\tjunk(cross)\tnewer-first\told-returned\n")
	for _, r := range rows {
		row("%s\t%s\t%.3f\t%.3f\t%.3f\t%.3f\t%.3f\t%.3f\n", r.part, r.config, r.overall.mrr, r.overall.recall, r.noAnswer.junk, r.cross.junk, r.overall.newerFirst, r.overall.olderReturned)
	}
	_ = w.Flush() // a strings.Builder never fails
	return b.String()
}

// registerTenantCleanup deletes the tenant of this run. If the first Ensure failed halfway,
// it looks the tenant up by the id this run asked for.
func registerTenantCleanup(ctx context.Context, t *testing.T, sdk *graphann.Client, slug string, m *Memory) {
	t.Helper()
	id := m.TenantID
	if id == "" {
		tn, err := sdk.GetTenant(ctx, serverTenantPrefix+slug)
		if err != nil || tn == nil || tn.ID == "" {
			t.Logf("no tenant %q found to clean up (lookup: %v)", slug, err)
			return
		}
		id = tn.ID
	}
	deleteTenantOnCleanup(t, sdk, slug, id, evalTenantPrefix)
}

// evalStoreMetadata maps the value of GRAPHANN_EVALSET_STORE to the write format of the corpus.
func evalStoreMetadata(v string) (bool, error) {
	switch v {
	case "", storePrefix:
		return false, nil
	case storeMetadata:
		return true, nil
	}
	return false, fmt.Errorf("%s=%q: want %s or %s", evalSetStoreEnv, v, storePrefix, storeMetadata)
}

// evalReplace maps the value of GRAPHANN_EVALSET_REPLACE to the switch that stores the newer
// memory of each superseded pair with replaces.
func evalReplace(v string) (bool, error) {
	switch v {
	case "", "0":
		return false, nil
	case "1":
		return true, nil
	}
	return false, fmt.Errorf("%s=%q: want 0 or 1", evalSetReplaceEnv, v)
}

// evalShared maps the value of GRAPHANN_EVALSET_SHARED to the switch that stores the shared set.
func evalShared(v string) (bool, error) {
	switch v {
	case "", "0":
		return false, nil
	case "1":
		return true, nil
	}
	return false, fmt.Errorf("%s=%q: want 0 or 1", evalSetSharedEnv, v)
}

// scopedOutcome is toOutcome for results that can come from the shared index. A document id is per
// index, so a shared hit takes its key from sharedKeyOf and carries the shared prefix.
func scopedOutcome(hits []setHit, keyOf, sharedKeyOf map[int]string) setOutcome {
	var project []setHit
	for _, h := range hits {
		if h.Scope != scopeShared {
			project = append(project, h)
		}
	}
	o := toOutcome(hits, keyOf)
	if len(project) == len(hits) {
		return o
	}
	for i, h := range hits {
		if h.Scope == scopeShared {
			key := "unmapped"
			if k, ok := sharedKeyOf[h.DocID]; ok && h.HasDoc {
				key = k
			}
			o.keys[i] = sharedKeyPrefix + key
		}
	}
	return o
}

// rankStats returns recall@n and MRR@n of the queries over their outcomes.
func rankStats(qs []setQuery, outs []setOutcome, n int) (recall, mrr float64) {
	if len(qs) == 0 {
		return 0, 0
	}
	for i, q := range qs {
		best := 0
		for _, w := range q.want {
			if r := rankOf(outs[i].keys, w); r > 0 && r <= n && (best == 0 || r < best) {
				best = r
			}
		}
		if best > 0 {
			recall++
			mrr += 1 / float64(best)
		}
	}
	return recall / float64(len(qs)), mrr / float64(len(qs))
}

// docIDOf returns the document id of the memory with this text. The ids of retired records change,
// so they are read from the index instead of counted.
func docIDOf(ctx context.Context, m *Memory, text string) (int, error) {
	hits, err := m.Query(ctx, text, 1, queryOpts{Collapse: true})
	if err != nil || len(hits) == 0 || !hits[0].HasDoc {
		return 0, fmt.Errorf("no document found for the memory text (err %v)", err)
	}
	doc, err := m.Get(ctx, hits[0].DocID)
	if err != nil || !strings.Contains(doc.Text, text[:min(len(text), idCheckLen)]) {
		return 0, fmt.Errorf("document %d does not hold the memory (err %v)", hits[0].DocID, err)
	}
	return hits[0].DocID, nil
}

// markerLine reports how many retired memories show the replaced marker on a search hit.
func markerLine(ctx context.Context, part, format string, mems map[string]*Memory, retired []setMemory) (string, error) {
	seen := 0
	for _, sm := range retired {
		hits, err := mems[sm.project].Query(ctx, sm.args.Text, 1, queryOpts{Collapse: true})
		if err != nil {
			return "", fmt.Errorf("marker query %s: %w", sm.key, err)
		}
		if len(hits) == 1 && hits[0].Replaced != nil {
			seen++
		}
	}
	return fmt.Sprintf("EVALSET %s store=%s replaced-marker-on-hit retired=%d seen=%d", part, format, len(retired), seen), nil
}

// pairLines prints the dense and rerank score of every result of the unfloored rerank search, so
// a floor can be tried offline against the same scores.
func pairLines(part string, qs []setQuery, outs []setOutcome) []string {
	var lines []string
	for i, q := range qs {
		for j, k := range outs[i].keys {
			sc := outs[i].scores[j]
			rr := "none"
			if sc.hasRerank {
				rr = fmt.Sprintf("%.4f", sc.rerank)
			}
			lines = append(lines, fmt.Sprintf("EVALSET %s pair query=%s class=%s want=%s key=%s dense=%.4f rerank=%s", part, q.id, q.class, strings.Join(q.want, "+"), k, sc.dense, rr))
		}
	}
	return lines
}

// storeSharedSet stores the shared set in the shared index and returns fresh Memory values for the
// projects, as a restart gives them: a running process learns of a new shared index at its next
// start. keyOf maps the shared document ids, which are numbered in store order, to memory keys.
func storeSharedSet(ctx context.Context, sdk *graphann.Client, slug string, metadataMode bool, mems map[string]*Memory, keyOf map[int]string) (map[string]*Memory, error) {
	target, err := mems[projectPay].forScope(ctx, scopeShared, true)
	if err != nil {
		return nil, fmt.Errorf("create shared index: %w", err)
	}
	for i, sm := range evalSharedMemories {
		res, err := target.Store(ctx, sm.args)
		if err != nil || res.Duplicate != nil {
			return nil, fmt.Errorf("store %s: duplicate=%v err=%v", sm.key, res.Duplicate != nil, err)
		}
		keyOf[i] = sm.key
	}
	fresh := map[string]*Memory{}
	for _, p := range []string{projectPay, projectApp} {
		m := NewMemory(sdk, slug, evalSetIndexPrefix+p).WithMetadataMode(metadataMode)
		if err := m.Ensure(ctx); err != nil {
			return nil, fmt.Errorf("restart %s: %w", p, err)
		}
		if m.sharedMemory() == nil {
			return nil, fmt.Errorf("restart %s: the shared index was not found", p)
		}
		fresh[p] = m
	}
	return fresh, nil
}

// sharedQueryLines asks each shared query from each project with recall and reports recall@5 and
// MRR@5 per project.
func sharedQueryLines(ctx context.Context, part string, mems map[string]*Memory, sharedKeyOf map[int]string) ([]string, error) {
	var lines []string
	for _, p := range []string{projectPay, projectApp} {
		outs := make([]setOutcome, len(evalSharedQueries))
		for i, q := range evalSharedQueries {
			hits, _, err := mems[p].QueryAcross(ctx, q.text, evalSetK, defaultRecallConfig().opts())
			if err != nil {
				return nil, fmt.Errorf("shared query %q from %s: %w", q.text, p, err)
			}
			outs[i] = scopedOutcome(plainHits(hits), nil, sharedKeyOf)
			lines = append(lines, fmt.Sprintf("EVALSET %s shared-query project=%s want=%s results=%s", part, p, q.want[0], strings.Join(outs[i].keys, ",")))
		}
		recall, mrr := rankStats(sharedWant(evalSharedQueries), outs, evalSetK)
		lines = append(lines, fmt.Sprintf("EVALSET %s shared-queries project=%s n=%d recall5=%.4f mrr5=%.4f", part, p, len(outs), recall, mrr))
	}
	return lines, nil
}

// sharedWant returns the queries with the shared prefix on their expected keys.
func sharedWant(qs []setQuery) []setQuery {
	out := make([]setQuery, len(qs))
	for i, q := range qs {
		out[i] = q
		out[i].want = []string{sharedKeyPrefix + q.want[0]}
	}
	return out
}

// sharedNoiseLines counts the shared results that the recall of the project queries returned.
func sharedNoiseLines(part string, qs []setQuery, outs []setOutcome) []string {
	results, shared, withShared := 0, 0, 0
	for i := range qs {
		n := 0
		for _, k := range outs[i].keys {
			results++
			if strings.HasPrefix(k, sharedKeyPrefix) {
				n++
			}
		}
		shared += n
		if n > 0 {
			withShared++
		}
	}
	return []string{fmt.Sprintf("EVALSET %s shared-noise queries=%d results=%d shared_results=%d queries_with_shared=%d", part, len(qs), results, shared, withShared)}
}

// scoreStats returns the count, minimum, mean and maximum of xs.
func scoreStats(xs []float64) (n int, lo, mean, hi float64) {
	if len(xs) == 0 {
		return 0, 0, 0, 0
	}
	lo, hi = math.Inf(1), math.Inf(-1)
	var sum float64
	for _, x := range xs {
		lo, hi, sum = math.Min(lo, x), math.Max(hi, x), sum+x
	}
	return len(xs), lo, sum / float64(len(xs)), hi
}

// exactDuplicateLine prints the dense score of each memory when its own text is the query.
func exactDuplicateLine(ctx context.Context, part, format string, mems map[string]*Memory, keyOf map[string]map[int]string) (string, error) {
	var scores []float64
	for _, sm := range evalSetMemories {
		hits, err := mems[sm.project].Query(ctx, sm.args.Text, 1, queryOpts{})
		if err != nil {
			return "", fmt.Errorf("exact duplicate query %s: %w", sm.key, err)
		}
		if len(hits) == 1 && hits[0].HasDoc && keyOf[sm.project][hits[0].DocID] == sm.key {
			scores = append(scores, hits[0].Score)
		}
	}
	n, lo, mean, hi := scoreStats(scores)
	return fmt.Sprintf("EVALSET %s store=%s exact-duplicate n=%d of=%d min=%.4f mean=%.4f max=%.4f", part, format, n, len(evalSetMemories), lo, mean, hi), nil
}

func TestEvalSet(t *testing.T) {
	if os.Getenv(evalSetEnv) == "" {
		t.Skip("set GRAPHANN_EVALSET=1 to run the live evaluation set")
	}
	part := envOr(evalSetPartEnv, partDev)
	if part != partDev && part != partHoldout2 {
		t.Fatalf("%s=%q: want %s or %s (the first holdout part is used up)", evalSetPartEnv, part, partDev, partHoldout2)
	}
	format := envOr(evalSetStoreEnv, storePrefix)
	metadataMode, err := evalStoreMetadata(format)
	if err != nil {
		t.Fatal(err)
	}
	replace, err := evalReplace(os.Getenv(evalSetReplaceEnv))
	if err != nil {
		t.Fatal(err)
	}
	shared, err := evalShared(os.Getenv(evalSetSharedEnv))
	if err != nil {
		t.Fatal(err)
	}
	qs := queriesForPart(part)
	ctx, cancel := context.WithTimeout(context.Background(), evalSetTimeout)
	t.Cleanup(cancel)

	sdk, err := graphann.NewClient(graphann.WithBaseURL(envOr("GRAPHANN_URL", defaultGraphANNURL)), graphann.WithRetryPolicy(evalRetry()))
	if err != nil {
		t.Fatal(err)
	}
	slug := fmt.Sprintf("%s%d", evalTenantPrefix, time.Now().UnixNano())
	mems := map[string]*Memory{
		projectPay: NewMemory(sdk, slug, evalSetIndexPrefix+projectPay).WithMetadataMode(metadataMode),
		projectApp: NewMemory(sdk, slug, evalSetIndexPrefix+projectApp).WithMetadataMode(metadataMode),
	}
	err = mems[projectPay].Ensure(ctx)
	registerTenantCleanup(ctx, t, sdk, slug, mems[projectPay])
	if err != nil {
		t.Fatalf("ensure %s: %v (tenant %q may exist)", projectPay, err, slug)
	}
	if err := mems[projectApp].Ensure(ctx); err != nil {
		t.Fatalf("ensure %s: %v", projectApp, err)
	}

	// Document ids are issued in store order per index; the Get check below proves the mapping.
	keyOf := map[string]map[int]string{projectPay: {}, projectApp: {}}
	sharedKeyOf := map[int]string{}
	// With replace on, a retire gives the older memory a new document id, so the ids are read back.
	pairs := supersededPairs()
	byKey := map[string]setMemory{}
	for _, sm := range evalSetMemories {
		byKey[sm.key] = sm
	}
	var retired []setMemory
	for _, sm := range evalSetMemories {
		args := sm.args
		if older, ok := pairs[sm.key]; ok && replace {
			id, err := docIDOf(ctx, mems[sm.project], byKey[older].args.Text)
			if err != nil {
				t.Fatalf("find %s to replace: %v", older, err)
			}
			args.Replaces = &id
			retired = append(retired, byKey[older])
		}
		res, err := mems[sm.project].Store(ctx, args)
		if err != nil || res.Duplicate != nil {
			t.Fatalf("store %s: duplicate=%v err=%v", sm.key, res.Duplicate != nil, err)
		}
		keyOf[sm.project][len(keyOf[sm.project])] = sm.key
	}
	if replace {
		keyOf = map[string]map[int]string{projectPay: {}, projectApp: {}}
		for _, sm := range evalSetMemories {
			id, err := docIDOf(ctx, mems[sm.project], sm.args.Text)
			if err != nil {
				t.Fatalf("find %s: %v", sm.key, err)
			}
			keyOf[sm.project][id] = sm.key
		}
	}
	for _, sm := range evalSetMemories {
		for id, key := range keyOf[sm.project] {
			if key != sm.key {
				continue
			}
			doc, err := mems[sm.project].Get(ctx, id)
			if err != nil || !strings.Contains(doc.Text, sm.args.Text[:min(len(sm.args.Text), idCheckLen)]) {
				t.Fatalf("document id %d of %s does not hold memory %s (err %v)", id, sm.project, sm.key, err)
			}
		}
	}

	if shared {
		var err error
		if mems, err = storeSharedSet(ctx, sdk, slug, metadataMode, mems, sharedKeyOf); err != nil {
			t.Fatal(err)
		}
		lines, err := sharedQueryLines(ctx, part, mems, sharedKeyOf)
		if err != nil {
			t.Fatal(err)
		}
		printLines(lines)
	}
	fmt.Printf("EVALSET %s store-format %s replace=%t shared=%t\n", part, format, replace, shared)
	if replace {
		line, err := markerLine(ctx, part, format, mems, retired)
		if err != nil {
			t.Fatal(err)
		}
		fmt.Println(line)
	}
	dupLine, err := exactDuplicateLine(ctx, part, format, mems, keyOf)
	if err != nil {
		t.Fatal(err)
	}
	fmt.Println(dupLine)

	configs := evalSetConfigs()
	outcomes := map[string][]setOutcome{}
	latency := map[string][]time.Duration{}
	var ran []setConfig
	for _, c := range configs {
		outs := make([]setOutcome, len(qs))
		failed := false
		for i, q := range qs {
			began := time.Now()
			hits, err := c.run(ctx, mems[q.project], q.text)
			latency[c.id] = append(latency[c.id], time.Since(began))
			if err != nil {
				if c.required {
					t.Fatalf("config %s query %s: %v", c.id, q.id, err)
				}
				fmt.Printf("EVALSET %s %s SKIPPED error=%q\n", part, c.id, err.Error())
				failed = true
				break
			}
			outs[i] = scopedOutcome(hits, keyOf[q.project], sharedKeyOf)
		}
		if !failed {
			outcomes[c.id] = outs
			ran = append(ran, c)
		}
	}

	var rows []summaryRow
	for _, p := range reportParts(part) {
		for _, c := range ran {
			pq, po := partSubset(p, qs, outcomes[c.id])
			for _, l := range scoreLines(p, c.id, pq, po) {
				fmt.Println(l)
			}
			gs := groupsOf(pq, po)
			row := summaryRow{part: p, config: c.name}
			for _, g := range gs {
				switch g.label {
				case "overall":
					row.overall = scoreGroup(g.qs, g.outs)
				case classNoAnswer:
					row.noAnswer = scoreGroup(g.qs, g.outs)
				case classCrossProject:
					row.cross = scoreGroup(g.qs, g.outs)
				}
			}
			rows = append(rows, row)
			switch c.id {
			case "dense-nofloor":
				printLines(gapLines(p, c.id, "gap", pq, po, false, floorGrid(denseFloorLow, denseFloorHigh, denseFloorStep)))
			case "rerank":
				printLines(gapLines(p, c.id, "gap-rerank", pq, po, true, floorGrid(rerankFloorLow, rerankFloorHigh, rerankFloorStep)))
			}
		}
	}
	fmt.Print("\n" + summaryTable(rows))
	for _, p := range reportParts(part) {
		pq, base := partSubset(p, qs, outcomes["default-tools"])
		_, rec := partSubset(p, qs, outcomes["recall"])
		m := recallMetrics(pq, base, rec)
		printLines(m.lines(p))
		for _, id := range []string{"recall"} {
			_, recQ := partSubset(p, qs, outcomes[id])
			printLines(recallQueryLines(p, id, pq, recQ))
		}
		// The thresholds were measured on the prefix format, so the metadata run only prints.
		if p == partDev && !metadataMode {
			m.check(t)
		}
	}
	wide := make([]setOutcome, len(qs))
	for i, q := range qs {
		hits, err := requestRunN(func(r *graphann.SearchRequest) { r.Rerank = true }, maxFetchK)(ctx, mems[q.project], q.text)
		if err != nil {
			t.Fatalf("wide search %s: %v", q.id, err)
		}
		wide[i] = scopedOutcome(hits, keyOf[q.project], sharedKeyOf)
	}
	for _, p := range reportParts(part) {
		pq, po := partSubset(p, qs, wide)
		printLines(pairLines(p, pq, po))
		_, bo := partSubset(p, qs, outcomes["default-tools"])
		for i, q := range pq {
			fmt.Printf("EVALSET %s base-keys query=%s keys=%s\n", p, q.id, strings.Join(bo[i].keys, ","))
		}
	}
	if shared {
		printLines(sharedNoiseLines(part, qs, outcomes["recall"]))
	}
	for _, c := range ran {
		fmt.Println(latencyLine(c.id, latency[c.id]))
	}
}

const (
	// recallMaxJunk is the highest dev junk of the three runs at the recall floor (0.833), rounded up to
	// the next 0.05: a regression guard, not a target. See experiments.md, "Recall floor margins".
	recallMaxJunk = 0.85
	// recallMaxLost is the number of answered dev queries that recall may lose; none were lost on 2026-12-14.
	recallMaxLost = 0
	msPerSecond   = 1000
)

// recallScore is the outcome of the recall configuration against the baseline on one part.
type recallScore struct {
	maxDense, maxRerank float64
	junk, mrr           float64
	lost, nPassing      int
}

// recallMetrics scores recall. lost counts answered queries for which the baseline returned an
// expected memory and recall returns none of the expected memories that the baseline returned.
func recallMetrics(qs []setQuery, base, rec []setOutcome) recallScore {
	s := recallScore{maxDense: math.Inf(-1), maxRerank: math.Inf(-1)}
	g := scoreGroup(qs, rec)
	s.junk, s.mrr = g.junk, g.mrr
	for i, q := range qs {
		if len(q.want) == 0 {
			if len(rec[i].keys) > 0 {
				s.nPassing++
				for _, sc := range rec[i].scores {
					s.maxDense = math.Max(s.maxDense, sc.dense)
					if sc.hasRerank {
						s.maxRerank = math.Max(s.maxRerank, sc.rerank)
					}
				}
			}
			continue
		}
		var kept []string
		for _, w := range q.want {
			if rankOf(base[i].keys, w) > 0 {
				kept = append(kept, w)
			}
		}
		if len(kept) == 0 {
			continue
		}
		found := false
		for _, w := range kept {
			found = found || rankOf(rec[i].keys, w) > 0
		}
		if !found {
			s.lost++
		}
	}
	return s
}

func (s recallScore) lines(part string) []string {
	return []string{
		fmt.Sprintf("EVALSET %s recall-metrics junk=%.4f lost=%d dev_mrr=%.4f", part, s.junk, s.lost, s.mrr),
		fmt.Sprintf("EVALSET %s recall-unanswered-pass n=%d max_dense=%.4f max_rerank=%.4f", part, s.nPassing, s.maxDense, s.maxRerank),
	}
}

// check fails the test when the recall thresholds no longer hold on the dev part.
func (s recallScore) check(t *testing.T) {
	t.Helper()
	if s.junk > recallMaxJunk {
		t.Errorf("recall junk = %.3f, want <= %.2f", s.junk, recallMaxJunk)
	}
	if s.lost > recallMaxLost {
		t.Errorf("recall lost %d answered queries, want at most %d", s.lost, recallMaxLost)
	}
}

// latencyLine prints the median and the maximum of one configuration.
func latencyLine(id string, ds []time.Duration) string {
	if len(ds) == 0 {
		return fmt.Sprintf("EVALSET latency %s n=0", id)
	}
	sorted := slices.Clone(ds)
	slices.Sort(sorted)
	med := sorted[len(sorted)/2]
	if len(sorted)%2 == 0 {
		med = (sorted[len(sorted)/2-1] + sorted[len(sorted)/2]) / 2
	}
	ms := func(d time.Duration) float64 { return d.Seconds() * msPerSecond }
	return fmt.Sprintf("EVALSET latency %s n=%d median_ms=%.1f max_ms=%.1f", id, len(ds), ms(med), ms(sorted[len(sorted)-1]))
}

// recallQueryLines prints the scores of the returned results of each recall query.
func recallQueryLines(part, cfg string, qs []setQuery, outs []setOutcome) []string {
	var lines []string
	for i, q := range qs {
		var parts []string
		for j, sc := range outs[i].scores {
			parts = append(parts, fmt.Sprintf("%s:%.4f/%.4f", outs[i].keys[j], sc.dense, sc.rerank))
		}
		lines = append(lines, fmt.Sprintf("EVALSET %s %s-query id=%s class=%s want=%s results=%s", part, cfg, q.id, q.class, strings.Join(q.want, "+"), strings.Join(parts, ",")))
	}
	return lines
}

func printLines(lines []string) {
	for _, l := range lines {
		fmt.Println(l)
	}
}

// partSubset keeps the queries of one reported part.
func partSubset(part string, qs []setQuery, outs []setOutcome) ([]setQuery, []setOutcome) {
	var pq []setQuery
	var po []setOutcome
	for i, q := range qs {
		if part == partAll || q.part == part {
			pq, po = append(pq, q), append(po, outs[i])
		}
	}
	return pq, po
}

func TestRecallMetrics(t *testing.T) {
	answered := setQuery{id: "a", want: []string{"k1"}}
	empty := setQuery{id: "e"}
	out := func(keys ...string) setOutcome {
		o := setOutcome{keys: keys}
		for range keys {
			o.scores = append(o.scores, hitScore{dense: 0.9})
		}
		return o
	}
	tests := []struct {
		name                   string
		qs                     []setQuery
		base, rec              []setOutcome
		wantJunk, wantMRR      float64
		wantLost, wantNPassing int
	}{
		{"recall keeps the answer and rejects the empty query", []setQuery{answered, empty}, []setOutcome{out("k1"), out("x")}, []setOutcome{out("k1"), out()}, 0, 1, 0, 0},
		{"recall loses an answer the baseline returned", []setQuery{answered}, []setOutcome{out("k1")}, []setOutcome{out()}, 0, 0, 1, 0},
		{"an answer the baseline missed is not lost", []setQuery{answered}, []setOutcome{out("x")}, []setOutcome{out()}, 0, 0, 0, 0},
		{"an empty query that returns a result is junk", []setQuery{empty}, []setOutcome{out("x")}, []setOutcome{out("x", "y")}, 1, 0, 0, 1},
		{"mrr uses the best rank", []setQuery{answered}, []setOutcome{out("k1")}, []setOutcome{out("x", "k1")}, 0, 0.5, 0, 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := recallMetrics(tc.qs, tc.base, tc.rec)
			if s.junk != tc.wantJunk || s.mrr != tc.wantMRR || s.lost != tc.wantLost || s.nPassing != tc.wantNPassing {
				t.Errorf("junk=%v mrr=%v lost=%d passing=%d, want %v %v %d %d", s.junk, s.mrr, s.lost, s.nPassing, tc.wantJunk, tc.wantMRR, tc.wantLost, tc.wantNPassing)
			}
		})
	}
}

func TestLatencyLine(t *testing.T) {
	ms := time.Millisecond
	tests := []struct {
		name, want string
		in         []time.Duration
	}{
		{"odd count", "EVALSET latency c n=3 median_ms=2.0 max_ms=3.0", []time.Duration{3 * ms, ms, 2 * ms}},
		{"even count averages the middle two", "EVALSET latency c n=4 median_ms=2.5 max_ms=10.0", []time.Duration{ms, 2 * ms, 3 * ms, 10 * ms}},
		{"empty", "EVALSET latency c n=0", nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := latencyLine("c", tc.in); got != tc.want {
				t.Errorf("line = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestEvalStoreFormat(t *testing.T) {
	tests := []struct {
		name, in string
		want     bool
		wantErr  bool
	}{
		{"unset means prefix", "", false, false},
		{"prefix", "prefix", false, false},
		{"metadata", "metadata", true, false},
		{"anything else is an error", "meta", false, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := evalStoreMetadata(tc.in)
			if (err != nil) != tc.wantErr || got != tc.want {
				t.Errorf("got (%v, %v), want (%v, wantErr %v)", got, err, tc.want, tc.wantErr)
			}
		})
	}
}

func TestScoreStats(t *testing.T) {
	n, lo, mean, hi := scoreStats([]float64{0.9, 0.8, 1.0})
	if n != 3 || lo != 0.8 || hi != 1.0 || math.Abs(mean-0.9) > 1e-9 {
		t.Errorf("got n=%d min=%v mean=%v max=%v", n, lo, mean, hi)
	}
	if n, _, _, _ := scoreStats(nil); n != 0 {
		t.Errorf("empty input: n = %d, want 0", n)
	}
}

func TestPairLines(t *testing.T) {
	qs := []setQuery{{id: "q01", class: classParaphrase, want: []string{"a"}}, {id: "q02", class: classNoAnswer}}
	outs := []setOutcome{
		{keys: []string{"a", "b"}, scores: []hitScore{{dense: 0.8, rerank: -1.5, hasRerank: true}, {dense: 0.7}}},
		{},
	}
	got := pairLines(partDev, qs, outs)
	want := []string{
		"EVALSET dev pair query=q01 class=paraphrase want=a key=a dense=0.8000 rerank=-1.5000",
		"EVALSET dev pair query=q01 class=paraphrase want=a key=b dense=0.7000 rerank=none",
	}
	if !slices.Equal(got, want) {
		t.Errorf("lines = %q, want %q", got, want)
	}
}

func TestChunkReport(t *testing.T) {
	stored := "alpha  beta\n\ngamma\t delta  \nepsilon"
	t.Run("chunks that concatenate exactly, with byte offsets", func(t *testing.T) {
		chunks := []graphann.DocumentChunk{
			{Text: stored[:10], Start: 0, End: 10},
			{Text: stored[10:], Start: 10, End: len(stored)},
		}
		got := chunkReport(stored, chunks)
		want := "chunks=2 lengths=10,25 offsets=true overlap=false concat_exact=true byte_offsets_exact=true rune_offsets_exact=true stored_bytes=35 stored_runes=35"
		if len(got) != 1 || got[0] != want {
			t.Errorf("report = %q, want %q", got, want)
		}
	})
	t.Run("overlapping chunks do not concatenate", func(t *testing.T) {
		chunks := []graphann.DocumentChunk{
			{Text: stored[:15], Start: 0, End: 15},
			{Text: stored[10:], Start: 10, End: len(stored)},
		}
		got := chunkReport(stored, chunks)[0]
		if !strings.Contains(got, "overlap=true") || !strings.Contains(got, "concat_exact=false") || !strings.Contains(got, "byte_offsets_exact=true") {
			t.Errorf("report = %q", got)
		}
	})
	t.Run("no offsets and trimmed white space", func(t *testing.T) {
		chunks := []graphann.DocumentChunk{{Text: "alpha  beta"}, {Text: "gamma\t delta"}}
		got := chunkReport(stored, chunks)[0]
		if !strings.Contains(got, "offsets=false") || !strings.Contains(got, "concat_exact=false") || !strings.Contains(got, "byte_offsets_exact=false") {
			t.Errorf("report = %q", got)
		}
	})
}

func TestChunkReportTellsBytesFromRunes(t *testing.T) {
	stored := "café — 日本語 and more text"
	r := []rune(stored)
	byRunes := []graphann.DocumentChunk{{Text: string(r[:8]), Start: 0, End: 8}, {Text: string(r[8:]), Start: 8, End: len(r)}}
	got := chunkReport(stored, byRunes)[0]
	if !strings.Contains(got, "byte_offsets_exact=false") || !strings.Contains(got, "rune_offsets_exact=true") || !strings.Contains(got, "concat_exact=true") {
		t.Errorf("report = %q", got)
	}
}

func TestChunkProbeText(t *testing.T) {
	text := chunkProbeText()
	if n := len(text); n < 2400 || n > 2700 {
		t.Errorf("length = %d, want about 2500", n)
	}
	for _, want := range []string{"  ", "\n\n", "\t", " \n"} {
		if !strings.Contains(text, want) {
			t.Errorf("text lacks %q", want)
		}
	}
	if text != strings.TrimSpace(text) {
		t.Error("the text must not start or end with white space, because Store trims it")
	}
}

// chunkProbeText is a memory of about 2,500 characters with white space that a rebuild could change:
// double spaces, a blank line, a tab and trailing spaces on a line.
func chunkProbeText() string {
	var b strings.Builder
	for i := range 12 {
		fmt.Fprintf(&b, "Paragraph %d  states a rule  about deploys — café naïve 日本語.\tIt has a tab and a trailing space. \n", i)
		b.WriteString("The next sentence follows the line break and keeps going so that the paragraph is long enough.\n\n")
	}
	return strings.TrimSpace(b.String())
}

// chunkReport describes how the chunks of a document relate to the text that was stored.
func chunkReport(stored string, chunks []graphann.DocumentChunk) []string {
	var lengths []string
	var concat strings.Builder
	offsets, overlap, offsetsExact, runesExact := false, false, len(chunks) > 0, len(chunks) > 0
	prevEnd := 0
	for i, c := range chunks {
		lengths = append(lengths, strconv.Itoa(len(c.Text)))
		concat.WriteString(c.Text)
		if c.End > 0 {
			offsets = true
		}
		if i > 0 && c.Start < prevEnd {
			overlap = true
		}
		prevEnd = c.End
		if c.Start < 0 || c.End > len(stored) || c.Start > c.End || stored[c.Start:c.End] != c.Text {
			offsetsExact = false
		}
		if r := []rune(stored); c.Start < 0 || c.End > len(r) || c.Start > c.End || string(r[c.Start:c.End]) != c.Text {
			runesExact = false
		}
	}
	return []string{fmt.Sprintf("chunks=%d lengths=%s offsets=%t overlap=%t concat_exact=%t byte_offsets_exact=%t rune_offsets_exact=%t stored_bytes=%d stored_runes=%d",
		len(chunks), strings.Join(lengths, ","), offsets, overlap, concat.String() == stored, offsetsExact && offsets, runesExact && offsets, len(stored), len([]rune(stored)))}
}

// TestChunkProbe stores one long memory in each storage format and prints how the server chunks it.
// It runs only with GRAPHANN_CHUNKS=1.
func TestChunkProbe(t *testing.T) {
	if os.Getenv("GRAPHANN_CHUNKS") == "" {
		t.Skip("set GRAPHANN_CHUNKS=1 to run the live chunk probe")
	}
	ctx := context.Background()
	sdk, err := graphann.NewClient(graphann.WithBaseURL(envOr("GRAPHANN_URL", defaultGraphANNURL)), graphann.WithRetryPolicy(evalRetry()))
	if err != nil {
		t.Fatal(err)
	}
	slug := fmt.Sprintf("%s%d", evalTenantPrefix, time.Now().UnixNano())
	text := chunkProbeText()
	for _, format := range []struct {
		name     string
		metadata bool
	}{{"prefix", false}, {"metadata", true}} {
		m := NewMemory(sdk, slug, "chunks-"+format.name).WithMetadataMode(format.metadata)
		if err := m.Ensure(ctx); err != nil {
			t.Fatalf("ensure: %v (tenant %q may exist)", err, slug)
		}
		if format.name == "prefix" {
			deleteTenantOnCleanup(t, sdk, slug, m.TenantID, evalTenantPrefix)
		}
		if _, err := m.Store(ctx, StoreArgs{Text: text, Kind: "fact"}); err != nil {
			t.Fatalf("store %s: %v", format.name, err)
		}
		stored := text
		if !format.metadata {
			stored = encodeMemoryText("fact", nil, "", text)
		}
		doc, err := sdk.GetDocument(ctx, m.TenantID, m.IndexID, 0)
		if err != nil {
			t.Fatalf("get %s: %v", format.name, err)
		}
		fmt.Printf("CHUNKS format=%s %s\n", format.name, chunkReport(stored, doc.Chunks)[0])
		for _, c := range doc.Chunks {
			fmt.Printf("CHUNKS format=%s chunk=%d start=%d end=%d text_len=%d\n", format.name, c.ChunkIndex, c.Start, c.End, len(c.Text))
		}
	}
}
