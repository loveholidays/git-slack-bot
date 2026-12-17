package handler_test

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"git-slack-bot/internal/config"
	"git-slack-bot/internal/handler"
	"git-slack-bot/internal/slack"
	"git-slack-bot/internal/user"

	gh "github.com/google/go-github/v93/github"
	sl "github.com/slack-go/slack"
)

const (
	sourceRepository = "loveholidays/packaging-engine"
	sourceSHA        = "a964a7e1b74cd35d070b66ba0359c214b04f51f3"
)

func TestGitOpsFailureWebhookSendsOneDMPerEnvironmentToMergedPRAuthor(t *testing.T) {
	// The GitHub fixture mirrors the failed staging job. The Slack identity is synthetic.
	event, github := gitOpsFailureFixture()
	event.Sender = &gh.User{Login: new("rerun-operator"), Type: new("User")}

	mergedAt := github.pullRequests[0].GetMergedAt().Time
	slackURL, postedMessages := gitOpsSlackFixture(t, mergedAt)
	for i, name := range []string{"deploy / staging", "deploy / staging", "deploy / production"} {
		// Recreate the connector to exercise deduplication after a restart as well as a rerun.
		slackConnector := slack.NewSlackConnector(config.SlackConfiguration{ChannelID: "C01PUBLIC"}, sl.New("fixture-token", sl.OptionAPIURL(slackURL)))
		users := user.NewService(slackConnector, nil, []config.GithubEmailToSlackEmail{
			{GithubEmail: "merged-pr-author", SlackEmail: "author@example.com"},
			{GithubEmail: "rerun-operator", SlackEmail: "operator@example.com"},
		}, nil, nil)
		gitHandler := handler.NewGitHandler(slackConnector, users, nil, config.Configuration{
			GitOpsFailureJobs: map[string]string{sourceRepository: "deploy"},
		})
		webhook := handler.NewWebhookEventHandler([]byte("test-secret"), nil, nil, func(ctx context.Context, event *gh.WorkflowJobEvent) error {
			return gitHandler.HandleWorkflowJob(ctx, event, github)
		})
		event.WorkflowJob.Name = &name
		event.WorkflowJob.RunAttempt = new(int64(i + 1))
		event.WorkflowJob.ID = new(int64(149297969237 + i))
		github.run.CreatedAt = &gh.Timestamp{Time: mergedAt.Add(time.Duration(i+1) * time.Minute)}
		r := httptest.NewRecorder()
		webhook.HandleWebhook(r, signedWorkflowJobRequest(t, event))
		if r.Code != http.StatusOK {
			t.Fatalf("webhook returned %d: %s", r.Code, r.Body)
		}
	}
	messages := postedMessages()
	const runURL = "https://github.com/loveholidays/packaging-engine/actions/runs/48586895414"
	const commitLink = "<https://github.com/loveholidays/packaging-engine/commit/" + sourceSHA + "|loveholidays/packaging-engine@a964a7e1b74c>"
	const alert = "*GitOps %s deployment failed* · <" + runURL + "|Workflow run> · <" + runURL + "/job/%d|Failed job>\n" + commitLink
	want := []string{fmt.Sprintf(alert, "staging", 149297969237), fmt.Sprintf(alert, "production", 149297969239)}
	if !slices.Equal(messages, want) {
		t.Errorf("expected one staging and one production DM, got %v", messages)
	}
}

func signedWorkflowJobRequest(t *testing.T, event *gh.WorkflowJobEvent) *http.Request {
	t.Helper()
	body, err := json.Marshal(event)
	if err != nil {
		t.Fatal(err)
	}
	sig := hmac.New(sha256.New, []byte("test-secret"))
	if _, err := sig.Write(body); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/git-event", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-GitHub-Event", "workflow_job")
	req.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(sig.Sum(nil)))
	return req
}

func gitOpsSlackFixture(t *testing.T, mergedAt time.Time) (apiURL string, postedMessages func() []string) {
	t.Helper()
	forms := map[string]map[string]string{
		"/users.lookupByEmail":   {"email": "author@example.com"},
		"/conversations.open":    {"users": "U01AUTHOR"},
		"/conversations.history": {"channel": "D01AUTHOR", "oldest": strconv.FormatInt(mergedAt.Unix(), 10)},
		"/chat.postMessage":      {"channel": "D01AUTHOR"},
	}
	responses := map[string]map[string]any{
		"/users.lookupByEmail":   {"ok": true, "user": map[string]string{"id": "U01AUTHOR"}},
		"/conversations.open":    {"ok": true, "channel": map[string]string{"id": "D01AUTHOR"}},
		"/conversations.history": {"ok": true},
		"/chat.postMessage":      {"ok": true, "channel": "D01AUTHOR", "ts": "1796918328.000001"},
	}
	var mu sync.Mutex
	var messages []sl.Message
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		response := responses[r.URL.Path]
		if response == nil {
			t.Errorf("unexpected Slack request %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		for key, want := range forms[r.URL.Path] {
			if got := r.FormValue(key); got != want {
				t.Errorf("%s %s = %q, expected %q", r.URL.Path, key, got, want)
			}
		}
		switch r.URL.Path {
		case "/conversations.history":
			response["messages"] = messages
		case "/chat.postMessage":
			messages = append(messages, sl.Message{Msg: sl.Msg{Text: r.FormValue("text")}})
		}
		if err := json.NewEncoder(w).Encode(response); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(server.Close)
	return server.URL + "/", func() []string {
		mu.Lock()
		defer mu.Unlock()
		texts := make([]string, len(messages))
		for i, message := range messages {
			texts[i] = message.Text
		}
		return texts
	}
}

func TestGitOpsFailureSkipsUnrelatedJobsAndUnsafeAttribution(t *testing.T) {
	for _, test := range []struct {
		name   string
		change func(*gh.WorkflowJobEvent, *gitOpsGitHubFixture)
	}{
		{"skipped production", func(event *gh.WorkflowJobEvent, _ *gitOpsGitHubFixture) {
			event.WorkflowJob.Name = new("deploy / production")
			event.WorkflowJob.Conclusion = new("skipped")
		}},
		{"successful staging", func(event *gh.WorkflowJobEvent, _ *gitOpsGitHubFixture) {
			event.WorkflowJob.Conclusion = new("success")
		}},
		{"build failure", func(event *gh.WorkflowJobEvent, _ *gitOpsGitHubFixture) {
			event.WorkflowJob.Name = new("build")
		}},
		{"repository did not opt in", func(event *gh.WorkflowJobEvent, _ *gitOpsGitHubFixture) {
			event.Repo.FullName = new("loveholidays/another-repo")
		}},
		{"non-default branch", func(_ *gh.WorkflowJobEvent, github *gitOpsGitHubFixture) {
			github.run.HeadBranch = new("feature-branch")
		}},
		{"unrelated reusable workflow", func(_ *gh.WorkflowJobEvent, github *gitOpsGitHubFixture) {
			github.run.ReferencedWorkflows[0].Path = new("loveholidays/other/.github/workflows/gitops.yaml@v1")
		}},
		{"GitOps called under a different job ID", func(_ *gh.WorkflowJobEvent, github *gitOpsGitHubFixture) {
			github.source = `jobs:
  deploy:
    name: deploy / staging
    runs-on: ubuntu-latest
  actual-deploy:
    uses: loveholidays/github-actions/.github/workflows/gitops.yaml@v1
`
		}},
		{"unrelated job shares the GitOps display name", func(_ *gh.WorkflowJobEvent, github *gitOpsGitHubFixture) {
			github.source += `  unrelated:
    name: deploy / staging
    runs-on: ubuntu-latest
`
		}},
		{"direct push", func(_ *gh.WorkflowJobEvent, github *gitOpsGitHubFixture) {
			github.pullRequests = nil
		}},
		{"associated PR merged at a different commit", func(_ *gh.WorkflowJobEvent, github *gitOpsGitHubFixture) {
			github.pullRequests[0].MergeCommitSHA = new("a-different-commit")
		}},
		{"ambiguous PR association", func(_ *gh.WorkflowJobEvent, github *gitOpsGitHubFixture) {
			second := *github.pullRequests[0]
			second.Number = new(301)
			github.pullRequests = append(github.pullRequests, &second)
		}},
		{"bot author", func(_ *gh.WorkflowJobEvent, github *gitOpsGitHubFixture) {
			github.pullRequests[0].User.Type = new("Bot")
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			event, github := gitOpsFailureFixture()
			test.change(event, github)
			// A recipient lookup or Slack call would fail this test.
			gitHandler := handler.NewGitHandler(nil, nil, nil, config.Configuration{
				GitOpsFailureJobs: map[string]string{sourceRepository: "deploy"},
			})
			if err := gitHandler.HandleWorkflowJob(t.Context(), event, github); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestGitOpsFailureSkipsAuthorWithoutSlackMapping(t *testing.T) {
	event, github := gitOpsFailureFixture()
	users := user.NewService(nil, nil, nil, nil, nil)
	gitHandler := handler.NewGitHandler(nil, users, nil, config.Configuration{
		GitOpsFailureJobs: map[string]string{sourceRepository: "deploy"},
	})
	if err := gitHandler.HandleWorkflowJob(t.Context(), event, github); err != nil {
		t.Fatal(err)
	}
}

type gitOpsGitHubFixture struct {
	run          *gh.WorkflowRun
	source       string
	pullRequests []*gh.PullRequest
}

func (fixture *gitOpsGitHubFixture) GetWorkflowRunAttempt(context.Context, *gh.Repository, *gh.WorkflowJob) (*gh.WorkflowRun, error) {
	return fixture.run, nil
}

func (fixture *gitOpsGitHubFixture) GetWorkflowSource(context.Context, *gh.Repository, *gh.WorkflowRun) (string, error) {
	return fixture.source, nil
}

func (fixture *gitOpsGitHubFixture) ListPullRequestsWithCommit(context.Context, *gh.Repository, string) ([]*gh.PullRequest, error) {
	return fixture.pullRequests, nil
}

func gitOpsFailureFixture() (*gh.WorkflowJobEvent, *gitOpsGitHubFixture) {
	repository := &gh.Repository{FullName: new(sourceRepository), DefaultBranch: new("main")}
	event := &gh.WorkflowJobEvent{
		Action: new("completed"),
		Repo:   repository,
		WorkflowJob: &gh.WorkflowJob{
			ID: new(int64(149297969237)), RunID: new(int64(48586895414)),
			Name: new("deploy / staging"), Conclusion: new("failure"), HeadSHA: new(sourceSHA), RunAttempt: new(int64(1)),
		},
	}
	fixture := &gitOpsGitHubFixture{
		run: &gh.WorkflowRun{
			Event: new("push"), HeadBranch: new("main"), HeadSHA: new(sourceSHA), Path: new(".github/workflows/gitops.yaml"),
			ReferencedWorkflows: []*gh.ReferencedWorkflow{{Path: new("loveholidays/github-actions/.github/workflows/gitops.yaml@v1")}},
		},
		source: "jobs:\n  deploy:\n    uses: loveholidays/github-actions/.github/workflows/gitops.yaml@v1\n",
		pullRequests: []*gh.PullRequest{{
			Number: new(300), MergedAt: &gh.Timestamp{Time: time.Unix(1796918328, 0)}, MergeCommitSHA: new(sourceSHA),
			Base: &gh.PullRequestBranch{Ref: new("main"), Repo: repository},
			User: &gh.User{Login: new("merged-pr-author"), Type: new("User")},
		}},
	}
	return event, fixture
}
