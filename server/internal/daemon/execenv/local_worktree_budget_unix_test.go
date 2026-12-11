//go:build !windows

package execenv

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestIsolatedWorktreeAddInterrupt(t *testing.T) {
	for _, tc := range []struct {
		name string
		want error
	}{
		{"deadline", ErrWorktreePrepareTimeout},
		{"cancel", context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := newTestRepo(t)
			root := t.TempDir()
			other := filepath.Join(root, "other")
			gitRun(t, repo, "worktree", "add", "--detach", "--lock", other, "HEAD")
			userFile := filepath.Join(other, "keep")
			if err := os.WriteFile(userFile, []byte("user data"), 0o600); err != nil {
				t.Fatal(err)
			}

			// A smudge filter blocks during reset, while Git still holds the
			// initializing lock. The filter deliberately emits private data
			// next to numeric progress to exercise the diagnostic boundary.
			attrs := filepath.Join(repo, ".gitattributes")
			if err := os.WriteFile(attrs, []byte("probe.txt filter=slow\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(repo, "probe.txt"), []byte("probe\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			gitRun(t, repo, "add", ".gitattributes", "probe.txt")
			gitRun(t, repo, "commit", "-m", "add filter fixture")
			filter := filepath.Join(root, "filter")
			if err := os.WriteFile(filter, []byte(`#!/bin/sh
printf '%s\n' "$$" > "$WORKTREE_FILTER_PID"
printf '\rUpdating files: 95%% (95/100)\rSECRET=private-value %s\n' "$PWD" >&2
exec /bin/sleep 180
`), 0o700); err != nil {
				t.Fatal(err)
			}
			gitRun(t, repo, "config", "filter.slow.smudge", fmt.Sprintf("%q", filter))
			gitRun(t, repo, "config", "filter.slow.clean", "cat")
			gitRun(t, repo, "config", "filter.slow.required", "true")
			pidFile := filepath.Join(root, "filter.pid")

			params := PrepareParams{
				WorkspacesRoot: filepath.Join(root, "workspaces"),
				WorkspaceID:    testBranchOwner.WorkspaceID, AgentName: "J", Provider: "claude",
				TaskID: "11112222-3333-4444-5555-666677778888", IssueIdentifier: "TEST-1",
				LocalWorktree: &LocalWorktreeParams{LocalPath: repo},
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if tc.want == ErrWorktreePrepareTimeout {
				var stop context.CancelFunc
				ctx, stop = context.WithTimeout(ctx, 45*time.Second)
				defer stop()
			}
			type result struct {
				env *Environment
				err error
			}
			done := make(chan result, 1)
			go func() {
				env, err := PrepareIsolated(ctx, preparationHelperTestCommand("WORKTREE_FILTER_PID="+pidFile), params, worktreeTestLogger())
				done <- result{env, err}
			}()

			var pid string
			for until := time.Now().Add(35 * time.Second); time.Now().Before(until) && pid == ""; {
				data, _ := os.ReadFile(pidFile)
				pid = strings.TrimSpace(string(data))
				if pid == "" {
					time.Sleep(10 * time.Millisecond)
				}
			}
			if pid == "" {
				cancel()
				got := <-done
				t.Fatalf("smudge filter did not start: %v", got.err)
			}
			if tc.want == context.Canceled {
				cancel()
			}
			got := <-done
			if got.env != nil || !errors.Is(got.err, tc.want) {
				t.Fatalf("PrepareIsolated = (%v, %v), want nil and %v", got.env, got.err, tc.want)
			}
			message := got.err.Error()
			if !strings.Contains(message, "git worktree add") ||
				strings.Contains(message, "private-value") || strings.Contains(message, root) {
				t.Fatalf("unexpected diagnostic: %q", message)
			}
			if tc.want == ErrWorktreePrepareTimeout && !strings.Contains(message, "95% (95/100)") {
				t.Fatalf("missing partial checkout progress: %q", message)
			}
			// An exited process may briefly remain a zombie until reaped.
			if status, _ := exec.Command("ps", "-o", "stat=", "-p", pid).Output(); len(status) > 0 &&
				!strings.HasPrefix(strings.TrimSpace(string(status)), "Z") {
				t.Fatalf("checkout descendant %s is still running: %s", pid, status)
			}
			worktrees := gitRun(t, repo, "worktree", "list", "--porcelain")
			if strings.Count(worktrees, "worktree ") != 2 || !strings.Contains(worktrees, "locked") ||
				readFile(t, userFile) != "user data" {
				t.Fatalf("interrupted add disturbed registrations or user files: %s", worktrees)
			}

			// Retry the same task. Both the env-root lock and repo lock must
			// already be released, and the partial worktree path reusable.
			gitRun(t, repo, "config", "--remove-section", "filter.slow")
			retryCtx, stop := context.WithTimeout(context.Background(), 90*time.Second)
			defer stop()
			env, err := PrepareIsolated(retryCtx, preparationHelperTestCommand(), params, worktreeTestLogger())
			if err != nil || env == nil || env.LocalWorktree == nil {
				t.Fatalf("retry PrepareIsolated: %v", err)
			}
			env.LocalWorktree.Discard(worktreeTestLogger())
			env.ReleaseLock()
		})
	}
}
