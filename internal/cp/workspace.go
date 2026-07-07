package cp

// Workspace manager: owns the on-disk filesystem for Projects and Sessions.
// Ported from the BFF's workspace manager (web/apps/bff/src/workspace/
// workspace.ts:1-159 and its git shell-out wrapper git.ts:28-58).
//
// Layout (under Root), identical to the BFF (workspace.ts:3-5):
//
//	projects/<projectId>/base            canonical Project base (clone or git init)
//	projects/<projectId>/wc/<sessionId>  per-Session isolated working copy
//
// Isolation model (workspace.ts:7-15): the base is NEVER a live session cwd.
// Each session forks its own working copy from the base — repo-bound projects
// get a `git worktree add … -b carrier/<session>` checkout; unbound projects
// get a `cp -a`-style snapshot carrying its own .git — so two sessions of one
// project never share a cwd and concurrent edits cannot corrupt the base or
// each other.

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
)

// Workspace provisions and forks project working directories under Root.
type Workspace struct {
	Root string

	// Per-project promotion lock (workspace.ts:68-69), lazily built — see
	// lockProject (files.go). Guarded by mu.
	mu    sync.Mutex
	locks map[string]*sync.Mutex
}

// projectDir is `<root>/projects/<projectId>` (workspace.ts:76-78).
func (w *Workspace) projectDir(projectID string) string {
	return filepath.Join(w.Root, "projects", projectID)
}

// BasePath is the canonical Project base directory (workspace.ts:80-82).
func (w *Workspace) BasePath(projectID string) string {
	return filepath.Join(w.projectDir(projectID), "base")
}

// ProvisionBase provisions the canonical Project base and returns its absolute
// path (workspace.ts:85-112). An empty cloneURL provisions an empty repo via
// `git init` on branch main (workspace.ts:108-110); otherwise the URL is
// cloned on the project's configured default branch — `--branch <branch>`,
// workspace.ts:96-102 — falling back to an empty init ON THAT BRANCH when the
// clone fails, mirroring the BFF's network-less fallback (workspace.ts:103-107).
// An empty branch with a cloneURL clones the remote's default branch and falls
// back to main.
//
// Idempotency follows the BFF exactly (workspace.ts:88): if `<base>/.git`
// already exists the base is returned untouched.
func (w *Workspace) ProvisionBase(ctx context.Context, projectID, cloneURL, branch string) (string, error) {
	base := w.BasePath(projectID)
	// mkdir(dirname(base), {recursive:true}) — workspace.ts:87.
	if err := os.MkdirAll(filepath.Dir(base), 0o755); err != nil {
		return "", fmt.Errorf("cp: provision base: %w", err)
	}
	// Existing repo → done (workspace.ts:88).
	if _, err := os.Stat(filepath.Join(base, ".git")); err == nil {
		return base, nil
	}

	if cloneURL != "" {
		// mkdir(base, {recursive:true}) then clone from the project dir with the
		// base as the destination, pinned to the configured default branch
		// (workspace.ts:95-102).
		if err := os.MkdirAll(base, 0o755); err != nil {
			return "", fmt.Errorf("cp: provision base: %w", err)
		}
		args := []string{"clone"}
		if branch != "" {
			args = append(args, "--branch", branch)
		}
		args = append(args, cloneURL, base)
		if _, _, code := runGit(ctx, w.projectDir(projectID), args...); code != 0 {
			// Network-less fallback: a usable empty repo on the requested branch
			// so the rest of the flow works (workspace.ts:103-107).
			if branch == "" {
				branch = "main"
			}
			if err := initEmpty(ctx, base, branch); err != nil {
				return "", err
			}
		}
	} else {
		// No repo binding → empty repo on main (workspace.ts:108-110).
		if err := initEmpty(ctx, base, "main"); err != nil {
			return "", err
		}
	}
	return base, nil
}

// initEmpty creates dir, inits a repo on branch, and seeds an empty commit so
// worktrees/branches have a base HEAD (workspace.ts:114-119).
func initEmpty(ctx context.Context, dir, branch string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("cp: init empty repo: %w", err)
	}
	if err := gitOrError(ctx, dir, "init", "-q", "-b", branch); err != nil {
		return err
	}
	return gitOrError(ctx, dir, "commit", "--allow-empty", "-q", "-m", "init")
}

// Fork forks an isolated working copy for a session from the project base and
// returns the working-copy path (workspace.ts:122-159). Repo-bound projects
// get a real, cheap, isolated `git worktree add -b carrier/<session> <wc> HEAD`
// checkout off the base HEAD (workspace.ts:132-141); unbound projects get a
// recursive snapshot copy of the base (its .git included) with a fresh
// `carrier/<session>` branch checked out at the same HEAD (workspace.ts:149-153).
func (w *Workspace) Fork(ctx context.Context, projectID, sessionID string, repoBound bool) (string, error) {
	base := w.BasePath(projectID)
	wcRoot := filepath.Join(w.projectDir(projectID), "wc")
	// mkdir(wcRoot, {recursive:true}) — workspace.ts:124.
	if err := os.MkdirAll(wcRoot, 0o755); err != nil {
		return "", fmt.Errorf("cp: fork: %w", err)
	}
	wcPath := filepath.Join(wcRoot, sessionID)
	branch := "carrier/" + sessionID // workspace.ts:130

	if repoBound {
		// workspace.ts:134-141 — gitOrThrow, so an existing wcPath (worktree add
		// refuses a non-empty destination) surfaces as an error, as in the BFF.
		if err := gitOrError(ctx, base, "worktree", "add", "-b", branch, wcPath, "HEAD"); err != nil {
			return "", err
		}
		return wcPath, nil
	}

	// Unbound: an isolated snapshot copy under its own git (workspace.ts:150).
	// Node's fs.cp(base, wcPath, {recursive:true}) overwrites into an existing
	// destination, so copy the base's CONTENTS into wcPath (`cp -a base/. wc`).
	if err := os.MkdirAll(wcPath, 0o755); err != nil {
		return "", fmt.Errorf("cp: fork: %w", err)
	}
	if out, err := exec.CommandContext(ctx, "cp", "-a", base+string(filepath.Separator)+".", wcPath).CombinedOutput(); err != nil {
		return "", fmt.Errorf("cp: fork copy failed: %v: %s", err, strings.TrimSpace(string(out)))
	}
	// Recreate a branch pointing at the same HEAD. Best-effort in the BFF
	// (plain git(), exit code ignored — workspace.ts:153), mirrored here.
	_, _, _ = runGit(ctx, wcPath, "checkout", "-q", "-b", branch)
	return wcPath, nil
}

// runGit runs `git args…` in cwd and returns (stdout, stderr, exitCode). It
// never fails on a non-zero exit — callers inspect the code — mirroring the
// BFF's git() (git.ts:12-14). The environment mirrors git.ts:36-45: prompts
// disabled and a deterministic fallback identity so commits succeed in clean
// test environments.
func runGit(ctx context.Context, cwd string, args ...string) (string, string, int) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = cwd
	env := append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	for _, kv := range [][2]string{
		{"GIT_AUTHOR_NAME", "Carrier"},
		{"GIT_AUTHOR_EMAIL", "carrier@carrier.local"},
		{"GIT_COMMITTER_NAME", "Carrier"},
		{"GIT_COMMITTER_EMAIL", "carrier@carrier.local"},
	} {
		if os.Getenv(kv[0]) == "" {
			env = append(env, kv[0]+"="+kv[1])
		}
	}
	cmd.Env = env
	var stdout, stderr strings.Builder
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	code := 0
	if err := cmd.Run(); err != nil {
		code = -1
		if ee, ok := err.(*exec.ExitError); ok {
			code = ee.ExitCode()
		}
	}
	return stdout.String(), stderr.String(), code
}

// gitOrError runs git and returns an error when it exits non-zero, carrying
// stderr (or stdout) like the BFF's gitOrThrow (git.ts:17-26).
func gitOrError(ctx context.Context, cwd string, args ...string) error {
	stdout, stderr, code := runGit(ctx, cwd, args...)
	if code != 0 {
		msg := strings.TrimSpace(stderr)
		if msg == "" {
			msg = strings.TrimSpace(stdout)
		}
		return fmt.Errorf("cp: git %s failed: %s", strings.Join(args, " "), msg)
	}
	return nil
}
