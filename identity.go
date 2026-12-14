package main

import (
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
	// gitTimeout bounds each git call so a hung git cannot block startup.
	gitTimeout = 2 * time.Second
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
)

var errNoWorktree = errors.New("git lists no worktree")

// gitRunner runs one git command in dir and returns its standard output.
type gitRunner interface {
	Output(ctx context.Context, dir string, args ...string) (string, error)
}

// execGit runs the git binary found on PATH.
type execGit struct{}

// Output runs git with the caller's fixed arguments. Errors name only the git
// subcommand: arguments and output can hold a remote URL with credentials.
func (execGit) Output(ctx context.Context, dir string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, gitTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, gitBinary, args...) // #nosec G204 -- binary and arguments are package constants; no user text reaches git
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git %s: %w", args[0], err)
	}
	return string(out), nil
}

// projectIndex names the index of a project and how the name was derived.
// Legacy is the pre-identity name; it is empty when it equals Slug.
type projectIndex struct {
	Slug       string
	Legacy     string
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

// resolveProject names the project index without any network call.
// Git failures fall back to the directory base name; they never fail startup.
func resolveProject(ctx context.Context, git gitRunner) projectIndex {
	if strings.TrimSpace(os.Getenv("GRAPHANN_INDEX")) != "" {
		return projectIndex{Slug: resolveIndex(), Resolution: resEnv}
	}
	dir := projectDir()
	if dir == "" {
		return projectIndex{Slug: resolveIndex(), Resolution: resDirectory}
	}
	return resolveProjectIndex(ctx, git, dir)
}

// resolveProjectIndex derives the candidate names for the project in dir.
func resolveProjectIndex(ctx context.Context, git gitRunner, dir string) projectIndex {
	lay, err := inspectGit(ctx, git, dir)
	if err != nil {
		return projectIndex{Slug: slugify(filepath.Base(dir)), Resolution: resDirectory}
	}
	legacy := slugify(lay.name)
	if lay.remote != "" {
		return projectIndex{Slug: identitySlug(lay.repo, lay.remote), Legacy: legacy, Resolution: resGitRemote}
	}
	return projectIndex{Slug: identitySlug(lay.name, lay.commonDir), Legacy: legacy, Resolution: resGitLocal}
}

// inspectGit reads the main worktree, common directory and origin of dir.
func inspectGit(ctx context.Context, git gitRunner, dir string) (gitLayout, error) {
	common, err := git.Output(ctx, dir, "rev-parse", "--git-common-dir")
	if err != nil {
		return gitLayout{}, err
	}
	commonDir := strings.TrimSpace(common)
	if commonDir == "" {
		return gitLayout{}, errNoWorktree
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
		return gitLayout{}, err
	}
	mainDir, bare := mainWorktree(list)
	if mainDir == "" {
		return gitLayout{}, errNoWorktree
	}
	name := filepath.Base(mainDir)
	if bare {
		// A bare repository has no checkout; its directory name stands in.
		if trimmed := strings.TrimSuffix(name, gitSuffix); trimmed != "" {
			name = trimmed
		}
	}

	lay := gitLayout{name: name, commonDir: commonDir}
	// An unreadable remote only means "no remote": the local identity still works.
	if url, uerr := git.Output(ctx, dir, "config", "--get", "--default", "", "remote.origin.url"); uerr == nil {
		lay.remote, lay.repo = normaliseRemote(url)
	}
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
// repository name. It drops the scheme, userinfo, port, a trailing ".git" and
// trailing slashes, and lower-cases the host. It returns empty strings when
// the URL names no repository. Credentials never leave this function.
func normaliseRemote(raw string) (canon, repo string) {
	s := strings.TrimSpace(raw)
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
