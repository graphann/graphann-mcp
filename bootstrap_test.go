package main

import (
	"context"
	"errors"
	"strings"
	"testing"

	graphann "github.com/graphann/graphann-client-go"
)

// racingAPI lets a second process finish its bootstrap during the first
// CreateIndex call of the plain id, then reports the conflict to the caller.
type racingAPI struct {
	*fakeAPI
	other   func()
	plainID string
	raced   bool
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

func TestEnsureRefusesAReservedProjectIndex(t *testing.T) {
	cases := []struct {
		name string
		p    projectIndex
		want bool
	}{
		{"plain slug", projectIndex{Slug: "proj"}, false},
		{"reserved name", projectIndex{Slug: sharedIndexName}, true},
		{"shared index id of the tenant", projectIndex{Slug: sharedIndexID("u-claude")}, true},
		{"reserved legacy slug", projectIndex{Slug: "proj-0123abcd", Legacy: sharedIndexName}, true},
		{"reserved old directory slug", projectIndex{Slug: "proj-0123abcd", OldDir: sharedIndexName + "_x"}, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFake()
			err := NewProjectMemory(f, "u-claude", c.p).Ensure(context.Background())
			if got := errors.Is(err, errReservedIndex); got != c.want {
				t.Fatalf("Ensure error = %v, want reserved = %v", err, c.want)
			}
			if c.want {
				if !strings.Contains(err.Error(), "reserved for the shared memory") {
					t.Errorf("error %q must say why", err)
				}
				if len(f.indexes) != 0 || len(f.tenants) != 0 {
					t.Errorf("a refused start created tenants %v or indexes %v", f.tenants, f.indexes)
				}
			}
		})
	}
}

func TestSharedIndexIsLearnedAtBootstrap(t *testing.T) {
	sharedID := "i_" + sharedIndexID("u-claude")
	t.Run("absent: one lookup, no creation", func(t *testing.T) {
		f := newFake()
		m := NewMemory(f, "u-claude", "proj")
		if err := m.Ensure(context.Background()); err != nil {
			t.Fatal(err)
		}
		if _, ok := f.indexes[sharedID]; ok || m.sharedMemory() != nil {
			t.Error("bootstrap must not create or report a shared index")
		}
		if got := f.calls["GetIndex "+sharedID]; got != 1 {
			t.Errorf("GetIndex calls for the shared id = %d, want 1", got)
		}
		if got := f.calls["GetIndex"]; got != 3 {
			t.Errorf("GetIndex calls = %d, want 3 (plain and qualified project id, shared id)", got)
		}
	})
	t.Run("present: found without creation", func(t *testing.T) {
		f := newFake()
		seedShared(f, "", "a shared rule", 0.9)
		m := NewMemory(f, "u-claude", "proj")
		if err := m.Ensure(context.Background()); err != nil {
			t.Fatal(err)
		}
		if m.sharedMemory() == nil {
			t.Fatal("a process that starts after the shared index exists must see it")
		}
		if got := m.sharedMemory().IndexID; got != sharedID {
			t.Errorf("shared index id = %q, want %q", got, sharedID)
		}
	})
	t.Run("present, from the listing of a git identity", func(t *testing.T) {
		f := newFake()
		seedShared(f, "", "a shared rule", 0.9)
		m := NewProjectMemory(f, "u-claude", projectIndex{Slug: "proj-0123abcd", Legacy: "proj", Resolution: resGitRemote})
		if err := m.Ensure(context.Background()); err != nil {
			t.Fatal(err)
		}
		if m.sharedMemory() == nil || f.calls["ListIndexes"] != 1 {
			t.Errorf("shared = %v, ListIndexes calls = %d, want the shared index from one listing", m.sharedMemory(), f.calls["ListIndexes"])
		}
		if got := f.calls["GetIndex "+sharedID]; got != 0 {
			t.Errorf("GetIndex calls for the shared id = %d, want 0: the listing already answers", got)
		}
	})
}
