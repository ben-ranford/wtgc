package integration_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/ben-ranford/wtgc/internal/model"
	"github.com/ben-ranford/wtgc/internal/testgit"
)

func TestSelectedConfirmationSignalsExitWithOpenStdin(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("SIGINT/SIGTERM delivery via os.Process.Signal is not supported on Windows; not signal coverage")
	}
	for _, signal := range []os.Signal{os.Interrupt, syscall.SIGTERM} {
		t.Run(signal.String(), func(t *testing.T) {
			checkSelectionConfirmationSignal(t, signal)
		})
	}
}

type selectionPromptWriter struct {
	buffer bytes.Buffer
	ready  chan struct{}
	once   sync.Once
}

func (w *selectionPromptWriter) Write(p []byte) (int, error) {
	n, err := w.buffer.Write(p)
	if strings.Contains(w.buffer.String(), "[y/N]") {
		w.once.Do(func() { close(w.ready) })
	}
	return n, err
}

func (w *selectionPromptWriter) String() string { return w.buffer.String() }

// Exercise inherited native stdin, not a strings.Reader passed to run. This
// contract runs on Windows too: deadline support is not a Close capability.
func TestSelectedConfirmationBinaryPipeAnswers(t *testing.T) {
	for _, answer := range []string{"yes\n", "no\n", "", "yes"} {
		t.Run(fmt.Sprintf("answer=%q", answer), func(t *testing.T) {
			checkSelectionBinaryPipeAnswer(t, answer)
		})
	}
}

func assertBinaryPipeReport(t *testing.T, answer string, stdout, stderr *bytes.Buffer) int {
	t.Helper()
	var inv model.Inventory
	if err := json.Unmarshal(stdout.Bytes(), &inv); err != nil {
		t.Fatal(err)
	}
	removed := 0
	if answer == "yes\n" {
		removed = 1
	}
	if inv.SchemaVersion != "1.1.0" || inv.Summary.Removed != removed || inv.Summary.Pruned != 0 {
		t.Fatalf("unexpected inventory: %+v", inv)
	}
	if strings.Count(stderr.String(), "[y/N]") != 1 {
		t.Fatalf("prompt=%s", stderr)
	}
	return removed
}

func assertBinaryPipeRepository(t *testing.T, repo *testgit.Repository, selected, other, before string, removed int) {
	t.Helper()
	_, err := os.Stat(selected)
	if removed == 1 && !os.IsNotExist(err) || removed == 0 && err != nil {
		t.Fatalf("selected: %v", err)
	}
	if _, err := os.Stat(other); err != nil {
		t.Fatal(err)
	}
	if !repo.BranchExists(t, "selected") || !repo.BranchExists(t, "unselected") {
		t.Fatal("changed branches")
	}
	if removed == 0 && repo.RegisteredWorktrees(t) != before {
		t.Fatal("decline/EOF changed registrations")
	}
}

func assertSelectionSignalResult(t *testing.T, repo *testgit.Repository, selected, other, before string, stdout *bytes.Buffer, stderr *selectionPromptWriter) {
	t.Helper()
	var inv model.Inventory
	if err := json.Unmarshal(stdout.Bytes(), &inv); err != nil {
		t.Fatalf("decode: %v\nstdout=%s\nstderr=%s", err, stdout, stderr.String())
	}
	if inv.Summary.Removed != 0 || inv.Summary.Pruned != 0 || !strings.Contains(strings.Join(inv.Errors, " "), "canceled") {
		t.Fatalf("inv=%+v", inv)
	}
	for _, item := range inv.Worktrees {
		requireKept(t, item)
	}
	for _, path := range []string{selected, other} {
		if _, err := os.Stat(path); err != nil {
			t.Fatal(err)
		}
	}
	for _, branch := range []string{"selected", "unselected", "stale"} {
		if !repo.BranchExists(t, branch) {
			t.Fatalf("deleted branch %s", branch)
		}
	}
	if got := repo.RegisteredWorktrees(t); got != before {
		t.Fatalf("registrations changed:\nbefore=%s\nafter=%s", before, got)
	}
}

func checkSelectionConfirmationSignal(t *testing.T, signal os.Signal) {
	t.Helper()
	repo := newRepository(t)
	selected := repo.CreateMergedWorktree(t, "selected")
	other := repo.CreateMergedWorktree(t, "unselected")
	stale := repo.CreateMergedWorktree(t, "stale")
	if err := os.RemoveAll(stale); err != nil {
		t.Fatal(err)
	}
	before := repo.RegisteredWorktrees(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, wtgcBinary(t), "clean", "--select", selected, "--interactive", "--delete-branch", "--json", repo.Root)
	cmd.Dir = repo.Path
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer stdin.Close() // Remains open through the signal and bounded exit assertion.
	var stdout bytes.Buffer
	stderr := &selectionPromptWriter{ready: make(chan struct{})}
	cmd.Stdout, cmd.Stderr = &stdout, stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done, exited := make(chan error, 1), make(chan struct{})
	go func() { done <- cmd.Wait(); close(exited) }()
	t.Cleanup(func() { cancel(); <-exited })
	select {
	case <-stderr.ready:
	case err := <-done:
		t.Fatalf("exited before confirmation: %v\n%s", err, stderr.String())
	case <-ctx.Done():
		t.Fatal("confirmation prompt deadline exceeded")
	}
	if err := cmd.Process.Signal(signal); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 {
			t.Fatalf("exit=%v, want cancellation exit 1", err)
		}
	case <-time.After(5 * time.Second):
		cancel()
		<-exited
		t.Fatal("signal did not interrupt selected confirmation while stdin stayed open")
	}
	assertSelectionSignalResult(t, repo, selected, other, before, &stdout, stderr)

}

func checkSelectionBinaryPipeAnswer(t *testing.T, answer string) {
	t.Helper()
	repo := newRepository(t)
	selected := repo.CreateMergedWorktree(t, "selected")
	other := repo.CreateMergedWorktree(t, "unselected")
	before := repo.RegisteredWorktrees(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, wtgcBinary(t), "clean", "--select", selected, "--interactive", "--json", repo.Root)
	cmd.Dir = repo.Path
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer stdin.Close()
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(stdin, answer); err != nil {
		t.Fatal(err)
	}
	if err := stdin.Close(); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("exit=%v stdout=%s stderr=%s", err, &stdout, &stderr)
	}
	removed := assertBinaryPipeReport(t, answer, &stdout, &stderr)
	assertBinaryPipeRepository(t, repo, selected, other, before, removed)

}
