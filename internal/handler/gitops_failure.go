package handler

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"

	"git-slack-bot/internal/slack"

	gh "github.com/google/go-github/v93/github"
	"go.yaml.in/yaml/v3"
)

const gitOpsWorkflowPath = "loveholidays/github-actions/.github/workflows/gitops.yaml"

type gitOpsRunReader interface {
	GetWorkflowRunAttempt(context.Context, *gh.Repository, *gh.WorkflowJob) (*gh.WorkflowRun, error)
	GetWorkflowSource(context.Context, *gh.Repository, *gh.WorkflowRun) (string, error)
	ListPullRequestsWithCommit(context.Context, *gh.Repository, string) ([]*gh.PullRequest, error)
}

func (g *GitHandler) HandleWorkflowJob(ctx context.Context, event *gh.WorkflowJobEvent, github gitOpsRunReader) error {
	repo := event.GetRepo()
	job := event.GetWorkflowJob()
	jobID := g.gitOpsFailureJobs[repo.GetFullName()]
	environment := failedEnvironment(event, jobID)
	if environment == "" {
		return nil
	}

	run, err := gitOpsRunForJob(ctx, event, jobID, github)
	if err != nil {
		return err
	}
	if run == nil {
		return nil
	}

	sha := run.GetHeadSHA()
	pullRequests, err := github.ListPullRequestsWithCommit(ctx, repo, sha)
	if err != nil {
		return fmt.Errorf("find pull request for %s: %w", sha, err)
	}
	pr := mergedSourcePR(pullRequests, repo, sha)
	login := pr.GetUser().GetLogin()
	if login == "" || strings.HasSuffix(login, "[bot]") {
		return nil
	}
	dm := g.directMessageRecipient(login)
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

func gitOpsRunForJob(ctx context.Context, event *gh.WorkflowJobEvent, jobID string, github gitOpsRunReader) (*gh.WorkflowRun, error) {
	repo, job := event.GetRepo(), event.GetWorkflowJob()
	run, err := github.GetWorkflowRunAttempt(ctx, repo, job)
	if err != nil {
		return nil, fmt.Errorf("load workflow run %d: %w", job.GetRunID(), err)
	}
	if !isDefaultBranchPush(run, job, repo) {
		return nil, nil
	}
	source, err := github.GetWorkflowSource(ctx, repo, run)
	if err != nil {
		return nil, fmt.Errorf("read caller workflow: %w", err)
	}
	uses, err := gitOpsCall(source, jobID, job.GetName())
	if err != nil {
		return nil, fmt.Errorf("parse caller workflow: %w", err)
	}
	if uses == "" || !slices.ContainsFunc(run.ReferencedWorkflows, func(workflow *gh.ReferencedWorkflow) bool {
		return workflow.GetPath() == uses
	}) {
		return nil, nil
	}
	return run, nil
}

func isDefaultBranchPush(run *gh.WorkflowRun, job *gh.WorkflowJob, repo *gh.Repository) bool {
	if run.GetEvent() != "push" || !strings.HasPrefix(run.GetPath(), ".github/workflows/") {
		return false
	}
	if branch := repo.GetDefaultBranch(); branch == "" || run.GetHeadBranch() != branch {
		return false
	}
	return job.GetHeadSHA() != "" && job.GetHeadSHA() == run.GetHeadSHA()
}

func failedEnvironment(event *gh.WorkflowJobEvent, jobID string) string {
	job := event.GetWorkflowJob()
	if jobID == "" {
		return ""
	}
	if event.GetAction() != "completed" || job.GetConclusion() != "failure" {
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
	if cmp.Or(job.Name, jobID) != jobID || !strings.HasPrefix(job.Uses, gitOpsWorkflowPath+"@") {
		return "", nil
	}
	delete(workflow.Jobs, jobID)
	for _, other := range workflow.Jobs {
		prefix, _, expression := strings.Cut(other.Name, "${{")
		if expression && strings.HasPrefix(failedJobName, prefix) {
			return "", nil
		}
		if slices.Contains([]string{jobID, failedJobName}, other.Name) {
			return "", nil
		}
	}
	return job.Uses, nil
}

func mergedSourcePR(pullRequests []*gh.PullRequest, repo *gh.Repository, sha string) *gh.PullRequest {
	var match *gh.PullRequest
	for _, pr := range pullRequests {
		base := pr.GetBase()
		if pr.GetMergedAt().IsZero() || pr.GetMergeCommitSHA() != sha {
			continue
		}
		if base.GetRef() != repo.GetDefaultBranch() || base.GetRepo().GetFullName() != repo.GetFullName() {
			continue
		}
		if match != nil {
			return nil
		}
		match = pr
	}
	author := match.GetUser()
	if author.GetType() != "User" {
		return nil
	}
	return match
}
