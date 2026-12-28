package app

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ben-ranford/wtgc/internal/gitx"
	"github.com/ben-ranford/wtgc/internal/model"
	"github.com/ben-ranford/wtgc/internal/testgit"
)

func TestSelectedRealGitMixedRepositoriesLeaveUnselectedAndStale(t *testing.T) {
	first, second := testgit.NewRepository(t), testgit.NewRepository(t)
	a := first.CreateMergedWorktree(t, "selected-a")
	b := second.CreateMergedWorktree(t, "selected-b")
	other := first.CreateMergedWorktree(t, "unselected")
	stale := first.CreateMergedWorktree(t, "stale")
	if err := os.RemoveAll(stale); err != nil {
		t.Fatal(err)
	}
	opts := Options{Roots: []string{first.Root, second.Root}, SelectedPaths: []string{a, b}, DeleteBranch: true}
	application := New(gitx.New("git"))
	dry, err := application.Run(context.Background(), opts)
	if err != nil {
		t.Fatal(err)
	}
	if dry.SchemaVersion != "1.1.0" || dry.Summary.PotentialBytes != selectedItemByPath(t, dry, a).DiskBytes+selectedItemByPath(t, dry, b).DiskBytes || selectedItemByPath(t, dry, other).Action != model.ActionKept || selectedItemByPath(t, dry, stale).Action != model.ActionKept {
		t.Fatalf("dry=%+v", dry)
	}
	opts.Execute = true
	inv, err := application.Run(context.Background(), opts)
	if err != nil {
		t.Fatal(err)
	}
	if inv.Summary.Removed != 2 || inv.Summary.Pruned != 0 || !selectedItemByPath(t, inv, a).BranchDeleted || !selectedItemByPath(t, inv, b).BranchDeleted {
		t.Fatalf("inv=%+v", inv)
	}
	for _, path := range []string{a, b} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("selected path survived: %s %v", path, err)
		}
	}
	if _, err := os.Stat(other); err != nil {
		t.Fatal(err)
	}
	if !first.BranchExists(t, "unselected") || !first.BranchExists(t, "stale") || first.BranchExists(t, "selected-a") || second.BranchExists(t, "selected-b") {
		t.Fatal("branch allowlist violated")
	}
	if !strings.Contains(first.RegisteredWorktrees(t), selectedItemByPath(t, dry, stale).Path) {
		t.Fatal("unselected stale registration pruned")
	}
}

func TestSelectedRealGitAdversarialRevalidation(t *testing.T) {
	for _, drift := range []string{"dirty", "lock", "HEAD", "branch", "git link", "protection"} {
		t.Run(drift, func(t *testing.T) {
			repo := testgit.NewRepository(t)
			path := repo.CreateMergedWorktree(t, "selected")
			other := repo.CreateMergedWorktree(t, "unselected")
			protected := repo.Path
			if drift == "protection" {
				protected = filepath.Join(t.TempDir(), "protected")
				selectionSymlink(t, repo.Path, protected)
			}
			opts := Options{Roots: []string{repo.Root}, SelectedPaths: []string{path}, Execute: true, Interactive: true, ProtectedPath: protected}
			opts.ConfirmSelection = func(SelectionPreview) bool {
				switch drift {
				case "dirty":
					testgit.WriteFile(t, filepath.Join(path, "untracked"), "keep me")
				case "lock":
					testgit.Run(t, repo.Path, "worktree", "lock", path)
				case "HEAD":
					testgit.Run(t, path, "reset", "--hard", "main")
				case "branch":
					testgit.Run(t, path, "switch", "-c", "replacement")
				case "git link":
					data, err := os.ReadFile(filepath.Join(other, ".git"))
					if err != nil {
						t.Fatal(err)
					}
					testgit.WriteFile(t, filepath.Join(path, ".git"), string(data))
				case "protection":
					if err := os.Remove(protected); err != nil {
						t.Fatal(err)
					}
					selectionSymlink(t, path, protected)
				}
				return true
			}
			inv, err := New(gitx.New("git")).Run(context.Background(), opts)
			if err == nil || inv.Summary.Removed != 0 || selectedItemByPath(t, inv, path).Action != model.ActionKept {
				t.Fatalf("err=%v inv=%+v", err, inv)
			}
			for _, remaining := range []string{path, other} {
				if _, err := os.Stat(remaining); err != nil {
					t.Fatalf("lost worktree: %v", err)
				}
			}
		})
	}
}

func TestSelectedRealGitPartialCancellation(t *testing.T) {
	repo := testgit.NewRepository(t)
	a, b := repo.CreateMergedWorktree(t, "a"), repo.CreateMergedWorktree(t, "b")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	backend := &selectionHooks{Git: gitx.New("git"), afterRemove: cancel}
	inv, err := New(backend).Run(ctx, Options{Roots: []string{repo.Root}, SelectedPaths: []string{a, b}, Execute: true, DeleteBranch: true})
	if err == nil || inv.Summary.Removed != 1 || !selectedItemByPath(t, inv, a).Removed || selectedItemByPath(t, inv, b).Action != model.ActionKept {
		t.Fatalf("err=%v inv=%+v", err, inv)
	}
	if _, err := os.Stat(a); !os.IsNotExist(err) {
		t.Fatalf("completed removal not reflected on disk: %v", err)
	}
	if _, err := os.Stat(b); err != nil {
		t.Fatal(err)
	}
	if !repo.BranchExists(t, "a") || !repo.BranchExists(t, "b") {
		t.Fatal("started branch deletion after cancellation")
	}
}

func TestSelectedRealGitProviderSquashRetainsBranch(t *testing.T) {
	repo, path, head, merge := squashFixture(t, "selected-squash")
	inv, err := New(gitx.New("git")).Run(context.Background(), Options{Roots: []string{repo.Root}, SelectedPaths: []string{path}, Provider: githubProofClient(head, merge, head), Execute: true, DeleteBranch: true})
	if err != nil {
		t.Fatal(err)
	}
	item := selectedItemByPath(t, inv, path)
	if !item.Removed || item.BranchDeleted || !repo.BranchExists(t, "selected-squash") {
		t.Fatalf("item=%+v", item)
	}
}

func TestSelectedRealGitProviderProofDrift(t *testing.T) {
	repo, path, head, merge := squashFixture(t, "selected-drift")
	inv, err := New(gitx.New("git")).Run(context.Background(), Options{Roots: []string{repo.Root}, SelectedPaths: []string{path}, Provider: githubProofClient(head, merge, "changed"), Execute: true, DeleteBranch: true})
	if err == nil || selectedItemByPath(t, inv, path).Removed || selectedItemByPath(t, inv, path).Action != model.ActionKept {
		t.Fatalf("err=%v inv=%+v", err, inv)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatal(err)
	}
	if !repo.BranchExists(t, "selected-drift") {
		t.Fatal("branch deleted without fresh proof")
	}
}

func TestSelectedRealGitRetainsSharedBranch(t *testing.T) {
	for _, dirty := range []bool{false, true} {
		t.Run(map[bool]string{false: "clean", true: "dirty"}[dirty], func(t *testing.T) {
			repo := testgit.NewRepository(t)
			selected := repo.CreateMergedWorktree(t, "shared")
			other := filepath.Join(repo.Worktrees, "unselected-shared")
			testgit.Run(t, repo.Path, "worktree", "add", "--force", other, "shared")
			if dirty {
				testgit.WriteFile(t, filepath.Join(other, "untracked.txt"), "unselected data\n")
			}
			head := testgit.Run(t, other, "rev-parse", "HEAD")
			status := testgit.Run(t, other, "status", "--porcelain")
			inv, err := New(gitx.New("git")).Run(context.Background(), Options{Roots: []string{repo.Root}, SelectedPaths: []string{selected}, Execute: true, DeleteBranch: true})
			item := selectedItemByPath(t, inv, selected)
			if !repo.BranchExists(t, "shared") {
				t.Fatal("deleted shared branch used by unselected checkout")
			}
			if err == nil || !item.Removed || item.BranchDeleted || item.Action != model.ActionRemoved || !strings.Contains(item.Error, "still checked out") {
				t.Fatalf("err=%v item=%+v", err, item)
			}
			if selectedItemByPath(t, inv, other).Action != model.ActionKept || inv.Summary.Removed != 1 {
				t.Fatalf("inv=%+v", inv)
			}
			assertSharedCheckoutPreserved(t, selected, other, head, status)

		})
	}
}

func TestSelectedRealGitRemovesBothSharedCheckouts(t *testing.T) {
	for _, reverse := range []bool{false, true} {
		t.Run(fmt.Sprint(reverse), func(t *testing.T) {
			repo := testgit.NewRepository(t)
			first := repo.CreateMergedWorktree(t, "shared")
			second := filepath.Join(repo.Worktrees, "second-shared")
			testgit.Run(t, repo.Path, "worktree", "add", "--force", second, "shared")
			other := repo.CreateMergedWorktree(t, "unselected")
			paths := []string{first, second}
			if reverse {
				paths[0], paths[1] = paths[1], paths[0]
			}
			inv, err := New(gitx.New("git")).Run(context.Background(), Options{Roots: []string{repo.Root}, SelectedPaths: paths, Execute: true, DeleteBranch: true})
			if err != nil || len(inv.Errors) != 0 || inv.Summary.Removed != 2 || inv.Summary.Pruned != 0 {
				t.Fatalf("err=%v inv=%+v", err, inv)
			}
			assertSharedBranchRemoved(t, repo, inv, paths)
			if selectedItemByPath(t, inv, other).Action != model.ActionKept || !repo.BranchExists(t, "unselected") {
				t.Fatal("changed unselected worktree/branch")
			}
		})
	}
}

func assertSharedCheckoutPreserved(t *testing.T, selected, other, head, status string) {
	t.Helper()
	if _, err := os.Stat(selected); !os.IsNotExist(err) {
		t.Fatalf("selected path survives: %v", err)
	}
	if got := testgit.Run(t, other, "rev-parse", "HEAD"); got != head {
		t.Fatalf("unselected HEAD changed: %q -> %q", head, got)
	}
	if got := testgit.Run(t, other, "status", "--porcelain"); got != status {
		t.Fatalf("unselected status changed: %q -> %q", status, got)
	}
}

func assertSharedBranchRemoved(t *testing.T, repo *testgit.Repository, inv model.Inventory, paths []string) {
	t.Helper()
	deleted := 0
	for _, path := range paths {
		item := selectedItemByPath(t, inv, path)
		if !item.Removed || item.Error != "" {
			t.Fatalf("contradictory result: %+v", item)
		}
		if item.BranchDeleted {
			deleted++
		}
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("selected survives: %v", err)
		}
	}
	if deleted != 1 || repo.BranchExists(t, "shared") {
		t.Fatalf("branch deleted actions=%d", deleted)
	}
}
