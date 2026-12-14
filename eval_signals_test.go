package main

import (
	"context"
	"fmt"
	"math"
	"os"
	"sort"
	"strings"
	"testing"
	"time"
	"unicode"

	graphann "github.com/graphann/graphann-client-go"
)

// Signal analysis for the recall rejection (GRAPH-417). Runs only with GRAPHANN_EVALSIGNALS=1.
// It measures which signal tells a query with an answer from one without. It never tunes
// a constant and never reads the holdout part.

const (
	evalSignalsEnv = "GRAPHANN_EVALSIGNALS"
	// signalTopN is the list length the score statistics use.
	signalTopN = 20
	// signalFetchK oversamples so the per-document collapse still leaves signalTopN documents.
	signalFetchK = 80
	// signalTailRanks is the last rank (1-based) of the mean that margin1k subtracts.
	signalTailRanks = 5
	// signalOverlapHits is the number of top hits overlap_best looks at.
	signalOverlapHits = 5
	// signalMinWordLen is the shortest content word.
	signalMinWordLen = 3
	// signalRuleTop is how many signals, ranked by AUC, enter the two-signal rules.
	signalRuleTop = 3
	// signalTopName is the reference signal that always enters the two-signal rules.
	signalTopName = "top1"

	opAnd = "and"
	opOr  = "or"

	subCrossProject = "cross-project"
)

var signalNames = []string{
	"top1", "margin12", "margin1k", "zscore", "relmedian",
	"overlap", "overlap_best", "idf_overlap",
	"hybrid_top1", "hybrid_agree", "rerank_top1", "rerank_margin12", "short",
}

// signalStopWords is a small fixed list; words shorter than signalMinWordLen are dropped anyway.
var signalStopWords = []string{
	"the", "and", "for", "are", "was", "were", "with", "that", "this", "what", "which", "who",
	"how", "when", "where", "why", "does", "did", "can", "you", "your", "our", "from", "into",
	"about", "than", "then", "there", "they", "them", "their", "have", "has", "had", "been",
	"will", "would", "should", "could", "must", "not", "but", "all", "any", "each", "per",
}

var signalStopSet = func() map[string]bool {
	m := make(map[string]bool, len(signalStopWords))
	for _, w := range signalStopWords {
		m[w] = true
	}
	return m
}()

// contentWords lower-cases s, splits on non-letters and non-digits, drops words shorter than
// signalMinWordLen and stop words, strips one trailing "s", and removes duplicates.
func contentWords(s string) []string {
	fields := strings.FieldsFunc(strings.ToLower(s), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
	seen := map[string]bool{}
	var out []string
	for _, w := range fields {
		if len([]rune(w)) < signalMinWordLen || signalStopSet[w] {
			continue
		}
		w = strings.TrimSuffix(w, "s")
		if !seen[w] {
			seen[w] = true
			out = append(out, w)
		}
	}
	return out
}

func wordSet(words []string) map[string]bool {
	m := make(map[string]bool, len(words))
	for _, w := range words {
		m[w] = true
	}
	return m
}

// weightedOverlap is the share of the query words (weighted by weight) found in text.
func weightedOverlap(query []string, text string, weight func(string) float64) float64 {
	have := wordSet(contentWords(text))
	var hit, total float64
	for _, w := range query {
		wt := weight(w)
		total += wt
		if have[w] {
			hit += wt
		}
	}
	if total == 0 {
		return 0
	}
	return hit / total
}

func unitWeight(string) float64 { return 1 }

// idfWeights returns ln((N+1)/(df+1)) over the content words of the texts.
func idfWeights(texts []string) func(string) float64 {
	df := map[string]int{}
	for _, t := range texts {
		for _, w := range contentWords(t) {
			df[w]++
		}
	}
	n := len(texts)
	return func(w string) float64 { return math.Log(float64(n+1) / float64(df[w]+1)) }
}

func meanOf(xs []float64) float64 {
	if len(xs) == 0 {
		return 0
	}
	var s float64
	for _, x := range xs {
		s += x
	}
	return s / float64(len(xs))
}

func medianOf(xs []float64) float64 {
	if len(xs) == 0 {
		return 0
	}
	c := append([]float64(nil), xs...)
	sort.Float64s(c)
	if len(c)%2 == 1 {
		return c[len(c)/2]
	}
	return (c[len(c)/2-1] + c[len(c)/2]) / 2
}

// stdOf is the population standard deviation.
func stdOf(xs []float64) float64 {
	m := meanOf(xs)
	var s float64
	for _, x := range xs {
		s += (x - m) * (x - m)
	}
	if len(xs) == 0 {
		return 0
	}
	return math.Sqrt(s / float64(len(xs)))
}

// scoreSignals derives the score-shape signals from a descending score list.
func scoreSignals(scores []float64) map[string]float64 {
	out := map[string]float64{}
	if len(scores) == 0 {
		return out
	}
	top := scores[0]
	out["top1"] = top
	out["margin12"] = top
	if len(scores) > 1 {
		out["margin12"] = top - scores[1]
	}
	tail := scores[min(1, len(scores)):min(signalTailRanks, len(scores))]
	out["margin1k"] = top - meanOf(tail)
	head := scores[:min(signalTopN, len(scores))]
	if sd := stdOf(head); sd > 0 {
		out["zscore"] = (top - meanOf(head)) / sd
	} else {
		out["zscore"] = 0
	}
	out["relmedian"] = top - medianOf(head)
	return out
}

// aucScore is the chance that a random positive scores above a random negative; ties count half.
func aucScore(pos, neg []float64) float64 {
	if len(pos) == 0 || len(neg) == 0 {
		return math.NaN()
	}
	var wins float64
	for _, p := range pos {
		for _, n := range neg {
			switch {
			case p > n:
				wins++
			case p == n:
				wins += 0.5
			}
		}
	}
	return wins / float64(len(pos)*len(neg))
}

// thresholdGrid is the sorted distinct observed values plus +Inf, which rejects everything.
func thresholdGrid(vals []float64) []float64 {
	c := append([]float64(nil), vals...)
	sort.Float64s(c)
	var out []float64
	for i, v := range c {
		if i == 0 || v != c[i-1] {
			out = append(out, v)
		}
	}
	return append(out, math.Inf(1))
}

type thrResult struct {
	thr        float64
	junk, lost int
}

func countAbove(vals []float64, thr float64) int {
	n := 0
	for _, v := range vals {
		if v >= thr {
			n++
		}
	}
	return n
}

// bestThreshold minimises junk+lost. Ties go to fewer lost answers, then to the lower threshold.
func bestThreshold(pos, neg []float64) thrResult {
	var best thrResult
	bestCost := math.MaxInt
	for _, thr := range thresholdGrid(append(append([]float64(nil), pos...), neg...)) {
		r := thrResult{thr: thr, junk: countAbove(neg, thr), lost: len(pos) - countAbove(pos, thr)}
		cost := r.junk + r.lost
		if cost < bestCost || (cost == bestCost && r.lost < best.lost) {
			best, bestCost = r, cost
		}
	}
	return best
}

// strictThreshold is the highest threshold that keeps every positive, so it has the least junk.
func strictThreshold(pos, neg []float64) thrResult {
	thr := math.Inf(1)
	for _, p := range pos {
		thr = math.Min(thr, p)
	}
	return thrResult{thr: thr, junk: countAbove(neg, thr)}
}

// ruleOutcome is one two-signal rule with its thresholds and the queries it passes.
type ruleOutcome struct {
	pass       []bool
	ta, tb     float64
	junk, lost int
}

func passes(op string, a, ta, b, tb float64) bool {
	if op == opAnd {
		return a >= ta && b >= tb
	}
	return a >= ta || b >= tb
}

// searchRule scans the observed-value grids of both signals for the best strict rule
// (no lost answer, least junk) and the best overall rule (least junk+lost).
func searchRule(op string, av, bv []float64, answered []bool) (strict, best ruleOutcome) {
	strict.junk, best.junk = math.MaxInt, math.MaxInt
	bestCost := math.MaxInt
	pass := make([]bool, len(av))
	for _, ta := range thresholdGrid(av) {
		for _, tb := range thresholdGrid(bv) {
			r := ruleOutcome{ta: ta, tb: tb}
			for i := range av {
				pass[i] = passes(op, av[i], ta, bv[i], tb)
				switch {
				case pass[i] && !answered[i]:
					r.junk++
				case !pass[i] && answered[i]:
					r.lost++
				}
			}
			if r.lost == 0 && r.junk < strict.junk {
				strict = r
				strict.pass = append([]bool(nil), pass...)
			}
			if cost := r.junk + r.lost; cost < bestCost || (cost == bestCost && r.lost < best.lost) {
				best, bestCost = r, cost
				best.pass = append([]bool(nil), pass...)
			}
		}
	}
	return strict, best
}

// sigRow is one analysed signal.
type sigRow struct {
	name         string
	auc          float64
	best, strict thrResult
}

func splitByAnswer(vals []float64, answered []bool) (pos, neg []float64) {
	for i, v := range vals {
		if answered[i] {
			pos = append(pos, v)
		} else {
			neg = append(neg, v)
		}
	}
	return pos, neg
}

func unansweredKind(q setQuery) string {
	if q.class == classCrossProject {
		return subCrossProject
	}
	return q.sub
}

// analyseSignals turns per-query signal values into the greppable report lines. A signal that
// is missing for any query is left out.
func analyseSignals(qs []setQuery, vals []map[string]float64) []string {
	answered := make([]bool, len(qs))
	nPos := 0
	for i, q := range qs {
		answered[i] = len(q.want) > 0
		if answered[i] {
			nPos++
		}
	}
	nNeg := len(qs) - nPos
	cols := map[string][]float64{}
	var rows []sigRow
	for _, name := range signalNames {
		col := make([]float64, len(qs))
		ok := true
		for i := range qs {
			v, has := vals[i][name]
			col[i], ok = v, ok && has
		}
		if !ok {
			continue
		}
		cols[name] = col
		pos, neg := splitByAnswer(col, answered)
		rows = append(rows, sigRow{name: name, auc: aucScore(pos, neg), best: bestThreshold(pos, neg), strict: strictThreshold(pos, neg)})
	}
	sort.SliceStable(rows, func(i, j int) bool {
		if rows[i].auc != rows[j].auc {
			return rows[i].auc > rows[j].auc
		}
		return rows[i].name < rows[j].name
	})

	var lines []string
	add := func(format string, args ...any) { lines = append(lines, fmt.Sprintf(format, args...)) }
	add("SIGNALS dev queries=%d answered=%d unanswered=%d", len(qs), nPos, nNeg)
	for i, q := range qs {
		var b strings.Builder
		for _, name := range signalNames {
			if v, ok := vals[i][name]; ok {
				fmt.Fprintf(&b, " %s=%.4f", name, v)
			}
		}
		add("SIGQ id=%s class=%s sub=%s answered=%t%s", q.id, q.class, q.sub, answered[i], b.String())
	}
	for _, r := range rows {
		add("SIGNAL %s auc=%.4f best_thr=%.4f junk=%d/%d lost=%d/%d strict_thr=%.4f strict_junk=%d/%d",
			r.name, r.auc, r.best.thr, r.best.junk, nNeg, r.best.lost, nPos, r.strict.thr, r.strict.junk, nNeg)
	}

	// Strict single signals also count as strict rules for the survivor lists.
	type namedRule struct {
		name string
		pass []bool
		junk int
	}
	var strictRules []namedRule
	for _, r := range rows {
		p := make([]bool, len(qs))
		for i, v := range cols[r.name] {
			p[i] = v >= r.strict.thr
		}
		strictRules = append(strictRules, namedRule{name: r.name, pass: p, junk: r.strict.junk})
	}

	chosen := []string{}
	for i, r := range rows {
		if i < signalRuleTop || r.name == signalTopName {
			chosen = append(chosen, r.name)
		}
	}
	for i := range chosen {
		for j := i + 1; j < len(chosen); j++ {
			a, b := chosen[i], chosen[j]
			for _, op := range []string{opAnd, opOr} {
				strict, best := searchRule(op, cols[a], cols[b], answered)
				add("RULE %s %s %s strict a>=%.4f b>=%.4f junk=%d/%d lost=%d/%d", a, op, b, strict.ta, strict.tb, strict.junk, nNeg, strict.lost, nPos)
				add("RULE %s %s %s best a>=%.4f b>=%.4f junk=%d/%d lost=%d/%d", a, op, b, best.ta, best.tb, best.junk, nNeg, best.lost, nPos)
				strictRules = append(strictRules, namedRule{name: fmt.Sprintf("%s %s %s", a, op, b), pass: strict.pass, junk: strict.junk})
			}
		}
	}

	add("SIGTABLE signal auc best_thr best_junk best_lost strict_junk")
	for _, r := range rows {
		add("SIGTABLE %s %.4f %.4f %d/%d %d/%d %d/%d", r.name, r.auc, r.best.thr, r.best.junk, nNeg, r.best.lost, nPos, r.strict.junk, nNeg)
	}

	if len(strictRules) == 0 {
		return lines
	}
	bestRule := strictRules[0]
	everyPass := make([]bool, len(qs))
	for i := range everyPass {
		everyPass[i] = true
	}
	for _, r := range strictRules {
		if r.junk < bestRule.junk {
			bestRule = r
		}
		for i := range everyPass {
			everyPass[i] = everyPass[i] && r.pass[i]
		}
	}
	add("BESTSTRICT rule=%q junk=%d/%d", bestRule.name, bestRule.junk, nNeg)
	for _, kind := range []string{subNoAnswerDomain, subNoAnswerShort, subNoAnswerUnrelat, subCrossProject} {
		for i, q := range qs {
			if answered[i] || unansweredKind(q) != kind {
				continue
			}
			if bestRule.pass[i] {
				add("SURVIVOR best_strict sub=%s id=%s text=%q", kind, q.id, q.text)
			}
			if everyPass[i] {
				add("SURVIVOR every_strict sub=%s id=%s text=%q", kind, q.id, q.text)
			}
		}
	}
	return lines
}

// hitKey identifies a result by document, or by chunk when it has no document id.
func hitKey(h Hit) string {
	if h.HasDoc {
		return fmt.Sprintf("doc-%d", h.DocID)
	}
	return h.ChunkID
}

// fetchList runs one search with per-document grouping and returns up to signalTopN documents.
func fetchList(ctx context.Context, m *Memory, text string, k int, mut func(*graphann.SearchRequest)) ([]setHit, error) {
	req := graphann.SearchRequest{Query: text, K: k, GroupBy: graphann.SearchGroupByDocument, MaxPerDoc: 1}
	mut(&req)
	resp, err := m.Client.Search(ctx, m.TenantID, m.IndexID, req)
	if err != nil || resp == nil {
		return nil, err
	}
	seen := map[string]bool{}
	var out []setHit
	for _, r := range resp.Results {
		h := setHit{Hit: toHit(r)}
		if r.RerankScore != nil {
			h.rerank, h.hasRerank = float64(*r.RerankScore), true
		}
		if seen[hitKey(h.Hit)] {
			continue
		}
		seen[hitKey(h.Hit)] = true
		out = append(out, h)
	}
	return out[:min(len(out), signalTopN)], nil
}

func denseScores(hits []setHit) []float64 {
	s := make([]float64, len(hits))
	for i, h := range hits {
		s[i] = h.Score
	}
	sort.Sort(sort.Reverse(sort.Float64Slice(s)))
	return s
}

func rerankScores(hits []setHit) ([]float64, bool) {
	s := make([]float64, len(hits))
	for i, h := range hits {
		if !h.hasRerank {
			return nil, false
		}
		s[i] = h.rerank
	}
	sort.Sort(sort.Reverse(sort.Float64Slice(s)))
	return s, len(s) > 0
}

// querySignals computes every available signal of one query. hybrid and rerank may be nil.
func querySignals(text string, dense, hybrid, rerank []setHit, idf func(string) float64) map[string]float64 {
	out := scoreSignals(denseScores(dense))
	qw := contentWords(text)
	out["short"] = float64(len(qw))
	var best float64
	for i, h := range dense[:min(len(dense), signalOverlapHits)] {
		o := weightedOverlap(qw, stripTagPrefix(h.Text), unitWeight)
		if i == 0 {
			out["overlap"], out["idf_overlap"] = o, weightedOverlap(qw, stripTagPrefix(h.Text), idf)
		}
		best = math.Max(best, o)
	}
	out["overlap_best"] = best
	if len(hybrid) > 0 {
		out["hybrid_top1"] = hybrid[0].Score
		out["hybrid_agree"] = 0
		if hitKey(hybrid[0].Hit) == hitKey(dense[0].Hit) {
			out["hybrid_agree"] = 1
		}
	}
	if rs, ok := rerankScores(rerank); ok {
		out["rerank_top1"] = rs[0]
		out["rerank_margin12"] = rs[0]
		if len(rs) > 1 {
			out["rerank_margin12"] = rs[0] - rs[1]
		}
	}
	return out
}

func TestEvalSignals(t *testing.T) {
	if os.Getenv(evalSignalsEnv) == "" {
		t.Skip("set GRAPHANN_EVALSIGNALS=1 to run the live signal analysis")
	}
	qs := queriesForPart(partDev)
	ctx, cancel := context.WithTimeout(context.Background(), evalSetTimeout)
	t.Cleanup(cancel)

	sdk, err := graphann.NewClient(graphann.WithBaseURL(envOr("GRAPHANN_URL", defaultGraphANNURL)), graphann.WithRetryPolicy(evalRetry()))
	if err != nil {
		t.Fatal(err)
	}
	slug := fmt.Sprintf("%s%d", evalTenantPrefix, time.Now().UnixNano())
	mems := map[string]*Memory{
		projectPay: NewMemory(sdk, slug, evalSetIndexPrefix+projectPay),
		projectApp: NewMemory(sdk, slug, evalSetIndexPrefix+projectApp),
	}
	err = mems[projectPay].Ensure(ctx)
	registerTenantCleanup(ctx, t, sdk, slug, mems[projectPay])
	if err != nil {
		t.Fatalf("ensure %s: %v (tenant %q may exist)", projectPay, err, slug)
	}
	if err := mems[projectApp].Ensure(ctx); err != nil {
		t.Fatalf("ensure %s: %v", projectApp, err)
	}
	texts := make([]string, 0, len(evalSetMemories))
	for _, sm := range evalSetMemories {
		res, err := mems[sm.project].Store(ctx, sm.args)
		if err != nil || res.Duplicate != nil {
			t.Fatalf("store %s: duplicate=%v err=%v", sm.key, res.Duplicate != nil, err)
		}
		texts = append(texts, sm.args.Text)
	}
	idf := idfWeights(texts)

	optional := func(id string, mut func(*graphann.SearchRequest), k int, q setQuery) ([]setHit, bool) {
		hits, err := fetchList(ctx, mems[q.project], q.text, k, mut)
		if err != nil {
			fmt.Printf("SIGNALS %s SKIPPED query=%s error=%q\n", id, q.id, err.Error())
			return nil, false
		}
		return hits, true
	}
	hybridOK, rerankOK := true, true
	vals := make([]map[string]float64, len(qs))
	for i, q := range qs {
		dense, err := fetchList(ctx, mems[q.project], q.text, signalFetchK, func(*graphann.SearchRequest) {})
		if err != nil || len(dense) == 0 {
			t.Fatalf("dense query %s: %v (hits %d)", q.id, err, len(dense))
		}
		var hybrid, rerank []setHit
		if hybridOK {
			if hybrid, hybridOK = optional("hybrid", func(r *graphann.SearchRequest) { r.Hybrid = true }, signalFetchK, q); !hybridOK {
				hybrid = nil
			}
		}
		if rerankOK {
			if rerank, rerankOK = optional("rerank", func(r *graphann.SearchRequest) { r.Rerank = true }, signalTopN, q); !rerankOK {
				rerank = nil
			}
		}
		vals[i] = querySignals(q.text, dense, hybrid, rerank, idf)
	}
	for _, l := range analyseSignals(qs, vals) {
		fmt.Println(l)
	}
}

func TestAucScore(t *testing.T) {
	tests := []struct {
		name     string
		pos, neg []float64
		want     float64
	}{
		{"perfect", []float64{3, 4}, []float64{1, 2}, 1},
		{"reversed", []float64{1, 2}, []float64{3, 4}, 0},
		{"one tie counts half", []float64{3, 4}, []float64{1, 3}, 0.875},
		{"all tied", []float64{2, 2}, []float64{2}, 0.5},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := aucScore(tt.pos, tt.neg); got != tt.want {
				t.Fatalf("auc = %v, want %v", got, tt.want)
			}
		})
	}
	if got := aucScore(nil, []float64{1}); !math.IsNaN(got) {
		t.Fatalf("auc with no positives = %v, want NaN", got)
	}
}

func TestContentWords(t *testing.T) {
	tests := []struct {
		in   string
		want []string
	}{
		{"How do we stop a retried request from charging a customer twice", []string{"stop", "retried", "request", "charging", "customer", "twice"}},
		{"Caches, CACHES and cache!", []string{"cache"}},
		{"to be or GPS 4GB 4G", []string{"gp", "4gb"}},
		{"Zażółć gęślą-jaźń", []string{"zażółć", "gęślą", "jaźń"}},
		{"the and for", nil},
		{"", nil},
	}
	for _, tt := range tests {
		got := contentWords(tt.in)
		if strings.Join(got, "|") != strings.Join(tt.want, "|") {
			t.Errorf("contentWords(%q) = %v, want %v", tt.in, got, tt.want)
		}
	}
}

func TestWeightedOverlap(t *testing.T) {
	q := contentWords("refund window days")
	if got := weightedOverlap(q, "The refund window is long.", unitWeight); math.Abs(got-2.0/3) > 1e-12 {
		t.Fatalf("plain overlap = %v, want 2/3", got)
	}
	weight := func(w string) float64 {
		if w == "day" {
			return 2
		}
		return 1
	}
	if got := weightedOverlap(q, "refund days", weight); math.Abs(got-0.75) > 1e-12 {
		t.Fatalf("weighted overlap = %v, want 0.75", got)
	}
	if got := weightedOverlap(nil, "anything", unitWeight); got != 0 {
		t.Fatalf("empty query overlap = %v, want 0", got)
	}
	idf := idfWeights([]string{"alpha beta", "alpha gamma"})
	if idf("alpha") >= idf("beta") || idf("unseen") <= idf("beta") {
		t.Fatalf("idf order wrong: alpha=%v beta=%v unseen=%v", idf("alpha"), idf("beta"), idf("unseen"))
	}
}

func TestScoreSignals(t *testing.T) {
	got := scoreSignals([]float64{0.9, 0.8, 0.7, 0.6, 0.5, 0.4})
	want := map[string]float64{
		"top1":      0.9,
		"margin12":  0.1,
		"margin1k":  0.9 - 0.65,
		"relmedian": 0.9 - 0.65,
		"zscore":    (0.9 - 0.65) / stdOf([]float64{0.9, 0.8, 0.7, 0.6, 0.5, 0.4}),
	}
	for k, w := range want {
		if math.Abs(got[k]-w) > 1e-12 {
			t.Errorf("%s = %v, want %v", k, got[k], w)
		}
	}
	if got := scoreSignals([]float64{0.5, 0.5}); got["zscore"] != 0 || got["margin12"] != 0 {
		t.Errorf("flat list: zscore=%v margin12=%v, want 0 and 0", got["zscore"], got["margin12"])
	}
	if got := scoreSignals(nil); len(got) != 0 {
		t.Errorf("empty list gave %v", got)
	}
}

func TestThresholds(t *testing.T) {
	pos := []float64{5, 6, 7}
	neg := []float64{1, 2, 6}
	if got := strictThreshold(pos, neg); got.thr != 5 || got.junk != 1 || got.lost != 0 {
		t.Errorf("strict = %+v, want thr 5, junk 1, lost 0", got)
	}
	// Threshold 6 passes pos {6,7} and neg {6}: cost 2. Threshold 5 passes all pos and neg {6}: cost 1.
	if got := bestThreshold(pos, neg); got.thr != 5 || got.junk != 1 || got.lost != 0 {
		t.Errorf("best = %+v, want thr 5, junk 1, lost 0", got)
	}
	// A lone answered outlier is cheaper to lose than the junk it lets through.
	pos2 := []float64{1, 8, 9}
	neg2 := []float64{2, 3, 4, 5}
	if got := bestThreshold(pos2, neg2); got.thr != 8 || got.junk != 0 || got.lost != 1 {
		t.Errorf("best with outlier = %+v, want thr 8, junk 0, lost 1", got)
	}
	if got := strictThreshold(pos2, neg2); got.thr != 1 || got.junk != 4 {
		t.Errorf("strict with outlier = %+v, want thr 1, junk 4", got)
	}
	if got := bestThreshold([]float64{1}, []float64{5, 6}); !math.IsInf(got.thr, 1) || got.junk != 0 || got.lost != 1 {
		t.Errorf("unseparable single pair = %+v, want reject-all with lost 1", got)
	}
}

func TestSearchRule(t *testing.T) {
	// Neither signal separates alone; together they do.
	answered := []bool{true, true, false, false}
	a := []float64{9, 8, 9, 1}
	b := []float64{9, 9, 1, 9}
	strict, _ := searchRule(opAnd, a, b, answered)
	if strict.junk != 0 || strict.lost != 0 || !strict.pass[0] || !strict.pass[1] || strict.pass[2] || strict.pass[3] {
		t.Errorf("and rule on a,b: %+v", strict)
	}
	c := []float64{9, 9, 1, 1}
	d := []float64{0, 0, 0, 0}
	orStrict, orBest := searchRule(opOr, c, d, answered)
	if orStrict.junk != 0 || orStrict.lost != 0 || orBest.junk+orBest.lost != 0 {
		t.Errorf("or rule on c,d: strict %+v best %+v", orStrict, orBest)
	}
	// With a on its own, no strict rule can reject the unanswered 9.
	andStrict, _ := searchRule(opAnd, a, a, answered)
	if andStrict.junk != 1 {
		t.Errorf("and rule on a,a: junk = %d, want 1", andStrict.junk)
	}
}

func TestAnalyseSignals(t *testing.T) {
	qs := []setQuery{
		{id: "q01", class: classParaphrase, want: []string{"k"}},
		{id: "q02", class: classParaphrase, want: []string{"k"}},
		{id: "q03", class: classNoAnswer, sub: subNoAnswerDomain, text: "same domain"},
		{id: "q04", class: classCrossProject, text: "other project"},
	}
	vals := []map[string]float64{
		{"top1": 0.9, "short": 3},
		{"top1": 0.8, "short": 3},
		{"top1": 0.85, "short": 3},
		{"top1": 0.7, "short": 3},
	}
	out := strings.Join(analyseSignals(qs, vals), "\n")
	for _, want := range []string{
		"SIGNALS dev queries=4 answered=2 unanswered=2",
		"SIGNAL short auc=0.5000",
		"SIGNAL top1 auc=0.7500 best_thr=0.8000 junk=1/2 lost=0/2 strict_thr=0.8000 strict_junk=1/2",
		"SURVIVOR best_strict sub=domain id=q03",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("report lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "id=q04 text") {
		t.Errorf("cross-project query q04 must not survive the best strict rule:\n%s", out)
	}
}
