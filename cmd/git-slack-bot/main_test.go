package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestAssignmentNotificationConfiguration(t *testing.T) {
	for _, testCase := range []struct {
		name          string
		notifications string
		author        string
		destination   string
		wantPosts     int
	}{
		{name: "legacy authored channel", author: "member", destination: "reviews", wantPosts: 1},
		{name: "assignee DM without legacy channel", notifications: "notifications:\n  - relationship: assignee\n    repositories: [example/deployments]\n    destination: directMessage\n", wantPosts: 1},
		{name: "empty rules disable authored notifications", notifications: "notifications: []\n", author: "member", wantPosts: 0},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			transport := &startupTransport{destination: testCase.destination}
			installStartupDependencies(t, transport)
			configuration := "github:\n  token: test-github-token\n  org: loveholidays\n  team: Trading OS\n  secretKey: test-secret\nslack:\n  token: test-slack-token\n  channelID: reviews\n  githubEmailToSlackEmail:\n    - githubEmail: member\n      slackEmail: member@example.com\n"
			configuration += testCase.notifications
			if testCase.notifications != "" {
				configuration = strings.Replace(configuration, "  channelID: reviews\n", "", 1)
			}
			configurationPath := filepath.Join(t.TempDir(), "config.yaml")
			if err := os.WriteFile(configurationPath, []byte(configuration), 0o600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("CONFIG_PATH", configurationPath)
			listenAndServe = func(server *http.Server) error {
				if server.Addr != ":8080" {
					t.Errorf("unexpected server address: %s", server.Addr)
				}
				sendPullRequestWebhook(t, testCase.author)
				return errors.New("test server stopped")
			}
			main()
			if transport.posts != testCase.wantPosts {
				t.Errorf("got %d Slack posts, want %d", transport.posts, testCase.wantPosts)
			}
		})
	}
}

func installStartupDependencies(t *testing.T, transport http.RoundTripper) {
	t.Helper()
	previousTransport := http.DefaultTransport
	previousMux := http.DefaultServeMux
	previousServer := listenAndServe
	previousLogger := slog.Default()
	http.DefaultTransport = transport
	http.DefaultServeMux = http.NewServeMux()
	t.Cleanup(func() {
		http.DefaultTransport = previousTransport
		http.DefaultServeMux = previousMux
		listenAndServe = previousServer
		slog.SetDefault(previousLogger)
	})
}

func sendPullRequestWebhook(t *testing.T, author string) {
	t.Helper()
	body := `{"action":"opened","assignee":{"login":"member"},"repository":{"name":"deployments","full_name":"example/deployments"},"pull_request":{"user":{"login":"external"},"assignees":[{"login":"member"}],"title":"Update deployment","html_url":"https://github.com/example/deployments/pull/42","created_at":"2026-10-21T12:00:00Z"}}`
	if author != "" {
		body = strings.Replace(body, `"login":"external"`, fmt.Sprintf(`"login":%q`, author), 1)
	}
	sendSignedWebhook(t, "pull_request", body)
}

func sendSignedWebhook(t *testing.T, event, body string) {
	t.Helper()
	signature := hmac.New(sha256.New, []byte("test-secret"))
	if _, err := signature.Write([]byte(body)); err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/git-event", strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-GitHub-Event", event)
	request.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(signature.Sum(nil)))
	response := httptest.NewRecorder()
	http.DefaultServeMux.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Errorf("unexpected webhook response: %d: %s", response.Code, response.Body.String())
	}
}

type startupTransport struct {
	destination string
	posts       int
	firstPage   string
	members     string
	failMembers atomic.Bool
	reads       int
}

func (transport *startupTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	if err := transport.validateSlackDestination(request); err != nil {
		return nil, err
	}
	responses := map[string]string{
		"/orgs/loveholidays":         `{"id":1}`,
		"/orgs/loveholidays/teams":   `[{"id":2,"name":"Trading OS"}]`,
		"/api/users.lookupByEmail":   `{"ok":true,"user":{"id":"member-id"}}`,
		"/api/conversations.open":    `{"ok":true,"channel":{"id":"direct-message"}}`,
		"/api/conversations.history": `{"ok":true,"messages":[]}`,
		"/api/chat.postMessage":      `{"ok":true,"channel":"direct-message","ts":"123.456"}`,
	}
	headers := http.Header{"Content-Type": {"application/json"}}
	if request.URL.Path == "/organizations/1/team/2/members" {
		body, err := transport.teamMembersPage(request, headers)
		if err != nil {
			return nil, err
		}
		responses[request.URL.Path] = body
	}
	body, found := responses[request.URL.Path]
	if !found {
		return nil, fmt.Errorf("unexpected outbound request: %s", request.URL)
	}
	if request.URL.Path == "/api/chat.postMessage" {
		transport.posts++
	}

	return &http.Response{StatusCode: http.StatusOK, Header: headers, Body: io.NopCloser(strings.NewReader(body)), Request: request}, nil
}

func TestInvalidConfiguration(t *testing.T) {
	previousExit := exitProcess
	t.Cleanup(func() { exitProcess = previousExit })
	exitCode := 0
	exitProcess = func(code int) { exitCode = code }
	t.Setenv("CONFIG_PATH", filepath.Join(t.TempDir(), "missing.yaml"))
	main()
	if exitCode != 1 {
		t.Errorf("expected exit status 1, got %d", exitCode)
	}
}

func (transport *startupTransport) validateSlackDestination(request *http.Request) error {
	expected := transport.destination
	if expected == "" {
		expected = "direct-message"
	}
	switch request.URL.Path {
	case "/api/conversations.open":
		if request.FormValue("users") != "member-id" {
			return fmt.Errorf("unexpected DM recipient")
		}
	case "/api/conversations.history", "/api/chat.postMessage":
		if request.FormValue("channel") != expected {
			return fmt.Errorf("unexpected Slack channel")
		}
	}
	return nil
}

func TestMembershipRefresh(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		transport := &startupTransport{destination: "reviews"}
		installStartupDependencies(t, transport)
		path := filepath.Join(t.TempDir(), "config.yaml")
		if err := os.WriteFile(path, []byte("github:\n  token: github\n  org: loveholidays\n  team: Trading OS\n  secretKey: test-secret\nslack:\n  token: slack\n  channelID: reviews\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("CONFIG_PATH", path)
		listenAndServe = func(*http.Server) error {
			event := func(action string, org, team int) {
				sendSignedWebhook(t, "membership", fmt.Sprintf(`{"action":%q,"organization":{"id":%d},"team":{"id":%d}}`, action, org, team))
				synctest.Wait()
			}
			invalid := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/git-event", strings.NewReader(`{"action":"added","organization":{"id":1},"team":{"id":2}}`))
			invalid.Header.Set("Content-Type", "application/json")
			invalid.Header.Set("X-GitHub-Event", "membership")
			invalid.Header.Set("X-Hub-Signature-256", "sha256=00")
			rejected := httptest.NewRecorder()
			http.DefaultServeMux.ServeHTTP(rejected, invalid)
			if rejected.Code < 400 {
				t.Fatal("invalid webhook signature accepted")
			}
			synctest.Wait()
			event("added", 9, 2)
			event("added", 1, 9)
			event("edited", 1, 2)
			if transport.reads != 1 {
				t.Fatal("unrelated event refreshed roster")
			}
			transport.firstPage = `[{"login":"first-page-member"}]`
			transport.members = `[{"login":"new-member"}]`
			transport.failMembers.Store(true)
			event("added", 1, 2)
			sendPullRequestWebhook(t, "member")
			if transport.posts != 1 {
				t.Fatal("lost previous roster during failure")
			}
			transport.failMembers.Store(false)
			time.Sleep(2 * time.Second)
			synctest.Wait()
			sendPullRequestWebhook(t, "new-member")
			if transport.posts != 2 {
				t.Fatal("new member missed notification after retry")
			}
			sendPullRequestWebhook(t, "first-page-member")
			if transport.posts != 3 {
				t.Fatal("member from first page missed notification")
			}
			transport.firstPage = "[]"
			transport.members = "[]"
			event("removed", 1, 2)
			event("added", 1, 2)
			sendPullRequestWebhook(t, "new-member")
			if transport.posts != 3 {
				t.Fatal("removed member still received notification")
			}
			return nil
		}
		main()
	})
}

func TestChangeDuringRosterRefresh(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	requests := make(chan struct{}, 1)
	started := make(chan struct{})
	resume := make(chan struct{})
	snapshots := make(chan []string)
	workerDone := make(chan struct{})
	attempts := 0
	load := func() ([]string, error) {
		attempts++
		if attempts == 1 {
			close(started)
			<-resume
			return []string{"before"}, nil
		}
		if attempts == 2 {
			return []string{"after"}, nil
		}
		return nil, errors.New("unexpected extra roster lookup")
	}
	go func() {
		defer close(workerDone)
		refreshTeamRoster(ctx, requests, load, func(members []string) { snapshots <- members })
	}()
	requests <- struct{}{}
	<-started
	requests <- struct{}{}
	close(resume)
	for _, want := range []string{"before", "after"} {
		if got := <-snapshots; len(got) != 1 || got[0] != want {
			t.Errorf("got roster %v, want %s", got, want)
		}
	}
	cancel()
	<-workerDone
}

func (transport *startupTransport) teamMembersPage(request *http.Request, headers http.Header) (string, error) {
	transport.reads++
	if transport.members == "" {
		return `[{"login":"member"}]`, nil
	}
	if request.URL.Query().Get("page") != "2" {
		headers.Set("Link", `<https://api.github.com/organizations/1/team/2/members?page=2>; rel="next"`)
		return transport.firstPage, nil
	}
	if transport.failMembers.Load() {
		return "", errors.New("second page unavailable")
	}
	return transport.members, nil
}
