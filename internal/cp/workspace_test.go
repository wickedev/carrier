package cp

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// gitOut runs git in dir and fails the test on a non-zero exit.
func gitOut(t *testing.T, dir string, args ...string) string {
	t.Helper()
	stdout, stderr, code := runGit(context.Background(), dir, args...)
	if code != 0 {
		t.Fatalf("git %s in %s: exit %d: %s", strings.Join(args, " "), dir, code, stderr)
	}
	return strings.TrimSpace(stdout)
}

// ProvisionBase with an empty cloneURL must `git init` an empty repo on main
// with a seed commit (workspace.ts:108-110,114-119) and be idempotent
// (workspace.ts:88 — existing .git returns the base untouched).
func TestProvisionBaseUnbound(t *testing.T) {
	ctx := context.Background()
	ws := &Workspace{Root: t.TempDir()}

	base, err := ws.ProvisionBase(ctx, "proj-1", "")
	if err != nil {
		t.Fatalf("ProvisionBase = %v", err)
	}
	if want := filepath.Join(ws.Root, "projects", "proj-1", "base"); base != want {
		t.Fatalf("base = %q, want %q", base, want)
	}
	if fi, err := os.Stat(filepath.Join(base, ".git")); err != nil || !fi.IsDir() {
		t.Fatalf(".git dir missing after init: fi=%v err=%v", fi, err)
	}
	if branch := gitOut(t, base, "rev-parse", "--abbrev-ref", "HEAD"); branch != "main" {
		t.Fatalf("branch = %q, want main", branch)
	}
	// The seed commit gives worktrees/branches a base HEAD.
	head := gitOut(t, base, "rev-parse", "HEAD")
	if head == "" {
		t.Fatal("no seed commit HEAD")
	}

	// Idempotent: a second provision returns the same path and keeps HEAD.
	again, err := ws.ProvisionBase(ctx, "proj-1", "")
	if err != nil {
		t.Fatalf("second ProvisionBase = %v", err)
	}
	if again != base {
		t.Fatalf("second base = %q, want %q", again, base)
	}
	if got := gitOut(t, base, "rev-parse", "HEAD"); got != head {
		t.Fatalf("HEAD changed on re-provision: %q -> %q", head, got)
	}
}

// Fork of an unbound project must snapshot-copy the base (files AND .git) into
// wc/<sessionId> and check out a carrier/<sessionId> branch at the same HEAD
// (workspace.ts:149-153).
func TestForkUnbound(t *testing.T) {
	ctx := context.Background()
	ws := &Workspace{Root: t.TempDir()}

	base, err := ws.ProvisionBase(ctx, "proj-1", "")
	if err != nil {
		t.Fatalf("ProvisionBase = %v", err)
	}
	// Put a committed file in the base so the copy is observable.
	if err := os.WriteFile(filepath.Join(base, "hello.txt"), []byte("hi\n"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	gitOut(t, base, "add", "hello.txt")
	gitOut(t, base, "commit", "-q", "-m", "add hello")
	baseHead := gitOut(t, base, "rev-parse", "HEAD")

	wc, err := ws.Fork(ctx, "proj-1", "sess-1", false)
	if err != nil {
		t.Fatalf("Fork = %v", err)
	}
	if want := filepath.Join(ws.Root, "projects", "proj-1", "wc", "sess-1"); wc != want {
		t.Fatalf("wc = %q, want %q", wc, want)
	}
	if b, err := os.ReadFile(filepath.Join(wc, "hello.txt")); err != nil || string(b) != "hi\n" {
		t.Fatalf("copied file = %q, %v", b, err)
	}
	// An independent repo: .git is a real directory, not a worktree link file.
	if fi, err := os.Stat(filepath.Join(wc, ".git")); err != nil || !fi.IsDir() {
		t.Fatalf(".git in unbound fork: fi=%v err=%v", fi, err)
	}
	if branch := gitOut(t, wc, "rev-parse", "--abbrev-ref", "HEAD"); branch != "carrier/sess-1" {
		t.Fatalf("fork branch = %q, want carrier/sess-1", branch)
	}
	if head := gitOut(t, wc, "rev-parse", "HEAD"); head != baseHead {
		t.Fatalf("fork HEAD = %q, want base HEAD %q", head, baseHead)
	}

	// Isolation: editing the fork must not touch the base.
	if err := os.WriteFile(filepath.Join(wc, "hello.txt"), []byte("changed\n"), 0o644); err != nil {
		t.Fatalf("write fork: %v", err)
	}
	if b, _ := os.ReadFile(filepath.Join(base, "hello.txt")); string(b) != "hi\n" {
		t.Fatalf("base file mutated by fork edit: %q", b)
	}
}

// ProvisionBase with a cloneURL (a local bare repo stands in for GitHub) must
// clone it (workspace.ts:96-102), and a repo-bound Fork must `git worktree
// add -b carrier/<sessionId>` off the base HEAD (workspace.ts:132-141):
// the working copy's .git is a gitfile link and history is shared.
func TestProvisionCloneAndRepoBoundFork(t *testing.T) {
	ctx := context.Background()

	// Build a local bare origin with one seed commit.
	origin := filepath.Join(t.TempDir(), "origin.git")
	seed := t.TempDir()
	if err := initEmpty(ctx, seed, "main"); err != nil {
		t.Fatalf("initEmpty: %v", err)
	}
	if err := os.WriteFile(filepath.Join(seed, "seed.txt"), []byte("seed\n"), 0o644); err != nil {
		t.Fatalf("write seed: %v", err)
	}
	gitOut(t, seed, "add", "seed.txt")
	gitOut(t, seed, "commit", "-q", "-m", "seed")
	seedHead := gitOut(t, seed, "rev-parse", "HEAD")
	gitOut(t, seed, "init", "--bare", "-q", "-b", "main", origin)
	gitOut(t, seed, "push", "-q", origin, "main")

	ws := &Workspace{Root: t.TempDir()}
	base, err := ws.ProvisionBase(ctx, "proj-git", origin)
	if err != nil {
		t.Fatalf("ProvisionBase(clone) = %v", err)
	}
	if head := gitOut(t, base, "rev-parse", "HEAD"); head != seedHead {
		t.Fatalf("cloned HEAD = %q, want %q", head, seedHead)
	}
	if b, err := os.ReadFile(filepath.Join(base, "seed.txt")); err != nil || string(b) != "seed\n" {
		t.Fatalf("cloned file = %q, %v", b, err)
	}

	wc, err := ws.Fork(ctx, "proj-git", "sess-9", true)
	if err != nil {
		t.Fatalf("Fork(repo-bound) = %v", err)
	}
	if want := filepath.Join(ws.Root, "projects", "proj-git", "wc", "sess-9"); wc != want {
		t.Fatalf("wc = %q, want %q", wc, want)
	}
	// A worktree's .git is a FILE ("gitdir: …"), not a directory.
	fi, err := os.Stat(filepath.Join(wc, ".git"))
	if err != nil {
		t.Fatalf(".git in worktree: %v", err)
	}
	if fi.IsDir() {
		t.Fatal(".git is a directory, want a worktree gitfile link")
	}
	if b, err := os.ReadFile(filepath.Join(wc, ".git")); err != nil || !strings.HasPrefix(string(b), "gitdir:") {
		t.Fatalf(".git gitfile = %q, %v", b, err)
	}
	if branch := gitOut(t, wc, "rev-parse", "--abbrev-ref", "HEAD"); branch != "carrier/sess-9" {
		t.Fatalf("worktree branch = %q, want carrier/sess-9", branch)
	}
	// Shared history: the worktree HEAD is the base HEAD (the seed commit).
	if head := gitOut(t, wc, "rev-parse", "HEAD"); head != seedHead {
		t.Fatalf("worktree HEAD = %q, want %q", head, seedHead)
	}
	// And the base actually lists the worktree.
	if list := gitOut(t, base, "worktree", "list"); !strings.Contains(list, "sess-9") {
		t.Fatalf("base worktree list does not include fork: %q", list)
	}

	// Forking the same session again must error (worktree add refuses an
	// existing destination — BFF gitOrThrow semantics, workspace.ts:134).
	if _, err := ws.Fork(ctx, "proj-git", "sess-9", true); err == nil {
		t.Fatal("second repo-bound Fork of same session succeeded, want error")
	}
}
