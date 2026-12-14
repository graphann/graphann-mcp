package main

import (
	"context"
	"testing"

	graphann "github.com/graphann/graphann-client-go"
)

// racingAPI lets a second process finish its bootstrap during the first
// CreateIndex call of the plain id, then reports the conflict to the caller.
type racingAPI struct {
	*fakeAPI
	other   func()
	raced   bool
	plainID string
}

func (r *racingAPI) CreateIndex(ctx context.Context, tenantID string, req graphann.CreateIndexRequest) (*graphann.Index, error) {
	if !r.raced && req.ID == r.plainID {
		r.raced = true
		r.other()
		return nil, graphann.ErrConflict
	}
	return r.fakeAPI.CreateIndex(ctx, tenantID, req)
}

func TestBootstrapParallelProcessesShareOneIndex(t *testing.T) {
	ctx := context.Background()
	f := newFake()
	var otherID string
	racing := &racingAPI{fakeAPI: f, plainID: "proj"}
	racing.other = func() {
		_, id, err := bootstrap(ctx, f, "u-claude", "proj", "d")
		if err != nil {
			t.Errorf("other process: %v", err)
		}
		otherID = id
	}

	_, loserID, err := bootstrap(ctx, racing, "u-claude", "proj", "d")
	if err != nil {
		t.Fatal(err)
	}
	if !racing.raced {
		t.Fatal("race was not simulated")
	}
	if loserID != otherID || loserID != "i_proj" {
		t.Fatalf("ids = %q and %q, want both i_proj", loserID, otherID)
	}
	if len(f.indexes) != 1 {
		t.Fatalf("indexes = %v, want exactly one", f.indexes)
	}
}

func TestBootstrapConflictWithOtherTenantUsesQualifiedID(t *testing.T) {
	f := newFake()
	f.tenants["t_other"] = true
	f.indexes["i_proj"] = "t_other"

	_, id, err := bootstrap(context.Background(), f, "u-claude", "proj", "d")
	if err != nil {
		t.Fatal(err)
	}
	if id != "i_u-claude-proj" {
		t.Fatalf("id = %q, want i_u-claude-proj", id)
	}
	if f.indexes["i_proj"] != "t_other" {
		t.Fatalf("plain index owner changed: %v", f.indexes)
	}
}
