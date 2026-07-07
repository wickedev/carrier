package cp

// Session working-copy read surface + promotion, ported from the BFF workspace
// manager (web/apps/bff/src/workspace/workspace.ts:179-440): path-safe tree
// listing, capped file reads, HEAD-vs-worktree diffs, the working-copy state
// summary, and the serialized promote-into-base merge. All git access shells
// out through runGit (git.ts parity), exactly like the provisioning half of
// this package.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
)

// ErrPathTraversal mirrors the BFF's PathTraversalError (workspace.ts:60-65):
// a user-supplied path resolved outside the working copy.
var ErrPathTraversal = errors.New("cp: path escapes working copy")

// ErrPromoteConflict mirrors PromoteConflictError (workspace.ts:53-58): the
// base advanced since the fork and the merge conflicts.
var ErrPromoteConflict = errors.New("cp: promote conflict")

// TreeEntry is one directory entry of a working-copy listing (contract
// TreeEntrySchema). Git is one of "A","M","D","U","clean" for files and ""
// for directories (the BFF left it undefined there — workspace.ts:209-214).
type TreeEntry struct {
	Path string
	Name string
	Dir  bool
	Git  string
}

// FileContent is a capped read of one working-copy file (contract
// FileContentSchema).
type FileContent struct {
	Path      string
	Content   string
	Truncated bool
	Binary    bool
}

// FileDiff is a file's content at HEAD vs the working tree (contract
// FileDiffSchema).
type FileDiff struct {
	Path   string
	Before string
	After  string
}

// WorkingCopyState summarizes a session working copy (contract
// WorkingCopyStateSchema). Ahead/Behind are approximated as 0, as in the BFF
// (workspace.ts:263-266).
type WorkingCopyState struct {
	Branch string // "" = unknown
	Dirty  bool
	Ahead  int
	Behind int
}

// maxFileBytes is the file-read cap (workspace.ts:231 MAX = 256 KiB).
const maxFileBytes = 256 * 1024

// resolveInside resolves a user-supplied relative path against the
// working-copy root, rejecting traversal/absolute escapes (workspace.ts:183-196).
func resolveInside(wcPath, userPath string) (string, error) {
	rootAbs, err := filepath.Abs(wcPath)
	if err != nil {
		return "", fmt.Errorf("cp: resolve working copy: %w", err)
	}
	// Node's resolve(root, p) lets an absolute p REPLACE the root; the rel
	// check below then rejects it unless it is inside the root. Mirror that.
	target := userPath
	if filepath.IsAbs(target) {
		target = filepath.Clean(target)
	} else {
		target = filepath.Join(rootAbs, target)
	}
	rel, err := filepath.Rel(rootAbs, target)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", ErrPathTraversal
	}
	return target, nil
}

// Tree lists one directory of the working copy — non-recursive, ".git"
// skipped, directories first then names ascending, per-file git status from
// `git status --porcelain` with "clean" as the default (workspace.ts:200-224).
func (w *Workspace) Tree(ctx context.Context, wcPath, dirPath string) ([]TreeEntry, error) {
	abs, err := resolveInside(wcPath, dirPath)
	if err != nil {
		return nil, err
	}
	statuses := gitStatusMap(ctx, wcPath)
	entries, err := os.ReadDir(abs)
	if err != nil {
		return nil, fmt.Errorf("cp: tree: %w", err)
	}
	rootAbs, err := filepath.Abs(wcPath)
	if err != nil {
		return nil, fmt.Errorf("cp: tree: %w", err)
	}
	out := make([]TreeEntry, 0, len(entries))
	for _, e := range entries {
		if e.Name() == ".git" {
			continue
		}
		rel, err := filepath.Rel(rootAbs, filepath.Join(abs, e.Name()))
		if err != nil {
			continue
		}
		te := TreeEntry{Path: rel, Name: e.Name(), Dir: e.IsDir()}
		if !te.Dir {
			te.Git = "clean"
			if st, ok := statuses[rel]; ok {
				te.Git = st
			}
		}
		out = append(out, te)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Dir != out[j].Dir {
			return out[i].Dir // dirs first (workspace.ts:216-222)
		}
		return out[i].Name < out[j].Name
	})
	return out, nil
}

// File reads one working-copy file, capped at maxFileBytes; binary content
// (any NUL byte) is withheld (workspace.ts:226-239).
func (w *Workspace) File(wcPath, filePath string) (FileContent, error) {
	abs, err := resolveInside(wcPath, filePath)
	if err != nil {
		return FileContent{}, err
	}
	buf, err := os.ReadFile(abs)
	if err != nil {
		return FileContent{}, fmt.Errorf("cp: file: %w", err)
	}
	fc := FileContent{
		Path:      filePath,
		Binary:    bytes.IndexByte(buf, 0) >= 0,
		Truncated: len(buf) > maxFileBytes,
	}
	if fc.Truncated {
		buf = buf[:maxFileBytes]
	}
	if !fc.Binary {
		fc.Content = string(buf)
	}
	return fc, nil
}

// Diff is a file's content at HEAD (the fork point) vs the working tree; a
// path unknown to HEAD (new file) or missing from the tree (deleted) yields
// an empty side (workspace.ts:242-255).
func (w *Workspace) Diff(ctx context.Context, wcPath, filePath string) (FileDiff, error) {
	abs, err := resolveInside(wcPath, filePath)
	if err != nil {
		return FileDiff{}, err
	}
	rootAbs, err := filepath.Abs(wcPath)
	if err != nil {
		return FileDiff{}, fmt.Errorf("cp: diff: %w", err)
	}
	rel, err := filepath.Rel(rootAbs, abs)
	if err != nil {
		return FileDiff{}, fmt.Errorf("cp: diff: %w", err)
	}
	d := FileDiff{Path: filePath}
	if out, _, code := runGit(ctx, wcPath, "show", "HEAD:"+filepath.ToSlash(rel)); code == 0 {
		d.Before = out
	}
	if buf, err := os.ReadFile(abs); err == nil {
		d.After = string(buf)
	}
	return d, nil
}

// State summarizes the working copy: dirty from `git status --porcelain`,
// branch from workingBranch or `rev-parse --abbrev-ref HEAD`, ahead/behind
// approximated as 0 (workspace.ts:257-271). A missing/broken working copy is
// an error — callers surface it as a null workingCopy, the BFF's
// `.catch(() => null)`.
func (w *Workspace) State(ctx context.Context, wcPath, workingBranch string) (WorkingCopyState, error) {
	out, stderr, code := runGit(ctx, wcPath, "status", "--porcelain")
	if code != 0 {
		return WorkingCopyState{}, fmt.Errorf("cp: working copy state: %s", strings.TrimSpace(stderr))
	}
	st := WorkingCopyState{Dirty: strings.TrimSpace(out) != ""}
	branch := workingBranch
	if branch == "" {
		b, _, _ := runGit(ctx, wcPath, "rev-parse", "--abbrev-ref", "HEAD")
		branch = strings.TrimSpace(b)
	}
	st.Branch = branch
	return st, nil
}

// gitStatusMap maps working-copy-relative paths to their porcelain status
// letters (workspace.ts:273-286); a failing git yields an empty map.
func gitStatusMap(ctx context.Context, wcPath string) map[string]string {
	m := map[string]string{}
	out, _, code := runGit(ctx, wcPath, "status", "--porcelain")
	if code != 0 {
		return m
	}
	for _, line := range strings.Split(out, "\n") {
		if strings.TrimSpace(line) == "" || len(line) < 4 {
			continue
		}
		m[strings.TrimSpace(line[3:])] = mapPorcelain(line[:2])
	}
	return m
}

// mapPorcelain collapses a porcelain XY code onto the contract GitStatus enum
// (workspace.ts:434-440).
func mapPorcelain(code string) string {
	switch {
	case strings.Contains(code, "?"):
		return "U"
	case strings.Contains(code, "D"):
		return "D"
	case strings.Contains(code, "A"):
		return "A"
	default:
		return "M"
	}
}

// ── promotion ────────────────────────────────────────────────────────────────

// lockProject serializes base mutation per project — the BFF's in-process
// promotion lock (workspace.ts:409-431). The returned func releases the lock.
func (w *Workspace) lockProject(projectID string) func() {
	w.mu.Lock()
	if w.locks == nil {
		w.locks = make(map[string]*sync.Mutex)
	}
	l := w.locks[projectID]
	if l == nil {
		l = &sync.Mutex{}
		w.locks[projectID] = l
	}
	w.mu.Unlock()
	l.Lock()
	return l.Unlock
}

// Promote commits any pending working-copy edits onto the session branch and
// merges the branch into the Project base, serialized per project
// (workspace.ts:297-339 minus the push+PR half, which needs the GitHub App
// and lives with the /api handler). Returns merged=true on success; a base
// that advanced since the fork surfaces as ErrPromoteConflict with the BFF's
// message, after aborting the merge to leave the base clean.
func (w *Workspace) Promote(ctx context.Context, projectID, basePath, wcPath, workingBranch, message string) (bool, error) {
	unlock := w.lockProject(projectID)
	defer unlock()

	// Commit pending edits onto the session branch (workspace.ts:312-317).
	_, _, _ = runGit(ctx, wcPath, "add", "-A")
	if out, _, _ := runGit(ctx, wcPath, "status", "--porcelain"); strings.TrimSpace(out) != "" {
		if err := gitOrError(ctx, wcPath, "commit", "-q", "-m", message); err != nil {
			return false, err
		}
	}

	// Fetch the branch tip from the working copy and merge it into the base
	// (workspace.ts:381-407 mergeBranchIntoBase).
	baseBranch, _, _ := runGit(ctx, basePath, "rev-parse", "--abbrev-ref", "HEAD")
	if err := gitOrError(ctx, basePath, "fetch", "-q", wcPath, workingBranch); err != nil {
		return false, err
	}
	if _, _, code := runGit(ctx, basePath, "merge", "--no-edit", "--no-ff", "FETCH_HEAD"); code != 0 {
		_, _, _ = runGit(ctx, basePath, "merge", "--abort") // leave the base clean
		return false, fmt.Errorf("%w: base '%s' advanced since fork; merge conflict",
			ErrPromoteConflict, strings.TrimSpace(baseBranch))
	}
	return true, nil
}

// PushBranch pushes the session branch to remoteURL from the working copy —
// best-effort, exactly like the BFF's tokenized push (workspace.ts:365-369:
// plain git(), exit code ignored; network-less environments simply skip).
func (w *Workspace) PushBranch(ctx context.Context, wcPath, remoteURL, branch string) {
	_, _, _ = runGit(ctx, wcPath, "push", remoteURL, branch+":"+branch)
}
