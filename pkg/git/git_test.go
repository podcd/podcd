package git

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/podcd/podcd/internal/subprocess"
)

// newUpstream creates a real local repository to clone from. A file:// remote
// exercises the same code path as a network remote, with no network and no SSH.
func newUpstream(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	dir := t.TempDir()
	run(t, dir, "init", "--quiet", "--initial-branch=main")
	run(t, dir, "config", "user.email", "test@example.com")
	run(t, dir, "config", "user.name", "podcd test")
	writeFile(t, filepath.Join(dir, "app.yaml"), "one\n")
	run(t, dir, "add", ".")
	run(t, dir, "commit", "--quiet", "-m", "first")
	return dir
}

func run(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return string(out)
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestCloneFetchAndPin(t *testing.T) {
	ctx := context.Background()
	upstream := newUpstream(t)
	repo := New("infra", upstream, "main", "", t.TempDir())

	sha, err := repo.Sync(ctx)
	if err != nil {
		t.Fatalf("first sync: %v", err)
	}
	if len(sha) != 40 {
		t.Fatalf("want a full commit sha, got %q", sha)
	}
	if _, err := os.Stat(filepath.Join(repo.Dir, "app.yaml")); err != nil {
		t.Fatalf("working tree is missing the file: %v", err)
	}

	// A second sync with no upstream change is a no-op at the same commit.
	again, err := repo.Sync(ctx)
	if err != nil {
		t.Fatalf("second sync: %v", err)
	}
	if again != sha {
		t.Fatalf("revision moved without an upstream change: %s -> %s", sha, again)
	}

	// A new commit upstream is picked up.
	writeFile(t, filepath.Join(upstream, "app.yaml"), "two\n")
	run(t, upstream, "commit", "--quiet", "-am", "second")
	moved, err := repo.Sync(ctx)
	if err != nil {
		t.Fatalf("third sync: %v", err)
	}
	if moved == sha {
		t.Fatal("the agent did not pick up the new commit")
	}
	content, err := os.ReadFile(filepath.Join(repo.Dir, "app.yaml"))
	if err != nil || string(content) != "two\n" {
		t.Fatalf("working tree was not updated: %q %v", content, err)
	}
}

func TestPinnedToATagDoesNotMove(t *testing.T) {
	ctx := context.Background()
	upstream := newUpstream(t)
	run(t, upstream, "tag", "v1.0.0")
	repo := New("infra", upstream, "v1.0.0", "", t.TempDir())

	pinned, err := repo.Sync(ctx)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(upstream, "app.yaml"), "moved on\n")
	run(t, upstream, "commit", "--quiet", "-am", "after the tag")

	still, err := repo.Sync(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if still != pinned {
		t.Fatal("a pinned tag must not follow the branch")
	}
}

func TestPinnedToACommitSha(t *testing.T) {
	ctx := context.Background()
	upstream := newUpstream(t)
	repo := New("infra", upstream, "main", "", t.TempDir())
	first, err := repo.Sync(ctx)
	if err != nil {
		t.Fatal(err)
	}

	writeFile(t, filepath.Join(upstream, "app.yaml"), "later\n")
	run(t, upstream, "commit", "--quiet", "-am", "second")

	pinned := New("infra", upstream, first, "", t.TempDir())
	got, err := pinned.Sync(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got != first {
		t.Fatalf("pinned sha resolved to %s, want %s", got, first)
	}
}

func TestUnreachableRemoteFallsBackToTheLocalCommit(t *testing.T) {
	ctx := context.Background()
	upstream := newUpstream(t)
	base := t.TempDir()
	repo := New("infra", upstream, "main", "", base)

	sha, err := repo.Sync(ctx)
	if err != nil {
		t.Fatal(err)
	}

	// The remote disappears, exactly like a network outage or a dead Git host.
	if err := os.RemoveAll(upstream); err != nil {
		t.Fatal(err)
	}

	got, err := repo.Sync(ctx)
	if !errors.Is(err, ErrOffline) {
		t.Fatalf("an unreachable remote must report ErrOffline, got: %v", err)
	}
	if got != sha {
		t.Fatalf("the agent must keep reconciling from the commit it has, got %q", got)
	}
}

// An interrupted fetch or clone is not an unreachable remote: it reports the interrupt, not ErrOffline.
func TestAnInterruptedFetchIsNotOffline(t *testing.T) {
	upstream := newUpstream(t)
	repo := New("infra", upstream, "main", "", t.TempDir())
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := repo.Sync(ctx); errors.Is(err, ErrOffline) || !errors.Is(err, context.Canceled) {
		t.Fatalf("an interrupted clone: want the interrupt, not ErrOffline, got %v", err)
	}
	if _, err := repo.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.Sync(ctx); errors.Is(err, ErrOffline) || !errors.Is(err, context.Canceled) {
		t.Fatalf("an interrupted fetch: want the interrupt, not ErrOffline, got %v", err)
	}
}

func TestUnknownRevisionIsAnError(t *testing.T) {
	ctx := context.Background()
	repo := New("infra", newUpstream(t), "no-such-branch", "", t.TempDir())
	if _, err := repo.Sync(ctx); err == nil {
		t.Fatal("a missing revision must fail rather than reconcile something arbitrary")
	}
}

func TestSubdirectoryTreePath(t *testing.T) {
	repo := New("infra", "https://example.com/x.git", "main", "clusters/prod", "/state/repos")
	want := filepath.Join("/state/repos", "infra", "clusters/prod")
	if repo.TreePath() != want {
		t.Fatalf("TreePath = %q, want %q", repo.TreePath(), want)
	}
}

func TestLocalChangesAreDiscarded(t *testing.T) {
	ctx := context.Background()
	upstream := newUpstream(t)
	repo := New("infra", upstream, "main", "", t.TempDir())
	if _, err := repo.Sync(ctx); err != nil {
		t.Fatal(err)
	}

	// Somebody edited the checkout on the host. Git is the source of truth.
	writeFile(t, filepath.Join(repo.Dir, "app.yaml"), "hand edited\n")
	writeFile(t, filepath.Join(repo.Dir, "extra.yaml"), "not in git\n")

	writeFile(t, filepath.Join(upstream, "app.yaml"), "three\n")
	run(t, upstream, "commit", "--quiet", "-am", "third")
	if _, err := repo.Sync(ctx); err != nil {
		t.Fatal(err)
	}

	content, _ := os.ReadFile(filepath.Join(repo.Dir, "app.yaml"))
	if string(content) != "three\n" {
		t.Fatalf("the local edit survived: %q", content)
	}
	if _, err := os.Stat(filepath.Join(repo.Dir, "extra.yaml")); !os.IsNotExist(err) {
		t.Fatal("an untracked file survived the checkout")
	}
}

func TestRevisionCanBeSwitchedOnAnExistingCheckout(t *testing.T) {
	ctx := context.Background()
	upstream := newUpstream(t)
	run(t, upstream, "tag", "v1")
	writeFile(t, filepath.Join(upstream, "app.yaml"), "two\n")
	run(t, upstream, "commit", "--quiet", "-am", "second")
	run(t, upstream, "checkout", "--quiet", "-b", "canary")
	writeFile(t, filepath.Join(upstream, "app.yaml"), "canary\n")
	run(t, upstream, "commit", "--quiet", "-am", "canary")
	run(t, upstream, "checkout", "--quiet", "main")

	base := t.TempDir()
	repo := New("infra", upstream, "main", "", base)
	if _, err := repo.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	for rev, want := range map[string]string{"v1": "one\n", "canary": "canary\n", "main": "two\n"} {
		repo = New("infra", upstream, rev, "", base)
		if _, err := repo.Sync(ctx); err != nil {
			t.Fatalf("switching to %s: %v", rev, err)
		}
		if got, _ := os.ReadFile(filepath.Join(repo.Dir, "app.yaml")); string(got) != want {
			t.Fatalf("at %s the tree holds %q, want %q", rev, got, want)
		}
	}
}

func TestSubdirectoryIsWhatTheAgentReads(t *testing.T) {
	ctx := context.Background()
	upstream := newUpstream(t)
	if err := os.MkdirAll(filepath.Join(upstream, "clusters", "prod"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(upstream, "clusters", "prod", "host.yaml"), "prod\n")
	run(t, upstream, "add", ".")
	run(t, upstream, "commit", "--quiet", "-m", "subdir")

	repo := New("infra", upstream, "main", "clusters/prod", t.TempDir())
	if _, err := repo.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(filepath.Join(repo.TreePath(), "host.yaml")); err != nil || string(got) != "prod\n" {
		t.Fatalf("tree path should be the subdirectory of the checkout: %q %v", got, err)
	}
}

func TestSyncIsSafeToRepeatAfterAnInterruptedClone(t *testing.T) {
	ctx := context.Background()
	upstream := newUpstream(t)
	base := t.TempDir()
	// A directory that exists but is not a repository: a clone that was cut
	// off, or a stray file. Sync must recover rather than fail forever.
	if err := os.MkdirAll(filepath.Join(base, "infra"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(base, "infra", "half.txt"), "leftover\n")
	repo := New("infra", upstream, "main", "", base)
	if _, err := repo.Sync(ctx); err != nil {
		t.Fatalf("sync over a half-made directory: %v", err)
	}
	if _, err := os.Stat(filepath.Join(repo.Dir, "app.yaml")); err != nil {
		t.Fatal("the checkout was not made")
	}
}

// A URL starting with "-" is a repository to clone, never an option to git.
func TestCloneTreatsADashURLAsARepository(t *testing.T) {
	repo := New("infra", "--version", "main", "", t.TempDir())
	err := repo.clone(context.Background())
	if err == nil || !strings.Contains(err.Error(), "repository '--version'") {
		t.Fatalf("want the clone of repository \"--version\" to fail, got %v", err)
	}
}

// A revision starting with "-" is refused before git sees it.
func TestRevisionStartingWithADashIsRefused(t *testing.T) {
	repo := New("infra", newUpstream(t), "--all", "", t.TempDir())
	if _, err := repo.Sync(context.Background()); err == nil || !strings.Contains(err.Error(), `revision "--all" is not a branch, tag or commit`) {
		t.Fatalf("want the revision refused, got %v", err)
	}
}

// #57: the clone's own local branch is frozen at the first clone. Once the remote branch is
// deleted, the revision is missing; it must never resolve to that stale local branch.
func TestADeletedRemoteBranchIsMissingNotTheFirstClone(t *testing.T) {
	ctx := context.Background()
	upstream := newUpstream(t)
	repo := New("infra", upstream, "main", "", t.TempDir())
	if _, err := repo.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(upstream, "app.yaml"), "two\n")
	run(t, upstream, "commit", "--quiet", "-am", "second")
	if _, err := repo.Sync(ctx); err != nil {
		t.Fatal(err)
	}

	run(t, upstream, "checkout", "--quiet", "-b", "other")
	run(t, upstream, "branch", "--quiet", "-D", "main")
	sha, err := repo.Sync(ctx)
	if err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("a deleted branch must be reported missing, got %s, %v", sha, err)
	}
}

// #58: a checkout broken by a killed run (not a repository, stale git locks) recovers.
func TestABrokenCheckoutRecovers(t *testing.T) {
	for name, breakIt := range map[string]func(t *testing.T, dir string){
		"HEAD deleted": func(t *testing.T, dir string) {
			if err := os.Remove(filepath.Join(dir, ".git", "HEAD")); err != nil {
				t.Fatal(err)
			}
		},
		"clone killed before the fetch line": func(t *testing.T, dir string) {
			// git clone writes the origin URL before the fetch refspec: a kill between leaves this.
			url := strings.TrimSpace(run(t, dir, "config", "--get", "remote.origin.url"))
			if err := os.RemoveAll(dir); err != nil {
				t.Fatal(err)
			}
			run(t, filepath.Dir(dir), "init", "--quiet", dir)
			run(t, dir, "config", "remote.origin.url", url)
		},
		"ref lock left by a killed fetch": func(t *testing.T, dir string) {
			writeFile(t, filepath.Join(dir, ".git", "refs", "remotes", "origin", "main.lock"), "")
		},
		"index lock left by a killed checkout": func(t *testing.T, dir string) {
			writeFile(t, filepath.Join(dir, ".git", "index.lock"), "")
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			upstream := newUpstream(t)
			repo := New("infra", upstream, "main", "", t.TempDir())
			if _, err := repo.Sync(ctx); err != nil {
				t.Fatal(err)
			}
			breakIt(t, repo.Dir)
			writeFile(t, filepath.Join(upstream, "app.yaml"), "two\n")
			run(t, upstream, "commit", "--quiet", "-am", "second")
			want := strings.TrimSpace(run(t, upstream, "rev-parse", "HEAD"))

			if sha, err := repo.Sync(ctx); err != nil || sha != want {
				t.Fatalf("Sync() = %s, %v; want %s from a fresh clone", sha, err, want)
			}
		})
	}
}

// A checkout with corrupt objects fails its fetch while the remote answers: it is cloned again, not offline.
func TestACorruptCheckoutIsClonedAgain(t *testing.T) {
	ctx := context.Background()
	upstream := newUpstream(t)
	// file://: a clone of its own objects, never hard links to upstream's.
	repo := New("infra", "file://"+upstream, "main", "", t.TempDir())
	if _, err := repo.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	packs, _ := filepath.Glob(filepath.Join(repo.Dir, ".git", "objects", "pack", "*.pack"))
	if len(packs) != 1 {
		t.Fatalf("want one pack, got %v", packs)
	}
	pack, err := os.ReadFile(packs[0])
	if err != nil {
		t.Fatal(err)
	}
	copy(pack[20:], "corrupt corrupt corrupt")
	if err := os.Chmod(packs[0], 0o600); err != nil {
		t.Fatal(err)
	}
	writeFile(t, packs[0], string(pack))

	writeFile(t, filepath.Join(upstream, "app.yaml"), "two\n")
	run(t, upstream, "commit", "--quiet", "-am", "second")
	want := strings.TrimSpace(run(t, upstream, "rev-parse", "HEAD"))
	if sha, err := repo.Sync(ctx); err != nil || sha != want {
		t.Fatalf("Sync() = %s, %v; want %s from a fresh clone", sha, err, want)
	}
}

// A corrupt loose object is cloned again too.
func TestACorruptLooseObjectIsClonedAgain(t *testing.T) {
	ctx := context.Background()
	upstream := newUpstream(t)
	repo := New("infra", "file://"+upstream, "main", "", t.TempDir())
	if _, err := repo.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(upstream, "app.yaml"), "two\n")
	run(t, upstream, "commit", "--quiet", "-am", "second")
	sha, err := repo.Sync(ctx) // a small fetch leaves loose objects
	if err != nil {
		t.Fatal(err)
	}
	loose := filepath.Join(repo.Dir, ".git", "objects", sha[:2], sha[2:])
	if err := os.Chmod(loose, 0o600); err != nil {
		t.Fatal(err)
	}
	writeFile(t, loose, "corrupt")

	writeFile(t, filepath.Join(upstream, "app.yaml"), "three\n")
	run(t, upstream, "commit", "--quiet", "-am", "third")
	want := strings.TrimSpace(run(t, upstream, "rev-parse", "HEAD"))
	if got, err := repo.Sync(ctx); err != nil || got != want {
		t.Fatalf("Sync() = %s, %v; want %s from a fresh clone", got, err, want)
	}
}

// A fetch that fails on the remote's side or runs out of time is offline, never a full clone, even while
// the remote still answers.
func TestAFailingRemoteIsNotClonedAgain(t *testing.T) {
	for name, uploadPack := range map[string]string{
		"the remote hangs up": `GIT_PROTOCOL= exec git upload-pack --advertise-refs "$@"`, // lists refs, sends no pack
		"timeout":             `sleep 5; exec git upload-pack "$@"`,
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := exec.LookPath("sh"); err != nil {
				t.Skip("no sh")
			}
			ctx := context.Background()
			upstream := newUpstream(t)
			repo := New("infra", "file://"+upstream, "main", "", t.TempDir())
			sha, err := repo.Sync(ctx)
			if err != nil {
				t.Fatal(err)
			}
			script := filepath.Join(t.TempDir(), "upload-pack")
			writeFile(t, script, "#!/bin/sh\n"+uploadPack+"\n")
			if err := os.Chmod(script, 0o755); err != nil {
				t.Fatal(err)
			}
			run(t, repo.Dir, "config", "remote.origin.uploadpack", script) // a clone would not keep it
			repo.Timeout = 2 * time.Second
			writeFile(t, filepath.Join(upstream, "app.yaml"), "two\n")
			run(t, upstream, "commit", "--quiet", "-am", "second")

			if got, err := repo.Sync(ctx); !errors.Is(err, ErrOffline) || got != sha {
				t.Fatalf("Sync() = %s, %v; want offline on %s", got, err, sha)
			}
			if out := run(t, repo.Dir, "config", "remote.origin.uploadpack"); strings.TrimSpace(out) != script {
				t.Fatalf("the checkout was cloned again")
			}
		})
	}
}

// A token in the URL never reaches an error, from the clone's command line or from git's own output.
func TestATokenInTheURLStaysOutOfErrors(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close() // nothing listens: the clone fails at once
	for _, userinfo := range []string{"s3cret", "user:s3cret"} {
		repo := New("infra", "http://"+userinfo+"@"+addr+"/infra.git", "main", "", t.TempDir())
		_, err := repo.Sync(context.Background())
		if !errors.Is(err, ErrOffline) || strings.Contains(err.Error(), "s3cret") || !strings.Contains(err.Error(), "http://***@"+addr) {
			t.Fatalf("want offline with the URL redacted, got %v", err)
		}
	}
}

// #60: a new URL that cannot be cloned leaves the old checkout and its commit in place.
func TestAFailedCloneOfANewURLKeepsTheCheckout(t *testing.T) {
	ctx := context.Background()
	upstream := newUpstream(t)
	repo := New("infra", upstream, "main", "", t.TempDir())
	sha, err := repo.Sync(ctx)
	if err != nil {
		t.Fatal(err)
	}

	repo.URL = filepath.Join(t.TempDir(), "typo.git")
	if _, err := repo.Sync(ctx); err == nil {
		t.Fatal("a URL that does not exist must fail")
	}
	if head, err := repo.Head(ctx); err != nil || head != sha {
		t.Fatalf("the old checkout must survive a failed clone: head %s, %v; want %s", head, err, sha)
	}

	repo.URL = upstream
	if got, err := repo.Sync(ctx); err != nil || got != sha {
		t.Fatalf("Sync() = %s, %v; want %s", got, err, sha)
	}
	if left, _ := filepath.Glob(filepath.Join(filepath.Dir(repo.Dir), ".*-infra")); len(left) != 0 {
		t.Fatalf("clone folders left behind: %v", left)
	}
}

// #59: a remote that accepts the connection and never answers fails in seconds, not at Timeout:
// over http, during a TLS handshake, and over git://, for a clone and for a fetch.
func TestAStalledRemoteFailsFast(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		var held []net.Conn // hold each connection open, say nothing
		for {
			c, err := ln.Accept()
			if err != nil {
				for _, c := range held {
					_ = c.Close()
				}
				return
			}
			held = append(held, c)
		}
	}()
	t.Cleanup(func(s int) func() { return func() { stallSeconds = s } }(stallSeconds))
	stallSeconds = 2
	ownLimits(t)

	for _, scheme := range []string{"http", "https", "git"} {
		url := scheme + "://" + ln.Addr().String() + "/infra.git"
		for _, fetch := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s fetch=%v", scheme, fetch), func(t *testing.T) {
				t.Parallel()
				repo := New("infra", url, "main", "", t.TempDir())
				repo.Timeout = 40 * time.Second
				var sha string
				if fetch { // a checkout whose remote goes silent
					repo.URL = newUpstream(t)
					var err error
					if sha, err = repo.Sync(context.Background()); err != nil {
						t.Fatal(err)
					}
					run(t, repo.Dir, "remote", "set-url", "origin", url)
					repo.URL = url
				}
				start := time.Now()
				got, err := repo.Sync(context.Background())
				if !errors.Is(err, ErrOffline) || got != sha {
					t.Fatalf("a stalled remote is offline and keeps the commit %q, got %q, %v", sha, got, err)
				}
				// Over http, curl's own low-speed limit may fire first, with its own message.
				stalled := errors.Is(err, subprocess.ErrStalled)
				hint := "no output for 2s; set GIT_HTTP_LOW_SPEED_TIME or http.lowSpeedTime to wait longer"
				if (scheme == "git" && !stalled) || (stalled && !strings.Contains(err.Error(), hint)) {
					t.Fatalf("a stall must name its time and how to wait longer, got %v", err)
				}
				if took := time.Since(start); took > 20*time.Second {
					t.Fatalf("a stalled remote took %s to fail", took)
				}
			})
		}
	}
}

// A run killed between clone's two renames left the checkout aside; the next pass puts it back.
func TestACheckoutMovedAsideIsPutBack(t *testing.T) {
	ctx := context.Background()
	upstream := newUpstream(t)
	repo := New("infra", upstream, "main", "", t.TempDir())
	sha, err := repo.Sync(ctx)
	if err != nil {
		t.Fatal(err)
	}
	fresh, old := repo.aside()
	if err := os.Rename(repo.Dir, old); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(fresh, 0o750); err != nil {
		t.Fatal(err)
	}

	repo.URL = filepath.Join(t.TempDir(), "down.git")
	if _, err := repo.Sync(ctx); err == nil {
		t.Fatal("a URL that does not exist must fail")
	}
	if head, err := repo.Head(ctx); err != nil || head != sha {
		t.Fatalf("the checkout moved aside must be put back: head %s, %v; want %s", head, err, sha)
	}
	if _, err := os.Stat(fresh); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a half clone must be removed: %v", err)
	}
}

// Revisions git resolved before #57 still resolve, except a local branch.
func TestRevisionFormsThatStillResolve(t *testing.T) {
	ctx := context.Background()
	upstream := newUpstream(t)
	run(t, upstream, "tag", "v1")
	want := strings.TrimSpace(run(t, upstream, "rev-parse", "HEAD"))
	for _, rev := range []string{"origin/main", "refs/tags/v1", strings.ToUpper(want), want[:5]} {
		repo := New("infra", upstream, rev, "", t.TempDir())
		if got, err := repo.Sync(ctx); err != nil || got != want {
			t.Errorf("revision %q: got %s, %v; want %s", rev, got, err, want)
		}
	}
}

// A user's own stall limits win over podcd's.
func TestStallLimitsKeepTheUsersOwn(t *testing.T) {
	ctx := context.Background()
	ownLimits(t)
	upstream := newUpstream(t)
	for _, scheme := range []string{"", "file://"} { // a path and a URL read gitconfig differently
		repo := New("infra", scheme+upstream, "main", "", t.TempDir())
		if _, err := repo.Sync(ctx); err != nil {
			t.Fatal(err)
		}
		t.Run(cmp.Or(scheme, "path"), func(t *testing.T) { stallLimitCases(t, repo) })
	}
}

func stallLimitCases(t *testing.T, repo *Repository) {
	ctx := context.Background()
	for _, c := range []struct {
		name, key, value string
		env              string
		override         bool
		stall            time.Duration
	}{
		{name: "none", override: true, stall: 30 * time.Second},
		{name: "longer http.lowSpeedTime", key: "http.lowSpeedTime", value: "600", stall: 600 * time.Second},
		{name: "shorter http.lowSpeedTime", key: "http.lowSpeedTime", value: "5", stall: 30 * time.Second},
		{name: "http.lowSpeedLimit", key: "http.lowSpeedLimit", value: "10", stall: 30 * time.Second},
		{name: "GIT_HTTP_LOW_SPEED_TIME", env: "600", stall: 600 * time.Second},
	} {
		t.Run(c.name, func(t *testing.T) {
			if c.key != "" {
				run(t, repo.Dir, "config", c.key, c.value)
				t.Cleanup(func() { run(t, repo.Dir, "config", "--unset", c.key) })
			}
			if c.env != "" {
				t.Setenv("GIT_HTTP_LOW_SPEED_TIME", c.env)
			}
			env, stall := repo.remoteEnv(ctx, repo.Dir)
			if got := slices.Contains(env, "GIT_HTTP_LOW_SPEED_LIMIT=1000"); got != c.override || stall != c.stall {
				t.Fatalf("podcd's limit set: %v, stall %s; want %v, %s", got, stall, c.override, c.stall)
			}
		})
	}
}

// ownLimits clears the low-speed limits a developer or CI may have set, in the environment or in gitconfig.
func ownLimits(t *testing.T) {
	t.Helper()
	for _, k := range []string{"GIT_HTTP_LOW_SPEED_TIME", "GIT_HTTP_LOW_SPEED_LIMIT"} {
		t.Setenv(k, "")
		_ = os.Unsetenv(k)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "gitconfig"))
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
}
