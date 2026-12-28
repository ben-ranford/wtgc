// Package gitx provides a small, stdlib-only adapter around Git commands used
// by wtgc. It intentionally exposes raw Git facts and leaves product decisions
// to higher layers.
package gitx

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/ben-ranford/wtgc/internal/model"
)

const localBranchRefPrefix = "refs/heads/"
const revParseCommand = "rev-parse"
const remoteTrackingRefPrefix = "refs/remotes/"
const verifyFlag = "--verify"
const commitSuffix = "^{commit}"
const defaultBranchLabel = "default branch"

func pathWithin(parent, candidate string) bool {
	return pathWithinCaseSensitive(parent, candidate, runtime.GOOS != "windows")
}

func pathWithinCaseSensitive(parent, candidate string, caseSensitive bool) bool {
	if !caseSensitive {
		parent, candidate = strings.ToLower(parent), strings.ToLower(candidate)
	}
	if parent == candidate {
		return true
	}
	rel, err := filepath.Rel(parent, candidate)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// RemoteRef is an exact local remote-tracking ref selected for provider proof.
type RemoteRef struct{ Remote, Branch, URL string }

func (c *Client) ProviderUpstream(ctx context.Context, repo model.Repository, branch string) (string, string, string, error) {
	r, err := c.BranchUpstream(ctx, repo, branch)
	return r.Remote, r.Branch, r.URL, err
}
func (c *Client) ProviderDefaultTracking(ctx context.Context, repo model.Repository, branch, selectedRemote string) (string, string, string, error) {
	if selectedRemote != "" {
		if err := validateShortBranchName("provider remote", selectedRemote); err != nil {
			return "", "", "", err
		}
		if err := validateShortBranchName(defaultBranchLabel, branch); err != nil {
			return "", "", "", err
		}
		out, err := c.run(ctx, repo.PrimaryPath, revParseCommand, verifyFlag, remoteTrackingRefPrefix+selectedRemote+"/"+branch+commitSuffix)
		if err != nil || !isFullObjectID(strings.TrimSpace(string(out))) {
			return "", "", "", fmt.Errorf("selected provider remote %q has no default tracking ref for %q", selectedRemote, branch)
		}
		url, err := c.remoteURL(ctx, repo, selectedRemote)
		return selectedRemote, branch, url, err
	}
	r, err := c.DefaultTrackingRef(ctx, repo, branch)
	return r.Remote, r.Branch, r.URL, err
}

// BranchUpstream returns the single configured upstream of a local branch.
func (c *Client) BranchUpstream(ctx context.Context, repo model.Repository, branch string) (RemoteRef, error) {
	if err := validateRepository(repo); err != nil {
		return RemoteRef{}, err
	}
	if err := validateShortBranchName("branch", branch); err != nil {
		return RemoteRef{}, err
	}
	out, err := c.run(ctx, repo.PrimaryPath, "for-each-ref", "--format=%(upstream:remotename)%00%(upstream:remoteref)", localBranchRefPrefix+branch)
	if err != nil {
		return RemoteRef{}, err
	}
	parts := strings.Split(strings.TrimSpace(string(out)), "\x00")
	if len(parts) != 2 || parts[0] == "" || !strings.HasPrefix(parts[1], localBranchRefPrefix) {
		return RemoteRef{}, fmt.Errorf("branch %q has no unambiguous upstream", branch)
	}
	remote, ref := parts[0], strings.TrimPrefix(parts[1], localBranchRefPrefix)
	url, err := c.remoteURL(ctx, repo, remote)
	if err != nil {
		return RemoteRef{}, err
	}
	return RemoteRef{Remote: remote, Branch: ref, URL: url}, nil
}

// DefaultTrackingRef returns the only remote-tracking ref for defaultBranch.
func (c *Client) DefaultTrackingRef(ctx context.Context, repo model.Repository, defaultBranch string) (RemoteRef, error) {
	if err := validateRepository(repo); err != nil {
		return RemoteRef{}, err
	}
	if err := validateShortBranchName(defaultBranchLabel, defaultBranch); err != nil {
		return RemoteRef{}, err
	}
	remotes, err := c.configuredRemotes(ctx, repo)
	if err != nil {
		return RemoteRef{}, err
	}
	var candidates []string
	for _, remote := range remotes {
		found, err := c.hasTrackingRef(ctx, repo, remote, defaultBranch)
		if err != nil {
			return RemoteRef{}, err
		}
		if found {
			candidates = append(candidates, remote)
		}
	}
	if len(candidates) != 1 {
		return RemoteRef{}, fmt.Errorf("default branch %q has %d candidate remote-tracking refs", defaultBranch, len(candidates))
	}
	url, err := c.remoteURL(ctx, repo, candidates[0])
	if err != nil {
		return RemoteRef{}, err
	}
	return RemoteRef{Remote: candidates[0], Branch: defaultBranch, URL: url}, nil
}

func (c *Client) configuredRemotes(ctx context.Context, repo model.Repository) ([]string, error) {
	out, err := c.run(ctx, repo.PrimaryPath, "remote")
	if err != nil {
		return nil, err
	}
	return strings.Fields(string(out)), nil
}

func (c *Client) hasTrackingRef(ctx context.Context, repo model.Repository, remote, branch string) (bool, error) {
	ref := remoteTrackingRefPrefix + remote + "/" + branch
	_, err := c.run(ctx, repo.PrimaryPath, "show-ref", verifyFlag, "--quiet", ref)
	if err == nil {
		out, err := c.run(ctx, repo.PrimaryPath, revParseCommand, verifyFlag, ref+commitSuffix)
		if err != nil {
			return false, err
		}
		return isFullObjectID(strings.TrimSpace(string(out))), nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
		return false, nil
	}
	return false, err
}

func (c *Client) remoteURL(ctx context.Context, repo model.Repository, remote string) (string, error) {
	out, err := c.run(ctx, repo.PrimaryPath, "remote", "get-url", remote)
	if err != nil {
		return "", err
	}
	url := strings.TrimSpace(string(out))
	if url == "" {
		return "", fmt.Errorf("remote %q has no URL", remote)
	}
	return url, nil
}

// Client executes Git commands for repository discovery and cleanup.
type Client struct {
	gitBinary      string
	commandTimeout time.Duration
}

// New returns a Git client. Empty gitBinary defaults to "git".
func New(gitBinary string) *Client {
	return NewWithTimeout(gitBinary, 0)
}

// NewWithTimeout returns a Git client with a per-command deadline. A non-positive
// timeout disables the client-level deadline and relies on the caller context.
func NewWithTimeout(gitBinary string, commandTimeout time.Duration) *Client {
	if gitBinary == "" {
		gitBinary = "git"
	}
	return &Client{gitBinary: gitBinary, commandTimeout: commandTimeout}
}

// Discover recursively finds Git repositories and worktrees beneath roots,
// deduplicating by `git rev-parse --git-common-dir`. Recoverable discovery
// failures are returned in the error slice so callers can surface ambiguity.
func (c *Client) Discover(ctx context.Context, roots []string) ([]model.Repository, []error) {
	return c.discover(ctx, roots, nil)
}

// DiscoverExcluding is the same local discovery operation with component-aware
// canonical subtree boundaries. It is intentionally an optional app capability
// so alternate Git implementations retain the stable Git interface.
func (c *Client) DiscoverExcluding(ctx context.Context, roots, excluded []string) ([]model.Repository, []error) {
	return c.discover(ctx, roots, excluded)
}

func (c *Client) discover(ctx context.Context, roots, excluded []string) ([]model.Repository, []error) {
	if len(roots) == 0 {
		return nil, []error{errors.New("no discovery roots provided")}
	}

	seen := map[string]string{}
	var errs []error
	for _, root := range roots {
		c.discoverRootExcluding(ctx, root, excluded, seen, &errs)
	}

	commonDirs := make([]string, 0, len(seen))
	for commonDir := range seen {
		commonDirs = append(commonDirs, commonDir)
	}
	sort.Strings(commonDirs)

	repos := make([]model.Repository, 0, len(commonDirs))
	for _, commonDir := range commonDirs {
		repo := model.Repository{
			CommonDir:   commonDir,
			PrimaryPath: seen[commonDir],
		}
		worktrees, err := c.List(ctx, repo)
		if err != nil {
			errs = append(errs, fmt.Errorf("list worktrees for %q: %w", repo.PrimaryPath, err))
		} else if len(worktrees) > 0 {
			repo.PrimaryPath = worktrees[0].Path
		}
		repos = append(repos, repo)
	}
	return repos, errs
}

func (c *Client) discoverRoot(ctx context.Context, root string, seen map[string]string, errs *[]error) {
	c.discoverRootExcluding(ctx, root, nil, seen, errs)
}

func (c *Client) discoverRootExcluding(ctx context.Context, root string, excluded []string, seen map[string]string, errs *[]error) {
	if strings.TrimSpace(root) == "" {
		*errs = append(*errs, errors.New("empty discovery root"))
		return
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		*errs = append(*errs, fmt.Errorf("resolve root %q: %w", root, err))
		return
	}
	info, err := os.Stat(absRoot)
	if err != nil {
		*errs = append(*errs, fmt.Errorf("stat root %q: %w", absRoot, err))
		return
	}
	if !info.IsDir() {
		*errs = append(*errs, fmt.Errorf("root %q is not a directory", absRoot))
		return
	}
	resolvedRoot, err := filepath.EvalSymlinks(absRoot)
	if err != nil {
		*errs = append(*errs, fmt.Errorf("resolve root symlinks %q: %w", absRoot, err))
		return
	}
	if err := c.walkRepositoryRoot(ctx, resolvedRoot, excluded, seen, errs); err != nil {
		*errs = append(*errs, fmt.Errorf("walk root %q: %w", resolvedRoot, err))
	}
}

func (c *Client) walkRepositoryRoot(ctx context.Context, root string, excluded []string, seen map[string]string, errs *[]error) error {
	return filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
		for _, excludedPath := range excluded {
			if pathWithin(excludedPath, path) {
				if d != nil && d.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
		}
		return c.walkRepositoryEntry(ctx, path, d, walkErr, seen, errs)
	})
}

func (c *Client) walkRepositoryEntry(ctx context.Context, path string, d fs.DirEntry, walkErr error, seen map[string]string, errs *[]error) error {
	if walkErr != nil {
		*errs = append(*errs, fmt.Errorf("walk %q: %w", path, walkErr))
		if d != nil && d.IsDir() {
			return filepath.SkipDir
		}
		return nil
	}
	if d.Name() != ".git" {
		return nil
	}
	worktreePath := filepath.Dir(path)
	commonGitDir, err := c.commonGitDir(ctx, worktreePath)
	if err != nil {
		*errs = append(*errs, fmt.Errorf("common git dir for %q: %w", worktreePath, err))
	} else if _, ok := seen[commonGitDir]; !ok {
		seen[commonGitDir] = worktreePath
	}
	if d.IsDir() {
		return filepath.SkipDir
	}
	return nil
}

// List returns raw worktree records for a repository.
func (c *Client) List(ctx context.Context, repo model.Repository) ([]model.RegisteredWorktree, error) {
	if err := validateRepository(repo); err != nil {
		return nil, err
	}
	out, err := c.run(ctx, repo.PrimaryPath, "worktree", "list", "--porcelain", "-z")
	if err != nil {
		return nil, err
	}
	worktrees, err := ParseWorktreeListPorcelainZ(out)
	if err != nil {
		return nil, err
	}
	for i := range worktrees {
		worktrees[i].Primary = i == 0
	}
	return worktrees, nil
}

// ResolveExplain finds a single registered worktree from its own nearest
// existing directory, avoiding discovery and inspection of sibling repositories.
func (c *Client) ResolveExplain(ctx context.Context, path string) (model.Repository, model.RegisteredWorktree, bool, error) {
	return c.resolveExplain(ctx, path, nil)
}

// ResolveExplainExcluding resolves the requested registration while preserving
// exclusion boundaries for the fallback discovery path. Reading target Git
// metadata remains intentional: it is needed to identify an excluded record.
func (c *Client) ResolveExplainExcluding(ctx context.Context, path string, excluded []string) (model.Repository, model.RegisteredWorktree, bool, error) {
	return c.resolveExplain(ctx, path, excluded)
}

func (c *Client) resolveExplain(ctx context.Context, path string, excluded []string) (model.Repository, model.RegisteredWorktree, bool, error) {
	root := filepath.Clean(path)
	for {
		if info, err := os.Stat(root); err == nil && info.IsDir() {
			break
		} else if err != nil && !os.IsNotExist(err) {
			return model.Repository{}, model.RegisteredWorktree{}, false, err
		}
		parent := filepath.Dir(root)
		if parent == root {
			return model.Repository{}, model.RegisteredWorktree{}, false, nil
		}
		root = parent
	}
	commonDir, err := c.commonGitDir(ctx, root)
	if err == nil {
		repo, record, found, resolveErr := c.resolveExplainRecords(ctx, []model.Repository{{CommonDir: commonDir, PrimaryPath: root}}, path)
		if resolveErr != nil || found {
			return repo, record, found, resolveErr
		}
		root = filepath.Dir(root)
	}
	repos, discoveryErrors := c.discover(ctx, []string{filepath.Dir(root)}, excluded)
	if len(discoveryErrors) > 0 {
		return model.Repository{}, model.RegisteredWorktree{}, false, discoveryErrors[0]
	}
	return c.resolveExplainRecords(ctx, repos, path)
}

func (c *Client) resolveExplainRecords(ctx context.Context, repos []model.Repository, path string) (model.Repository, model.RegisteredWorktree, bool, error) {
	var matchedRepo model.Repository
	var matchedRecord model.RegisteredWorktree
	found := false
	for _, repo := range repos {
		records, err := c.List(ctx, repo)
		if err != nil {
			return model.Repository{}, model.RegisteredWorktree{}, false, err
		}
		if len(records) > 0 {
			repo.PrimaryPath = records[0].Path
		}
		for _, record := range records {
			if !sameResolvedPath(record.Path, path) {
				continue
			}
			if found {
				return model.Repository{}, model.RegisteredWorktree{}, false, explainAmbiguousError{path: path}
			}
			matchedRepo, matchedRecord, found = repo, record, true
		}
	}
	return matchedRepo, matchedRecord, found, nil
}

type explainAmbiguousError struct{ path string }

func (e explainAmbiguousError) Error() string {
	return fmt.Sprintf("ambiguous registered worktree %q", e.path)
}
func (e explainAmbiguousError) ExplainUsage() bool { return true }

func sameResolvedPath(left, right string) bool {
	leftResolved, leftErr := filepath.EvalSymlinks(left)
	rightResolved, rightErr := filepath.EvalSymlinks(right)
	if leftErr == nil && rightErr == nil {
		return filepath.Clean(leftResolved) == filepath.Clean(rightResolved)
	}
	left, right = canonicalExistingPrefix(left), canonicalExistingPrefix(right)
	return left == right || (runtime.GOOS == "windows" && strings.EqualFold(left, right))
}

func canonicalExistingPrefix(path string) string {
	path = filepath.Clean(path)
	var suffix []string
	for {
		if resolved, err := filepath.EvalSymlinks(path); err == nil {
			return filepath.Join(append([]string{resolved}, suffix...)...)
		}
		parent := filepath.Dir(path)
		if parent == path {
			return filepath.Join(append([]string{path}, suffix...)...)
		}
		suffix = append([]string{filepath.Base(path)}, suffix...)
		path = parent
	}
}

// ParseWorktreeListPorcelainZ parses `git worktree list --porcelain -z`.
func ParseWorktreeListPorcelainZ(data []byte) ([]model.RegisteredWorktree, error) {
	if len(data) == 0 {
		return nil, nil
	}
	fields := bytes.Split(data, []byte{0})
	var records []model.RegisteredWorktree
	var current *model.RegisteredWorktree
	var errs []error

	finish := func() {
		if current != nil {
			records = append(records, *current)
			current = nil
		}
	}

	for _, raw := range fields {
		if len(raw) == 0 {
			continue
		}
		line := string(raw)
		key, value, hasValue := strings.Cut(line, " ")
		if key == "worktree" {
			finish()
			if !hasValue || value == "" {
				errs = append(errs, fmt.Errorf("malformed worktree field %q", line))
				continue
			}
			current = &model.RegisteredWorktree{Path: value}
			continue
		}
		if current == nil {
			errs = append(errs, fmt.Errorf("field before worktree: %q", line))
			continue
		}
		if err := applyWorktreeField(current, key, value, hasValue); err != nil {
			errs = append(errs, err)
		}
	}
	finish()
	return records, errors.Join(errs...)
}

func applyWorktreeField(record *model.RegisteredWorktree, key, value string, hasValue bool) error {
	switch key {
	case "HEAD":
		if !hasValue || value == "" {
			return fmt.Errorf("malformed HEAD field for %q", record.Path)
		}
		record.Head = value
	case "branch":
		if !hasValue || value == "" {
			return fmt.Errorf("malformed branch field for %q", record.Path)
		}
		record.Branch = shortBranch(value)
	case "bare":
		record.Bare = true
	case "detached":
		record.Detached = true
	case "locked":
		record.Locked = true
	case "prunable":
		record.Prunable = true
	default:
		return fmt.Errorf("unknown worktree field %q for %q", key, record.Path)
	}
	return nil
}

// DefaultBranch detects a single unambiguous local remote HEAD and returns its
// short branch name. It deliberately does not guess from the checked-out branch.
func (c *Client) DefaultBranch(ctx context.Context, repo model.Repository) (string, error) {
	if err := validateRepository(repo); err != nil {
		return "", err
	}
	out, err := c.run(ctx, repo.PrimaryPath, "remote")
	if err != nil {
		return "", fmt.Errorf("list remotes: %w", err)
	}
	remotes := strings.Fields(string(out))
	if len(remotes) == 0 {
		return "", errors.New("detect default branch: repository has no remotes")
	}
	resolved := make(map[string]struct{})
	var resolvedBranch string
	var errs []error
	for _, remote := range remotes {
		ref := remoteTrackingRefPrefix + remote + "/HEAD"
		out, err := c.run(ctx, repo.PrimaryPath, "symbolic-ref", "--quiet", "--short", ref)
		if err != nil {
			errs = append(errs, fmt.Errorf("resolve %s: %w", ref, err))
			continue
		}
		branch := strings.TrimSpace(string(out))
		prefix := remote + "/"
		if !strings.HasPrefix(branch, prefix) || strings.TrimPrefix(branch, prefix) == "" {
			errs = append(errs, fmt.Errorf("remote HEAD %s returned unexpected ref %q", ref, branch))
			continue
		}
		resolvedBranch = strings.TrimPrefix(branch, prefix)
		resolved[resolvedBranch] = struct{}{}
	}
	if len(resolved) > 1 {
		branches := make([]string, 0, len(resolved))
		for branch := range resolved {
			branches = append(branches, branch)
		}
		sort.Strings(branches)
		return "", fmt.Errorf("detect default branch: remote HEADs disagree: %s", strings.Join(branches, ", "))
	}
	if len(resolved) == 0 {
		return "", fmt.Errorf("detect default branch: no local remote HEAD is configured: %w", errors.Join(errs...))
	}
	if len(errs) > 0 {
		return "", fmt.Errorf("detect default branch: every remote must have a valid local remote HEAD: %w", errors.Join(errs...))
	}
	// Only one distinct, nonempty branch remains after the checks above.
	return resolvedBranch, nil
}

// IsClean reports whether path has no tracked or untracked changes.
func (c *Client) IsClean(ctx context.Context, path string) (bool, error) {
	out, err := c.run(ctx, path, "status", "--porcelain=v1", "-z", "--untracked-files=all", "--ignore-submodules=none")
	if err != nil {
		return false, err
	}
	return strings.TrimSpace(string(out)) == "", nil
}

// IsAncestor reports whether ancestor is reachable from descendant.
func (c *Client) IsAncestor(ctx context.Context, repo model.Repository, ancestor, descendant string) (bool, error) {
	if err := validateRepository(repo); err != nil {
		return false, err
	}
	if strings.TrimSpace(ancestor) == "" || strings.TrimSpace(descendant) == "" {
		return false, errors.New("ancestor and descendant refs are required")
	}
	if !strings.HasPrefix(descendant, "refs/") && !isFullObjectID(descendant) {
		descendant = localBranchRefPrefix + descendant
	}
	_, err := c.run(ctx, repo.PrimaryPath, "merge-base", "--is-ancestor", ancestor, descendant)
	if err == nil {
		return true, nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
		return false, nil
	}
	return false, err
}

// RemoteContains reports whether any remote branch contains commit.
func (c *Client) RemoteContains(ctx context.Context, repo model.Repository, commit string) (bool, error) {
	if err := validateRepository(repo); err != nil {
		return false, err
	}
	if strings.TrimSpace(commit) == "" {
		return false, errors.New("commit is required")
	}
	out, err := c.run(ctx, repo.PrimaryPath, "branch", "-r", "--contains", commit, "--format=%(refname)")
	if err != nil {
		return false, err
	}
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		line = strings.TrimSpace(line)
		if line != "" && !strings.HasSuffix(line, "/HEAD") {
			return true, nil
		}
	}
	return false, nil
}

// DiskUsage returns a recursive size in bytes for path.
func DiskUsage(path string) (int64, error) {
	var total int64
	err := filepath.WalkDir(path, func(p string, d fs.DirEntry, walkErr error) error {
		return diskUsageEntry(path, &total, p, d, walkErr)
	})
	if err != nil {
		return 0, err
	}
	return total, nil
}

func diskUsageEntry(root string, total *int64, path string, d fs.DirEntry, walkErr error) error {
	if walkErr != nil {
		if isTransientWalkNotExist(root, path, walkErr) {
			return nil
		}
		return fmt.Errorf("walk %q: %w", path, walkErr)
	}
	info, err := d.Info()
	if err != nil {
		if isTransientWalkNotExist(root, path, err) {
			return nil
		}
		return fmt.Errorf("stat %q: %w", path, err)
	}
	*total += info.Size()
	return nil
}

// isTransientWalkNotExist ignores files that disappear after WalkDir reads a
// directory entry. Git frequently creates and removes index locks while a
// worktree scan is in progress; a missing descendant cannot affect cleanup
// safety. A missing root remains an error.
func isTransientWalkNotExist(root, path string, err error) bool {
	return path != root && errors.Is(err, fs.ErrNotExist)
}

// DiskUsage returns a recursive size in bytes for path.
func (c *Client) DiskUsage(path string) (int64, error) {
	return DiskUsage(path)
}

// Remove removes a registered worktree.
func (c *Client) Remove(ctx context.Context, repo model.Repository, path string) error {
	if err := validateRepository(repo); err != nil {
		return err
	}
	if strings.TrimSpace(path) == "" {
		return errors.New("worktree path is required")
	}
	_, err := c.run(ctx, repo.PrimaryPath, "worktree", "remove", "--", path)
	return err
}

// Prune prunes stale Git worktree metadata.
func (c *Client) Prune(ctx context.Context, repo model.Repository) error {
	if err := validateRepository(repo); err != nil {
		return err
	}
	_, err := c.run(ctx, repo.PrimaryPath, "worktree", "prune", "--expire=now")
	return err
}

// DeleteBranch deletes a local branch only when its exact current tip is merged
// into the named default branch.
func (c *Client) DeleteBranch(ctx context.Context, repo model.Repository, shortBranch, defaultBranch string) error {
	if err := validateRepository(repo); err != nil {
		return err
	}
	if err := validateShortBranchName("branch", shortBranch); err != nil {
		return err
	}
	if err := validateShortBranchName(defaultBranchLabel, defaultBranch); err != nil {
		return err
	}
	if shortBranch == defaultBranch {
		return fmt.Errorf("refusing to delete default branch %q", defaultBranch)
	}

	branchRef := localBranchRefPrefix + shortBranch
	defaultRef := localBranchRefPrefix + defaultBranch
	out, err := c.run(ctx, repo.PrimaryPath, revParseCommand, verifyFlag, branchRef+commitSuffix)
	if err != nil {
		return fmt.Errorf("resolve branch %s: %w", branchRef, err)
	}
	branchOID := strings.TrimSpace(string(out))
	if !isFullObjectID(branchOID) {
		return fmt.Errorf("resolve branch %s: unexpected object id %q", branchRef, branchOID)
	}
	if _, err := c.run(ctx, repo.PrimaryPath, revParseCommand, verifyFlag, defaultRef+commitSuffix); err != nil {
		return fmt.Errorf("resolve default branch %s: %w", defaultRef, err)
	}
	merged, err := c.IsAncestor(ctx, repo, branchOID, defaultRef)
	if err != nil {
		return fmt.Errorf("prove %s is merged into %s: %w", branchRef, defaultRef, err)
	}
	if !merged {
		return fmt.Errorf("refusing to delete unmerged branch %q", shortBranch)
	}
	_, err = c.run(ctx, repo.PrimaryPath, "update-ref", "-d", branchRef, branchOID)
	return err
}

func (c *Client) commonGitDir(ctx context.Context, repoPath string) (string, error) {
	out, err := c.run(ctx, repoPath, revParseCommand, "--git-common-dir")
	if err != nil {
		return "", err
	}
	common := strings.TrimSpace(string(out))
	if common == "" {
		return "", errors.New("git returned empty common git dir")
	}
	if !filepath.IsAbs(common) {
		common = filepath.Join(repoPath, common)
	}
	abs, err := filepath.Abs(common)
	if err != nil {
		return "", err
	}
	if evaluated, err := filepath.EvalSymlinks(abs); err == nil {
		return evaluated, nil
	}
	return abs, nil
}

func (c *Client) run(ctx context.Context, dir string, args ...string) ([]byte, error) {
	if strings.TrimSpace(dir) == "" {
		return nil, errors.New("git command directory is required")
	}
	commandCtx := ctx
	cancel := func() {
		// No timeout is configured.
	}
	if c.commandTimeout > 0 {
		commandCtx, cancel = context.WithTimeout(ctx, c.commandTimeout)
	}
	defer cancel()

	cmd := exec.CommandContext(commandCtx, c.gitBinary, args...)
	cmd.Dir = dir
	configureCommand(cmd)
	out, err := cmd.CombinedOutput()
	if err != nil {
		if commandCtx.Err() != nil {
			if errors.Is(commandCtx.Err(), context.DeadlineExceeded) && c.commandTimeout > 0 {
				return nil, fmt.Errorf("%s %s in %q timed out after %s: %w: %s", c.gitBinary, strings.Join(args, " "), dir, c.commandTimeout, commandCtx.Err(), strings.TrimSpace(string(out)))
			}
			return nil, fmt.Errorf("%s %s in %q canceled: %w: %s", c.gitBinary, strings.Join(args, " "), dir, commandCtx.Err(), strings.TrimSpace(string(out)))
		}
		return nil, fmt.Errorf("%s %s in %q failed: %w: %s", c.gitBinary, strings.Join(args, " "), dir, err, strings.TrimSpace(string(out)))
	}
	return out, nil
}

func validateRepository(repo model.Repository) error {
	if strings.TrimSpace(repo.PrimaryPath) == "" {
		return errors.New("repository path is required")
	}
	if strings.TrimSpace(repo.CommonDir) == "" {
		return errors.New("repository common git dir is required")
	}
	return nil
}

func shortBranch(ref string) string {
	return strings.TrimPrefix(ref, localBranchRefPrefix)
}

func validateShortBranchName(label, branch string) error {
	if strings.TrimSpace(branch) == "" {
		return fmt.Errorf("%s is required", label)
	}
	if branch != strings.TrimSpace(branch) {
		return fmt.Errorf("%s has surrounding whitespace: %q", label, branch)
	}
	if strings.HasPrefix(branch, "-") {
		return fmt.Errorf("refusing %s name that looks like an option: %q", label, branch)
	}
	if strings.HasPrefix(branch, "refs/") {
		return fmt.Errorf("expected short %s name, got %q", label, branch)
	}
	if strings.Contains(branch, "\\") {
		return fmt.Errorf("%s contains invalid character: %q", label, branch)
	}
	if branch == "@" || strings.Contains(branch, "..") || strings.Contains(branch, "//") || strings.Contains(branch, "@{") {
		return fmt.Errorf("%s is not a valid short branch name: %q", label, branch)
	}
	if strings.HasPrefix(branch, "/") || strings.HasSuffix(branch, "/") || strings.HasSuffix(branch, ".") || strings.HasSuffix(branch, ".lock") {
		return fmt.Errorf("%s is not a valid short branch name: %q", label, branch)
	}
	for _, char := range branch {
		if char <= ' ' || strings.ContainsRune("~^:?*[", char) || char == 0x7f {
			return fmt.Errorf("%s contains invalid character: %q", label, branch)
		}
	}
	return nil
}

func isFullObjectID(value string) bool {
	if len(value) != 40 && len(value) != 64 {
		return false
	}
	for _, char := range value {
		if (char < '0' || char > '9') && (char < 'a' || char > 'f') && (char < 'A' || char > 'F') {
			return false
		}
	}
	return true
}
