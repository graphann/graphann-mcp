package main

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"testing"
	"time"

	graphann "github.com/graphann/graphann-client-go"
)

const (
	floorRecordPath = "testdata/recall_floor.json"
	// floorNoiseFactor is the margin of the floor under the lowest correct score, in noise units.
	floorNoiseFactor = 3
	floorStepsPerOne = 100
)

// floorRecord is the provenance of recallMinScore.
type floorRecord struct {
	Measured      string        `json:"measured"`
	Commit        string        `json:"commit"`
	Server        string        `json:"server"`
	Embedder      string        `json:"embedder"`
	Corpus        string        `json:"corpus"`
	Floor         float64       `json:"floor"`
	LowestCorrect float64       `json:"lowest_correct_score"`
	Noise         float64       `json:"largest_score_change_between_runs"`
	Canaries      []floorCanary `json:"canaries"`
}

// floorCanary is a fixed (query, memory) pair and the dense score it had at measurement time.
type floorCanary struct {
	Text  string  `json:"text"`
	Query string  `json:"query"`
	Score float64 `json:"score"`
}

func loadFloorRecord(t *testing.T) floorRecord {
	t.Helper()
	raw, err := os.ReadFile(floorRecordPath)
	if err != nil {
		t.Fatal(err)
	}
	var r floorRecord
	if err := json.Unmarshal(raw, &r); err != nil {
		t.Fatal(err)
	}
	return r
}

// tolerance is the score change of a canary that cannot be run noise.
func (r floorRecord) tolerance() float64 { return floorNoiseFactor * r.Noise }

func TestRecallFloorMatchesItsRecord(t *testing.T) {
	r := loadFloorRecord(t)
	for name, v := range map[string]string{"measured": r.Measured, "commit": r.Commit, "server": r.Server, "embedder": r.Embedder, "corpus": r.Corpus} {
		if v == "" {
			t.Errorf("%s: %q is empty", floorRecordPath, name)
		}
	}
	if len(r.Canaries) == 0 || r.Noise <= 0 {
		t.Fatalf("%s needs canaries and a positive noise", floorRecordPath)
	}
	if r.Floor != recallMinScore {
		t.Errorf("recallMinScore = %v, but the record holds %v: measure again and update both", recallMinScore, r.Floor)
	}
	want := math.Floor((r.LowestCorrect-r.tolerance())*floorStepsPerOne) / floorStepsPerOne
	if r.Floor != want {
		t.Errorf("floor = %v, the margin rule gives %v", r.Floor, want)
	}
}

// TestEvalRecallCanary fails when the live server scores the fixed pairs differently, which
// means that the embedding model changed and recallMinScore must be measured again.
func TestEvalRecallCanary(t *testing.T) {
	if os.Getenv("GRAPHANN_EVAL") == "" && os.Getenv(evalSetEnv) == "" {
		t.Skip("set GRAPHANN_EVAL=1 to compare the live scores with the recorded ones")
	}
	r := loadFloorRecord(t)
	ctx, cancel := context.WithTimeout(context.Background(), evalSetTimeout)
	t.Cleanup(cancel)
	sdk, err := graphann.NewClient(graphann.WithBaseURL(envOr("GRAPHANN_URL", defaultGraphANNURL)), graphann.WithRetryPolicy(evalRetry()))
	if err != nil {
		t.Fatal(err)
	}
	slug := fmt.Sprintf("%scanary-%d", evalTenantPrefix, time.Now().UnixNano())
	m := NewMemory(sdk, slug, "canary").WithMetadataMode(true)
	err = m.Ensure(ctx)
	registerTenantCleanup(ctx, t, sdk, slug, m)
	if err != nil {
		t.Fatalf("%v (tenant %q may exist)", err, slug)
	}
	for _, c := range r.Canaries {
		if _, err := m.Store(ctx, StoreArgs{Text: c.Text}); err != nil {
			t.Fatal(err)
		}
	}
	for i, c := range r.Canaries {
		hits, err := m.Query(ctx, c.Query, len(r.Canaries), queryOpts{Collapse: true})
		if err != nil {
			t.Fatal(err)
		}
		// Documents are numbered in store order.
		got := math.NaN()
		for _, h := range hits {
			if h.HasDoc && h.DocID == i {
				got = h.Score
			}
		}
		t.Logf("canary %d score=%.4f recorded=%.4f", i, got, c.Score)
		if math.IsNaN(got) || math.Abs(got-c.Score) > r.tolerance() {
			t.Errorf("canary %q scored %.4f, recorded %.4f (tolerance %.4f): the embedding changed, so measure recallMinScore again (experiments.md)", c.Query, got, c.Score, r.tolerance())
		}
	}
}
