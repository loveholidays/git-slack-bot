package main

import (
	"cmp"
	"context"
	"git-slack-bot/internal/config"
	"git-slack-bot/internal/github"
	"git-slack-bot/internal/handler"
	"git-slack-bot/internal/messagebuilder"
	"git-slack-bot/internal/slack"
	"git-slack-bot/internal/user"
	"log/slog"
	"net/http"
	"os"
	"time"

	gh "github.com/google/go-github/v93/github"
	config_loader "github.com/loveholidays/go-config-loader"
	sl "github.com/slack-go/slack"
)

var (
	listenAndServe = (*http.Server).ListenAndServe
	exitProcess    = os.Exit
)

func main() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, nil)))

	cfg, err := config_loader.LoadConfiguration[config.Configuration](os.Getenv("CONFIG_PATH"))
	if err == nil {
		err = cfg.Validate()
	}
	if err != nil {
		slog.Error("Failed to load configuration", slog.Any("error", err))
		exitProcess(1)
		return
	}

	externalSlackClient := sl.New(cfg.Slack.Token)
	slackConnector := slack.NewSlackConnector(cfg.Slack, externalSlackClient)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	gitHubClient, err := github.NewExternalClient(ctx, cfg.GitHub.Token)
	if err != nil {
		slog.Error("Failed to create GitHub client", slog.Any("error", err))
		exitProcess(1)
		return
	}
	gitHubConnector, err := github.NewGitHubConnector(ctx, cfg.GitHub, gitHubClient)
	if err != nil {
		slog.Error("Failed to establish GitHub connection", slog.Any("error", err))
		exitProcess(1)
		return
	}

	refreshes := make(chan struct{}, 1)
	members, err := gitHubConnector.GetTeamMembers()
	if err != nil {
		slog.Warn("Failed to load initial team roster; scheduling retry", "error", err)
		refreshes <- struct{}{}
	}
	userService := user.NewService(slackConnector, members, cfg.Slack.GithubEmailToSlackEmail, cfg.GitHub.IgnoredCommentUsers, cfg.GitHub.IgnoredReviewUsers)
	emojiConfiguration := cfg.Slack.EmojiConfiguration
	emojiConfiguration.Approve = cmp.Or(emojiConfiguration.Approve, "+1")
	emojiConfiguration.Merge = cmp.Or(emojiConfiguration.Merge, "merged")
	emojiConfiguration.Close = cmp.Or(emojiConfiguration.Close, "x")
	singlePRNotifier := handler.NewSinglePRNotifier(userService, emojiConfiguration)
	stackMessageBuilder := &messagebuilder.MessageBuilder{}
	stackedPRNotifier := handler.NewStackedPRNotifier(gitHubConnector, stackMessageBuilder, userService, emojiConfiguration)
	notifier := handler.NewSelectingPRNotifier(singlePRNotifier, stackedPRNotifier, gitHubConnector)
	gitHandler := handler.NewGitHandler(slackConnector, userService, notifier, *cfg)
	go refreshTeamRoster(ctx, refreshes, gitHubConnector.GetTeamMembers, userService.ReplaceTeamMembers)
	var workflowJobCompleted func(context.Context, *gh.WorkflowJobEvent) error
	if len(cfg.GitOpsFailureJobs) > 0 {
		workflowJobCompleted = func(ctx context.Context, event *gh.WorkflowJobEvent) error {
			return gitHandler.HandleWorkflowJob(ctx, event, gitHubClient)
		}
	}
	webhookEventHandler := handler.NewWebhookEventHandler([]byte(cfg.GitHub.SecretKey), gitHandler, onMembershipChange(gitHubConnector, refreshes), workflowJobCompleted)
	http.HandleFunc("/git-event", webhookEventHandler.HandleWebhook)
	http.HandleFunc("/", webhookEventHandler.HandleHeathCheck)

	server := &http.Server{
		Addr:              ":8080",
		ReadHeaderTimeout: time.Second * 3,
	}

	err = listenAndServe(server)
	if err != nil {
		slog.Error("Server error", slog.Any("error", err))
	}
}

// One worker serializes reads. A change arriving during a read queues another pass.
func refreshTeamRoster(ctx context.Context, requests <-chan struct{}, load func() ([]string, error), replace func([]string)) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-requests:
		}
		for delay := time.Second; ; delay = min(2*delay, time.Minute) {
			members, err := load()
			if err == nil {
				replace(members)
				slog.Info("Refreshed GitHub team roster", "memberCount", len(members))
				break
			}
			slog.Warn("Failed to refresh GitHub team roster", "error", err, "retryIn", delay)
			select {
			case <-ctx.Done():
				return
			case <-time.After(delay):
			}
		}
	}
}

func onMembershipChange(connector *github.Connector, refreshes chan<- struct{}) func(*gh.MembershipEvent) {
	return func(event *gh.MembershipEvent) {
		if !connector.MatchesTeam(event) {
			return
		}
		select {
		case refreshes <- struct{}{}:
		default:
		}
	}
}
