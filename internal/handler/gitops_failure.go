package handler

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strings"

	"git-slack-bot/internal/slack"

	gh "github.com/google/go-github/v93/github"
	"go.yaml.in/yaml/v3"
)

const gitOpsWorkflowPath = "loveholidays/github-actions/.github/workflows/gitops.yaml"

type gitOpsRunReader interface {
	GetWorkflowRunAttempt(ctx context.Context, owner, repo string, runID int64, attempt int) (*gh.WorkflowRun, error)
	GetWorkflowSource(ctx context.Context, owner, repo, path, sha string) (string, error)
	ListPullRequestsWithCommit(ctx context.Context, owner, repo, sha string) ([]*gh.PullRequest, error)
}

func (g *GitHandler) HandleWorkflowJob(ctx context.Context, event *gh.WorkflowJobEvent, github gitOpsRunReader) error {
	repo := event.GetRepo()
	job := event.GetWorkflowJob()
	jobID := g.gitOpsFailureJobs[repo.GetFullName()]
	environment := failedEnvironment(event, jobID)
	attempt := job.GetRunAttempt()
	if environment == "" || job.GetID() <= 0 || job.GetRunID() <= 0 || attempt <= 0 || attempt > math.MaxInt32 {
		return nil
	}

	owner, name, _ := strings.Cut(repo.GetFullName(), "/")
	run, err := github.GetWorkflowRunAttempt(ctx, owner, name, job.GetRunID(), int(attempt))
	if err != nil {
		return fmt.Errorf("load workflow run %d: %w", job.GetRunID(), err)
	}
	sha, branch := run.GetHeadSHA(), repo.GetDefaultBranch()
	if branch == "" || run.GetEvent() != "push" || run.GetHeadBranch() != branch || sha == "" || job.GetHeadSHA() != sha {
		return nil
	}
	if !strings.HasPrefix(run.GetPath(), ".github/workflows/") {
		return nil
	}
	workflowSource, err := github.GetWorkflowSource(ctx, owner, name, run.GetPath(), sha)
	if err != nil {
		return fmt.Errorf("read caller workflow: %w", err)
	}
	uses, err := gitOpsCall(workflowSource, jobID, job.GetName())
	if err != nil {
		return fmt.Errorf("parse caller workflow: %w", err)
	}
	if uses == "" || !slices.ContainsFunc(run.ReferencedWorkflows, func(workflow *gh.ReferencedWorkflow) bool {
		return workflow.GetPath() == uses
	}) {
		return nil
	}

	pullRequests, err := github.ListPullRequestsWithCommit(ctx, owner, name, sha)
	if err != nil {
		return fmt.Errorf("find pull request for %s: %w", sha, err)
	}
	pr := mergedSourcePR(pullRequests, repo.GetFullName(), branch, sha)
	if pr == nil {
		return nil
	}
	dm := g.directMessageRecipient(pr.GetUser().GetLogin())
	if dm == nil {
		return nil
	}

	repoURL := "https://github.com/" + repo.GetFullName()
	runURL := fmt.Sprintf("%s/actions/runs/%d", repoURL, job.GetRunID())
	key := fmt.Sprintf("*GitOps %s deployment failed* · <%s|Workflow run>", environment, runURL)
	dm.SendMessageOnce(slack.Notification{
		Key: key,
		Text: fmt.Sprintf("%s · <%s/job/%d|Failed job>\n<%s/commit/%s|%s@%.12s>",
			key, runURL, job.GetID(), repoURL, sha, repo.GetFullName(), sha),
		CreatedAt: pr.GetMergedAt().Time,
	})
	return nil
}

func failedEnvironment(event *gh.WorkflowJobEvent, jobID string) string {
	job := event.GetWorkflowJob()
	if jobID == "" || event.GetAction() != "completed" || job.GetConclusion() != "failure" {
		return ""
	}
	switch job.GetName() {
	case jobID + " / staging":
		return "staging"
	case jobID + " / production":
		return "production"
	default:
		return ""
	}
}

func gitOpsCall(source, jobID, failedJobName string) (string, error) {
	var workflow struct {
		Jobs map[string]struct {
			Name string `yaml:"name"`
			Uses string `yaml:"uses"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal([]byte(source), &workflow); err != nil {
		return "", err
	}
	job := workflow.Jobs[jobID]
	workflowPath, ref, _ := strings.Cut(job.Uses, "@")
	if workflowPath != gitOpsWorkflowPath || ref == "" || (job.Name != "" && job.Name != jobID) {
		return "", nil
	}
	for id, other := range workflow.Jobs {
		if id == jobID {
			continue
		}
		prefix, _, expression := strings.Cut(other.Name, "${{")
		if other.Name == jobID || other.Name == failedJobName ||
			(expression && (strings.HasPrefix(jobID, prefix) || strings.HasPrefix(failedJobName, prefix))) {
			return "", nil
		}
	}
	return job.Uses, nil
}

func mergedSourcePR(pullRequests []*gh.PullRequest, repository, branch, sha string) *gh.PullRequest {
	var match *gh.PullRequest
	for _, pr := range pullRequests {
		base := pr.GetBase()
		if pr.GetMergedAt().IsZero() || pr.GetMergeCommitSHA() != sha || base.GetRef() != branch || base.GetRepo().GetFullName() != repository {
			continue
		}
		if match != nil {
			return nil
		}
		match = pr
	}
	author := match.GetUser()
	if author.GetLogin() == "" || author.GetType() != "User" || strings.HasSuffix(author.GetLogin(), "[bot]") {
		return nil
	}
	return match
}
