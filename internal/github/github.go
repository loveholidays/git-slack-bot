/*
git-slack-bot
Copyright (C) 2025 loveholidays

This program is free software; you can redistribute it and/or
modify it under the terms of the GNU Lesser General Public
License as published by the Free Software Foundation; either
version 3 of the License, or (at your option) any later version.

This program is distributed in the hope that it will be useful,
but WITHOUT ANY WARRANTY; without even the implied warranty of
MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the GNU
Lesser General Public License for more details.

You should have received a copy of the GNU Lesser General Public License
along with this program; if not, write to the Free Software Foundation,
Inc., 51 Franklin Street, Fifth Floor, Boston, MA  02110-1301, USA.
*/

package github

//go:generate mockgen -destination=./mocks/github.go . Client,Interactor

import (
	"context"
	"errors"
	"git-slack-bot/internal/config"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/go-github/v93/github"
	"golang.org/x/oauth2"
)

type Client interface {
	ListTeams(ctx context.Context, org string, options *github.ListOptions) ([]*github.Team, error)
	ListTeamMembers(ctx context.Context, team, orgID int64, opt *github.TeamListTeamMembersOptions) ([]*github.User, error)
	GetOrg(ctx context.Context, orgName string) (*github.Organization, error)
	GetStack(ctx context.Context, owner, repo string, stackNumber int) (*github.PullRequestStackDetails, error)
	GetPullRequest(ctx context.Context, owner, repo string, number int) (*github.PullRequest, error)
}

type ExternalClient struct {
	client *github.Client
}

func NewExternalClient(ctx context.Context, gitHubToken string) (*ExternalClient, error) {
	ts := oauth2.StaticTokenSource(
		&oauth2.Token{AccessToken: gitHubToken},
	)
	tc := oauth2.NewClient(ctx, ts)
	client, err := github.NewClient(github.WithHTTPClient(tc))
	if err != nil {
		return nil, err
	}
	return &ExternalClient{
		client: client,
	}, nil
}

func (c *ExternalClient) ListTeams(ctx context.Context, org string, options *github.ListOptions) ([]*github.Team, error) {
	teams, _, err := c.client.Teams.ListTeams(ctx, org, options)
	return teams, err
}

func (c *ExternalClient) ListTeamMembers(ctx context.Context, team, orgID int64, opt *github.TeamListTeamMembersOptions) ([]*github.User, error) {
	var members []*github.User
	page := *opt
	for {
		batch, response, err := c.client.Teams.ListTeamMembersByID(ctx, orgID, team, &page)
		if err != nil {
			return nil, err
		}
		members = append(members, batch...)
		if response.NextPage == 0 {
			return members, nil
		}
		page.Page = response.NextPage
	}
}

func (c *ExternalClient) GetOrg(ctx context.Context, orgName string) (*github.Organization, error) {
	org, _, err := c.client.Organizations.Get(ctx, orgName)
	return org, err
}

func (c *ExternalClient) GetStack(ctx context.Context, owner, repo string, stackNumber int) (*github.PullRequestStackDetails, error) {
	stack, _, err := c.client.PullRequests.GetStack(ctx, owner, repo, stackNumber)
	return stack, err
}

func (c *ExternalClient) GetPullRequest(ctx context.Context, owner, repo string, number int) (*github.PullRequest, error) {
	pullRequest, _, err := c.client.PullRequests.Get(ctx, owner, repo, number)
	return pullRequest, err
}

func (c *ExternalClient) GetWorkflowRunAttempt(ctx context.Context, owner, repo string, runID int64, attempt int) (*github.WorkflowRun, error) {
	run, _, err := c.client.Actions.GetWorkflowRunAttempt(ctx, owner, repo, runID, attempt, nil)
	return run, err
}

func (c *ExternalClient) GetWorkflowSource(ctx context.Context, owner, repo, path, sha string) (string, error) {
	file, _, _, err := c.client.Repositories.GetContents(ctx, owner, repo, path, &github.RepositoryContentGetOptions{Ref: sha})
	if err != nil {
		return "", err
	}
	if file == nil {
		return "", errors.New("workflow path is not a file")
	}
	return file.GetContent()
}

func (c *ExternalClient) ListPullRequestsWithCommit(ctx context.Context, owner, repo, sha string) ([]*github.PullRequest, error) {
	pullRequests := make([]*github.PullRequest, 0, 1)
	for pr, err := range c.client.PullRequests.ListPullRequestsWithCommitIter(ctx, owner, repo, sha, nil) {
		if err != nil {
			return nil, err
		}
		pullRequests = append(pullRequests, pr)
	}
	return pullRequests, nil
}

type Interactor interface {
	GetStack(owner, repo string, stackNumber int) (*github.PullRequestStackDetails, error)
	GetPullRequest(pullRequestURL string) (*github.PullRequest, error)
}

type Connector struct {
	ctx           context.Context
	client        Client
	repoOwner     string
	orgID         int64
	teamID        int64
	userBlackList []string
}

func (ghc *Connector) GetStack(owner, repo string, stackNumber int) (*github.PullRequestStackDetails, error) {
	stack, err := ghc.client.GetStack(ghc.ctx, owner, repo, stackNumber)
	if err != nil {
		return nil, err
	}
	if stack == nil {
		return nil, nil
	}
	if len(stack.PullRequests) == 0 || slices.Contains(stack.PullRequests, nil) {
		return nil, nil
	}
	return stack, nil
}

func (ghc *Connector) GetPullRequest(pullRequestURL string) (*github.PullRequest, error) {
	parsed, err := url.Parse(pullRequestURL)
	if err != nil {
		return nil, err
	}
	parts := strings.Split(strings.Trim(parsed.Path, "/"), "/")
	if len(parts) != 4 || parts[2] != "pull" {
		return nil, errors.New("invalid pull request URL")
	}
	number, err := strconv.Atoi(parts[3])
	if err != nil {
		return nil, err
	}
	return ghc.client.GetPullRequest(ghc.ctx, parts[0], parts[1], number)
}

func NewGitHubConnector(ctx context.Context, cfg config.GitHubConfiguration, client Client) (*Connector, error) {
	org, err := client.GetOrg(ctx, cfg.Org)
	if err != nil {
		return nil, err
	}
	teams, err := client.ListTeams(ctx, cfg.Org, &github.ListOptions{PerPage: 9999})
	if err != nil {
		return nil, err
	}
	for _, team := range teams {
		if *team.Name == cfg.Team {
			return &Connector{
				ctx:           ctx,
				client:        client,
				repoOwner:     cfg.Org,
				orgID:         *org.ID,
				teamID:        *team.ID,
				userBlackList: cfg.IgnoredPRUsers,
			}, nil
		}
	}
	return nil, errors.New("did not find team in organisation")
}

func (ghc *Connector) MatchesTeam(event *github.MembershipEvent) bool {
	return ghc.orgID == event.GetOrg().GetID() && ghc.teamID == event.GetTeam().GetID()
}

func (ghc *Connector) GetTeamMembers() ([]string, error) {
	ctx, cancel := context.WithTimeout(ghc.ctx, 30*time.Second)
	defer cancel()
	members, err := ghc.client.ListTeamMembers(ctx, ghc.teamID, ghc.orgID, &github.TeamListTeamMembersOptions{ListOptions: github.ListOptions{PerPage: 100}})
	if err != nil {
		return nil, err
	}
	var users []string
	for _, member := range members {
		login := member.GetLogin()
		if login != "" && !slices.Contains(ghc.userBlackList, login) {
			users = append(users, login)
		}
	}
	return users, nil
}
