package workspace

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"charm.land/bubbles/v2/textarea"
	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
	"github.com/marcus/sidecar/internal/clip"
	"github.com/marcus/sidecar/internal/issueview"
	appmsg "github.com/marcus/sidecar/internal/msg"
	"github.com/marcus/sidecar/internal/plugins/gitstatus"
)

// MergeWorkflowStep represents the current step in the merge workflow.
type MergeWorkflowStep int

const (
	MergeStepReviewDiff   MergeWorkflowStep = iota
	MergeStepTargetBranch                   // Choose target branch for merge/PR
	MergeStepMergeMethod                    // Choose: PR workflow or direct merge
	MergeStepPush
	MergeStepGeneratePR // User chooses deterministic or disclosed agent assistance
	MergeStepEditPR     // User edits title/body before creation
	MergeStepCreatePR
	MergeStepWaitingMerge
	MergeStepDirectMerge           // Performing direct merge (no PR)
	MergeStepPostMergeConfirmation // User confirms cleanup options after PR merge
	MergeStepCleanup
	MergeStepDone
	MergeStepError // Error display step (strategy-agnostic)
)

// String returns a display name for the merge step.
func (s MergeWorkflowStep) String() string {
	switch s {
	case MergeStepReviewDiff:
		return "Review Diff"
	case MergeStepTargetBranch:
		return "Target Branch"
	case MergeStepMergeMethod:
		return "Merge Method"
	case MergeStepPush:
		return "Push Branch"
	case MergeStepGeneratePR:
		return "Draft PR"
	case MergeStepEditPR:
		return "Edit PR"
	case MergeStepCreatePR:
		return "Create PR"
	case MergeStepWaitingMerge:
		return "Waiting for Merge"
	case MergeStepDirectMerge:
		return "Direct Merge"
	case MergeStepPostMergeConfirmation:
		return "Confirm Cleanup"
	case MergeStepCleanup:
		return "Cleanup"
	case MergeStepDone:
		return "Done"
	case MergeStepError:
		return "Error"
	default:
		return "Unknown"
	}
}

// MergeWorkflowState holds the state for the merge workflow modal.
type MergeWorkflowState struct {
	OperationScope
	Worktree         *Worktree
	Step             MergeWorkflowStep
	DiffSummary      string
	PRTitle          string
	PRBody           string
	PRURL            string
	PR               PRIdentity
	ExistingPR       bool // True if using an existing PR (vs newly created)
	ReviewedOID      string
	PushRemote       string
	BaseRemote       string
	Error            error
	ErrorTitle       string                       // Short title for error display (e.g. "Direct Merge Failed")
	ErrorDetail      string                       // Full error text for display and clipboard copy
	ErrorFromStep    MergeWorkflowStep            // Which step produced the error
	StepStatus       map[MergeWorkflowStep]string // "pending", "running", "done", "error", "skipped"
	DeleteAfterMerge bool                         // true = delete worktree after merge (default)

	// Target branch selection
	TargetBranch       string   // Resolved target branch for merge/PR
	TargetBranchOption int      // Selected index in branch list
	TargetBranches     []string // Available branches for selection

	// Merge method selection
	UseDirectMerge    bool // true = direct merge to base, false = PR workflow
	MergeMethodOption int  // 0 = Create PR (default), 1 = Direct merge

	// Post-merge confirmation options
	DeleteLocalWorktree bool   // Checkbox: delete local worktree (default: true)
	DeleteLocalBranch   bool   // Checkbox: delete local branch (default: true)
	DeleteRemoteBranch  bool   // Checkbox: delete remote branch (default: false)
	PullAfterMerge      bool   // Checkbox: pull changes to current branch after merge
	CurrentBranch       string // Branch user was on before merge (for pull)
	ConfirmationFocus   int    // 0-3=checkboxes, 4=confirm btn, 5=skip btn
	ConfirmationHover   int    // Mouse hover state

	// PR generation state
	PRGenerationDots       int                // Animation counter for progress dots (0-3)
	PRGenerationCancel     context.CancelFunc // Cancel func for in-flight agent process
	PRGenerationActive     bool
	PRTitleInput           textinput.Model
	PRBodyInput            textarea.Model
	PRPollAttempt          int
	PRWatchStopped         bool
	PRPollKind             PRPollKind
	ForceDeleteRequired    bool // squash/rebase means ordinary branch -d cannot prove safety
	ForceDeleteLocalBranch bool // explicit user choice after the explanation is shown

	// Cleanup results for summary display
	CleanupResults    *CleanupResults
	PendingCleanupOps int // Counter for cleanup result messages in flight
	DirectOperation   *DirectMergeOperation
}

// CleanupResults holds the results of cleanup operations for display in summary.
type CleanupResults struct {
	LocalWorktreeDeleted bool
	LocalBranchDeleted   bool
	RemoteBranchDeleted  bool
	PullAttempted        bool
	PullSuccess          bool
	PullError            error
	Errors               []string

	// Error detail expansion state (for UX improvements)
	ShowErrorDetails bool   // Toggle for expanded error view
	PullErrorSummary string // Concise 1-line summary
	PullErrorFull    string // Full git output for details view
	PullMessage      string // Explicit update/intentional-no-update result
	BranchDiverged   bool   // Enables rebase/merge resolution actions
	BaseBranch       string // Branch name for resolution commands
}

// MergeStepCompleteMsg signals a merge workflow step completed.
type MergeStepCompleteMsg struct {
	OperationScope
	WorkspaceName   string
	Step            MergeWorkflowStep
	Data            string // Step-specific data (e.g., PR URL)
	Err             error
	ExistingPRFound bool // True if PR already existed (vs newly created)
	PR              PRIdentity
	ReviewedOID     string
	BaseRemote      string
}

// CheckPRMergedMsg signals the result of checking if a PR was merged.
type CheckPRMergedMsg struct {
	OperationScope
	WorkspaceName string
	Result        PRPollResult
}

// UncommittedChangesCheckMsg signals the result of checking for uncommitted changes.
type UncommittedChangesCheckMsg struct {
	OperationScope
	WorkspaceName  string
	HasChanges     bool
	StagedCount    int
	ModifiedCount  int
	UntrackedCount int
	// Changes and Stats are the live porcelain result used to make this
	// decision. The update handler writes them back onto the worktree so the
	// shared snapshot matches what merge just saw.
	Changes *WorktreeChanges
	Stats   *GitStats
	Err     error
}

// MergeCommitDoneMsg signals that the commit before merge completed.
type MergeCommitDoneMsg struct {
	OperationScope
	WorkspaceName string
	CommitHash    string
	// NothingToCommit reports that the worktree was already clean by the time
	// the commit ran (the modal's counts came from a cached status snapshot).
	NothingToCommit bool
	Err             error
}

// PRGenerationDoneMsg signals that agent-powered PR description generation completed.
type PRGenerationDoneMsg struct {
	OperationScope
	WorkspaceName string
	Title         string
	Body          string
	Err           error
}

// prGenerationTickMsg triggers an animation tick during PR generation.
type prGenerationTickMsg struct {
	OperationScope
	WorkspaceName string
}

// MergeCommitState holds state for the commit-before-merge modal.
type MergeCommitState struct {
	Worktree       *Worktree
	StagedCount    int
	ModifiedCount  int
	UntrackedCount int
	CommitMessage  string
	Error          string
}

// RemoteBranchDeleteMsg signals the result of deleting a remote branch.
type RemoteBranchDeleteMsg struct {
	OperationScope
	WorkspaceName string
	BranchName    string
	Err           error
}

// CleanupDoneMsg signals that cleanup operations completed.
type CleanupDoneMsg struct {
	OperationScope
	WorkspaceName string
	Results       *CleanupResults
}

// DirectMergeDoneMsg signals that direct merge completed.
type DirectMergeDoneMsg struct {
	OperationScope
	WorkspaceName string
	BaseBranch    string
	Operation     *DirectMergeOperation
	Err           error
}

type DirectMergePreflightMsg struct {
	OperationScope
	WorkspaceName string
	BaseBranch    string
	Operation     *DirectMergeOperation
	Err           error
}

// PullAfterMergeMsg signals that pull after merge completed.
type PullAfterMergeMsg struct {
	OperationScope
	WorkspaceName string
	Branch        string
	Success       bool
	Err           error
}

// checkUncommittedChanges refreshes this worktree's shared porcelain snapshot
// and reports whether anything is still uncommitted. The last workspace
// refresh can lag the live diff pane, so merge cannot trust it.
func (p *Plugin) checkUncommittedChanges(wt *Worktree) tea.Cmd {
	scope := p.lifecycleScope(wt)
	name := wt.Name
	path := wt.Path
	ctx := p.operationCtx
	if ctx == nil {
		ctx = context.Background()
	}
	return func() tea.Msg {
		if path == "" {
			return UncommittedChangesCheckMsg{
				OperationScope: scope,
				WorkspaceName:  name,
				Err:            fmt.Errorf("worktree path is unavailable"),
			}
		}
		changes, stats := collectWorktreeChanges(ctx, path, nil)
		if changes.Err != nil || changes.State == LoadStateError {
			err := changes.Err
			if err == nil {
				err = fmt.Errorf("git status failed")
			}
			return UncommittedChangesCheckMsg{
				OperationScope: scope,
				WorkspaceName:  name,
				Changes:        changes,
				Stats:          stats,
				Err:            err,
			}
		}
		stagedCount := len(changes.Staged)
		modifiedCount := len(changes.Unstaged)
		untrackedCount := len(changes.Untracked)
		return UncommittedChangesCheckMsg{
			OperationScope: scope,
			WorkspaceName:  name,
			HasChanges:     stagedCount > 0 || modifiedCount > 0 || untrackedCount > 0,
			StagedCount:    stagedCount,
			ModifiedCount:  modifiedCount,
			UntrackedCount: untrackedCount,
			Changes:        changes,
			Stats:          stats,
		}
	}
}

// indexMatchesHEAD reports whether the index is identical to HEAD, i.e. there
// is nothing for `git commit` to record. A repository without any commits yet
// is treated as "has changes" whenever the index is non-empty.
func indexMatchesHEAD(ctx context.Context, path string) (bool, error) {
	rev := exec.CommandContext(ctx, "git", "rev-parse", "--verify", "HEAD")
	rev.Dir = path
	if err := rev.Run(); err != nil {
		// Unborn HEAD: anything staged is committable.
		ls := exec.CommandContext(ctx, "git", "diff", "--cached", "--name-only")
		ls.Dir = path
		out, lerr := ls.Output()
		if lerr != nil {
			return false, lerr
		}
		return len(bytes.TrimSpace(out)) == 0, nil
	}

	cmd := exec.CommandContext(ctx, "git", "diff", "--cached", "--quiet", "HEAD")
	cmd.Dir = path
	err := cmd.Run()
	if err == nil {
		return true, nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
		return false, nil
	}
	return false, err
}

// stageAllAndCommit stages all changes and commits with the given message.
func (p *Plugin) stageAllAndCommit(wt *Worktree, message string) tea.Cmd {
	scope := p.lifecycleScope(wt)
	ctx := p.operationCtx
	path, name := wt.Path, wt.Name
	return func() tea.Msg {
		tree := gitstatus.NewFileTree(path)
		if tree == nil {
			return MergeCommitDoneMsg{
				OperationScope: scope,
				WorkspaceName:  name,
				Err:            fmt.Errorf("failed to initialize git tree for %s", path),
			}
		}

		// Stage all changes
		if err := tree.StageAllContext(ctx); err != nil {
			return MergeCommitDoneMsg{
				OperationScope: scope,
				WorkspaceName:  name,
				Err:            fmt.Errorf("failed to stage: %w", err),
			}
		}

		// An agent may commit while the modal is open. If nothing is staged
		// after `git add -A`, treat that as success so merge can continue
		// instead of dead-ending on git's "nothing to commit" error.
		if clean, cerr := indexMatchesHEAD(ctx, path); cerr == nil && clean {
			return MergeCommitDoneMsg{
				OperationScope:  scope,
				WorkspaceName:   name,
				NothingToCommit: true,
			}
		}

		// Execute commit
		hash, err := gitstatus.ExecuteCommitContext(ctx, path, message)
		if err != nil {
			return MergeCommitDoneMsg{
				OperationScope: scope,
				WorkspaceName:  name,
				Err:            err,
			}
		}

		return MergeCommitDoneMsg{
			OperationScope: scope,
			WorkspaceName:  name,
			CommitHash:     hash,
		}
	}
}

// startMergeWorkflow initializes the merge workflow for a worktree.
// It first refreshes this worktree's porcelain status and shows a commit
// modal if anything is still uncommitted.
func (p *Plugin) startMergeWorkflow(wt *Worktree) tea.Cmd {
	if wt == nil {
		return nil
	}

	p.newLifecycleScope(wt)
	return p.checkUncommittedChanges(wt)
}

// proceedToMergeWorkflow initializes the actual merge workflow (after commit check passes).
func (p *Plugin) proceedToMergeWorkflow(wt *Worktree) tea.Cmd {
	scope := p.lifecycleScope(wt)
	// Capture current branch in main repo for pull option later
	currentBranch, _ := getCurrentBranch(p.ctx.WorkDir)

	// Initialize merge state
	p.mergeState = &MergeWorkflowState{
		OperationScope:   scope,
		Worktree:         wt,
		Step:             MergeStepReviewDiff,
		PRTitle:          wt.Branch, // Default title to branch name
		PRBody:           "",
		StepStatus:       make(map[MergeWorkflowStep]string),
		DeleteAfterMerge: true, // default to delete worktree after merge
		CurrentBranch:    currentBranch,
	}
	p.mergeState.StepStatus[MergeStepReviewDiff] = "running"
	p.mergeState.TargetBranch = resolveBaseBranch(wt)

	p.viewMode = ViewModeMerge

	// Load diff summary for review
	return p.loadMergeDiff(wt)
}

// loadMergeDiff loads the diff file summary for the merge workflow.
func (p *Plugin) loadMergeDiff(wt *Worktree) tea.Cmd {
	scope := p.lifecycleScope(wt)
	ctx := p.operationCtx
	path, name, baseBranch := wt.Path, wt.Name, resolveBaseBranch(wt)
	return func() tea.Msg {
		reviewedOID, err := gitOutputContext(ctx, path, "rev-parse", "HEAD")
		if err != nil {
			return MergeStepCompleteMsg{OperationScope: scope, WorkspaceName: name, Step: MergeStepReviewDiff, Err: fmt.Errorf("resolve reviewed HEAD: %w", err)}
		}
		stat, err := getDiffStatFromBaseContext(ctx, path, baseBranch)
		if err != nil {
			return MergeStepCompleteMsg{
				OperationScope: scope,
				WorkspaceName:  name,
				Step:           MergeStepReviewDiff,
				Data:           "",
				Err:            err,
			}
		}

		return MergeStepCompleteMsg{
			OperationScope: scope,
			WorkspaceName:  name,
			Step:           MergeStepReviewDiff,
			Data:           stat,
			ReviewedOID:    reviewedOID,
		}
	}
}

// truncateDiff truncates a diff to a maximum number of lines.
func truncateDiff(diff string, maxLines int) string {
	lines := strings.Split(diff, "\n")
	if len(lines) <= maxLines {
		return diff
	}
	truncated := strings.Join(lines[:maxLines], "\n")
	return truncated + fmt.Sprintf("\n... (%d more lines)", len(lines)-maxLines)
}

// pushForMerge pushes the branch for the merge workflow.
func (p *Plugin) pushForMerge(wt *Worktree) tea.Cmd {
	scope := p.lifecycleScope(wt)
	ctx := p.operationCtx
	path, branch, name := wt.Path, wt.Branch, wt.Name
	reviewedOID, targetBranch := "", ""
	if p.mergeState != nil {
		reviewedOID = p.mergeState.ReviewedOID
		targetBranch = p.mergeState.TargetBranch
	}
	return func() tea.Msg {
		if reviewedOID == "" {
			return MergeStepCompleteMsg{OperationScope: scope, WorkspaceName: name, Step: MergeStepPush, Err: fmt.Errorf("reviewed source OID is missing; return to review")}
		}
		head, err := gitOutputContext(ctx, path, "rev-parse", "HEAD")
		if err != nil || head != reviewedOID {
			return MergeStepCompleteMsg{OperationScope: scope, WorkspaceName: name, Step: MergeStepPush, Err: fmt.Errorf("HEAD changed after review; return to review")}
		}
		baseRemote, repository, topologyErr := resolveBaseTopologyContext(ctx, path, targetBranch)
		if topologyErr != nil {
			return MergeStepCompleteMsg{OperationScope: scope, WorkspaceName: name, Step: MergeStepPush, Err: topologyErr}
		}
		configuredHeadRemote, configuredHeadErr := gitOutputContext(ctx, path, "config", "--get", "branch."+branch+".remote")
		if configuredHeadErr == nil && configuredHeadRemote == "." {
			return MergeStepCompleteMsg{OperationScope: scope, WorkspaceName: name, Step: MergeStepPush, Err: fmt.Errorf("head branch %q uses local remote '.'; configure a GitHub push remote", branch)}
		}
		remote, err := resolveBranchRemoteContext(ctx, path, branch)
		if err != nil {
			remote, err = resolveRemoteForRepositoryContext(ctx, path, repository)
		}
		pr := PRIdentity{Repository: repository, HeadRef: branch, HeadOID: reviewedOID, BaseRef: targetBranch}
		if err == nil {
			remoteURL, urlErr := configuredRemoteURLContext(ctx, path, remote)
			if urlErr == nil {
				pr.HeadRepo, urlErr = parseGitHubRepositoryURL(remoteURL)
			}
			if urlErr != nil {
				err = fmt.Errorf("resolve head repository from %s: %w", remote, urlErr)
			} else if owner, _, ok := strings.Cut(pr.HeadRepo, "/"); ok {
				pr.HeadOwner = owner
			}
		}
		if err == nil {
			_, err = gitOutputContext(ctx, path, "push", "-u", remote, reviewedOID+":refs/heads/"+branch)
		}
		if err == nil {
			head, err = gitOutputContext(ctx, path, "rev-parse", "HEAD")
			if err == nil && head != reviewedOID {
				err = fmt.Errorf("HEAD changed while pushing; return to review")
			}
		}
		return MergeStepCompleteMsg{
			OperationScope: scope,
			WorkspaceName:  name,
			Step:           MergeStepPush,
			Data:           remote,
			BaseRemote:     baseRemote,
			Err:            err,
			PR:             pr,
		}
	}
}

// createPR creates a pull request using gh CLI.
func (p *Plugin) createPR(wt *Worktree, title, body, targetBranch string) tea.Cmd {
	scope := p.lifecycleScope(wt)
	ctx := p.operationCtx
	path, name := wt.Path, wt.Name
	pr := PRIdentity{HeadRef: wt.Branch, BaseRef: targetBranch}
	reviewedOID, pushRemote, expectedBaseRemote := "", "", ""
	if p.mergeState != nil {
		pr = p.mergeState.PR
		pr.BaseRef = targetBranch
		reviewedOID, pushRemote, expectedBaseRemote = p.mergeState.ReviewedOID, p.mergeState.PushRemote, p.mergeState.BaseRemote
	}
	return func() tea.Msg {
		baseRemote, repository, err := resolveBaseTopologyContext(ctx, path, targetBranch)
		if err != nil {
			return MergeStepCompleteMsg{OperationScope: scope, WorkspaceName: name, Step: MergeStepCreatePR, Err: err}
		}
		if expectedBaseRemote != "" && baseRemote != expectedBaseRemote {
			return MergeStepCompleteMsg{OperationScope: scope, WorkspaceName: name, Step: MergeStepCreatePR, Err: fmt.Errorf("base remote changed from %s to %s; return to review", expectedBaseRemote, baseRemote)}
		}
		if pr.Repository != "" && repository != pr.Repository {
			return MergeStepCompleteMsg{OperationScope: scope, WorkspaceName: name, Step: MergeStepCreatePR, Err: fmt.Errorf("base repository changed from %s to %s; return to review", pr.Repository, repository)}
		}
		pr.Repository = repository
		if err := revalidateReviewedPushContext(ctx, path, pushRemote, pr.HeadRef, reviewedOID); err != nil {
			return MergeStepCompleteMsg{OperationScope: scope, WorkspaceName: name, Step: MergeStepCreatePR, Err: err}
		}
		existing, err := queryExistingPRContext(ctx, path, repository, pr.HeadOwner, pr.HeadRef, targetBranch)
		if err != nil {
			return MergeStepCompleteMsg{OperationScope: scope, WorkspaceName: name, Step: MergeStepCreatePR, Err: err}
		}
		if existing != nil {
			if existing.HeadOID != reviewedOID {
				return MergeStepCompleteMsg{OperationScope: scope, WorkspaceName: name, Step: MergeStepCreatePR, Err: fmt.Errorf("%w: existing PR head is %s, expected %s", errReviewedSourceChanged, existing.HeadOID, reviewedOID)}
			}
			return MergeStepCompleteMsg{OperationScope: scope, WorkspaceName: name, Step: MergeStepCreatePR, Data: existing.URL, PR: *existing, ExistingPRFound: true}
		}
		if err := revalidateReviewedPushContext(ctx, path, pushRemote, pr.HeadRef, reviewedOID); err != nil {
			return MergeStepCompleteMsg{OperationScope: scope, WorkspaceName: name, Step: MergeStepCreatePR, Err: err}
		}
		head := pr.HeadRef
		if pr.HeadOwner != "" {
			head = pr.HeadOwner + ":" + pr.HeadRef
		}
		args := []string{"pr", "create", "--repo", repository, "--title", title, "--body", body, "--base", targetBranch, "--head", head}
		output, err := ghOutputContext(ctx, path, args...)
		if err != nil {
			return MergeStepCompleteMsg{OperationScope: scope, WorkspaceName: name, Step: MergeStepCreatePR, Err: err}
		}
		prURL := strings.TrimSpace(string(output))
		created, err := viewPRIdentityContext(ctx, path, prURL, repository)
		if err != nil {
			return MergeStepCompleteMsg{OperationScope: scope, WorkspaceName: name, Step: MergeStepCreatePR, Err: err}
		}

		return MergeStepCompleteMsg{
			OperationScope: scope,
			WorkspaceName:  name,
			Step:           MergeStepCreatePR,
			Data:           prURL,
			PR:             created,
		}
	}
}

// generatePRDescription uses the worktree's chosen agent to generate a PR title and body.
// Runs the agent CLI in print/non-interactive mode with git context piped via stdin.
// Falls back to a basic commit-based description if the agent doesn't support print mode
// or if generation fails.
func (p *Plugin) generatePRDescription(wt *Worktree, targetBranch string, useAgent bool) tea.Cmd {
	scope := p.lifecycleScope(wt)
	agentType := wt.ChosenAgentType
	wtName := wt.Name
	wtPath := wt.Path
	branch := wt.Branch
	taskID := wt.TaskID
	taskTitle := wt.TaskTitle
	titleTemplate, bodyTemplate := "", ""
	if p.ctx != nil && p.ctx.Config != nil {
		titleTemplate = p.ctx.Config.Plugins.Workspace.PRTitleTemplate
		bodyTemplate = p.ctx.Config.Plugins.Workspace.PRBodyTemplate
	}

	// Create context with cancel outside the closure so we can store the cancel func
	// in mergeState. This allows cancelMergeWorkflow to kill the agent subprocess.
	parentCtx := p.operationCtx
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	ctx, cancel := context.WithTimeout(parentCtx, 3*time.Minute)
	if p.mergeState != nil {
		p.mergeState.PRGenerationCancel = cancel
	}

	return func() tea.Msg {
		defer cancel()

		// Gather git context
		commitLog := getCommitLogForPRContext(ctx, wtPath, targetBranch)
		diffStat := getDiffStatForPRContext(ctx, wtPath, targetBranch)
		if taskID != "" &&
			(strings.Contains(titleTemplate, "{task_title}") || strings.Contains(bodyTemplate, "{task_title}")) {
			if data, _, err := issueview.LookupContext(ctx, wtPath, taskID, nil); err == nil && data != nil && data.Title != "" {
				taskTitle = data.Title
			}
		}
		buildDraft := func() (string, string) {
			return buildPRDescription(branch, targetBranch, taskID, taskTitle, commitLog, diffStat, titleTemplate, bodyTemplate)
		}
		if !useAgent {
			title, body := buildDraft()
			return PRGenerationDoneMsg{OperationScope: scope, WorkspaceName: wtName, Title: title, Body: body}
		}
		diff := getDiffForPRContext(ctx, wtPath, targetBranch)

		// Check if agent supports print mode
		printArgs, supported := PrintModeArgs[agentType]
		if !supported || len(printArgs) == 0 {
			// Fall back to commit-based description
			title, body := buildDraft()
			return PRGenerationDoneMsg{
				OperationScope: scope,
				WorkspaceName:  wtName,
				Title:          title,
				Body:           body,
			}
		}

		// Build the prompt for the agent
		prompt := buildPRPrompt(branch, targetBranch, commitLog, diffStat, diff)

		// Get the agent command
		agentCmd := AgentCommands[agentType]
		if agentCmd == "" {
			title, body := buildDraft()
			return PRGenerationDoneMsg{
				OperationScope: scope,
				WorkspaceName:  wtName,
				Title:          title,
				Body:           body,
			}
		}

		// Run agent in print mode with a timeout.
		// Pipe prompt via stdin to avoid OS argument length limits on large diffs.
		// Capture stdout and stderr separately so agent warnings don't pollute output.

		cmd := exec.CommandContext(ctx, agentCmd, printArgs...)
		cmd.Dir = wtPath
		cmd.Stdin = strings.NewReader(prompt)
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr

		err := cmd.Run()
		if err != nil {
			// Agent failed — fall back to commit-based description
			title, body := buildDraft()
			return PRGenerationDoneMsg{
				OperationScope: scope,
				WorkspaceName:  wtName,
				Title:          title,
				Body:           body,
				Err:            fmt.Errorf("agent %s failed: %w", agentCmd, err),
			}
		}

		// Parse the agent output for PR title and body
		title, body := parsePRGenerationOutput(stdout.String())
		fallbackTitle, fallbackBody := buildDraft()
		if title == "" {
			title = fallbackTitle
		}
		if body == "" {
			body = fallbackBody
		}

		return PRGenerationDoneMsg{
			OperationScope: scope,
			WorkspaceName:  wtName,
			Title:          title,
			Body:           body,
		}
	}
}

// buildPRPrompt constructs the prompt sent to the agent for PR description generation.
func buildPRPrompt(branch, targetBranch, commitLog, diffStat, diff string) string {
	// Truncate diff if too large to avoid token limits
	const maxDiffLen = 30000
	truncatedDiff := diff
	if len(truncatedDiff) > maxDiffLen {
		truncatedDiff = truncatedDiff[:maxDiffLen] + "\n\n... (diff truncated)"
	}

	var sb strings.Builder
	sb.WriteString("Generate a pull request title and description for the following code changes. ")
	sb.WriteString("The PR merges branch '")
	sb.WriteString(branch)
	sb.WriteString("' into '")
	sb.WriteString(targetBranch)
	sb.WriteString("'.\n\n")

	sb.WriteString("## Commits\n")
	if commitLog != "" {
		sb.WriteString(commitLog)
	} else {
		sb.WriteString("(no commits)")
	}
	sb.WriteString("\n\n")

	sb.WriteString("## Files Changed\n")
	if diffStat != "" {
		sb.WriteString(diffStat)
	} else {
		sb.WriteString("(no file changes)")
	}
	sb.WriteString("\n\n")

	sb.WriteString("## Diff\n")
	if truncatedDiff != "" {
		sb.WriteString(truncatedDiff)
	} else {
		sb.WriteString("(no diff)")
	}
	sb.WriteString("\n\n")

	sb.WriteString("---\n")
	sb.WriteString("Output EXACTLY in this format with no extra text before it:\n\n")
	sb.WriteString("PR_TITLE: <concise one-line title describing the changes>\n")
	sb.WriteString("PR_BODY:\n")
	sb.WriteString("<markdown body with a Summary section and Key Changes section>\n")

	return sb.String()
}

// parsePRGenerationOutput extracts PR title and body from the agent's output.
// Expects format:
//
//	PR_TITLE: <title>
//	PR_BODY:
//	<body>
//
// Returns empty strings if the expected markers are not found.
func parsePRGenerationOutput(output string) (title, body string) {
	output = strings.TrimSpace(output)
	if output == "" {
		return "", ""
	}

	// Find PR_TITLE line — agents may include preamble text before it
	titleIdx := strings.Index(output, "PR_TITLE:")
	if titleIdx == -1 {
		// Markers not found — return empty so caller uses fallback
		return "", ""
	}

	afterTitle := output[titleIdx+len("PR_TITLE:"):]
	bodyMarkerIdx := strings.Index(afterTitle, "PR_BODY:")
	newlineIdx := strings.Index(afterTitle, "\n")

	switch {
	case bodyMarkerIdx != -1 && (newlineIdx == -1 || bodyMarkerIdx <= newlineIdx):
		// PR_BODY: appears before the first newline (or on a single line with no newline).
		// Title is everything between PR_TITLE: and PR_BODY:.
		title = strings.TrimSpace(afterTitle[:bodyMarkerIdx])
		body = strings.TrimSpace(afterTitle[bodyMarkerIdx+len("PR_BODY:"):])
	case newlineIdx != -1:
		// Title is the first line after PR_TITLE:.
		title = strings.TrimSpace(afterTitle[:newlineIdx])
		if bodyMarkerIdx != -1 {
			body = strings.TrimSpace(afterTitle[bodyMarkerIdx+len("PR_BODY:"):])
		} else {
			body = strings.TrimSpace(afterTitle[newlineIdx:])
		}
	default:
		// Single line, no body marker, no newline.
		title = strings.TrimSpace(afterTitle)
	}

	return title, body
}

// PRTemplateData holds the placeholders available to PR title/body templates.
type PRTemplateData struct {
	Branch    string
	Base      string
	TaskID    string
	TaskTitle string
	CommitLog string
	DiffStat  string
}

// renderPRTemplate expands the simple {placeholder} syntax used by workspace
// configuration. Unknown placeholders are left untouched.
func renderPRTemplate(tmpl string, data PRTemplateData) string {
	return strings.NewReplacer(
		"{branch}", data.Branch,
		"{base}", data.Base,
		"{task_id}", data.TaskID,
		"{task_title}", data.TaskTitle,
		"{commits}", data.CommitLog,
		"{diffstat}", data.DiffStat,
	).Replace(tmpl)
}

// buildPRDescription builds the deterministic PR draft, applying configured
// templates when present. Empty rendered titles/bodies fall back to defaults so
// a template referencing an unlinked task never leaves the title blank.
func buildPRDescription(
	branch, baseBranch, taskID, taskTitle, commitLog, diffStat, titleTemplate, bodyTemplate string,
) (title, body string) {
	title = strings.ReplaceAll(branch, "-", " ")
	title = strings.ReplaceAll(title, "_", " ")
	title = strings.ReplaceAll(title, "/", " ")
	title = strings.Join(strings.Fields(title), " ")

	var sb strings.Builder
	sb.WriteString("## Summary\n\n")

	if commitLog != "" {
		sb.WriteString("### Commits\n")
		for _, line := range strings.Split(commitLog, "\n") {
			line = strings.TrimSpace(line)
			if line != "" {
				sb.WriteString("- ")
				sb.WriteString(line)
				sb.WriteString("\n")
			}
		}
		sb.WriteString("\n")
	}

	if diffStat != "" {
		sb.WriteString("### Files Changed\n")
		sb.WriteString("```\n")
		sb.WriteString(diffStat)
		sb.WriteString("\n```\n")
	}
	body = sb.String()

	data := PRTemplateData{
		Branch:    branch,
		Base:      baseBranch,
		TaskID:    taskID,
		TaskTitle: taskTitle,
		CommitLog: commitLog,
		DiffStat:  diffStat,
	}
	if titleTemplate != "" {
		if rendered := strings.Join(strings.Fields(renderPRTemplate(titleTemplate, data)), " "); rendered != "" {
			title = rendered
		}
	}
	if bodyTemplate != "" {
		if rendered := strings.TrimSpace(renderPRTemplate(bodyTemplate, data)); rendered != "" {
			body = rendered
		}
	}

	return title, body
}

// buildFallbackPRDescription generates a basic PR description from commit messages.
// Used when the agent doesn't support print mode or generation fails.
func buildFallbackPRDescription(branch, commitLog, diffStat string) (title, body string) {
	return buildPRDescription(branch, "", "", "", commitLog, diffStat, "", "")
}

func getCommitLogForPRContext(ctx context.Context, workdir, baseBranch string) string {
	if baseBranch == "" {
		baseBranch = detectDefaultBranchContext(ctx, workdir)
	}
	cmd := exec.CommandContext(ctx, "git", "log", baseBranch+"..HEAD", "--oneline", "--no-merges")
	cmd.Dir = workdir
	output, err := cmd.Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(output))
}

func getDiffStatForPRContext(ctx context.Context, workdir, baseBranch string) string {
	stat, err := getDiffStatFromBaseContext(ctx, workdir, baseBranch)
	if err != nil {
		return ""
	}
	return stat
}

func getDiffForPRContext(ctx context.Context, workdir, baseBranch string) string {
	if baseBranch == "" {
		baseBranch = detectDefaultBranchContext(ctx, workdir)
	}

	// Try merge-base for accurate diff
	mbCmd := exec.CommandContext(ctx, "git", "merge-base", baseBranch, "HEAD")
	mbCmd.Dir = workdir
	mbOutput, err := mbCmd.Output()

	var args []string
	if err == nil {
		mbHash := strings.TrimSpace(string(mbOutput))
		if len(mbHash) >= 7 {
			args = []string{"diff", mbHash + "..HEAD"}
		} else {
			args = []string{"diff", baseBranch + "..HEAD"}
		}
	} else {
		args = []string{"diff", baseBranch + "..HEAD"}
	}

	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = workdir
	output, err := cmd.Output()
	if err != nil {
		return ""
	}
	return string(output)
}

// schedulePRGenerationTick schedules the next animation tick for PR generation progress.
// Tick-runaway prevention: the handler in Update only re-schedules when
// mergeState is non-nil AND Step == MergeStepGeneratePR. Once generation
// completes (step advances) or the workflow is cancelled (mergeState set to nil),
// the tick message is silently dropped and the chain stops.
func (p *Plugin) schedulePRGenerationTick(wtName string) tea.Cmd {
	scope := OperationScope{}
	if p.mergeState != nil {
		scope = p.mergeState.OperationScope
	}
	return tea.Tick(400*time.Millisecond, func(t time.Time) tea.Msg {
		return prGenerationTickMsg{OperationScope: scope, WorkspaceName: wtName}
	})
}

// checkPRMerged checks if a PR has been merged using gh CLI.
func (p *Plugin) checkPRMerged(wt *Worktree) tea.Cmd {
	scope := p.lifecycleScope(wt)
	ctx := p.operationCtx
	path, name := wt.Path, wt.Name
	identity := PRIdentity{}
	reviewedOID, targetBranch := "", ""
	if p.mergeState != nil {
		identity = p.mergeState.PR
		reviewedOID, targetBranch = p.mergeState.ReviewedOID, p.mergeState.TargetBranch
	}
	return func() tea.Msg {
		result := pollPRContext(ctx, path, identity)
		if result.Kind == PRPollMerged {
			force, err := validateMergedPRForCleanupContext(ctx, path, reviewedOID, targetBranch, result.Identity)
			if err != nil {
				result.Kind, result.Err = PRPollRepository, err
			} else {
				result.ForceDeleteRequired = force
			}
		}
		return CheckPRMergedMsg{OperationScope: scope, WorkspaceName: name, Result: result}
	}
}

// performDirectMerge merges the branch directly to base without creating a PR.
func (p *Plugin) performDirectMerge(wt *Worktree, targetBranch string) tea.Cmd {
	scope := p.lifecycleScope(wt)
	ctx := p.operationCtx
	repoPath := p.ctx.ProjectRoot
	if p.repoSnapshot != nil {
		repoPath = p.repoSnapshot.CanonicalRoot
	}
	if repoPath == "" {
		repoPath = p.ctx.WorkDir
	}
	sourcePath, sourceBranch, name := wt.Path, wt.Branch, wt.Name
	return func() tea.Msg {
		op, err := preflightDirectMergeContext(ctx, repoPath, sourcePath, sourceBranch, targetBranch)
		if err != nil {
			return DirectMergePreflightMsg{OperationScope: scope, WorkspaceName: name, BaseBranch: targetBranch, Err: fmt.Errorf("preflight: %w", err)}
		}
		return DirectMergePreflightMsg{OperationScope: scope, WorkspaceName: name, BaseBranch: targetBranch, Operation: op}
	}
}

func (p *Plugin) executeDirectMerge(scope OperationScope, name, branch string, op *DirectMergeOperation) tea.Cmd {
	ctx := p.operationCtx
	private := cloneDirectMergeOperation(op)
	return func() tea.Msg {
		result := runDirectMergeContext(ctx, private)
		result.runContext = nil
		return DirectMergeDoneMsg{OperationScope: scope, WorkspaceName: name, BaseBranch: branch, Operation: result, Err: result.Err}
	}
}

func (p *Plugin) recoverDirectMerge(action string) tea.Cmd {
	if p.mergeState == nil || p.mergeState.DirectOperation == nil {
		return nil
	}
	op := cloneDirectMergeOperation(p.mergeState.DirectOperation)
	if (action == "continue" || action == "abort") && op.Recovery != DirectMergeRecoveryConflict {
		return nil
	}
	if action == "retry-push" && op.Recovery != DirectMergeRecoveryPushFailure {
		return nil
	}
	name, branch := p.mergeState.Worktree.Name, p.mergeState.TargetBranch
	scope := p.mergeState.OperationScope
	ctx := p.operationCtx
	return func() tea.Msg {
		switch action {
		case "continue":
			op = continueDirectMergeContext(ctx, op)
		case "abort":
			op = abortDirectMergeContext(ctx, op)
		case "retry-push":
			op = retryDirectMergePushContext(ctx, op)
		}
		op.runContext = nil
		return DirectMergeDoneMsg{OperationScope: scope, WorkspaceName: name, BaseBranch: branch, Operation: op, Err: op.Err}
	}
}

// summarizeGitError parses git pull/rebase/merge output and returns a concise summary.
// Returns: (summary string, fullError string, isDiverged bool)
func summarizeGitError(err error) (string, string, bool) {
	if err == nil {
		return "", "", false
	}

	fullMsg := err.Error()
	lowerMsg := strings.ToLower(fullMsg)

	// Check for divergence patterns
	divergePatterns := []string{
		"cannot fast-forward",
		"not possible to fast-forward",
		"have diverged",
		"diverging",
		"divergent",
	}

	isDiverged := false
	for _, pattern := range divergePatterns {
		if strings.Contains(lowerMsg, pattern) {
			isDiverged = true
			break
		}
	}

	// Generate concise summary based on error type
	var summary string
	switch {
	// Divergence errors
	case strings.Contains(lowerMsg, "not possible to fast-forward"):
		summary = "Local and remote branches have diverged"
	case strings.Contains(lowerMsg, "cannot fast-forward"):
		summary = "Local and remote branches have diverged"
	case strings.Contains(lowerMsg, "have diverged"):
		summary = "Local and remote branches have diverged"
	// Conflict errors (rebase/merge)
	case strings.Contains(lowerMsg, "conflict"):
		summary = "Conflicts detected - resolve manually"
	case strings.Contains(lowerMsg, "rebase failed"):
		summary = "Rebase failed - resolve conflicts manually"
	case strings.Contains(lowerMsg, "merge failed"):
		summary = "Merge failed - resolve conflicts manually"
	case strings.Contains(lowerMsg, "unmerged files"):
		summary = "Unmerged files - resolve conflicts manually"
	// Other common errors
	case strings.Contains(lowerMsg, "your local changes"):
		summary = "Uncommitted local changes blocking pull"
	case strings.Contains(lowerMsg, "could not resolve host"):
		summary = "Network error - unable to reach remote"
	case strings.Contains(lowerMsg, "permission denied"):
		summary = "Authentication failed"
	case strings.Contains(lowerMsg, "not a git repository"):
		summary = "Git repository not found"
	default:
		// Extract first meaningful line (skip common prefixes)
		lines := strings.Split(fullMsg, "\n")
		if len(lines) > 0 {
			firstLine := strings.TrimSpace(lines[0])
			firstLine = strings.TrimPrefix(firstLine, "pull: ")
			firstLine = strings.TrimPrefix(firstLine, "rebase failed: ")
			firstLine = strings.TrimPrefix(firstLine, "merge failed: ")
			if len(firstLine) > 60 {
				firstLine = firstLine[:57] + "..."
			}
			summary = firstLine
		} else {
			summary = "Operation failed (unknown error)"
		}
	}

	return summary, fullMsg, isDiverged
}

// RebaseResolutionMsg signals result of rebase resolution attempt.
type RebaseResolutionMsg struct {
	OperationScope
	WorkspaceName string
	Branch        string
	Success       bool
	Err           error
}

// MergeResolutionMsg signals result of merge resolution attempt.
type MergeResolutionMsg struct {
	OperationScope
	WorkspaceName string
	Branch        string
	Success       bool
	Err           error
}

// executeRebaseResolution performs git pull --rebase to resolve diverged branches.
func (p *Plugin) executeRebaseResolution() tea.Cmd {
	if p.mergeState == nil || p.mergeState.CleanupResults == nil {
		return nil
	}

	branch := p.mergeState.CleanupResults.BaseBranch
	workDir := p.ctx.WorkDir
	wtName := p.mergeState.Worktree.Name
	scope := p.mergeState.OperationScope
	ctx := p.operationCtx

	return func() tea.Msg {
		cmd := exec.CommandContext(ctx, "git", "pull", "--rebase", "origin", branch)
		cmd.Dir = workDir
		output, err := cmd.CombinedOutput()

		if err != nil {
			return RebaseResolutionMsg{
				OperationScope: scope,
				WorkspaceName:  wtName,
				Branch:         branch,
				Success:        false,
				Err:            fmt.Errorf("rebase failed: %s", strings.TrimSpace(string(output))),
			}
		}

		return RebaseResolutionMsg{
			OperationScope: scope,
			WorkspaceName:  wtName,
			Branch:         branch,
			Success:        true,
		}
	}
}

// executeMergeResolution performs git pull (with merge) to resolve diverged branches.
func (p *Plugin) executeMergeResolution() tea.Cmd {
	if p.mergeState == nil || p.mergeState.CleanupResults == nil {
		return nil
	}

	branch := p.mergeState.CleanupResults.BaseBranch
	workDir := p.ctx.WorkDir
	wtName := p.mergeState.Worktree.Name
	scope := p.mergeState.OperationScope
	ctx := p.operationCtx

	return func() tea.Msg {
		cmd := exec.CommandContext(ctx, "git", "pull", "origin", branch)
		cmd.Dir = workDir
		output, err := cmd.CombinedOutput()

		if err != nil {
			return MergeResolutionMsg{
				OperationScope: scope,
				WorkspaceName:  wtName,
				Branch:         branch,
				Success:        false,
				Err:            fmt.Errorf("merge failed: %s", strings.TrimSpace(string(output))),
			}
		}

		return MergeResolutionMsg{
			OperationScope: scope,
			WorkspaceName:  wtName,
			Branch:         branch,
			Success:        true,
		}
	}
}

// performSelectedCleanup executes only the user-selected cleanup actions.
func (p *Plugin) performSelectedCleanup(wt *Worktree, state *MergeWorkflowState) tea.Cmd {
	scope := state.OperationScope
	ctx := p.operationCtx
	name, path, branch := wt.Name, wt.Path, wt.Branch
	// No session name is resolved here any more. Closing the worktree's
	// session belongs to the shared removal path, which is reached through
	// runCleanupPlan below (td-3df472).

	repoPath := p.ctx.ProjectRoot
	if p.repoSnapshot != nil {
		repoPath = p.repoSnapshot.CanonicalRoot
	}
	if state.DirectOperation != nil && state.DirectOperation.TargetPath != "" {
		repoPath = state.DirectOperation.TargetPath
	}
	// The owning project, not the checkout the git commands run from: it is
	// the project's shells.json that records the shells rooted in the worktree
	// being removed (td-f017b9).
	projectRoot := p.ctx.ProjectRoot
	if repoPath == "" || filepath.Clean(repoPath) == filepath.Clean(path) {
		return func() tea.Msg {
			return CleanupDoneMsg{OperationScope: scope, WorkspaceName: name, Results: &CleanupResults{Errors: []string{"Cleanup: no surviving repository path is available"}}}
		}
	}
	targetBranch := state.TargetBranch
	deleteWorktree, deleteBranch := state.DeleteLocalWorktree, state.DeleteLocalBranch
	deleteRemote, updateBase := state.DeleteRemoteBranch, state.PullAfterMerge
	directRemote := ""
	if state.DirectOperation != nil {
		directRemote = state.DirectOperation.Remote
	}
	return func() tea.Msg {
		expectedOID, err := gitOutputContext(ctx, path, "rev-parse", "HEAD")
		if err != nil {
			return CleanupDoneMsg{OperationScope: scope, WorkspaceName: name, Results: &CleanupResults{Errors: []string{"Workspace: " + err.Error()}}}
		}
		branchRemote, _ := resolveBranchRemoteContext(ctx, repoPath, branch)
		baseRemote, _ := resolveBranchRemoteContext(ctx, repoPath, targetBranch)
		if directRemote != "" {
			baseRemote = directRemote
		}
		var expectedRemoteOID string
		if deleteRemote {
			if branchRemote == "" {
				return CleanupDoneMsg{OperationScope: scope, WorkspaceName: name, Results: &CleanupResults{Errors: []string{fmt.Sprintf("Remote branch: remote is not resolved for branch %q", branch)}}}
			}
			expectedRemoteOID, err = remoteBranchOIDContext(ctx, repoPath, branchRemote, branch)
			if err != nil {
				return CleanupDoneMsg{OperationScope: scope, WorkspaceName: name, Results: &CleanupResults{Errors: []string{"Remote branch: " + err.Error()}}}
			}
		}
		plan := CleanupPlan{
			RepoPath: repoPath, ProjectRoot: projectRoot,
			WorktreePath: path, Branch: branch, ExpectedOID: expectedOID,
			BranchRemote: branchRemote, ExpectedRemoteOID: expectedRemoteOID,
			BaseRemote: baseRemote, BaseBranch: targetBranch,
			DeleteWorktree: deleteWorktree, DeleteBranch: deleteBranch,
			DeleteRemote: deleteRemote, UpdateBase: updateBase,
			ReviewedOID: state.ReviewedOID, ForceDeleteBranch: state.ForceDeleteLocalBranch,
		}
		if state.PR.Number > 0 {
			identity := state.PR
			plan.PRIdentity = &identity
		}
		// No kill here. The session teardown belongs to the shared removal
		// path, which closes it before the directory goes; killing it
		// afterwards left whatever was running in that session alive in a
		// deleted working directory (td-3df472).
		results := runCleanupPlanContext(ctx, plan)
		return CleanupDoneMsg{OperationScope: scope, WorkspaceName: name, Results: results}
	}
}

// schedulePRCheck schedules a periodic check for PR merge status.
func (p *Plugin) schedulePRCheck(worktreeName string, delay time.Duration) tea.Cmd {
	scope := OperationScope{}
	if p.mergeState != nil {
		scope = p.mergeState.OperationScope
	}
	return tea.Tick(delay, func(t time.Time) tea.Msg {
		return checkPRMergeMsg{OperationScope: scope, WorkspaceName: worktreeName}
	})
}

// checkPRMergeMsg triggers a PR merge status check.
type checkPRMergeMsg struct {
	OperationScope
	WorkspaceName string
}

// LocalBranchesMsg returns available local branches for target selection.
type LocalBranchesMsg struct {
	OperationScope
	Branches []string
	Err      error
}

// loadLocalBranches fetches local branch names for the target branch picker.
func (p *Plugin) loadLocalBranches(wt *Worktree) tea.Cmd {
	scope := p.lifecycleScope(wt)
	ctx := p.operationCtx
	path, branch := wt.Path, wt.Branch
	return func() tea.Msg {
		cmd := exec.CommandContext(ctx, "git", "branch", "--list", "--format=%(refname:short)")
		cmd.Dir = path
		output, err := cmd.Output()
		if err != nil {
			return LocalBranchesMsg{OperationScope: scope, Err: err}
		}
		var branches []string
		for _, line := range strings.Split(strings.TrimSpace(string(output)), "\n") {
			line = strings.TrimSpace(line)
			if line != "" && line != branch {
				branches = append(branches, line)
			}
		}
		return LocalBranchesMsg{OperationScope: scope, Branches: branches}
	}
}

// advanceMergeStep moves to the next step in the merge workflow.
// It marks the current step as "done" and advances to the next step.
func (p *Plugin) advanceMergeStep() tea.Cmd {
	if p.mergeState == nil {
		return nil
	}

	switch p.mergeState.Step {
	case MergeStepReviewDiff:
		// Move to target branch selection step
		p.mergeState.StepStatus[MergeStepReviewDiff] = "done"
		p.mergeState.Step = MergeStepTargetBranch
		p.mergeState.StepStatus[MergeStepTargetBranch] = "running"
		// Load local branches for the picker
		return p.loadLocalBranches(p.mergeState.Worktree)

	case MergeStepTargetBranch:
		p.mergeState.StepStatus[MergeStepTargetBranch] = "done"
		// Set target from selection
		if p.mergeState.TargetBranchOption >= 0 && p.mergeState.TargetBranchOption < len(p.mergeState.TargetBranches) {
			p.mergeState.TargetBranch = p.mergeState.TargetBranches[p.mergeState.TargetBranchOption]
		}
		p.mergeState.Step = MergeStepMergeMethod
		p.mergeState.StepStatus[MergeStepMergeMethod] = "running"
		p.mergeState.MergeMethodOption = 0
		p.mergeState.UseDirectMerge = false
		return nil

	case MergeStepMergeMethod:
		// User has selected merge method
		p.mergeState.StepStatus[MergeStepMergeMethod] = "done"
		p.mergeState.UseDirectMerge = p.mergeState.MergeMethodOption == 1

		if p.mergeState.UseDirectMerge {
			// Direct merge path - skip PR workflow
			p.mergeState.StepStatus[MergeStepPush] = "skipped"
			p.mergeState.StepStatus[MergeStepGeneratePR] = "skipped"
			p.mergeState.StepStatus[MergeStepCreatePR] = "skipped"
			p.mergeState.StepStatus[MergeStepWaitingMerge] = "skipped"
			p.mergeState.Step = MergeStepDirectMerge
			p.mergeState.StepStatus[MergeStepDirectMerge] = "running"
			return p.performDirectMerge(p.mergeState.Worktree, p.mergeState.TargetBranch)
		}

		// PR workflow path - push first
		p.mergeState.Step = MergeStepPush
		p.mergeState.StepStatus[MergeStepPush] = "running"
		return p.pushForMerge(p.mergeState.Worktree)

	case MergeStepDirectMerge:
		// Direct merge completed, go to confirmation
		p.mergeState.StepStatus[MergeStepDirectMerge] = "done"
		p.mergeState.Step = MergeStepPostMergeConfirmation
		p.mergeState.StepStatus[MergeStepPostMergeConfirmation] = "running"
		// Initialize default checkbox values
		p.mergeState.DeleteLocalWorktree = true
		p.mergeState.DeleteLocalBranch = true
		p.mergeState.DeleteRemoteBranch = false // Don't delete remote - wasn't pushed for direct merge
		// Pull option: default checked if current branch matches base branch
		p.mergeState.PullAfterMerge = p.mergeState.CurrentBranch == p.mergeState.TargetBranch
		p.mergeState.ConfirmationFocus = 0
		return nil

	case MergeStepPush:
		// Mark Push as done, then let the user explicitly choose whether an
		// external agent may receive the capped diff.
		p.mergeState.StepStatus[MergeStepPush] = "done"
		p.mergeState.Step = MergeStepGeneratePR
		p.mergeState.StepStatus[MergeStepGeneratePR] = "running"
		p.mergeState.PRGenerationActive = false
		return nil

	case MergeStepEditPR:
		p.mergeState.PRTitle = strings.TrimSpace(p.mergeState.PRTitleInput.Value())
		p.mergeState.PRBody = p.mergeState.PRBodyInput.Value()
		if p.mergeState.PRTitle == "" {
			return nil
		}
		p.mergeState.StepStatus[MergeStepEditPR] = "done"
		p.mergeState.Step = MergeStepCreatePR
		p.mergeState.StepStatus[MergeStepCreatePR] = "running"
		return p.createPR(p.mergeState.Worktree, p.mergeState.PRTitle, p.mergeState.PRBody, p.mergeState.TargetBranch)

	case MergeStepCreatePR:
		// Mark CreatePR as done, move to waiting for merge
		p.mergeState.StepStatus[MergeStepCreatePR] = "done"
		p.mergeState.Step = MergeStepWaitingMerge
		p.mergeState.StepStatus[MergeStepWaitingMerge] = "running"
		// Schedule periodic checks
		return p.schedulePRCheck(p.mergeState.Worktree.Name, 10*time.Second)

	case MergeStepWaitingMerge:
		// Mark WaitingMerge as done, go to confirmation step
		p.mergeState.StepStatus[MergeStepWaitingMerge] = "done"
		p.mergeState.Step = MergeStepPostMergeConfirmation
		p.mergeState.StepStatus[MergeStepPostMergeConfirmation] = "running"

		// Initialize default checkbox values
		p.mergeState.DeleteLocalWorktree = true // Default: checked
		p.mergeState.DeleteLocalBranch = true   // Default: checked
		p.mergeState.DeleteRemoteBranch = false // Default: unchecked (safer)
		// Pull option: default checked if current branch matches base branch
		p.mergeState.PullAfterMerge = p.mergeState.CurrentBranch == p.mergeState.TargetBranch
		p.mergeState.ConfirmationFocus = 0
		return nil // Wait for user interaction

	case MergeStepPostMergeConfirmation:
		// Mark confirmation as done
		p.mergeState.StepStatus[MergeStepPostMergeConfirmation] = "done"

		// Check if any cleanup or pull is selected
		hasCleanup := p.mergeState.DeleteLocalWorktree ||
			p.mergeState.DeleteLocalBranch ||
			p.mergeState.DeleteRemoteBranch
		hasPull := p.mergeState.PullAfterMerge

		if !hasCleanup && !hasPull {
			// Skip cleanup, go directly to done
			p.mergeState.Step = MergeStepDone
			p.mergeState.StepStatus[MergeStepCleanup] = "skipped"
			p.mergeState.StepStatus[MergeStepDone] = "done"
			return nil
		}

		// Proceed to cleanup
		p.mergeState.Step = MergeStepCleanup
		p.mergeState.StepStatus[MergeStepCleanup] = "running"

		// One command owns the ordered cleanup transaction. It always runs from a
		// captured checkout that survives deletion of the feature worktree.
		p.mergeState.PendingCleanupOps = 1
		return p.performSelectedCleanup(p.mergeState.Worktree, p.mergeState)

	case MergeStepCleanup:
		// Done
		p.mergeState.Step = MergeStepDone
		p.mergeState.StepStatus[MergeStepDone] = "done"
		return nil
	}

	return nil
}

func (p *Plugin) startPRDraft(useAgent bool) tea.Cmd {
	if p.mergeState == nil || p.mergeState.Step != MergeStepGeneratePR || p.mergeState.PRGenerationActive {
		return nil
	}
	p.mergeState.PRGenerationActive = true
	p.mergeState.PRGenerationDots = 0
	p.clearMergeModal()
	cmd := p.generatePRDescription(p.mergeState.Worktree, p.mergeState.TargetBranch, useAgent)
	return tea.Batch(cmd, p.schedulePRGenerationTick(p.mergeState.Worktree.Name))
}

// cancelMergeWorkflow cancels the merge workflow and returns to list view.
func (p *Plugin) cancelMergeWorkflow() {
	if p.mergeState != nil && p.mergeState.PRGenerationCancel != nil {
		p.mergeState.PRGenerationCancel()
	}
	p.mergeState = nil
	p.viewMode = ViewModeList
}

// transitionToMergeError transitions the merge workflow to the error display step.
func (p *Plugin) transitionToMergeError(fromStep MergeWorkflowStep, title string, err error) {
	p.mergeState.Error = err
	p.mergeState.ErrorTitle = title
	p.mergeState.ErrorDetail = err.Error()
	if op := p.mergeState.DirectOperation; op != nil {
		if len(op.Completed) > 0 {
			p.mergeState.ErrorDetail += "\n\nCompleted: " + strings.Join(op.Completed, ", ")
		}
		if op.GitState != "" {
			p.mergeState.ErrorDetail += "\n\nCurrent Git state:\n" + op.GitState
		}
	}
	p.mergeState.ErrorFromStep = fromStep
	p.mergeState.StepStatus[fromStep] = "error"
	p.mergeState.Step = MergeStepError
	p.clearMergeModal()
}

// yankMergeErrorToClipboard copies the merge error detail to the system clipboard.
func (p *Plugin) yankMergeErrorToClipboard() tea.Cmd {
	if p.mergeState == nil || p.mergeState.ErrorDetail == "" {
		return nil
	}
	return clip.Copy(p.mergeState.ErrorDetail, func(r clip.Result) tea.Msg {
		return appmsg.FlashMsg{Text: r.Message("Copied error to clipboard")}
	})
}

// yankPRURLToClipboard copies the PR URL to the system clipboard.
func (p *Plugin) yankPRURLToClipboard() tea.Cmd {
	if p.mergeState == nil || p.mergeState.PRURL == "" {
		return nil
	}
	return clip.Copy(p.mergeState.PRURL, func(r clip.Result) tea.Msg {
		return appmsg.FlashMsg{Text: r.Message("Copied PR URL to clipboard")}
	})
}

// checkCleanupComplete decrements pending ops counter and advances to done step when all complete.
// Returns true if all cleanup operations are now complete.
func (p *Plugin) checkCleanupComplete() bool {
	if p.mergeState == nil || p.mergeState.Step != MergeStepCleanup {
		return false
	}

	p.mergeState.PendingCleanupOps--

	if p.mergeState.PendingCleanupOps <= 0 {
		// All done - advance to done step
		p.mergeState.StepStatus[MergeStepCleanup] = "done"
		p.mergeState.Step = MergeStepDone
		p.mergeState.StepStatus[MergeStepDone] = "done"
		return true
	}

	return false
}
