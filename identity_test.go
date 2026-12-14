package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	graphann "github.com/graphann/graphann-client-go"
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

// resolveAt resolves dir with real git and clears OldDir, which differs per directory.
func resolveAt(t *testing.T, dir string) projectIndex {
	t.Helper()
	p := resolveFull(t, dir)
	p.OldDir = ""
	return p
}

func resolveFull(t *testing.T, dir string) projectIndex {
	t.Helper()
	p, err := resolveProjectIndex(context.Background(), execGit{}, dir)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func mustResolve(t *testing.T, git gitRunner, dir string) projectIndex {
	t.Helper()
	p, err := resolveProjectIndex(context.Background(), git, dir)
	if err != nil {
		t.Fatal(err)
	}
	return p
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
		{"https://host/o/r.git?private_token=" + testToken, "host/o/r", "r"},
		{"https://host/o/r/?x=" + testToken, "host/o/r", "r"},
		{"https://host/o/r#tok=" + testToken, "host/o/r", "r"},
		{"git@host:o/r.git?token=" + testToken, "host/o/r", "r"},
		{"/srv/git/r.git?token=" + testToken, "/srv/git/r", "r"},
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
			got := mustResolve(t, remoteGit(f), "/work/proj")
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
	plain := "https://github.com/o/r.git"
	forms := []string{
		"https://alice:" + testToken + "@github.com/o/r.git",
		"https://github.com/o/r.git?private_token=" + testToken,
		"https://github.com/o/r/?x=" + testToken,
		"https://github.com/o/r#tok=" + testToken,
		"git@github.com:o/r.git?token=" + testToken,
	}
	want := mustResolve(t, remoteGit(plain), "/work/proj")
	for _, form := range forms {
		t.Run(form, func(t *testing.T) {
			got := mustResolve(t, remoteGit(form), "/work/proj")
			if got != want {
				t.Fatalf("credentials change the identity: %+v vs %+v", got, want)
			}
			m := NewProjectMemory(newFake(), "u-claude", got)
			for label, text := range map[string]string{
				"slug": got.Slug, "legacy": got.Legacy, "resolution": got.Resolution, "log": m.bootstrapLine(),
			} {
				for _, secret := range []string{testToken, "alice", "github.com", "private-token", "token"} {
					if strings.Contains(strings.ToLower(text), strings.ToLower(secret)) {
						t.Errorf("%s %q contains %q", label, text, secret)
					}
				}
			}
			// A failed origin read must not echo the URL either.
			bad := fakeGit{out: map[string]string{"rev-parse": "/work/proj/.git\n", "worktree": "worktree /work/proj\n\n"}, err: nil}
			_, err := resolveProjectIndex(context.Background(), failingConfigGit{bad, errors.New("bad " + form)}, "/work/proj")
			if err == nil || strings.Contains(err.Error(), testToken) || strings.Contains(err.Error(), "github.com") {
				t.Fatalf("error = %v, want one without the URL", err)
			}
		})
	}
}

// failingConfigGit answers like inner but fails the config call with err.
type failingConfigGit struct {
	inner fakeGit
	err   error
}

func (f failingConfigGit) Output(ctx context.Context, dir string, args ...string) (string, error) {
	if args[0] == "config" {
		return "", f.err
	}
	return f.inner.Output(ctx, dir, args...)
}

func TestResolveProjectEnvWins(t *testing.T) {
	isolateGit(t)
	root := newRepo(t, filepath.Join(t.TempDir(), "proj"), "git@github.com:o/proj.git")
	t.Setenv("CLAUDE_PROJECT_DIR", root)
	t.Setenv("GRAPHANN_INDEX", "Shared Notes")
	got, err := resolveProject(context.Background(), execGit{})
	want := projectIndex{Slug: "shared-notes", Resolution: resEnv}
	if err != nil || got != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

func TestResolveProjectUsesProjectDir(t *testing.T) {
	isolateGit(t)
	root := newRepo(t, filepath.Join(t.TempDir(), "proj"), "")
	t.Setenv("GRAPHANN_INDEX", "")
	t.Setenv("CLAUDE_PROJECT_DIR", root)
	got, err := resolveProject(context.Background(), execGit{})
	if err != nil || got.Resolution != resGitLocal || got.Legacy != "proj" {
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
	f.numDocs["i_proj"] = 1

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
	f.numDocs["i_u-claude-proj"] = 2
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

// flakyGit fails its first failures calls with err, then answers from inner.
type flakyGit struct {
	inner    gitRunner
	err      error
	failures int
}

func (f *flakyGit) Output(ctx context.Context, dir string, args ...string) (string, error) {
	if f.failures > 0 {
		f.failures--
		return "", f.err
	}
	return f.inner.Output(ctx, dir, args...)
}

// deadlineGit records the context deadline of every call.
type deadlineGit struct {
	inner     gitRunner
	deadlines []time.Time
}

func (d *deadlineGit) Output(ctx context.Context, dir string, args ...string) (string, error) {
	dl, _ := ctx.Deadline()
	d.deadlines = append(d.deadlines, dl)
	return d.inner.Output(ctx, dir, args...)
}

// countingAPI counts ListIndexes calls.
type countingAPI struct {
	*fakeAPI
	lists int
}

func (c *countingAPI) ListIndexes(ctx context.Context, tenantID string) (*graphann.ListIndexesResponse, error) {
	c.lists++
	return c.fakeAPI.ListIndexes(ctx, tenantID)
}

func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	return &buf
}

func TestResolveProjectIndexGitFailureClasses(t *testing.T) {
	leaky := errors.New("fatal: https://alice:" + testToken + "@github.com/o/r.git denied")
	okOut := map[string]string{"rev-parse": "/x/.git\n", "worktree": "worktree /x\n\n", "config": "\n"}
	cases := []struct {
		git       gitRunner
		name      string
		wantInErr string
		wantErr   bool
	}{
		{fakeGit{err: exec.ErrNotFound}, "git binary missing", "", false},
		{fakeGit{err: fmt.Errorf("git rev-parse: %w", errNotRepo)}, "not a repository", "", false},
		{fakeGit{err: leaky}, "other failure", "git rev-parse failed", true},
		{fakeGit{err: context.DeadlineExceeded}, "timeout", "timed out", true},
		{fakeGit{out: map[string]string{"rev-parse": "/x/.git\n", "worktree": "", "config": ""}}, "empty worktree list", "git worktree failed", true},
		{fakeGit{out: map[string]string{"rev-parse": "/x/.git\n", "worktree": "worktree /x\n\n"}}, "origin read fails", "git config failed", true},
		{fakeGit{out: okOut}, "git works, no remote", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := resolveProjectIndex(context.Background(), tc.git, "/home/u/Some Project")
			if tc.wantErr {
				if err == nil || !errors.Is(err, errGitFailed) {
					t.Fatalf("err = %v, want errGitFailed", err)
				}
				for _, want := range []string{tc.wantInErr, "GRAPHANN_INDEX"} {
					if !strings.Contains(err.Error(), want) {
						t.Errorf("error %q lacks %q", err, want)
					}
				}
				for _, secret := range []string{testToken, "alice", "github.com", "denied"} {
					if strings.Contains(err.Error(), secret) {
						t.Errorf("error %q leaks %q", err, secret)
					}
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			switch tc.name {
			case "git works, no remote":
				if got.Resolution != resGitLocal {
					t.Fatalf("got %+v, want git-local", got)
				}
			default:
				want := projectIndex{Slug: "some-project", Resolution: resDirectory}
				if got != want {
					t.Fatalf("got %+v, want %+v", got, want)
				}
			}
		})
	}
}

func TestExecGitMissingBinaryIsDirectoryMode(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	dir := mkdir(t, filepath.Join(t.TempDir(), "Plain Dir"))
	got, err := resolveProjectIndex(context.Background(), execGit{}, dir)
	want := projectIndex{Slug: "plain-dir", Resolution: resDirectory}
	if err != nil || got != want {
		t.Fatalf("got %+v, %v; want %+v", got, err, want)
	}
}

func TestGitCallsShareOneBudget(t *testing.T) {
	d := &deadlineGit{inner: remoteGit("https://github.com/o/r")}
	start := time.Now()
	mustResolve(t, d, "/work/proj")
	if len(d.deadlines) != 3 {
		t.Fatalf("git calls = %d, want 3", len(d.deadlines))
	}
	for i, dl := range d.deadlines {
		if !dl.Equal(d.deadlines[0]) {
			t.Errorf("call %d deadline differs: one budget expected", i)
		}
	}
	if left := d.deadlines[0].Sub(start); left > gitBudget+time.Second || left < gitBudget-time.Second {
		t.Errorf("budget = %v, want about %v", left, gitBudget)
	}
	if gitBudget != 5*time.Second {
		t.Errorf("gitBudget = %v, want 5s", gitBudget)
	}
}

func TestEnsureGitFailureKeepsIndex(t *testing.T) {
	ctx := context.Background()
	f := newFake()
	f.tenants["t_u-claude"] = true
	f.indexes["i_proj"] = "t_u-claude"
	f.numDocs["i_proj"] = 3
	git := &flakyGit{inner: remoteGit("https://github.com/o/proj"), err: errors.New("exit status 128"), failures: 1}
	m := NewResolvingMemory(f, "u-claude", func(ctx context.Context) (projectIndex, error) {
		return resolveProjectIndex(ctx, git, "/work/proj")
	})

	if err := m.Ensure(ctx); !errors.Is(err, errGitFailed) {
		t.Fatalf("first Ensure err = %v, want errGitFailed", err)
	}
	if len(f.indexes) != 1 || len(f.tenants) != 1 {
		t.Fatalf("failed start changed the server: indexes=%v tenants=%v", f.indexes, f.tenants)
	}
	if err := m.Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	if m.IndexID != "i_proj" || m.indexSlug() != "proj" {
		t.Fatalf("index = %q (%q), want the legacy index with documents", m.IndexID, m.indexSlug())
	}
	if len(f.indexes) != 1 {
		t.Fatalf("indexes = %v, want only the legacy one", f.indexes)
	}
}

func TestBootstrapProjectLookupOrder(t *testing.T) {
	const ident = "proj-0123abcd"
	p := projectIndex{Slug: ident, Legacy: "proj", Resolution: resGitRemote}
	cases := []struct {
		setup   func(f *fakeAPI)
		name    string
		wantID  string
		wantRes string
		wantNew bool
	}{
		{func(f *fakeAPI) {}, "nothing exists: create identity", "i_" + ident, resGitRemote, true},
		{func(f *fakeAPI) { f.indexes["i_proj"] = "t_u-claude" }, "empty legacy loses", "i_" + ident, resGitRemote, true},
		{func(f *fakeAPI) { f.indexes["i_proj"] = "t_u-claude"; f.numDocs["i_proj"] = 1 }, "legacy with one document wins", "i_proj", resLegacy, false},
		{func(f *fakeAPI) { f.indexes["i_u-claude-proj"] = "t_u-claude"; f.numDocs["i_u-claude-proj"] = 4 }, "qualified legacy with documents wins", "i_u-claude-proj", resLegacy, false},
		{func(f *fakeAPI) {
			f.indexes["i_proj"] = "t_u-claude"
			f.numDocs["i_proj"] = 9
			f.indexes["i_"+ident] = "t_u-claude"
		}, "existing identity beats non-empty legacy", "i_" + ident, resGitRemote, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFake()
			f.tenants["t_u-claude"] = true
			tc.setup(f)
			before := len(f.indexes)
			m := NewProjectMemory(f, "u-claude", p)
			if err := m.Ensure(context.Background()); err != nil {
				t.Fatal(err)
			}
			if m.IndexID != tc.wantID || !strings.Contains(m.bootstrapLine(), "resolution="+tc.wantRes) {
				t.Fatalf("IndexID = %q, log = %q; want %q, %q", m.IndexID, m.bootstrapLine(), tc.wantID, tc.wantRes)
			}
			if created := len(f.indexes) - before; (created == 1) != tc.wantNew || created > 1 {
				t.Fatalf("created %d indexes, want new = %v", created, tc.wantNew)
			}
		})
	}
}

func TestEnsureHintsAtOldDirectoryIndex(t *testing.T) {
	p := projectIndex{Slug: "proj-0123abcd", Legacy: "proj", OldDir: "x", Resolution: resGitRemote}
	cases := []struct {
		setup func(f *fakeAPI)
		name  string
		want  string
	}{
		{func(f *fakeAPI) { f.indexes["i_x"] = "t_u-claude"; f.numDocs["i_x"] = 3 }, "non-empty old index", `index "x" holds 3 memories`},
		{func(f *fakeAPI) { f.indexes["i_x"] = "t_u-claude" }, "empty old index", ""},
		{func(f *fakeAPI) {}, "no old index", ""},
		{func(f *fakeAPI) { f.indexes["i_x"] = "t_other"; f.numDocs["i_x"] = 3 }, "old index of another tenant", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			buf := captureLog(t)
			f := newFake()
			f.tenants["t_u-claude"] = true
			tc.setup(f)
			api := &countingAPI{fakeAPI: f}
			if err := NewProjectMemory(api, "u-claude", p).Ensure(context.Background()); err != nil {
				t.Fatal(err)
			}
			out := buf.String()
			if tc.want == "" {
				if strings.Contains(out, "GRAPHANN_INDEX") {
					t.Fatalf("unexpected hint: %q", out)
				}
			} else if !strings.Contains(out, tc.want) || !strings.Contains(out, "GRAPHANN_INDEX=x") {
				t.Fatalf("log = %q, want %q and GRAPHANN_INDEX=x", out, tc.want)
			}
			if api.lists != 1 {
				t.Fatalf("ListIndexes calls = %d, want 1", api.lists)
			}
		})
	}
}

func TestEnsureNoHintWhenOldIndexIsChosen(t *testing.T) {
	buf := captureLog(t)
	f := newFake()
	f.tenants["t_u-claude"] = true
	f.indexes["i_proj"] = "t_u-claude"
	f.numDocs["i_proj"] = 2
	p := projectIndex{Slug: "proj-0123abcd", Legacy: "proj", OldDir: "proj", Resolution: resGitRemote}
	if err := NewProjectMemory(f, "u-claude", p).Ensure(context.Background()); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(buf.String(), "GRAPHANN_INDEX") {
		t.Fatalf("hint for the chosen index: %q", buf.String())
	}
}

func TestResolveProjectIndexMissingDirectoryIsDirectoryMode(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "Gone Project")
	p, err := resolveProjectIndex(context.Background(), execGit{}, dir)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if p.Slug != "gone-project" || p.Resolution != resDirectory {
		t.Errorf("got slug %q resolution %q, want gone-project and %q", p.Slug, p.Resolution, resDirectory)
	}
}
