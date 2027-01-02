package workspace

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/marcus/sidecar/internal/config"
	"github.com/marcus/sidecar/internal/plugin"
)

func TestMergeWorkflowStepString(t *testing.T) {
	tests := []struct {
		step     MergeWorkflowStep
		expected string
	}{
		{MergeStepReviewDiff, "Review Diff"},
		{MergeStepPush, "Push Branch"},
		{MergeStepGeneratePR, "Draft PR"},
		{MergeStepEditPR, "Edit PR"},
		{MergeStepCreatePR, "Create PR"},
		{MergeStepWaitingMerge, "Waiting for Merge"},
		{MergeStepPostMergeConfirmation, "Confirm Cleanup"},
		{MergeStepCleanup, "Cleanup"},
		{MergeStepDone, "Done"},
		{MergeWorkflowStep(99), "Unknown"},
	}

	for _, tt := range tests {
		t.Run(tt.expected, func(t *testing.T) {
			result := tt.step.String()
			if result != tt.expected {
				t.Errorf("MergeWorkflowStep(%d).String() = %q, want %q", tt.step, result, tt.expected)
			}
		})
	}
}

func TestTruncateDiff(t *testing.T) {
	tests := []struct {
		name     string
		diff     string
		maxLines int
		wantLen  int // Expected number of lines
	}{
		{
			name:     "short diff",
			diff:     "line1\nline2\nline3",
			maxLines: 5,
			wantLen:  3,
		},
		{
			name:     "exact limit",
			diff:     "line1\nline2\nline3\nline4\nline5",
			maxLines: 5,
			wantLen:  5,
		},
		{
			name:     "over limit",
			diff:     "line1\nline2\nline3\nline4\nline5\nline6\nline7",
			maxLines: 3,
			wantLen:  4, // 3 lines + truncation message
		},
		{
			name:     "empty diff",
			diff:     "",
			maxLines: 5,
			wantLen:  1, // Just the empty string
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := truncateDiff(tt.diff, tt.maxLines)

			// For short diff, result should equal input
			if tt.name == "short diff" && result != tt.diff {
				t.Errorf("truncateDiff() should not modify short diff")
			}

			// For over limit, result should contain truncation message
			if tt.name == "over limit" && !strings.Contains(result, "more lines") {
				t.Errorf("truncateDiff() over limit should contain truncation message")
			}
		})
	}
}

func TestMergeWorkflowState(t *testing.T) {
	wt := &Worktree{
		Name:       "test-branch",
		Path:       "/tmp/test",
		Branch:     "test-branch",
		BaseBranch: "main",
	}

	state := &MergeWorkflowState{
		Worktree:   wt,
		Step:       MergeStepReviewDiff,
		PRTitle:    "Test PR",
		StepStatus: make(map[MergeWorkflowStep]string),
	}

	// Test initial state
	if state.Worktree != wt {
		t.Error("Worktree not set correctly")
	}
	if state.Step != MergeStepReviewDiff {
		t.Errorf("Step = %v, want MergeStepReviewDiff", state.Step)
	}

	// Test step status
	state.StepStatus[MergeStepReviewDiff] = "done"
	if state.StepStatus[MergeStepReviewDiff] != "done" {
		t.Error("StepStatus not working correctly")
	}
}

func TestCancelMergeWorkflow(t *testing.T) {
	p := &Plugin{
		viewMode: ViewModeMerge,
		mergeState: &MergeWorkflowState{
			Worktree: &Worktree{Name: "test"},
		},
	}

	p.cancelMergeWorkflow()

	if p.mergeState != nil {
		t.Error("mergeState should be nil after cancel")
	}
	if p.viewMode != ViewModeList {
		t.Errorf("viewMode = %v, want ViewModeList", p.viewMode)
	}
}

func TestParsePRMergeStatus(t *testing.T) {
	// Test parsing various JSON responses from gh pr view
	tests := []struct {
		name     string
		json     string
		expected bool
	}{
		{
			name:     "merged true",
			json:     `{"state":"MERGED","merged":true}`,
			expected: true,
		},
		{
			name:     "merged true with whitespace",
			json:     `{"state": "MERGED", "merged": true}`,
			expected: true,
		},
		{
			name:     "state MERGED only",
			json:     `{"state":"MERGED","merged":false}`,
			expected: true, // State takes precedence
		},
		{
			name:     "not merged",
			json:     `{"state":"OPEN","merged":false}`,
			expected: false,
		},
		{
			name:     "closed but not merged",
			json:     `{"state":"CLOSED","merged":false}`,
			expected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Parse using same logic as checkPRMerged
			var prStatus struct {
				State  string `json:"state"`
				Merged bool   `json:"merged"`
			}
			err := json.Unmarshal([]byte(tt.json), &prStatus)
			if err != nil {
				t.Fatalf("failed to parse JSON: %v", err)
			}

			merged := prStatus.Merged || prStatus.State == "MERGED"
			if merged != tt.expected {
				t.Errorf("parsed merged = %v, want %v", merged, tt.expected)
			}
		})
	}
}

func TestCheckCleanupComplete(t *testing.T) {
	tests := []struct {
		name        string
		pendingOps  int
		wantDone    bool
		wantOpsLeft int
	}{
		{
			name:        "last operation completes",
			pendingOps:  1,
			wantDone:    true,
			wantOpsLeft: 0,
		},
		{
			name:        "still waiting for more",
			pendingOps:  3,
			wantDone:    false,
			wantOpsLeft: 2,
		},
		{
			name:        "already zero",
			pendingOps:  0,
			wantDone:    true,
			wantOpsLeft: -1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := &Plugin{
				mergeState: &MergeWorkflowState{
					Step:              MergeStepCleanup,
					StepStatus:        make(map[MergeWorkflowStep]string),
					PendingCleanupOps: tt.pendingOps,
				},
			}

			done := p.checkCleanupComplete()

			if done != tt.wantDone {
				t.Errorf("checkCleanupComplete() = %v, want %v", done, tt.wantDone)
			}
			if p.mergeState.PendingCleanupOps != tt.wantOpsLeft {
				t.Errorf("PendingCleanupOps = %v, want %v", p.mergeState.PendingCleanupOps, tt.wantOpsLeft)
			}
			if done && p.mergeState.Step != MergeStepDone {
				t.Errorf("Step = %v, want MergeStepDone when done", p.mergeState.Step)
			}
		})
	}
}

func TestDeleteDoneMsgWarnings(t *testing.T) {
	// Test that DeleteDoneMsg properly carries warnings
	msg := DeleteDoneMsg{
		Name:     "test-worktree",
		Err:      nil,
		Warnings: []string{"Local branch: branch 'feature' not found", "Remote branch: not found"},
	}

	if msg.Name != "test-worktree" {
		t.Errorf("Name = %v, want test-worktree", msg.Name)
	}
	if msg.Err != nil {
		t.Errorf("Err = %v, want nil", msg.Err)
	}
	if len(msg.Warnings) != 2 {
		t.Errorf("len(Warnings) = %v, want 2", len(msg.Warnings))
	}
}

func TestParsePRGenerationOutput(t *testing.T) {
	tests := []struct {
		name      string
		output    string
		wantTitle string
		wantBody  string
	}{
		{
			name:      "clean output with both markers",
			output:    "PR_TITLE: Fix authentication bug\nPR_BODY:\n## Summary\nFixed the auth flow.",
			wantTitle: "Fix authentication bug",
			wantBody:  "## Summary\nFixed the auth flow.",
		},
		{
			name:      "output with preamble before markers",
			output:    "Here is the PR description:\n\nPR_TITLE: Add user dashboard\nPR_BODY:\nNew dashboard feature.",
			wantTitle: "Add user dashboard",
			wantBody:  "New dashboard feature.",
		},
		{
			name:      "title only no body marker",
			output:    "PR_TITLE: Quick fix\nSome body text here.",
			wantTitle: "Quick fix",
			wantBody:  "Some body text here.",
		},
		{
			name:      "empty output",
			output:    "",
			wantTitle: "",
			wantBody:  "",
		},
		{
			name:      "no markers at all",
			output:    "This is just some random text without markers.",
			wantTitle: "",
			wantBody:  "",
		},
		{
			name:      "title with empty body",
			output:    "PR_TITLE: Some title\nPR_BODY:\n",
			wantTitle: "Some title",
			wantBody:  "",
		},
		{
			name:      "title only on last line",
			output:    "PR_TITLE: Solo title",
			wantTitle: "Solo title",
			wantBody:  "",
		},
		{
			name:      "whitespace around markers",
			output:    "  \n PR_TITLE:   Trimmed title  \n PR_BODY: \n  Body with spaces  \n",
			wantTitle: "Trimmed title",
			wantBody:  "Body with spaces",
		},
		{
			name:      "multiline body",
			output:    "PR_TITLE: Feature X\nPR_BODY:\n## Summary\n- Change 1\n- Change 2\n\n## Details\nMore info here.",
			wantTitle: "Feature X",
			wantBody:  "## Summary\n- Change 1\n- Change 2\n\n## Details\nMore info here.",
		},
		{
			name:      "title and body on same line",
			output:    "PR_TITLE: foo PR_BODY: bar",
			wantTitle: "foo",
			wantBody:  "bar",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotTitle, gotBody := parsePRGenerationOutput(tt.output)
			if gotTitle != tt.wantTitle {
				t.Errorf("parsePRGenerationOutput() title = %q, want %q", gotTitle, tt.wantTitle)
			}
			if gotBody != tt.wantBody {
				t.Errorf("parsePRGenerationOutput() body = %q, want %q", gotBody, tt.wantBody)
			}
		})
	}
}

func TestBuildFallbackPRDescription(t *testing.T) {
	tests := []struct {
		name        string
		branch      string
		commitLog   string
		diffStat    string
		wantTitle   string
		wantBodyHas []string
	}{
		{
			name:        "basic branch name cleanup",
			branch:      "feature/add-user-auth",
			commitLog:   "abc1234 Add login endpoint\ndef5678 Add logout",
			diffStat:    " 3 files changed, 50 insertions(+)",
			wantTitle:   "feature add user auth",
			wantBodyHas: []string{"Add login endpoint", "Add logout", "Files Changed"},
		},
		{
			name:        "underscore and dash cleanup",
			branch:      "fix_the-broken_thing",
			commitLog:   "",
			diffStat:    "",
			wantTitle:   "fix the broken thing",
			wantBodyHas: []string{"## Summary"},
		},
		{
			name:        "empty everything",
			branch:      "",
			commitLog:   "",
			diffStat:    "",
			wantTitle:   "",
			wantBodyHas: []string{"## Summary"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotTitle, gotBody := buildFallbackPRDescription(tt.branch, tt.commitLog, tt.diffStat)
			if gotTitle != tt.wantTitle {
				t.Errorf("buildFallbackPRDescription() title = %q, want %q", gotTitle, tt.wantTitle)
			}
			for _, substr := range tt.wantBodyHas {
				if !strings.Contains(gotBody, substr) {
					t.Errorf("buildFallbackPRDescription() body missing %q", substr)
				}
			}
		})
	}
}

func TestBuildPRDescriptionTemplates(t *testing.T) {
	baseArgs := []string{"feature/login", "main", "td-1a2b", "Fix login flow", "abc123 Add login", " 1 file changed, 2 insertions(+)"}

	t.Run("empty templates keep defaults", func(t *testing.T) {
		title, body := buildPRDescription(baseArgs[0], baseArgs[1], baseArgs[2], baseArgs[3], baseArgs[4], baseArgs[5], "", "")
		if title != "feature login" {
			t.Fatalf("title = %q", title)
		}
		if !strings.Contains(body, "## Summary") || !strings.Contains(body, "- abc123 Add login") || !strings.Contains(body, "1 file changed") {
			t.Fatalf("body = %q", body)
		}
	})

	t.Run("expands all placeholders", func(t *testing.T) {
		title, body := buildPRDescription(baseArgs[0], baseArgs[1], baseArgs[2], baseArgs[3], baseArgs[4], baseArgs[5],
			"{task_title} [{base}]", "Branch: {branch}\nTask: {task_id}\n\n{commits}\n\n{diffstat}")
		if title != "Fix login flow [main]" {
			t.Fatalf("title = %q", title)
		}
		wantBody := "Branch: feature/login\nTask: td-1a2b\n\nabc123 Add login\n\n 1 file changed, 2 insertions(+)"
		if body != wantBody {
			t.Fatalf("body = %q, want %q", body, wantBody)
		}
	})

	t.Run("unknown placeholders are preserved and title whitespace collapses", func(t *testing.T) {
		title, body := buildPRDescription(baseArgs[0], baseArgs[1], baseArgs[2], baseArgs[3], baseArgs[4], baseArgs[5],
			"{task_title}\n  {unknown}", "{unknown}\n{commits}")
		if title != "Fix login flow {unknown}" {
			t.Fatalf("title = %q", title)
		}
		if body != "{unknown}\nabc123 Add login" {
			t.Fatalf("body = %q", body)
		}
	})

	t.Run("empty rendered template falls back to defaults", func(t *testing.T) {
		title, body := buildPRDescription("feature/login", "main", "", "", "", "", "{task_title}", "{task_id}")
		if title != "feature login" {
			t.Fatalf("title = %q", title)
		}
		if !strings.Contains(body, "## Summary") {
			t.Fatalf("body = %q", body)
		}
	})
}

func initTemplateTestRepo(t *testing.T) string {
	t.Helper()
	repo := t.TempDir()
	mustGit(t, repo, "init", "-b", "main")
	mustGit(t, repo, "config", "user.email", "test@example.com")
	mustGit(t, repo, "config", "user.name", "Test")
	mustWrite(t, filepath.Join(repo, "base.txt"), "base\n")
	mustGit(t, repo, "add", "base.txt")
	mustGit(t, repo, "commit", "-m", "base")
	mustGit(t, repo, "checkout", "-b", "feature/login")
	mustWrite(t, filepath.Join(repo, "login.go"), "package login\n")
	mustGit(t, repo, "add", "login.go")
	mustGit(t, repo, "commit", "-m", "Add login flow")
	return repo
}

func TestGeneratePRDescriptionUsesConfiguredTemplates(t *testing.T) {
	repo := initTemplateTestRepo(t)
	cfg := config.Default()
	cfg.Plugins.Workspace.PRTitleTemplate = "{task_title} ({base})"
	cfg.Plugins.Workspace.PRBodyTemplate = "Branch: {branch}\nTask: {task_id}\n\n{commits}\n\n{diffstat}"

	p := New()
	p.operationCtx = context.Background()
	p.ctx = &plugin.Context{Config: cfg, WorkDir: repo, ProjectRoot: repo}
	wt := &Worktree{
		Name: "login", Path: repo, Branch: "feature/login",
		TaskID: "td-1a2b", TaskTitle: "Fix login flow",
	}

	msg := p.generatePRDescription(wt, "main", false)().(PRGenerationDoneMsg)
	if msg.Err != nil {
		t.Fatal(msg.Err)
	}
	if msg.Title != "Fix login flow (main)" {
		t.Fatalf("title = %q", msg.Title)
	}
	for _, want := range []string{"Branch: feature/login", "Task: td-1a2b", "Add login flow", "login.go"} {
		if !strings.Contains(msg.Body, want) {
			t.Fatalf("body missing %q:\n%s", want, msg.Body)
		}
	}
}

func TestGeneratePRDescriptionFetchesLinkedTaskTitleForTemplate(t *testing.T) {
	stubTd(t)
	repo := initTemplateTestRepo(t)
	cfg := config.Default()
	cfg.Plugins.Workspace.PRTitleTemplate = "{task_title}"
	cfg.Plugins.Workspace.PRBodyTemplate = "Task {task_id}"

	p := New()
	p.operationCtx = context.Background()
	p.ctx = &plugin.Context{Config: cfg, WorkDir: repo, ProjectRoot: repo}
	wt := &Worktree{Name: "login", Path: repo, Branch: "feature/login", TaskID: "td-1a2b", TaskTitle: "Stale title"}

	msg := p.generatePRDescription(wt, "main", false)().(PRGenerationDoneMsg)
	if msg.Err != nil {
		t.Fatal(msg.Err)
	}
	if msg.Title != "Issue td-1a2b" {
		t.Fatalf("title = %q, want fresh fetched task title", msg.Title)
	}
	if msg.Body != "Task td-1a2b" {
		t.Fatalf("body = %q", msg.Body)
	}
}

func TestParsePRGenerationOutput_EmptyTitleFallback(t *testing.T) {
	// When agent output has PR_TITLE marker but no actual title text,
	// parsePRGenerationOutput returns "" so the caller uses the cleaned branch name.
	tests := []struct {
		name      string
		output    string
		wantTitle string
	}{
		{
			name:      "empty title after marker",
			output:    "PR_TITLE: \nPR_BODY:\nSome body text.",
			wantTitle: "",
		},
		{
			name:      "whitespace-only title",
			output:    "PR_TITLE:    \nPR_BODY:\nBody.",
			wantTitle: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotTitle, _ := parsePRGenerationOutput(tt.output)
			if gotTitle != tt.wantTitle {
				t.Errorf("parsePRGenerationOutput() title = %q, want %q", gotTitle, tt.wantTitle)
			}
		})
	}

	// Verify that buildFallbackPRDescription cleans branch names properly
	// when used as a title fallback (matches the logic in generatePRDescription).
	branchTests := []struct {
		branch    string
		wantTitle string
	}{
		{"shrike/td-2abc-fix-auth-flow", "shrike td 2abc fix auth flow"},
		{"feature/my_branch-name", "feature my branch name"},
		{"simple", "simple"},
		{"---", ""},
		{"/_-/", ""},
	}
	for _, tt := range branchTests {
		t.Run("fallback_"+tt.branch, func(t *testing.T) {
			gotTitle, _ := buildFallbackPRDescription(tt.branch, "", "")
			if gotTitle != tt.wantTitle {
				t.Errorf("buildFallbackPRDescription(%q) title = %q, want %q", tt.branch, gotTitle, tt.wantTitle)
			}
		})
	}
}

func TestPrintModeArgsEntries(t *testing.T) {
	// Verify all PrintModeArgs entries have corresponding AgentCommands
	for agentType, args := range PrintModeArgs {
		if len(args) == 0 {
			t.Errorf("PrintModeArgs[%q] is empty", agentType)
		}
		cmd, ok := AgentCommands[agentType]
		if !ok || cmd == "" {
			t.Errorf("PrintModeArgs has %q but AgentCommands does not", agentType)
		}
	}
}

func TestSummarizeGitError(t *testing.T) {
	tests := []struct {
		name         string
		errMsg       string
		wantSummary  string
		wantDiverged bool
	}{
		{
			name:         "nil error",
			errMsg:       "",
			wantSummary:  "",
			wantDiverged: false,
		},
		{
			name:         "fast-forward not possible",
			errMsg:       "pull: fatal: Not possible to fast-forward, aborting.: exit status 128",
			wantSummary:  "Local and remote branches have diverged",
			wantDiverged: true,
		},
		{
			name:         "cannot fast-forward",
			errMsg:       "pull: error: cannot fast-forward your working tree",
			wantSummary:  "Local and remote branches have diverged",
			wantDiverged: true,
		},
		{
			name:         "branches have diverged",
			errMsg:       "pull: hint: Diverging branches have diverged and must be merged",
			wantSummary:  "Local and remote branches have diverged",
			wantDiverged: true,
		},
		{
			name:         "rebase conflict",
			errMsg:       "rebase failed: CONFLICT (content): Merge conflict in file.go",
			wantSummary:  "Conflicts detected - resolve manually",
			wantDiverged: false,
		},
		{
			name:         "merge conflict",
			errMsg:       "merge failed: Automatic merge failed; fix conflicts and then commit",
			wantSummary:  "Conflicts detected - resolve manually",
			wantDiverged: false,
		},
		{
			name:         "unmerged files",
			errMsg:       "error: you have unmerged files in the working tree",
			wantSummary:  "Unmerged files - resolve conflicts manually",
			wantDiverged: false,
		},
		{
			name:         "local changes blocking",
			errMsg:       "error: Your local changes to the following files would be overwritten",
			wantSummary:  "Uncommitted local changes blocking pull",
			wantDiverged: false,
		},
		{
			name:         "network error",
			errMsg:       "fatal: Could not resolve host: github.com",
			wantSummary:  "Network error - unable to reach remote",
			wantDiverged: false,
		},
		{
			name:         "permission denied",
			errMsg:       "Permission denied (publickey)",
			wantSummary:  "Authentication failed",
			wantDiverged: false,
		},
		{
			name:         "not a git repository",
			errMsg:       "fatal: not a git repository",
			wantSummary:  "Git repository not found",
			wantDiverged: false,
		},
		{
			name:         "unknown error truncated",
			errMsg:       "some very long error message that exceeds sixty characters and should be truncated properly",
			wantSummary:  "some very long error message that exceeds sixty character...",
			wantDiverged: false,
		},
		{
			name:         "multiline error uses first line",
			errMsg:       "first line of error\nsecond line\nthird line",
			wantSummary:  "first line of error",
			wantDiverged: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var err error
			if tt.errMsg != "" {
				err = fmt.Errorf("%s", tt.errMsg)
			}

			gotSummary, gotFull, gotDiverged := summarizeGitError(err)

			if gotSummary != tt.wantSummary {
				t.Errorf("summarizeGitError() summary = %q, want %q", gotSummary, tt.wantSummary)
			}
			if gotDiverged != tt.wantDiverged {
				t.Errorf("summarizeGitError() diverged = %v, want %v", gotDiverged, tt.wantDiverged)
			}
			// Full error should preserve original message
			if err != nil && gotFull != tt.errMsg {
				t.Errorf("summarizeGitError() full = %q, want %q", gotFull, tt.errMsg)
			}
		})
	}
}
