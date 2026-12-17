package github

import (
	"context"
	"errors"
	"math"

	"github.com/google/go-github/v93/github"
)

func (c *ExternalClient) GetWorkflowRunAttempt(ctx context.Context, repo *github.Repository, job *github.WorkflowJob) (*github.WorkflowRun, error) {
	if job.GetRunID() <= 0 || job.GetID() <= 0 {
		return nil, nil
	}
	attempt := job.GetRunAttempt()
	if attempt <= 0 || attempt > math.MaxInt32 {
		return nil, nil
	}
	run, _, err := c.client.Actions.GetWorkflowRunAttempt(ctx, repo.GetOwner().GetLogin(), repo.GetName(), job.GetRunID(), int(attempt), nil)
	return run, err
}

func (c *ExternalClient) GetWorkflowSource(ctx context.Context, repo *github.Repository, run *github.WorkflowRun) (string, error) {
	file, _, _, err := c.client.Repositories.GetContents(ctx, repo.GetOwner().GetLogin(), repo.GetName(), run.GetPath(), &github.RepositoryContentGetOptions{Ref: run.GetHeadSHA()})
	if err != nil {
		return "", err
	}
	if file == nil {
		return "", errors.New("workflow path is not a file")
	}
	return file.GetContent()
}

func (c *ExternalClient) ListPullRequestsWithCommit(ctx context.Context, repo *github.Repository, sha string) ([]*github.PullRequest, error) {
	pullRequests := make([]*github.PullRequest, 0, 1)
	for pr, err := range c.client.PullRequests.ListPullRequestsWithCommitIter(ctx, repo.GetOwner().GetLogin(), repo.GetName(), sha, nil) {
		if err != nil {
			return nil, err
		}
		pullRequests = append(pullRequests, pr)
	}
	return pullRequests, nil
}
