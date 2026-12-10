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

package handler

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"

	gh "github.com/google/go-github/v93/github"
)

type GithubPullRequestAction string

type Header string

const (
	pullRequestEvent              string = "pull_request"
	pullRequestReviewEvent        string = "pull_request_review"
	pullRequestReviewCommentEvent string = "pull_request_review_comment"
	issueCommentEvent             string = "issue_comment"
)

type WebhookHandler struct {
	secretKey            []byte
	gitHandler           GitEventHandler
	membershipChanged    func(*gh.MembershipEvent)
	workflowJobCompleted func(context.Context, *gh.WorkflowJobEvent) error
}

func NewWebhookEventHandler(secretKey []byte, gitHandler GitEventHandler, membershipChanged func(*gh.MembershipEvent), workflowJobCompleted func(context.Context, *gh.WorkflowJobEvent) error) *WebhookHandler {
	return &WebhookHandler{
		secretKey:            secretKey,
		gitHandler:           gitHandler,
		membershipChanged:    membershipChanged,
		workflowJobCompleted: workflowJobCompleted,
	}
}

func (h *WebhookHandler) HandleHeathCheck(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusOK)
}

func (h *WebhookHandler) HandleWebhook(w http.ResponseWriter, r *http.Request) {
	body, err := gh.ValidatePayload(r, h.secretKey)
	if err != nil {
		slog.Error("Error validating message", slog.Any("error", err))
		http.Error(w, "Error reading request body", http.StatusInternalServerError)
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	slog.Debug("webhook", slog.String("github-event", r.Header.Get("X-GitHub-Event")), slog.String("body", string(body)))

	switch r.Header.Get("X-GitHub-Event") {
	case "membership":
		h.handleMembership(w, body)
		return
	case pullRequestEvent:
		h.gitHandler.HandlePullRequestEvent(body)
	case pullRequestReviewEvent:
		h.gitHandler.HandlePullRequestReviewEvent(body)
	case pullRequestReviewCommentEvent:
		h.gitHandler.HandlePullRequestReviewCommentEvent(body)
	case issueCommentEvent:
		h.gitHandler.HandleIssueCommentEvent(body)
	case "workflow_job":
		h.handleWorkflowJob(w, r, body)
		return
	}
	w.WriteHeader(http.StatusOK)
}

func (h *WebhookHandler) handleWorkflowJob(w http.ResponseWriter, r *http.Request, body []byte) {
	if h.workflowJobCompleted == nil {
		w.WriteHeader(http.StatusOK)
		return
	}
	var event gh.WorkflowJobEvent
	if err := json.Unmarshal(body, &event); err != nil {
		http.Error(w, "Invalid workflow job event", http.StatusBadRequest)
		return
	}
	if err := h.workflowJobCompleted(r.Context(), &event); err != nil {
		slog.Error("Could not process GitOps deployment failure", "error", err)
		http.Error(w, "Could not process workflow job event", http.StatusBadGateway)
		return
	}
	w.WriteHeader(http.StatusOK)
}

func (h *WebhookHandler) handleMembership(w http.ResponseWriter, body []byte) {
	var event gh.MembershipEvent
	if err := json.Unmarshal(body, &event); err != nil {
		http.Error(w, "Invalid membership event", http.StatusBadRequest)
		return
	}
	switch event.GetAction() {
	case "added", "removed":
		h.membershipChanged(&event)
	}
	w.WriteHeader(http.StatusOK)
}
