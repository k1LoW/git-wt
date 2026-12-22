package git

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/k1LoW/exec"
)

// DetachedMarker is used to indicate a detached HEAD state.
// This is an invalid branch name to avoid confusion with actual branch names.
const DetachedMarker = "[detached]"

// Worktree represents a git worktree.
type Worktree struct {
	Path   string
	Branch string
	Head   string
	Bare   bool
}

// ListWorktrees returns a list of all worktrees.
func ListWorktrees(ctx context.Context) ([]Worktree, error) {
	cmd, err := gitCommand(ctx, "worktree", "list", "--porcelain")
	if err != nil {
		return nil, err
	}
	out, err := cmd.Output()
	if err != nil {
		return nil, err
	}

	var worktrees []Worktree
	var current Worktree

	scanner := bufio.NewScanner(strings.NewReader(string(out)))
	for scanner.Scan() {
		line := scanner.Text()

		if line == "" {
			if current.Path != "" {
				worktrees = append(worktrees, current)
			}
			current = Worktree{}
			continue
		}

		switch {
		case strings.HasPrefix(line, "worktree "):
			current.Path = strings.TrimPrefix(line, "worktree ")
		case strings.HasPrefix(line, "HEAD "):
			head := strings.TrimPrefix(line, "HEAD ")
			if len(head) >= 7 {
				current.Head = head[:7]
			} else {
				current.Head = head
			}
		case strings.HasPrefix(line, "branch "):
			branch := strings.TrimPrefix(line, "branch ")
			// Remove refs/heads/ prefix
			current.Branch = strings.TrimPrefix(branch, "refs/heads/")
		case line == "bare":
			current.Bare = true
		case line == "detached":
			current.Branch = DetachedMarker
		}
	}

	// Add the last worktree if exists
	if current.Path != "" {
		worktrees = append(worktrees, current)
	}

	return worktrees, nil
}

// CurrentLocation returns the path that identifies the current position
// in the worktree list.
//   - bare root or inside the git directory: returns MainRepoRoot()
//   - worktree or normal repo: returns CurrentWorktree() (--show-toplevel)
func CurrentLocation(ctx context.Context) (string, error) {
	isBareRoot, err := IsBareRoot(ctx)
	if err != nil {
		return "", err
	}
	isInsideGitDir, err := IsInsideGitDir(ctx)
	if err != nil {
		return "", err
	}
	if isBareRoot || isInsideGitDir {
		return MainRepoRoot(ctx)
	}
	return CurrentWorktree(ctx)
}

// CurrentWorktree returns the path of the current worktree.
func CurrentWorktree(ctx context.Context) (string, error) {
	cmd, err := gitCommand(ctx, "rev-parse", "--show-toplevel")
	if err != nil {
		return "", err
	}
	out, err := cmd.Output()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// FindWorktreeByBranch finds a worktree by branch name.
func FindWorktreeByBranch(ctx context.Context, branch string) (*Worktree, error) {
	worktrees, err := ListWorktrees(ctx)
	if err != nil {
		return nil, err
	}

	for _, wt := range worktrees {
		if wt.Branch == branch {
			return &wt, nil
		}
	}
	return nil, nil
}

// FindWorktreeByBranchOrDir finds a worktree by branch name or directory name.
// It first tries to match by branch name, then by directory name (relative path from base dir),
// and finally by filesystem path (relative or absolute).
func FindWorktreeByBranchOrDir(ctx context.Context, query string) (*Worktree, error) {
	worktrees, err := ListWorktrees(ctx)
	if err != nil {
		return nil, err
	}

	// First, try to find by branch name
	for _, wt := range worktrees {
		if wt.Bare {
			continue
		}
		if wt.Branch != DetachedMarker && wt.Branch == query {
			return &wt, nil
		}
	}

	// Get worktree base directory for relative path comparison
	cfg, err := LoadConfig(ctx)
	if err != nil {
		return nil, err
	}
	baseDir, err := ExpandBaseDir(ctx, cfg.BaseDir)
	if err != nil {
		return nil, err
	}

	// Then, try to find by directory name (relative path from base dir)
	for _, wt := range worktrees {
		if wt.Bare {
			continue
		}
		relPath, err := filepath.Rel(baseDir, wt.Path)
		if err != nil {
			continue
		}
		// Skip if the path is outside the base dir (starts with ..)
		if strings.HasPrefix(relPath, "..") {
			continue
		}
		if relPath == query {
			return &wt, nil
		}
	}

	// Finally, if query is a valid filesystem path, resolve it and try to match
	if info, err := os.Stat(query); err == nil && info.IsDir() {
		absPath, err := filepath.Abs(query)
		if err != nil {
			return nil, fmt.Errorf("failed to get absolute path for %q: %w", query, err)
		}
		// Resolve symlinks (e.g., macOS /var -> /private/var)
		absPath, err = filepath.EvalSymlinks(absPath)
		if err != nil {
			return nil, fmt.Errorf("failed to resolve symlinks for %q: %w", absPath, err)
		}
		for _, wt := range worktrees {
			if wt.Bare {
				continue
			}
			wtPath, err := filepath.EvalSymlinks(wt.Path)
			if err != nil {
				continue
			}
			if wtPath == absPath {
				return &wt, nil
			}
		}
	}

	return nil, nil
}

// IsBareEntry checks if the given query (branch name or path) corresponds to
// the bare repository entry. In bare repos the worktree-list "bare" entry
// carries no branch field, so we compare against HEAD's symbolic-ref for
// branch matching, and against the bare entry's path for path matching.
// Returns false (not an error) for non-bare repositories.
func IsBareEntry(ctx context.Context, query string) (bool, error) {
	isBare, err := IsBareRepository(ctx)
	if err != nil {
		return false, err
	}
	if !isBare {
		return false, nil
	}

	// Check branch match: compare against HEAD's symbolic-ref
	headBranch, err := HeadBranch(ctx)
	if err != nil {
		return false, fmt.Errorf("failed to resolve HEAD branch: %w", err)
	}
	if headBranch == query {
		return true, nil
	}

	// Check path match: resolve query and compare against bare entry path
	info, statErr := os.Stat(query)
	if statErr != nil || !info.IsDir() {
		return false, nil
	}

	absPath, err := filepath.Abs(query)
	if err != nil {
		return false, fmt.Errorf("failed to resolve absolute path for %q: %w", query, err)
	}
	if resolved, err := filepath.EvalSymlinks(absPath); err == nil {
		absPath = resolved
	}

	worktrees, err := ListWorktrees(ctx)
	if err != nil {
		return false, fmt.Errorf("failed to list worktrees: %w", err)
	}
	for _, w := range worktrees {
		if w.Bare {
			wtPath := w.Path
			if resolved, err := filepath.EvalSymlinks(w.Path); err == nil {
				wtPath = resolved
			}
			if wtPath == absPath {
				return true, nil
			}
		}
	}

	return false, nil
}

// WorktreeDirName returns the directory name of a worktree (relative path from base dir).
func WorktreeDirName(ctx context.Context, wt *Worktree) (string, error) {
	cfg, err := LoadConfig(ctx)
	if err != nil {
		return "", err
	}
	baseDir, err := ExpandBaseDir(ctx, cfg.BaseDir)
	if err != nil {
		return "", err
	}
	relPath, err := filepath.Rel(baseDir, wt.Path)
	if err != nil {
		return "", err
	}
	return relPath, nil
}

// addWorktreeContext holds pre-computed state shared by AddWorktree and AddWorktreeWithNewBranch.
//
// Invariant: when isBareRoot is true, srcRoot is always empty because bare
// repositories have no working tree to copy files from.
type addWorktreeContext struct {
	isBareRoot bool
	srcRoot    string // empty when isBareRoot is true
}

// prepareAdd detects the repository type (bare vs normal), determines the
// copy source worktree root, and initializes the destination parent directory.
func prepareAdd(ctx context.Context, path string) (*addWorktreeContext, error) {
	isBareRoot, err := IsBareRoot(ctx)
	if err != nil {
		return nil, err
	}

	var srcRoot string
	if !isBareRoot {
		srcRoot, err = CurrentLocation(ctx)
		if err != nil {
			return nil, err
		}
	}

	parentDir := filepath.Dir(path)
	if err := os.MkdirAll(parentDir, 0755); err != nil {
		return nil, fmt.Errorf("failed to create parent directory: %w", err)
	}
	if err := initBaseDirFor(ctx, parentDir); err != nil {
		return nil, err
	}

	return &addWorktreeContext{isBareRoot: isBareRoot, srcRoot: srcRoot}, nil
}

// copyAfterAdd copies files from the current worktree to the newly created worktree.
// It is a no-op when running from a bare root (no working tree to copy from).
func copyAfterAdd(ctx context.Context, ac *addWorktreeContext, dstPath string, copyOpts CopyOptions) error {
	if ac.isBareRoot {
		return nil
	}

	// Exclude basedir from copy to prevent circular copying, but only when
	// srcRoot is outside the basedir. When srcRoot is inside the basedir
	// (e.g., bare-derived worktree at .wt/main), git ls-files already scopes
	// to srcRoot, so adding the basedir would incorrectly skip all source files.
	parentDir := filepath.Dir(dstPath)
	// Exclude parentDir when srcRoot is outside it (Rel fails or returns ".."),
	// meaning srcRoot is not itself inside the basedir. When srcRoot IS inside
	// the basedir (bare-derived worktree), we must not exclude it or git ls-files
	// would find nothing to copy.
	if rel, err := filepath.Rel(parentDir, ac.srcRoot); err != nil || strings.HasPrefix(rel, "..") {
		copyOpts.ExcludeDirs = append(copyOpts.ExcludeDirs, parentDir)
	}

	if err := CopyFilesToWorktree(ctx, ac.srcRoot, dstPath, copyOpts, os.Stderr); err != nil {
		return fmt.Errorf("failed to copy files: %w", err)
	}
	return nil
}

// AddWorktree creates a new worktree for the given branch.
func AddWorktree(ctx context.Context, path, branch string, copyOpts CopyOptions) error {
	if err := ensureUnambiguousRemoteBranch(ctx, branch); err != nil {
		return err
	}

	ac, err := prepareAdd(ctx, path)
	if err != nil {
		return err
	}

	cmd, err := gitCommand(ctx, "worktree", "add", path, branch)
	if err != nil {
		return err
	}
	cmd.Stdout = os.Stderr
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return err
	}

	return copyAfterAdd(ctx, ac, path, copyOpts)
}

// qualifyStartPoint rewrites a start point that names a branch existing only
// on a remote to its remote-qualified form (e.g. "develop" -> "origin/develop").
//
// Since git v2.42.0 (commit 128e5496b3) `git worktree add -b <new-branch>
// <path> <start-point>` applies branch DWIM when <start-point> does not
// resolve locally but matches exactly one remote-tracking branch: -b is
// silently dropped and a local branch named after <start-point> is created and
// checked out instead. The worktree directory still carries <new-branch>, so
// the mismatch is easy to miss and commits land on the wrong branch.
// Qualifying the start point keeps -b authoritative.
//
// Anything that already resolves (local branch, tag, "origin/x", a SHA,
// "HEAD~1", ...) and anything that resolves nowhere is passed through
// untouched, so git keeps reporting its own errors.
func qualifyStartPoint(ctx context.Context, startPoint string) (string, error) {
	if startPoint == "" {
		return startPoint, nil
	}
	resolves, err := ResolvesToCommit(ctx, startPoint)
	if err != nil {
		return "", err
	}
	if resolves {
		return startPoint, nil
	}

	remotes, err := RemoteTrackingBranchesNamed(ctx, startPoint)
	if err != nil {
		return "", err
	}
	switch len(remotes) {
	case 0:
		return startPoint, nil
	case 1:
		fmt.Fprintf(os.Stderr, "Using %s as the start point ('%s' has no local branch)\n", remotes[0], startPoint)
		return remotes[0], nil
	}

	// Ambiguous: git's own DWIM gives up here too. Honor the same config git
	// uses to disambiguate before refusing.
	if preferred, ok := defaultRemoteBranch(ctx, startPoint, remotes); ok {
		fmt.Fprintf(os.Stderr, "Using %s as the start point (checkout.defaultRemote)\n", preferred)
		return preferred, nil
	}
	return "", fmt.Errorf("start point %q has no local branch and matches several remotes (%s): qualify it (e.g. %s) or set checkout.defaultRemote",
		startPoint, strings.Join(remotes, ", "), remotes[0])
}

// ensureUnambiguousRemoteBranch refuses a branch that has no local branch and
// matches several remote-tracking branches, unless checkout.defaultRemote
// picks one of them.
//
// git's DWIM refuses this case as well, but older versions only report
// "fatal: invalid reference", which does not tell the user how to proceed.
func ensureUnambiguousRemoteBranch(ctx context.Context, branch string) error {
	exists, err := LocalBranchExists(ctx, branch)
	if err != nil {
		return err
	}
	if exists {
		return nil
	}

	remotes, err := RemoteTrackingBranchesNamed(ctx, branch)
	if err != nil {
		return err
	}
	if len(remotes) < 2 {
		return nil
	}
	// Leave the pick to git's DWIM, which honors checkout.defaultRemote itself.
	if _, ok := defaultRemoteBranch(ctx, branch, remotes); ok {
		return nil
	}
	return fmt.Errorf("branch %q has no local branch and matches several remotes (%s): specify one as the start point (e.g. %s) or set checkout.defaultRemote",
		branch, strings.Join(remotes, ", "), remotes[0])
}

// defaultRemoteBranch returns the entry of remotes that belongs to the remote
// named by checkout.defaultRemote, if any.
func defaultRemoteBranch(ctx context.Context, name string, remotes []string) (string, bool) {
	values, err := GitConfig(ctx, "checkout.defaultRemote")
	if err != nil || len(values) == 0 {
		return "", false
	}
	preferred := values[len(values)-1] + "/" + name
	if !slices.Contains(remotes, preferred) {
		return "", false
	}
	return preferred, true
}

// AddWorktreeWithNewBranch creates a new worktree with a new branch.
// If startPoint is specified, the new branch will be created from that commit/branch.
func AddWorktreeWithNewBranch(ctx context.Context, path, branch, startPoint string, copyOpts CopyOptions) error {
	ac, err := prepareAdd(ctx, path)
	if err != nil {
		return err
	}

	startPoint, err = qualifyStartPoint(ctx, startPoint)
	if err != nil {
		return err
	}

	args := []string{"worktree", "add", "-b", branch, path}
	if startPoint != "" {
		args = append(args, startPoint)
	}

	cmd, err := gitCommand(ctx, args...)
	if err != nil {
		return err
	}
	cmd.Stdout = os.Stderr
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return err
	}

	return copyAfterAdd(ctx, ac, path, copyOpts)
}

// AddWorktreeWithNewOrphanBranch creates a new worktree with a new orphan
// branch using git worktree add --orphan, which requires Git 2.42 or later.
func AddWorktreeWithNewOrphanBranch(ctx context.Context, path, branch string) error {
	_, err := prepareAdd(ctx, path)
	if err != nil {
		return err
	}

	cmd, err := gitCommand(ctx, "worktree", "add", "--orphan", "-b", branch, path)
	if err != nil {
		return err
	}
	cmd.Stdout = os.Stderr
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

// baseDirGitignoreContent is the exact content initBaseDir plants into a
// fresh basedir's .gitignore. It is also used by RemoveEmptyParents to
// recognize an untouched decoration file when cleaning up.
const baseDirGitignoreContent = "*\n"

// baseDirReadmeContent is the exact content initBaseDir plants into a fresh
// basedir's README.md. It is also used by RemoveEmptyParents to recognize an
// untouched decoration file when cleaning up.
const baseDirReadmeContent = `# Git worktrees added by ` + "`git wt`" + `

This directory contains Git worktrees created with ` + "`git wt`" + `.

- Do NOT edit files here from parent directory contexts.
- Each subdirectory is an independent Git worktree and should be opened
  and operated on directly.
- Depending on your configuration, this directory may be placed under a Git repository.
  A ` + "`.gitignore`" + ` file ensures everything under it is ignored in that case.
`

// initBaseDir initializes the basedir with .gitignore and README.md files.
// It creates these files only if they don't already exist.
func initBaseDir(baseDir string) error {
	gitignorePath := filepath.Join(baseDir, ".gitignore")
	if _, err := os.Stat(gitignorePath); os.IsNotExist(err) {
		if err := os.WriteFile(gitignorePath, []byte(baseDirGitignoreContent), 0600); err != nil {
			return fmt.Errorf("failed to create .gitignore: %w", err)
		}
	}

	readmePath := filepath.Join(baseDir, "README.md")
	if _, err := os.Stat(readmePath); os.IsNotExist(err) {
		if err := os.WriteFile(readmePath, []byte(baseDirReadmeContent), 0600); err != nil {
			return fmt.Errorf("failed to create README.md: %w", err)
		}
	}

	return nil
}

// initBaseDirFor initializes the basedir that contains parentDir, the
// directory a worktree is about to be created in. When parentDir lies below
// the configured basedir (e.g. ".wt/feat" for the branch "feat/foo"), the
// files are written to the basedir itself rather than to every intermediate
// directory, since the basedir's .gitignore already covers its descendants.
// Otherwise parentDir is treated as the basedir.
func initBaseDirFor(ctx context.Context, parentDir string) error {
	cfg, err := LoadConfig(ctx)
	if err != nil {
		return err
	}
	baseDir, err := ExpandBaseDir(ctx, cfg.BaseDir)
	if err != nil {
		return err
	}
	baseDir = filepath.Clean(baseDir)
	if filepath.IsAbs(baseDir) && filepath.IsAbs(parentDir) && isStrictDescendant(filepath.Clean(parentDir), baseDir) {
		return initBaseDir(baseDir)
	}
	return initBaseDir(parentDir)
}

// RunRemover executes a custom remover command to remove a worktree directory.
// The worktree path is passed safely as a positional argument via sh -c.
func RunRemover(ctx context.Context, remover string, wtPath string, dir string, w io.Writer) error {
	cmd := exec.CommandContext(ctx, "sh", "-c", remover+` "$1"`, "--", wtPath)
	cmd.Dir = dir
	cmd.Stdout = w
	cmd.Stderr = w
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("remover %q failed: %w", remover, err)
	}
	return nil
}

// PruneWorktrees runs 'git worktree prune' to clean up stale worktree entries.
func PruneWorktrees(ctx context.Context) error {
	cmd, err := gitCommand(ctx, "worktree", "prune")
	if err != nil {
		return err
	}
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

// RemoveWorktree removes a worktree.
func RemoveWorktree(ctx context.Context, path string, force bool) error {
	args := []string{"worktree", "remove"}
	if force {
		args = append(args, "--force")
	}
	args = append(args, path)

	cmd, err := gitCommand(ctx, args...)
	if err != nil {
		return err
	}
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

// MoveWorktree moves a worktree directory from oldPath to newPath using
// 'git worktree move'. The parent directory of newPath is created if needed.
// If force is true, '--force' is passed to allow moving worktrees with
// uncommitted or untracked changes.
func MoveWorktree(ctx context.Context, oldPath, newPath string, force bool) error {
	parentDir := filepath.Dir(newPath)
	if err := os.MkdirAll(parentDir, 0755); err != nil {
		return fmt.Errorf("failed to create parent directory: %w", err)
	}
	if err := initBaseDirFor(ctx, parentDir); err != nil {
		return err
	}

	args := []string{"worktree", "move"}
	if force {
		args = append(args, "--force")
	}
	args = append(args, oldPath, newPath)

	cmd, err := gitCommand(ctx, args...)
	if err != nil {
		return err
	}
	cmd.Stdout = os.Stderr
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

// RemoveEmptyParents walks up from startDir removing empty directories until
// it reaches stopDir (exclusive) or hits a non-empty directory. stopDir is
// never removed.
//
// Both paths must be absolute; the function returns an error otherwise so a
// caller that hands in a relative path cannot accidentally trigger deletions
// against its current working directory. As a further safety guard, startDir
// must itself be a strict descendant of stopDir; otherwise the walk refuses
// to remove anything (returning nil) so a misconfigured basedir cannot cause
// the loop to climb out of basedir and delete unrelated directories.
//
// Directories that contain only the basedir decoration files written by
// initBaseDir (.gitignore, README.md) are treated as empty for cleanup
// purposes, because slash-style branch names (e.g. "feat/foo") cause those
// files to be planted in every intermediate directory under basedir.
// To avoid clobbering user-edited files, the decoration files are only
// considered removable when their content is bit-identical to what
// initBaseDir wrote.
func RemoveEmptyParents(startDir, stopDir string) error {
	if !filepath.IsAbs(startDir) || !filepath.IsAbs(stopDir) {
		return fmt.Errorf("absolute paths required: startDir=%q stopDir=%q", startDir, stopDir)
	}
	stopDir = filepath.Clean(stopDir)
	cur := filepath.Clean(startDir)
	if !isStrictDescendant(cur, stopDir) {
		return nil
	}
	for cur != stopDir {
		entries, err := os.ReadDir(cur)
		if err != nil {
			if os.IsNotExist(err) {
				cur = filepath.Dir(cur)
				if !isStrictDescendant(cur, stopDir) && cur != stopDir {
					return nil
				}
				continue
			}
			return err
		}
		removable, err := onlyUntouchedDecorationFiles(cur, entries)
		if err != nil {
			return err
		}
		if !removable {
			return nil
		}
		if err := os.RemoveAll(cur); err != nil {
			return err
		}
		cur = filepath.Dir(cur)
		if !isStrictDescendant(cur, stopDir) && cur != stopDir {
			return nil
		}
	}
	return nil
}

// isStrictDescendant reports whether path lies strictly below root.
// Both inputs must already be absolute and filepath.Clean'd.
func isStrictDescendant(path, root string) bool {
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return false
	}
	if rel == "." || rel == "" {
		return false
	}
	// Reject only genuine parent traversals: the rel must be exactly ".."
	// or start with "../" (i.e. ".." followed by the path separator).
	// A bare strings.HasPrefix(rel, "..") would also reject legitimate
	// child names that happen to start with two dots (e.g. "..cache").
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return false
	}
	return true
}

// onlyUntouchedDecorationFiles reports whether the entries of dir consist
// solely of .gitignore and/or README.md files whose content matches what
// initBaseDir wrote. Empty directories are also considered "removable" by
// returning true with an empty entries slice. Any subdirectory, any other
// filename, or a decoration file whose content has been edited makes the
// directory non-removable.
func onlyUntouchedDecorationFiles(dir string, entries []os.DirEntry) (bool, error) {
	for _, e := range entries {
		if e.IsDir() {
			return false, nil
		}
		// Symlinks report IsDir()==false even when they point at a directory.
		// Conservatively refuse to remove a directory containing any symlink:
		// a symlink named .gitignore/README.md whose target happens to match
		// the expected content would otherwise be considered removable, and
		// os.RemoveAll would follow the symlink semantics unpredictably.
		if e.Type()&os.ModeSymlink != 0 {
			return false, nil
		}
		var want string
		switch e.Name() {
		case ".gitignore":
			want = baseDirGitignoreContent
		case "README.md":
			want = baseDirReadmeContent
		default:
			return false, nil
		}
		got, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			return false, err
		}
		if string(got) != want {
			return false, nil
		}
	}
	return true, nil
}
