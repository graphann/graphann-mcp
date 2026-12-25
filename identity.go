package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

const (
	gitBinary = "git"
	// gitBudget is one shared time limit for all git calls of a start. The first
	// call of the macOS /usr/bin/git shim can take seconds.
	gitBudget = 5 * time.Second
	// notRepoText is what git prints, in the C locale, outside a repository.
	notRepoText = "not a git repository"
	// identityHashLen is the number of hex characters of the identity hash in a slug.
	identityHashLen = 8
	// identityNameMax keeps the slug short enough that the tenant-qualified
	// fallback id still fits slugify's 64-character cap without losing the hash.
	identityNameMax = 32
	gitSuffix       = ".git"
	worktreeKey     = "worktree "
	bareKey         = "bare"
)

// Resolution words that the startup log reports.
const (
	resEnv       = "env"
	resLegacy    = "legacy"
	resGitRemote = "git-remote"
	resGitLocal  = "git-local"
	resDirectory = "directory"
	// resCredential means that the credentials file of the HTTP mode names the index.
	resCredential = "credential"
)

var (
	errNoWorktree = errors.New("git lists no worktree")
	// errNotRepo reports that the directory is outside any git repository.
	errNotRepo = errors.New("not a git repository")
	// errGitFailed reports a git failure other than a missing git or repository.
	errGitFailed = errors.New("resolve project index")
)

// gitRunner runs one git command in dir and returns its standard output.
type gitRunner interface {
	Output(ctx context.Context, dir string, args ...string) (string, error)
}

// execGit runs the git binary found on PATH.
type execGit struct{}

// Output runs git with the caller's fixed arguments. Errors name only the git
// subcommand: arguments and output can hold a remote URL with credentials.
func (execGit) Output(ctx context.Context, dir string, args ...string) (string, error) {
	// git cannot start in a directory that does not exist, so it is not a repository.
	if st, err := os.Stat(dir); err != nil || !st.IsDir() {
		return "", fmt.Errorf("git %s: %w", args[0], errNotRepo)
	}
	cmd := exec.CommandContext(ctx, gitBinary, args...) // #nosec G204 -- binary and arguments are package constants; no user text reaches git
	cmd.Dir = dir
	// The C locale makes the "not a git repository" text match on any system.
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return "", fmt.Errorf("git %s: %w", args[0], ctxErr)
		}
		if strings.Contains(stderr.String(), notRepoText) {
			return "", fmt.Errorf("git %s: %w", args[0], errNotRepo)
		}
		return "", fmt.Errorf("git %s: %w", args[0], err)
	}
	return string(out), nil
}

// projectIndex names the index of a project and how the name was derived.
// Legacy is the name of the main worktree directory and OldDir the name of the
// project directory itself, as release 0.2.37 used it. Both are empty when git
// is not in use.
type projectIndex struct {
	Slug       string
	Legacy     string
	OldDir     string
	Resolution string
}

// gitLayout is what git reports about a project directory. remote holds the
// normalised remote with credentials already removed.
type gitLayout struct {
	name      string
	commonDir string
	remote    string
	repo      string
}

// projectDir returns the project directory from the environment, or "".
func projectDir() string {
	for _, env := range []string{"CLAUDE_PROJECT_DIR", "PWD"} {
		if v := strings.TrimSpace(os.Getenv(env)); v != "" {
			return v
		}
	}
	if cwd, err := os.Getwd(); err == nil {
		return cwd
	}
	return ""
}

// resolveProject names the project index without any network call. A missing
// git or a directory outside a repository gives the directory name; any other
// git failure is an error, so a failed call cannot move the project.
func resolveProject(ctx context.Context, git gitRunner) (projectIndex, error) {
	if strings.TrimSpace(os.Getenv("GRAPHANN_INDEX")) != "" {
		return projectIndex{Slug: resolveIndex(), Resolution: resEnv}, nil
	}
	dir := projectDir()
	if dir == "" {
		return projectIndex{Slug: resolveIndex(), Resolution: resDirectory}, nil
	}
	return resolveProjectIndex(ctx, git, dir)
}

// resolveProjectIndex derives the candidate names for the project in dir.
func resolveProjectIndex(ctx context.Context, git gitRunner, dir string) (projectIndex, error) {
	lay, err := inspectGit(ctx, git, dir)
	switch {
	case errors.Is(err, errNotRepo):
		return projectIndex{Slug: slugify(filepath.Base(dir)), Resolution: resDirectory}, nil
	case err != nil:
		return projectIndex{}, err
	}
	p := projectIndex{Legacy: slugify(lay.name), OldDir: slugify(filepath.Base(dir)), Resolution: resGitLocal}
	if lay.remote != "" {
		p.Slug, p.Resolution = identitySlug(lay.repo, lay.remote), resGitRemote
		return p, nil
	}
	p.Slug = identitySlug(lay.name, lay.commonDir)
	return p, nil
}

// gitFailure names the failed subcommand and nothing else: the cause can
// carry a remote URL or git's stderr.
func gitFailure(sub string, err error) error {
	reason := "failed"
	if errors.Is(err, context.DeadlineExceeded) {
		reason = "timed out"
	}
	return fmt.Errorf("%w: git %s %s; set GRAPHANN_INDEX to choose the index by name", errGitFailed, sub, reason)
}

// inspectGit reads the main worktree, common directory and origin of dir.
// It returns errNotRepo when git is missing or dir is outside a repository.
func inspectGit(ctx context.Context, git gitRunner, dir string) (gitLayout, error) {
	ctx, cancel := context.WithTimeout(ctx, gitBudget)
	defer cancel()
	common, err := git.Output(ctx, dir, "rev-parse", "--git-common-dir")
	if errors.Is(err, errNotRepo) || errors.Is(err, exec.ErrNotFound) {
		return gitLayout{}, errNotRepo
	}
	if err != nil {
		return gitLayout{}, gitFailure("rev-parse", err)
	}
	commonDir := strings.TrimSpace(common)
	if commonDir == "" {
		return gitLayout{}, gitFailure("rev-parse", errNoWorktree)
	}
	if !filepath.IsAbs(commonDir) {
		commonDir = filepath.Join(dir, commonDir)
	}
	// Symlinks resolve so that every path to one repository hashes the same.
	if resolved, rerr := filepath.EvalSymlinks(commonDir); rerr == nil {
		commonDir = resolved
	}

	list, err := git.Output(ctx, dir, "worktree", "list", "--porcelain")
	if err != nil {
		return gitLayout{}, gitFailure("worktree", err)
	}
	mainDir, bare := mainWorktree(list)
	if mainDir == "" {
		return gitLayout{}, gitFailure("worktree", errNoWorktree)
	}
	name := filepath.Base(mainDir)
	if bare {
		// A bare repository has no checkout; its directory name stands in.
		if trimmed := strings.TrimSuffix(name, gitSuffix); trimmed != "" {
			name = trimmed
		}
	}

	// A failed read must not look like "no remote": that would pick another index.
	url, err := git.Output(ctx, dir, "config", "--get", "--default", "", "remote.origin.url")
	if err != nil {
		return gitLayout{}, gitFailure("config", err)
	}
	lay := gitLayout{name: name, commonDir: commonDir}
	lay.remote, lay.repo = normaliseRemote(url)
	return lay, nil
}

// mainWorktree returns the first entry of `git worktree list --porcelain`,
// which git documents as the main worktree (or the bare repository).
func mainWorktree(porcelain string) (dir string, bare bool) {
	for _, line := range strings.Split(porcelain, "\n") {
		line = strings.TrimRight(line, "\r")
		switch {
		case strings.HasPrefix(line, worktreeKey) && dir == "":
			dir = strings.TrimPrefix(line, worktreeKey)
		case line == "" && dir != "":
			return dir, bare
		case line == bareKey && dir != "":
			bare = true
		}
	}
	return dir, bare
}

// normaliseRemote reduces a remote URL to "host/path" and returns it with the
// repository name. It drops the query, fragment, scheme, userinfo, port, a trailing ".git" and
// trailing slashes, and lower-cases the host. It returns empty strings when
// the URL names no repository. Credentials never leave this function.
func normaliseRemote(raw string) (canon, repo string) {
	s := strings.TrimSpace(raw)
	// Query and fragment can carry a token; cut them before any other step.
	if i := strings.IndexAny(s, "?#"); i >= 0 {
		s = s[:i]
	}
	if s == "" {
		return "", ""
	}
	var authority, path string
	scheme := false
	if i := strings.Index(s, "://"); i >= 0 {
		scheme = true
		authority, path, _ = strings.Cut(s[i+len("://"):], "/")
	} else {
		head, _, _ := strings.Cut(s, "/")
		at := strings.LastIndex(head, "@")
		if c := strings.IndexByte(head[at+1:], ':'); c >= 0 {
			authority, path = s[:at+1+c], s[at+1+c+1:]
		} else {
			path = s
		}
	}
	host := authority
	if at := strings.LastIndex(host, "@"); at >= 0 {
		host = host[at+1:]
	}
	if i := strings.LastIndex(host, ":"); scheme && i >= 0 && !strings.Contains(host[i:], "]") {
		host = host[:i]
	}
	host = strings.ToLower(host)

	path = strings.Trim(path, "/")
	path = strings.Trim(strings.TrimSuffix(path, gitSuffix), "/")
	if path == "" {
		return "", ""
	}
	repo = path[strings.LastIndex(path, "/")+1:]
	return host + "/" + path, repo
}

// identitySlug joins a readable name and a short hash of the stable key.
func identitySlug(name, key string) string {
	n := slugify(name)
	if len(n) > identityNameMax {
		n = strings.TrimRight(n[:identityNameMax], "-")
	}
	sum := sha256.Sum256([]byte(key))
	return n + "-" + hex.EncodeToString(sum[:])[:identityHashLen]
}
