// Package git keeps a local checkout pinned to an exact commit, via the git
// binary so the host's existing auth (ssh, credential helpers) works.
package git

import (
	"cmp"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/podcd/podcd/internal/subprocess"
)

// ErrOffline: remote unreachable; the existing checkout may still be used.
var ErrOffline = errors.New("git remote unreachable")

var shaRE = regexp.MustCompile(`^(?i)[0-9a-f]{7,40}$`)

// stallSeconds: a remote that sends nothing for this long, or an http(s) transfer below 1000 bytes/s, has stalled.
var stallSeconds = 30

// Repository is a local checkout of one remote repository.
type Repository struct {
	Name     string
	URL      string
	Revision string // branch, tag or commit
	Subdir   string // optional subdirectory containing the YAML
	Dir      string // local checkout path
	Insecure bool

	// Auth holds the read credentials for a private repository.
	Auth Auth

	// Timeout bounds any single git invocation.
	Timeout time.Duration
}

// Auth is a read credential for one repository.
type Auth struct {
	Username string
	Token    string // the resolved value; set before every Sync

	SSHKeyPath        string
	SSHKnownHostsPath string
}

// DefaultUsername pairs with a token when none is set: x-access-token on
// GitHub, oauth2 elsewhere. GitLab deploy tokens need an explicit username.
func DefaultUsername(url string) string {
	if strings.Contains(url, "github.com") {
		return "x-access-token"
	}
	return "oauth2"
}

// New returns a repository that will be checked out under baseDir.
func New(name, url, revision, subdir, baseDir string) *Repository {
	if revision == "" {
		revision = "main"
	}
	return &Repository{
		Name:     name,
		URL:      url,
		Revision: revision,
		Subdir:   subdir,
		Dir:      filepath.Join(baseDir, name),
		Timeout:  5 * time.Minute,
	}
}

// TreePath is the directory holding the configuration documents.
func (r *Repository) TreePath() string {
	if r.Subdir == "" {
		return r.Dir
	}
	return filepath.Join(r.Dir, r.Subdir)
}

// Exists reports whether a usable local checkout is already present.
func (r *Repository) Exists() bool {
	_, err := os.Stat(filepath.Join(r.Dir, ".git"))
	return err == nil
}

// Fetch clones or fetches the remote's refs; network failures wrap ErrOffline, an interrupt does not.
// The checkout is a cache: a broken one, or one of another URL, is cloned again,
// into a sibling folder swapped in only once the clone succeeded, so a failure never loses the commit on disk.
func (r *Repository) Fetch(ctx context.Context) error {
	r.recover()
	if !r.Exists() {
		return r.clone(ctx)
	}
	// --git-dir: a broken .git must fail here, not be skipped for a repository in a parent folder.
	origin, err := r.run(ctx, "--git-dir="+filepath.Join(r.Dir, ".git"), "config", "--get-regexp", `^remote\.origin\.(url|fetch)$`)
	if err != nil || !strings.Contains(origin, "remote.origin.fetch ") || !strings.Contains(origin+"\n", "remote.origin.url "+r.URL+"\n") {
		// Not a repository (a clone killed half-way, a deleted HEAD) or another URL.
		return r.clone(ctx)
	}
	if _, err := r.remote(ctx, r.Dir, "fetch", "--progress", "--prune", "--tags", "--force", "origin"); err != nil {
		if ctx.Err() == nil && !errors.Is(err, subprocess.ErrStalled) && corrupt(err) {
			return r.clone(ctx)
		}
		return r.fetchErr(ctx, "repository "+r.Name, err)
	}
	return nil
}

// corruptMarkers are git's own messages for objects the checkout cannot read.
var corruptMarkers = []string{
	"fatal: bad object ",                 // a ref names an unreadable object
	") is corrupt",                       // fatal: loose|packed object <sha> (stored in <path>) is corrupt
	"error: object file ",                // error: object file <path> is empty
	"did not send all necessary objects", // the checkout lacks objects its refs need
}

// corrupt reports whether a failed fetch names a broken local object. Only that is worth a clone: a
// remote error, a dropped link, a timeout or a full disk would fail the clone the same way, every pass.
func corrupt(err error) bool {
	msg := err.Error()
	if strings.Contains(msg, "No space left on device") {
		return false
	}
	for line := range strings.SplitSeq(msg, "\n") {
		if strings.Contains(line, "remote: ") { // the server's own output
			continue
		}
		for _, m := range corruptMarkers {
			if strings.Contains(line, m) {
				return true
			}
		}
	}
	return false
}

// fetchErr wraps a failed fetch or clone in ErrOffline, unless the caller cancelled it: an interrupted
// command is not an unreachable remote.
func (r *Repository) fetchErr(ctx context.Context, what string, err error) error {
	if errors.Is(ctx.Err(), context.Canceled) {
		return fmt.Errorf("%s: interrupted: %w", what, ctx.Err())
	}
	return fmt.Errorf("%w: %s: %w", ErrOffline, what, redacted{err})
}

// userinfoRE matches the user and token of a URL.
var userinfoRE = regexp.MustCompile(`://[^/@\s]+@`)

// redacted hides any URL's user and token in an error's text, as git's command line and output carry them.
type redacted struct{ err error }

func (e redacted) Error() string { return userinfoRE.ReplaceAllString(e.err.Error(), "://***@") }
func (e redacted) Unwrap() error { return e.err }

// recover undoes what a killed run left: a checkout moved aside mid-swap, a half clone, git lock files.
// Callers hold the checkout lock, so no other git runs in Dir.
func (r *Repository) recover() {
	fresh, old := r.aside()
	if _, err := os.Stat(r.Dir); errors.Is(err, os.ErrNotExist) {
		_ = os.Rename(old, r.Dir)
	}
	_ = os.RemoveAll(fresh)
	root, err := os.OpenRoot(filepath.Join(r.Dir, ".git"))
	if err != nil {
		return
	}
	defer func() { _ = root.Close() }()
	_ = fs.WalkDir(root.FS(), ".", func(p string, d fs.DirEntry, err error) error {
		switch {
		case err != nil:
			return err
		case d.IsDir() && p == "objects":
			return fs.SkipDir
		case !d.IsDir() && strings.HasSuffix(p, ".lock"):
			_ = root.Remove(p)
		}
		return nil
	})
}

// aside names the sibling folders clone swaps through.
func (r *Repository) aside() (fresh, old string) {
	parent, base := filepath.Split(r.Dir)
	return filepath.Join(parent, ".clone-"+base), filepath.Join(parent, ".old-"+base)
}

// clone clones into a sibling folder and swaps it in only on success: the checkout on disk stays usable
// until then, whatever the remote does.
func (r *Repository) clone(ctx context.Context) error {
	parent := filepath.Dir(r.Dir)
	fresh, old := r.aside()
	if err := os.MkdirAll(filepath.Dir(r.Dir), 0o755); err != nil {
		return err
	}
	for _, dir := range []string{fresh, old} { // leftovers of a run killed mid-clone or mid-swap
		if err := os.RemoveAll(dir); err != nil {
			return err
		}
	}
	args := []string{"clone", "--progress", "--", r.URL, fresh} // "--": a URL starting with "-" is not an option
	if _, err := r.remote(ctx, parent, args...); err != nil {
		_ = os.RemoveAll(fresh)
		return r.fetchErr(ctx, "cloning "+r.Name, err)
	}
	if err := os.Rename(r.Dir, old); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("repository %s: moving the old checkout aside: %w", r.Name, err)
	}
	if err := os.Rename(fresh, r.Dir); err != nil {
		return fmt.Errorf("repository %s: putting the new checkout in place: %w", r.Name, err)
	}
	return os.RemoveAll(old)
}

// Resolve turns the revision into a commit sha, from the local checkout only.
func (r *Repository) Resolve(ctx context.Context) (string, error) {
	// No branch, tag or sha starts with "-"; refused rather than handed to git as an option.
	if strings.HasPrefix(r.Revision, "-") {
		return "", fmt.Errorf("repository %s: revision %q is not a branch, tag or commit", r.Name, r.Revision)
	}
	// Never a local branch: the clone's own one is frozen at the first clone, and would win once the
	// remote branch is deleted.
	candidates := []string{
		"refs/remotes/origin/" + r.Revision,
		"refs/tags/" + r.Revision,
	}
	if shaRE.MatchString(r.Revision) {
		candidates = append([]string{r.Revision}, candidates...)
	}
	// The bare name still covers origin/x, refs/tags/x and short shas, unless git reads it as a local branch.
	if full, _ := r.run(ctx, "rev-parse", "--symbolic-full-name", r.Revision); !strings.HasPrefix(full, "refs/heads/") {
		candidates = append(candidates, r.Revision)
	}
	for _, c := range candidates {
		out, err := r.run(ctx, "rev-parse", "--verify", "--quiet", c+"^{commit}")
		if err == nil {
			if sha := strings.TrimSpace(out); sha != "" {
				return sha, nil
			}
		}
	}
	return "", fmt.Errorf("repository %s: revision %q not found (no such branch, tag or commit)", r.Name, r.Revision)
}

// Head returns the commit currently checked out.
func (r *Repository) Head(ctx context.Context) (string, error) {
	out, err := r.run(ctx, "rev-parse", "--verify", "HEAD")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(out), nil
}

// Checkout puts the working tree at a commit and removes untracked files.
func (r *Repository) Checkout(ctx context.Context, sha string) error {
	if _, err := r.run(ctx, "-c", "advice.detachedHead=false", "checkout", "--force", "--detach", sha); err != nil {
		return fmt.Errorf("repository %s: checking out %s: %w", r.Name, sha, err)
	}
	if _, err := r.run(ctx, "clean", "-ffdx"); err != nil {
		return fmt.Errorf("repository %s: cleaning worktree: %w", r.Name, err)
	}
	return nil
}

// Sync fetches, resolves and checks out the revision, returning the commit.
// Offline with an existing checkout, it returns that commit plus ErrOffline.
func (r *Repository) Sync(ctx context.Context) (string, error) {
	fetchErr := r.Fetch(ctx)
	if fetchErr != nil {
		if !errors.Is(fetchErr, ErrOffline) || !r.Exists() {
			return "", fetchErr
		}
		head, err := r.Head(ctx)
		if err != nil {
			return "", fetchErr
		}
		return head, fetchErr
	}
	sha, err := r.Resolve(ctx)
	if err != nil {
		return "", err
	}
	head, err := r.Head(ctx)
	if err != nil || head != sha {
		if err := r.Checkout(ctx, sha); err != nil {
			return "", err
		}
	}
	return sha, nil
}

// ShortLog returns a one-line description of a commit, for logs a human reads.
func (r *Repository) ShortLog(ctx context.Context, sha string) string {
	out, err := r.run(ctx, "show", "--no-patch", "--format=%h %s", sha)
	if err != nil {
		return sha
	}
	return strings.TrimSpace(out)
}

func (r *Repository) run(ctx context.Context, args ...string) (string, error) {
	return r.runIn(ctx, r.Dir, r.env(), 0, args...)
}

// remote runs a git command that talks to the remote, killed once it prints nothing for the stall time.
// The low-speed limit misses a remote that never answers (a TLS handshake, git://), so commands that
// transfer report --progress: a live transfer keeps printing, a silent remote does not.
func (r *Repository) remote(ctx context.Context, dir string, args ...string) (string, error) {
	env, stall := r.remoteEnv(ctx, dir)
	out, err := r.runIn(ctx, dir, env, stall, args...)
	if errors.Is(err, subprocess.ErrStalled) { // a healthy remote silent for longer shows up as offline
		err = fmt.Errorf("%w; set GIT_HTTP_LOW_SPEED_TIME or http.lowSpeedTime to wait longer", err)
	}
	return out, err
}

// remoteEnv adds podcd's low-speed limit unless the user set one, in the environment or in gitconfig, and
// returns the stall time: GIT_HTTP_LOW_SPEED_TIME if set, else the longer of http.lowSpeedTime and 30 s.
func (r *Repository) remoteEnv(ctx context.Context, dir string) ([]string, time.Duration) {
	env := r.env()
	own := os.Getenv("GIT_HTTP_LOW_SPEED_TIME") != "" || os.Getenv("GIT_HTTP_LOW_SPEED_LIMIT") != ""
	stall := stallSeconds
	args := []string{"config", "--get-urlmatch", "http", r.URL}
	if !strings.Contains(r.URL, "://") { // a path or scp-like ssh: no URL to match
		args = []string{"config", "--get-regexp", `^http\.lowspeed(time|limit)$`}
	}
	cfg, _ := r.runIn(ctx, dir, env, 0, args...) // exit 1: none set
	for line := range strings.Lines(cfg) {
		key, value, _ := strings.Cut(strings.TrimSpace(line), " ")
		switch key {
		case "http.lowspeedtime":
			own = true
			if s, err := strconv.Atoi(value); err == nil {
				stall = max(stall, s)
			}
		case "http.lowspeedlimit":
			own = true
		}
	}
	if s, err := strconv.Atoi(os.Getenv("GIT_HTTP_LOW_SPEED_TIME")); err == nil && s > 0 {
		stall = s
	}
	if !own { // an http(s) transfer that slows to a trickle fails in about 30 s, not at the end of Timeout
		env = append(env, "GIT_HTTP_LOW_SPEED_LIMIT=1000", "GIT_HTTP_LOW_SPEED_TIME="+strconv.Itoa(stallSeconds))
	}
	return env, time.Duration(stall) * time.Second
}

func (r *Repository) runIn(ctx context.Context, dir string, env []string, stall time.Duration, args ...string) (string, error) {
	return subprocess.Run(ctx, subprocess.Command{
		Bin: "git", Args: args, Dir: dir, Env: env, Timeout: cmp.Or(r.Timeout, 5*time.Minute), Stall: stall,
	})
}

// env builds a non-interactive environment for git, so a missing credential fails instead of hanging.
func (r *Repository) env() []string {
	base := os.Environ()
	env := make([]string, 0, len(base)+8)

	for _, kv := range base {
		key, _, _ := strings.Cut(kv, "=")

		// drop inherited askpass helpers and credential UIs
		switch key {
		case "GIT_ASKPASS",
			"GIT_TERMINAL_PROMPT",
			"GCM_INTERACTIVE",
			"SSH_ASKPASS":
			continue
		}

		env = append(env, kv)
	}

	env = append(env,
		"GIT_TERMINAL_PROMPT=0",
		"GIT_ASKPASS=",
		"GCM_INTERACTIVE=never",
		"LC_ALL=C",
	)

	ssh := "ssh -o BatchMode=yes -o ConnectTimeout=15 -o ServerAliveInterval=15 -o ServerAliveCountMax=2"
	if r.Auth.SSHKeyPath != "" {
		ssh += " -o IdentitiesOnly=yes -i " + shellQuote(r.Auth.SSHKeyPath)
	}
	if r.Auth.SSHKnownHostsPath != "" {
		ssh += " -o UserKnownHostsFile=" + shellQuote(r.Auth.SSHKnownHostsPath)
	}
	if r.Insecure {
		ssh += " -o StrictHostKeyChecking=no"
		env = append(env, "GIT_SSL_NO_VERIFY=true")
	}
	env = append(env, "GIT_SSH_COMMAND="+ssh)

	return r.authConfig(env)
}

// authConfig appends (after any inherited GIT_CONFIG_COUNT entries) an
// Authorization header scoped to this repository's URL, never sent elsewhere.
func (r *Repository) authConfig(env []string) []string {
	if r.Auth.Token == "" {
		return env
	}
	username := r.Auth.Username
	if username == "" {
		username = DefaultUsername(r.URL)
	}
	basic := base64.StdEncoding.EncodeToString([]byte(username + ":" + r.Auth.Token))

	count := 0
	kept := env[:0:0]
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, "GIT_CONFIG_COUNT="); ok {
			count, _ = strconv.Atoi(v)
			continue
		}
		kept = append(kept, kv)
	}
	n := strconv.Itoa(count)
	return append(kept,
		"GIT_CONFIG_COUNT="+strconv.Itoa(count+1),
		"GIT_CONFIG_KEY_"+n+"=http."+r.URL+".extraheader",
		"GIT_CONFIG_VALUE_"+n+"=Authorization: Basic "+basic,
	)
}

// shellQuote makes a path safe inside GIT_SSH_COMMAND, which git hands to a shell.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
