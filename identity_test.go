package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const testToken = "s3cr3tT0kenValue"

// fakeGit answers by the first git argument, so tests do not depend on the exact flags.
type fakeGit struct {
	out map[string]string
	err error
}

func (f fakeGit) Output(_ context.Context, _ string, args ...string) (string, error) {
	if f.err != nil {
		return "", f.err
	}
	if v, ok := f.out[args[0]]; ok {
		return v, nil
	}
	return "", errors.New("unexpected git call " + args[0])
}

// remoteGit fakes a non-bare repository at /work/proj whose origin is url.
func remoteGit(url string) fakeGit {
	return fakeGit{out: map[string]string{
		"rev-parse": "/work/proj/.git\n",
		"worktree":  "worktree /work/proj\nHEAD abc\nbranch refs/heads/main\n",
		"config":    url + "\n",
	}}
}

func isolateGit(t *testing.T) {
	t.Helper()
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
}

func runGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	full := append([]string{
		"-c", "user.name=Test", "-c", "user.email=test@example.invalid",
		"-c", "commit.gpgsign=false", "-c", "protocol.file.allow=always",
		"-c", "init.defaultBranch=main",
	}, args...)
	cmd := exec.Command("git", full...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
}

// newRepo makes a repository with one commit; remote "" leaves it without origin.
func newRepo(t *testing.T, path, remote string) string {
	t.Helper()
	if err := os.MkdirAll(path, 0o750); err != nil {
		t.Fatal(err)
	}
	runGit(t, path, "init")
	runGit(t, path, "commit", "--allow-empty", "-m", "init")
	if remote != "" {
		runGit(t, path, "remote", "add", "origin", remote)
	}
	return path
}

func mkdir(t *testing.T, path string) string {
	t.Helper()
	if err := os.MkdirAll(path, 0o750); err != nil {
		t.Fatal(err)
	}
	return path
}

func resolveAt(t *testing.T, dir string) projectIndex {
	t.Helper()
	return resolveProjectIndex(context.Background(), execGit{}, dir)
}

func TestResolveProjectIndexOneIndexPerRepository(t *testing.T) {
	isolateGit(t)
	for _, remote := range []string{"git@github.com:o/proj.git", ""} {
		name := "with remote"
		if remote == "" {
			name = "without remote"
		}
		t.Run(name, func(t *testing.T) {
			root := newRepo(t, filepath.Join(t.TempDir(), "proj"), remote)
			wt := filepath.Join(root, ".worktrees", "x")
			runGit(t, root, "worktree", "add", "-b", "x", wt)
			sub := mkdir(t, filepath.Join(root, "a", "b"))

			want := resolveAt(t, root)
			for label, dir := range map[string]string{"worktree": wt, "subdirectory": sub} {
				if got := resolveAt(t, dir); got != want {
					t.Errorf("%s = %+v, want %+v", label, got, want)
				}
			}
			if want.Legacy != "proj" {
				t.Errorf("legacy = %q, want proj", want.Legacy)
			}
			wantRes := resGitLocal
			if remote != "" {
				wantRes = resGitRemote
			}
			if want.Resolution != wantRes {
				t.Errorf("resolution = %q, want %q", want.Resolution, wantRes)
			}
		})
	}
}

func TestResolveProjectIndexBareLayout(t *testing.T) {
	isolateGit(t)
	for _, withOrigin := range []bool{true, false} {
		name := "bare clone with origin"
		if !withOrigin {
			name = "bare init without origin"
		}
		t.Run(name, func(t *testing.T) {
			base := t.TempDir()
			src := newRepo(t, filepath.Join(base, "src"), "")
			bare := filepath.Join(base, "layout", "repo.git")
			if withOrigin {
				runGit(t, base, "clone", "--bare", src, bare)
			} else {
				runGit(t, src, "clone", "--bare", src, bare)
				runGit(t, bare, "remote", "remove", "origin")
			}
			wt1 := filepath.Join(base, "layout", "one")
			wt2 := filepath.Join(base, "layout", "two")
			runGit(t, bare, "worktree", "add", wt1, "main")
			runGit(t, bare, "worktree", "add", "-b", "two", wt2, "main")

			got1, got2, gotBare := resolveAt(t, wt1), resolveAt(t, wt2), resolveAt(t, bare)
			if got1 != got2 || got1 != gotBare {
				t.Fatalf("bare layout split: %+v %+v %+v", got1, got2, gotBare)
			}
			if got1.Legacy != "repo" {
				t.Errorf("legacy = %q, want repo (bare directory without .git)", got1.Legacy)
			}
			wantRes := resGitLocal
			if withOrigin {
				wantRes = resGitRemote
			}
			if got1.Resolution != wantRes {
				t.Errorf("resolution = %q, want %q", got1.Resolution, wantRes)
			}
		})
	}
}

func TestResolveProjectIndexSameNameDifferentRemotes(t *testing.T) {
	isolateGit(t)
	base := t.TempDir()
	a := newRepo(t, filepath.Join(base, "one", "app"), "git@github.com:alice/app.git")
	b := newRepo(t, filepath.Join(base, "two", "app"), "git@github.com:bob/app.git")
	ra, rb := resolveAt(t, a), resolveAt(t, b)
	if ra.Slug == rb.Slug {
		t.Fatalf("both resolve to %q", ra.Slug)
	}
	if ra.Legacy != rb.Legacy {
		t.Errorf("legacy names differ: %q vs %q", ra.Legacy, rb.Legacy)
	}
}

func TestResolveProjectIndexNoRemoteClonesDiffer(t *testing.T) {
	isolateGit(t)
	base := t.TempDir()
	src := newRepo(t, filepath.Join(base, "src"), "")
	var roots []string
	for _, d := range []string{"one", "two"} {
		c := filepath.Join(base, d, "app")
		mkdir(t, filepath.Dir(c))
		runGit(t, base, "clone", src, c)
		runGit(t, c, "remote", "remove", "origin")
		roots = append(roots, c)
	}
	r1, r2 := resolveAt(t, roots[0]), resolveAt(t, roots[1])
	if r1.Slug == r2.Slug {
		t.Fatalf("clones share %q", r1.Slug)
	}
	wt := filepath.Join(roots[0], ".worktrees", "x")
	runGit(t, roots[0], "worktree", "add", "-b", "x", wt)
	if got := resolveAt(t, wt); got != r1 {
		t.Errorf("worktree = %+v, want its main checkout %+v", got, r1)
	}
}

func TestResolveProjectIndexNotARepository(t *testing.T) {
	isolateGit(t)
	dir := mkdir(t, filepath.Join(t.TempDir(), "My Notes"))
	got := resolveAt(t, dir)
	want := projectIndex{Slug: "my-notes", Resolution: resDirectory}
	if got != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

func TestResolveProjectIndexGitFailure(t *testing.T) {
	cases := []struct {
		git  gitRunner
		name string
	}{
		{fakeGit{err: exec.ErrNotFound}, "binary missing"},
		{fakeGit{err: errors.New("exit status 128")}, "command fails"},
		{fakeGit{out: map[string]string{"rev-parse": "/x/.git\n", "worktree": "", "config": ""}}, "empty worktree list"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := resolveProjectIndex(context.Background(), tc.git, "/home/u/Some Project")
			want := projectIndex{Slug: "some-project", Resolution: resDirectory}
			if got != want {
				t.Fatalf("got %+v, want %+v", got, want)
			}
		})
	}
}

func TestNormaliseRemote(t *testing.T) {
	cases := []struct {
		in, canon, repo string
	}{
		{"git@github.com:o/r.git", "github.com/o/r", "r"},
		{"https://github.com/o/r", "github.com/o/r", "r"},
		{"https://github.com/o/r.git/", "github.com/o/r", "r"},
		{"ssh://git@github.com/o/r.git", "github.com/o/r", "r"},
		{"https://GitHub.COM/o/r.git", "github.com/o/r", "r"},
		{"ssh://git@github.com:2222/o/r.git", "github.com/o/r", "r"},
		{"git@GITHUB.com:o/r", "github.com/o/r", "r"},
		{"https://gitlab.com/g/sub/r.git", "gitlab.com/g/sub/r", "r"},
		{"https://user:" + testToken + "@github.com/o/r.git", "github.com/o/r", "r"},
		{"user:" + testToken + "@github.com:o/r.git", "github.com/o/r", "r"},
		{"https://" + testToken + "@github.com/o/r", "github.com/o/r", "r"},
		{"/srv/git/r.git", "/srv/git/r", "r"},
		{"file:///srv/git/r.git", "/srv/git/r", "r"},
		{"", "", ""},
		{"https://github.com/", "", ""},
		{"   ", "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.in, func(t *testing.T) {
			canon, repo := normaliseRemote(tc.in)
			if canon != tc.canon || repo != tc.repo {
				t.Fatalf("normaliseRemote(%q) = %q, %q; want %q, %q", tc.in, canon, repo, tc.canon, tc.repo)
			}
			if strings.Contains(canon, testToken) {
				t.Fatalf("token leaked into %q", canon)
			}
		})
	}
}

func TestResolveProjectIndexSameRemoteOneIdentity(t *testing.T) {
	forms := []string{
		"git@github.com:o/r.git",
		"https://github.com/o/r",
		"https://github.com/o/r.git/",
		"ssh://git@github.com/o/r.git",
		"https://GITHUB.com/o/r.git",
		"git@GitHub.Com:o/r.git",
	}
	var want projectIndex
	for i, f := range forms {
		t.Run(f, func(t *testing.T) {
			got := resolveProjectIndex(context.Background(), remoteGit(f), "/work/proj")
			if i == 0 {
				want = got
			}
			if got != want {
				t.Fatalf("got %+v, want %+v", got, want)
			}
			if !strings.HasPrefix(got.Slug, "r-") || len(got.Slug) != len("r-")+identityHashLen {
				t.Fatalf("slug %q does not look like r-<8 hex>", got.Slug)
			}
			if got.Resolution != resGitRemote {
				t.Fatalf("resolution = %q", got.Resolution)
			}
		})
	}
}

func TestResolveProjectIndexKeepsCredentialsOut(t *testing.T) {
	withToken := "https://alice:" + testToken + "@github.com/o/r.git"
	plain := "https://github.com/o/r.git"
	got := resolveProjectIndex(context.Background(), remoteGit(withToken), "/work/proj")
	if want := resolveProjectIndex(context.Background(), remoteGit(plain), "/work/proj"); got != want {
		t.Fatalf("credentials change the identity: %+v vs %+v", got, want)
	}

	m := NewProjectMemory(newFake(), "u-claude", got)
	for label, text := range map[string]string{
		"slug": got.Slug, "legacy": got.Legacy, "resolution": got.Resolution, "log": m.bootstrapLine(),
	} {
		for _, secret := range []string{testToken, "alice", "github.com"} {
			if strings.Contains(text, secret) {
				t.Errorf("%s %q contains %q", label, text, secret)
			}
		}
	}
}

func TestResolveProjectEnvWins(t *testing.T) {
	isolateGit(t)
	root := newRepo(t, filepath.Join(t.TempDir(), "proj"), "git@github.com:o/proj.git")
	t.Setenv("CLAUDE_PROJECT_DIR", root)
	t.Setenv("GRAPHANN_INDEX", "Shared Notes")
	got := resolveProject(context.Background(), execGit{})
	want := projectIndex{Slug: "shared-notes", Resolution: resEnv}
	if got != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

func TestResolveProjectUsesProjectDir(t *testing.T) {
	isolateGit(t)
	root := newRepo(t, filepath.Join(t.TempDir(), "proj"), "")
	t.Setenv("GRAPHANN_INDEX", "")
	t.Setenv("CLAUDE_PROJECT_DIR", root)
	got := resolveProject(context.Background(), execGit{})
	if got.Resolution != resGitLocal || got.Legacy != "proj" {
		t.Fatalf("got %+v", got)
	}
}

func TestBootstrapProjectLegacyIndexKept(t *testing.T) {
	isolateGit(t)
	ctx := context.Background()
	root := newRepo(t, filepath.Join(t.TempDir(), "proj"), "git@github.com:o/proj.git")
	wt := filepath.Join(root, ".worktrees", "x")
	runGit(t, root, "worktree", "add", "-b", "x", wt)

	f := newFake()
	f.tenants["t_u-claude"] = true
	f.indexes["i_proj"] = "t_u-claude"

	for label, dir := range map[string]string{"main checkout": root, "worktree": wt} {
		t.Run(label, func(t *testing.T) {
			m := NewProjectMemory(f, "u-claude", resolveAt(t, dir))
			if err := m.Ensure(ctx); err != nil {
				t.Fatal(err)
			}
			if m.IndexID != "i_proj" || m.IndexSlug != "proj" {
				t.Fatalf("index = %q (%q), want i_proj", m.IndexID, m.IndexSlug)
			}
			if !strings.Contains(m.bootstrapLine(), "resolution=legacy") {
				t.Fatalf("log = %q", m.bootstrapLine())
			}
		})
	}
	if len(f.indexes) != 1 {
		t.Fatalf("indexes = %v, want only the legacy one", f.indexes)
	}
}

func TestBootstrapProjectLegacyQualifiedIDKept(t *testing.T) {
	f := newFake()
	f.tenants["t_u-claude"] = true
	f.indexes["i_u-claude-proj"] = "t_u-claude"
	m := NewProjectMemory(f, "u-claude", projectIndex{Slug: "proj-0123abcd", Legacy: "proj", Resolution: resGitRemote})
	if err := m.Ensure(context.Background()); err != nil {
		t.Fatal(err)
	}
	if m.IndexID != "i_u-claude-proj" {
		t.Fatalf("IndexID = %q, want the legacy qualified index", m.IndexID)
	}
}

func TestBootstrapProjectCreatesIdentityIndexOnce(t *testing.T) {
	isolateGit(t)
	ctx := context.Background()
	root := newRepo(t, filepath.Join(t.TempDir(), "proj"), "git@github.com:o/proj.git")
	wt := filepath.Join(root, ".worktrees", "x")
	runGit(t, root, "worktree", "add", "-b", "x", wt)
	want := resolveAt(t, root)

	f := newFake()
	var firstID string
	for _, dir := range []string{root, wt, root} {
		m := NewProjectMemory(f, "u-claude", resolveAt(t, dir))
		if err := m.Ensure(ctx); err != nil {
			t.Fatal(err)
		}
		if firstID == "" {
			firstID = m.IndexID
		}
		if m.IndexID != firstID || m.IndexID != "i_"+want.Slug {
			t.Fatalf("IndexID = %q, want i_%s", m.IndexID, want.Slug)
		}
		if !strings.Contains(m.bootstrapLine(), "resolution=git-remote") {
			t.Fatalf("log = %q", m.bootstrapLine())
		}
	}
	if len(f.indexes) != 1 {
		t.Fatalf("indexes = %v, want exactly one", f.indexes)
	}
}

func TestBootstrapProjectIdentityConflictUsesQualifiedID(t *testing.T) {
	f := newFake()
	f.tenants["t_other"] = true
	f.indexes["i_proj-0123abcd"] = "t_other"
	m := NewProjectMemory(f, "u-claude", projectIndex{Slug: "proj-0123abcd", Legacy: "proj", Resolution: resGitRemote})
	if err := m.Ensure(context.Background()); err != nil {
		t.Fatal(err)
	}
	if m.IndexID != "i_u-claude-proj-0123abcd" {
		t.Fatalf("IndexID = %q", m.IndexID)
	}
}

func TestBootstrapProjectWithoutLegacyKeepsPlainBehaviour(t *testing.T) {
	f := newFake()
	m := NewProjectMemory(f, "u-claude", projectIndex{Slug: "notes", Resolution: resDirectory})
	if err := m.Ensure(context.Background()); err != nil {
		t.Fatal(err)
	}
	if m.IndexID != "i_notes" || !strings.Contains(m.bootstrapLine(), "resolution=directory") {
		t.Fatalf("IndexID = %q, log = %q", m.IndexID, m.bootstrapLine())
	}
}

func TestIdentitySlugLength(t *testing.T) {
	long := strings.Repeat("abcdefghij", 10)
	got := identitySlug(long, "github.com/o/"+long)
	if len(got) > 64 || slugify(got) != got {
		t.Fatalf("slug %q (len %d) is not a stable 64-char identifier", got, len(got))
	}
}
