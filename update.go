package main

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	// updateInterval is the least time between two checks.
	updateInterval = 24 * time.Hour
	// updateTimeout bounds the whole request, including the connection and the body.
	updateTimeout = 5 * time.Second
	// latestReleaseURL is the only address that the check asks. GitHub answers a HEAD with a
	// redirect to the page of the latest release, and the answer has no rate limit headers.
	latestReleaseURL = "https://github.com/graphann/graphann-mcp/releases/latest"
	// releaseHost and releaseTagPrefix describe the one Location that the check accepts.
	releaseHost      = "github.com"
	releaseTagPrefix = "/graphann/graphann-mcp/releases/tag/"
	// releasePageURL is where a user finds a release when brew does not manage the binary.
	releasePageURL = "https://github.com/graphann/graphann-mcp/releases"
	// brewUpgradeCommand updates the cask. The tap is already known to a user who installed it.
	brewUpgradeCommand = "brew upgrade --cask graphann-mcp"
	// caskroomDir is the directory that Homebrew installs the files of a cask into.
	caskroomDir = "Caskroom"
	cacheSubdir = "graphann-mcp"
	stampName   = "update-check"
	// updateCheckEnv turns the check off with 0 or false. A flag overrides it.
	updateCheckEnv = "GRAPHANN_UPDATE_CHECK"
	cacheDirMode   = 0o700
	stampFileMode  = 0o600
)

// releaseTagRe is the only tag form that the check accepts: numbers only, no pre-release.
var releaseTagRe = regexp.MustCompile(`^v?(\d+)\.(\d+)\.(\d+)$`)

// semver holds the three numbers of a release.
type semver [3]int

// parseRelease reads a tag or a version of the form v1.2.3 or 1.2.3. Anything else is not a release.
func parseRelease(s string) (semver, bool) {
	m := releaseTagRe.FindStringSubmatch(s)
	if m == nil {
		return semver{}, false
	}
	var v semver
	for i := range v {
		n, err := strconv.Atoi(m[i+1])
		if err != nil {
			return semver{}, false
		}
		v[i] = n
	}
	return v, true
}

// newer reports whether v is a later release than o.
func (v semver) newer(o semver) bool {
	for i := range v {
		if v[i] != o[i] {
			return v[i] > o[i]
		}
	}
	return false
}

func (v semver) String() string { return fmt.Sprintf("v%d.%d.%d", v[0], v[1], v[2]) }

// updateChecker asks GitHub for the latest release and logs one line when it is newer. Everything
// that touches the outside is a field, so a test replaces it.
type updateChecker struct {
	client   *http.Client
	now      func() time.Time
	exe      func() (string, error)
	logf     func(format string, args ...any)
	url      string
	cacheDir string
	version  string
	timeout  time.Duration
}

// newUpdateChecker returns the checker of the running binary. It returns nil when the user cache
// directory is unknown, because the time stamp could not be kept and the check would repeat.
func newUpdateChecker(ver string) *updateChecker {
	dir, err := os.UserCacheDir()
	if err != nil {
		return nil
	}
	return &updateChecker{
		client:   noRedirectClient(&http.Client{}),
		now:      time.Now,
		exe:      os.Executable,
		url:      latestReleaseURL,
		cacheDir: dir,
		version:  ver,
		timeout:  updateTimeout,
	}
}

// noRedirectClient returns a copy of c that does not follow a redirect: the redirect is the answer.
func noRedirectClient(c *http.Client) *http.Client {
	out := *c
	out.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &out
}

// Run checks once, if a check is due. It never returns an error: a failure only means no notice.
func (c *updateChecker) Run(ctx context.Context) {
	current, ok := parseRelease(c.version)
	if !ok || c.version == devVersion {
		return
	}
	if u, err := url.Parse(c.url); err != nil || u.Scheme != "https" {
		return
	}
	if !c.due() {
		return
	}
	latest, ok := c.fetch(ctx)
	// An attempt that the end of the server cut short is not an attempt.
	if ctx.Err() != nil {
		return
	}
	c.stamp()
	if ok && latest.newer(current) {
		c.log("update: graphann-mcp %s is available (running %s). %s", latest, current, c.action())
	}
}

func (c *updateChecker) log(format string, args ...any) {
	if c.logf != nil {
		c.logf(format, args...)
		return
	}
	log.Printf(format, args...)
}

// action is the end of the notice: the brew command, or the release page.
func (c *updateChecker) action() string {
	if exe, err := c.exe(); err == nil && isHomebrewCask(exe) {
		return "Update with: " + brewUpgradeCommand
	}
	return "Release page: " + releasePageURL
}

// isHomebrewCask reports whether the binary at path lives in a Homebrew Caskroom. A link in the
// Homebrew bin directory points into the Caskroom, so the link is resolved first.
func isHomebrewCask(path string) bool {
	if path == "" {
		return false
	}
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		path = resolved
	}
	for _, part := range strings.Split(filepath.ToSlash(filepath.Clean(path)), "/") {
		if part == caskroomDir {
			return true
		}
	}
	return false
}

func (c *updateChecker) stampPath() string { return filepath.Join(c.cacheDir, cacheSubdir, stampName) }

// due reports whether the last check is a day old or more. A missing, unreadable or corrupt stamp,
// and a stamp in the future, mean that a check is due.
func (c *updateChecker) due() bool {
	raw, err := os.ReadFile(c.stampPath())
	if err != nil {
		return true
	}
	last, err := time.Parse(time.RFC3339, strings.TrimSpace(string(raw)))
	if err != nil {
		return true
	}
	age := c.now().Sub(last)
	return age < 0 || age >= updateInterval
}

// stamp keeps the time of this attempt. A failure to write is not reported: the check then runs
// again at the next start, which costs one request.
func (c *updateChecker) stamp() {
	dir := filepath.Dir(c.stampPath())
	if err := os.MkdirAll(dir, cacheDirMode); err != nil {
		return
	}
	_ = os.WriteFile(c.stampPath(), []byte(c.now().UTC().Format(time.RFC3339)), stampFileMode)
}

// fetch returns the release that the page of the latest release redirects to. Any failure gives
// false.
func (c *updateChecker) fetch(ctx context.Context) (semver, bool) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, c.url, nil)
	if err != nil {
		return semver{}, false
	}
	req.Header.Set("User-Agent", "graphann-mcp/"+strings.TrimPrefix(c.version, "v"))
	resp, err := c.client.Do(req)
	if err != nil {
		return semver{}, false
	}
	defer func() { _ = resp.Body.Close() }()
	switch resp.StatusCode {
	case http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther, http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
	default:
		return semver{}, false
	}
	return releaseFromLocation(resp.Header.Get("Location"))
}

// releaseFromLocation reads the release from the one Location that the check accepts:
// https://github.com/graphann/graphann-mcp/releases/tag/<tag>, with one tag segment and nothing
// after it.
func releaseFromLocation(location string) (semver, bool) {
	u, err := url.Parse(location)
	if err != nil || u.Scheme != "https" || u.Host != releaseHost || u.User != nil ||
		u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || strings.Contains(location, "#") || u.Opaque != "" {
		return semver{}, false
	}
	tag, ok := strings.CutPrefix(u.Path, releaseTagPrefix)
	if !ok || strings.Contains(tag, "/") {
		return semver{}, false
	}
	return parseRelease(tag)
}

// updateCheckSetting reads the off switch. The flag wins over the variable. A value other than 0,
// false, 1, true or empty is not an error: the check stays on, and the warning says so.
func updateCheckSetting(getenv func(string) string, flagOff bool) (on bool, warning string) {
	raw := strings.TrimSpace(getenv(updateCheckEnv))
	on = true
	switch strings.ToLower(raw) {
	case "", "1", "true":
	case "0", "false":
		on = false
	default:
		warning = fmt.Sprintf("%s=%q is not 0, false, 1 or true, so the update check stays on", updateCheckEnv, raw)
	}
	return on && !flagOff, warning
}
