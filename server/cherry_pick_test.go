package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-github/v93/github"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/mattermost/mattermost-mattermod/model"
	"github.com/mattermost/mattermost-mattermod/server/mocks"
)

func TestHandleCherryPick(t *testing.T) {
	ctrl := gomock.NewController(t)

	s := Server{
		Config: &Config{
			Org: "some-organization",
		},
		OrgMembers: []string{
			"org-member",
		},
		GithubClient: &GithubClient{},
	}

	pr := &model.PullRequest{
		RepoOwner: "user",
		RepoName:  "repo-name",
		Number:    123,
		Sha:       "some-sha",
		Merged:    NewBool(false),
	}

	ctxInterface := reflect.TypeOf((*context.Context)(nil)).Elem()

	msg := new(string)
	comment := gomock.Cond(func(c github.IssueCommentRequest) bool { return c.Body == *msg })
	is := mocks.NewMockIssuesService(ctrl)
	is.EXPECT().CreateComment(gomock.AssignableToTypeOf(ctxInterface), pr.RepoOwner, pr.RepoName, pr.Number, comment).AnyTimes().Return(nil, nil, nil)
	s.GithubClient.Issues = is

	t.Run("should ignore for non org members", func(t *testing.T) {
		*msg = msgCommenterPermission

		err := s.handleCherryPick(context.Background(), "non-org-member", "/cherry-pick release-5.28", pr)
		require.NoError(t, err)
	})

	t.Run("should ignore not merged PRs", func(t *testing.T) {
		err := s.handleCherryPick(context.Background(), "org-member", "/cherry-pick release-5.28", pr)
		require.NoError(t, err)
	})

	t.Run("should ignore when server is closing", func(t *testing.T) {
		s.cherryPickStopChan = make(chan struct{})
		s.cherryPickRequests = make(chan *cherryPickRequest, 1)
		pr.Merged = NewBool(true)
		close(s.cherryPickStopChan)
		close(s.cherryPickRequests)

		err := s.handleCherryPick(context.Background(), "org-member", "/cherry-pick release-5.28", pr)
		require.EqualError(t, err, "server is closing")
	})

	t.Run("should fail on too many cherry pick tasks", func(t *testing.T) {
		s.cherryPickStopChan = make(chan struct{})
		s.cherryPickRequests = make(chan *cherryPickRequest, 1)
		pr.Merged = NewBool(true)

		*msg = cherryPickScheduledMsg

		err := s.handleCherryPick(context.Background(), "org-member", "/cherry-pick release-5.28", pr)
		require.NoError(t, err)

		*msg = tooManyCherryPickMsg

		err = s.handleCherryPick(context.Background(), "org-member", "/cherry-pick release-5.28", pr)
		require.EqualError(t, err, "too many requests")
	})

	t.Run("should not panic on empty requests", func(t *testing.T) {
		require.NotPanics(t, func() {
			err := s.handleCherryPick(context.Background(), "org-member", "/cherry-pick", pr)
			require.NoError(t, err)
		})
	})
}

func TestHandleCherryPickFailure(t *testing.T) {
	ctxInterface := reflect.TypeOf((*context.Context)(nil)).Elem()
	milestone := 42
	cmdOut := "+++ Conflicts detected:\nUU server/app/app.go\nAborting."

	newJob := func() *cherryPickRequest {
		return &cherryPickRequest{
			pr: &model.PullRequest{
				RepoOwner:      "mattermost",
				RepoName:       "mattermost",
				Number:         123,
				Username:       "author",
				MergeCommitSHA: "merge-sha",
				Ref:            "feature-branch",
			},
			milestone: &milestone,
			version:   " release-11.1 ",
		}
	}

	type webhookCall struct {
		authorization string
		contentType   string
		payload       cherryPickAgentPayload
	}

	newWebhook := func(t *testing.T, status int) (*httptest.Server, *int32, *webhookCall) {
		var calls int32
		call := &webhookCall{}
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			atomic.AddInt32(&calls, 1)
			call.authorization = r.Header.Get("Authorization")
			call.contentType = r.Header.Get("Content-Type")
			assert.NoError(t, json.NewDecoder(r.Body).Decode(&call.payload))
			w.WriteHeader(status)
		}))
		t.Cleanup(server.Close)
		return server, &calls, call
	}

	newServer := func(t *testing.T, webhookURL, token, expectedComment string) *Server {
		ctrl := gomock.NewController(t)
		is := mocks.NewMockIssuesService(ctrl)
		is.EXPECT().CreateComment(gomock.AssignableToTypeOf(ctxInterface), "mattermost", "mattermost", 123, github.IssueCommentRequest{Body: expectedComment}).Return(nil, nil, nil)
		return &Server{
			Config: &Config{
				CherryPickAgentWebhookURL:   webhookURL,
				CherryPickAgentWebhookToken: token,
			},
			GithubClient: &GithubClient{Issues: is},
		}
	}

	errorComment := fmt.Sprintf(cherryPickFailedMsg, cmdOut)

	t.Run("hands off to the agent and posts a short comment", func(t *testing.T) {
		webhook, calls, call := newWebhook(t, http.StatusOK)
		s := newServer(t, webhook.URL, "secret-token", fmt.Sprintf(cherryPickHandedOffMsg, "release-11.1"))

		s.handleCherryPickFailure(newJob(), cmdOut)

		require.EqualValues(t, 1, atomic.LoadInt32(calls))
		assert.Equal(t, "Bearer secret-token", call.authorization)
		assert.Equal(t, "application/json", call.contentType)
		assert.Equal(t, cherryPickAgentPayload{
			Repository:      "mattermost/mattermost",
			PRNumber:        123,
			PRURL:           "https://github.com/mattermost/mattermost/pull/123",
			MergeCommitSHA:  "merge-sha",
			SourceRef:       "feature-branch",
			TargetBranch:    "release-11.1",
			MilestoneNumber: &milestone,
			OriginalAuthor:  "author",
			FailureOutput:   cmdOut,
		}, call.payload)
	})

	t.Run("omits the milestone for /cherry-pick requests", func(t *testing.T) {
		webhook, _, call := newWebhook(t, http.StatusOK)
		s := newServer(t, webhook.URL, "secret-token", fmt.Sprintf(cherryPickHandedOffMsg, "release-11.1"))
		job := newJob()
		job.milestone = nil

		s.handleCherryPickFailure(job, cmdOut)

		assert.Nil(t, call.payload.MilestoneNumber)
	})

	t.Run("posts the error when the webhook fails", func(t *testing.T) {
		webhook, calls, _ := newWebhook(t, http.StatusInternalServerError)
		s := newServer(t, webhook.URL, "secret-token", errorComment)

		s.handleCherryPickFailure(newJob(), cmdOut)

		require.EqualValues(t, 1, atomic.LoadInt32(calls))
	})

	t.Run("posts the error when the webhook is not configured", func(t *testing.T) {
		webhook, calls, _ := newWebhook(t, http.StatusOK)

		for name, cfg := range map[string][2]string{
			"no URL":   {"", "secret-token"},
			"no token": {webhook.URL, ""},
		} {
			t.Run(name, func(t *testing.T) {
				s := newServer(t, cfg[0], cfg[1], errorComment)
				s.handleCherryPickFailure(newJob(), cmdOut)
			})
		}

		require.EqualValues(t, 0, atomic.LoadInt32(calls))
	})

	t.Run("posts the error without calling the webhook when the script did not run", func(t *testing.T) {
		webhook, calls, _ := newWebhook(t, http.StatusOK)
		s := newServer(t, webhook.URL, "secret-token", fmt.Sprintf(cherryPickFailedMsg, ""))

		s.handleCherryPickFailure(newJob(), "")

		require.EqualValues(t, 0, atomic.LoadInt32(calls))
	})

	t.Run("sends only the tail of long output", func(t *testing.T) {
		webhook, _, call := newWebhook(t, http.StatusOK)
		s := newServer(t, webhook.URL, "secret-token", fmt.Sprintf(cherryPickHandedOffMsg, "release-11.1"))
		longOut := strings.Repeat("a", cherryPickAgentMaxOutputBytes) + cmdOut

		s.handleCherryPickFailure(newJob(), longOut)

		require.Len(t, call.payload.FailureOutput, cherryPickAgentMaxOutputBytes)
		assert.True(t, strings.HasSuffix(call.payload.FailureOutput, cmdOut))
	})
}

func TestDoCherryPickPassesSourceBranch(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	tempDir := t.TempDir()
	repoName := "repo-name"
	repoFolder := filepath.Join(tempDir, "repos")
	repoDir := filepath.Join(repoFolder, repoName)
	require.NoError(t, os.MkdirAll(repoDir, 0755))
	// A checkout cloned over SSH from the old fork, which doCherryPick must convert.
	for _, args := range [][]string{
		{"init", "-q"},
		{"remote", "add", "origin", "git@github.com:mattermost-build/repo-name.git"},
		{"remote", "add", "upstream", "git@github.com:mattermost/repo-name.git"},
	} {
		out, err := exec.Command("git", append([]string{"-C", repoDir}, args...)...).CombinedOutput()
		require.NoError(t, err, string(out))
	}
	scriptsFolder := filepath.Join(tempDir, "scripts")
	require.NoError(t, os.MkdirAll(scriptsFolder, 0755))

	argsFile := filepath.Join(tempDir, "args")
	tokenFile := filepath.Join(tempDir, "token")
	envFile := filepath.Join(tempDir, "env")
	t.Setenv("MATTERMOD_TEST_SECRET", "must-not-leak")
	script := fmt.Sprintf(`#!/usr/bin/env bash
printf "%%s\n" "$@" > %q
printf "%%s" "$MATTERMOD_GIT_TOKEN" > %q
env > %q
echo "cherry-pick-branch: automated-cherry-pick-of-feature-shared-branch-release-5.28"
`, argsFile, tokenFile, envFile)
	// #nosec G306 -- the test script must be executable because doCherryPick runs it directly.
	require.NoError(t, os.WriteFile(filepath.Join(scriptsFolder, "cherry-pick.sh"), []byte(script), 0755))

	s := Server{
		Config: &Config{
			Org:           "mattermost",
			RepoFolder:    repoFolder,
			ScriptsFolder: scriptsFolder,
		},
		OrgMembers: []string{
			"org-member",
		},
		GithubClient: &GithubClient{},
		githubApps:   newTestGithubAppsMintingTokens(t, "mattermost", "mattermod[bot]"),
	}
	revoked := recordRevokedTokens()

	pr := &model.PullRequest{
		RepoOwner:      "mattermost",
		RepoName:       repoName,
		Number:         123,
		Username:       "org-member",
		MergeCommitSHA: "merge-sha",
		Ref:            "feature/shared-branch",
	}

	ctxInterface := reflect.TypeOf((*context.Context)(nil)).Elem()
	is := mocks.NewMockIssuesService(ctrl)
	is.EXPECT().AddLabelsToIssue(gomock.AssignableToTypeOf(ctxInterface), pr.RepoOwner, pr.RepoName, 456, []string{"AutomatedCherryPick", "Changelog/Not Needed", "Docs/Not Needed"}).Return(nil, nil, nil)
	is.EXPECT().AddLabelsToIssue(gomock.AssignableToTypeOf(ctxInterface), pr.RepoOwner, pr.RepoName, pr.Number, []string{"CherryPick/Done"}).Return(nil, nil, nil)
	is.EXPECT().RemoveLabelForIssue(gomock.AssignableToTypeOf(ctxInterface), pr.RepoOwner, pr.RepoName, pr.Number, "CherryPick/Approved").Return(nil, nil)
	is.EXPECT().AddAssignees(gomock.AssignableToTypeOf(ctxInterface), pr.RepoOwner, pr.RepoName, 456, []string{"org-member"}).Return(nil, nil, nil)
	s.GithubClient.Issues = is

	prs := mocks.NewMockPullRequestsService(ctrl)
	prs.EXPECT().Create(gomock.AssignableToTypeOf(ctxInterface), "mattermost", pr.RepoName, github.CreatePullRequest{
		Title: new("Automated cherry pick of #123"),
		Head:  "automated-cherry-pick-of-feature-shared-branch-release-5.28",
		Base:  "release-5.28",
		Body:  new("Cherry pick of #123 on release-5.28.\n\n/cc @org-member\n\n```release-note\nNONE\n```\n"),
	}).Return(&github.PullRequest{Number: new(456)}, nil, nil)
	prs.EXPECT().RequestReviewers(gomock.AssignableToTypeOf(ctxInterface), pr.RepoOwner, pr.RepoName, 456, github.ReviewersRequest{Reviewers: []string{"org-member"}}).Return(nil, nil, nil)
	s.GithubClient.PullRequests = prs

	cmdOutput, err := s.doCherryPick(context.Background(), "release-5.28", nil, pr)
	require.NoError(t, err)
	require.Empty(t, cmdOutput)

	args, err := os.ReadFile(argsFile)
	require.NoError(t, err)
	assert.Equal(t, "upstream/release-5.28\n123\nmerge-sha\nfeature/shared-branch\n", string(args))

	token, err := os.ReadFile(tokenFile)
	require.NoError(t, err)
	assert.Equal(t, "test-token-repo-name", string(token))
	assert.Equal(t, []string{"Bearer test-token-repo-name"}, *revoked)

	env, err := os.ReadFile(envFile)
	require.NoError(t, err)
	assert.NotContains(t, string(env), "MATTERMOD_TEST_SECRET", "the script only gets the git environment")
	assert.Contains(t, string(env), "GIT_CONFIG_GLOBAL=/dev/null\n")

	for key, want := range map[string]string{
		"remote.origin.url":   "https://github.com/mattermost/repo-name.git",
		"remote.upstream.url": "https://github.com/mattermost/repo-name.git",
		"user.name":           "mattermod[bot]",
		"user.email":          "1+mattermod[bot]@users.noreply.github.com",
	} {
		out, err := exec.Command("git", "-C", repoDir, "config", "--local", key).Output()
		require.NoError(t, err, key)
		assert.Equal(t, want, strings.TrimSpace(string(out)), key)
	}
}

func TestDoCherryPickFailsWithoutReportedBranch(t *testing.T) {
	tempDir := t.TempDir()
	// A secondary owner's checkout lives under the owner, apart from Config.Org's repo-name.
	repoDir := filepath.Join(tempDir, "repos", "mattermosttest", "repo-name")
	require.NoError(t, os.MkdirAll(repoDir, 0755))
	out, err := exec.Command("git", "-C", repoDir, "init", "-q").CombinedOutput()
	require.NoError(t, err, string(out))
	out, err = exec.Command("git", "-C", repoDir, "remote", "add", "origin", "https://github.com/mattermosttest/repo-name.git").CombinedOutput()
	require.NoError(t, err, string(out))

	scriptsFolder := filepath.Join(tempDir, "scripts")
	require.NoError(t, os.MkdirAll(scriptsFolder, 0755))
	// #nosec G306 -- the test script must be executable because doCherryPick runs it directly.
	require.NoError(t, os.WriteFile(filepath.Join(scriptsFolder, "cherry-pick.sh"), []byte("#!/usr/bin/env bash\necho pushed\n"), 0755))

	s := Server{
		Config:       &Config{Org: "mattermost", RepoFolder: filepath.Join(tempDir, "repos"), ScriptsFolder: scriptsFolder},
		GithubClient: &GithubClient{},
		githubApps:   newTestGithubAppsMintingTokens(t, "mattermosttest", "mattermod[bot]"),
	}
	revoked := recordRevokedTokens()
	pr := &model.PullRequest{RepoOwner: "mattermosttest", RepoName: "repo-name", Number: 123, MergeCommitSHA: "merge-sha", Ref: "branch"}

	cmdOutput, err := s.doCherryPick(context.Background(), "release-5.28", nil, pr)
	require.ErrorContains(t, err, "did not report the pushed branch")
	assert.Equal(t, "pushed\n\n"+cherryPickPRFailedMsg, cmdOutput)
	assert.Equal(t, []string{"Bearer test-token-repo-name"}, *revoked, "a failed run revokes its token too")

	out, err = exec.Command("git", "-C", repoDir, "config", "--get", "remote.upstream.url").Output()
	require.NoError(t, err)
	assert.Equal(t, "https://github.com/mattermosttest/repo-name.git\n", string(out))
}

func TestDoCherryPickRemovesCheckoutAfterTimeout(t *testing.T) {
	tempDir := t.TempDir()
	repoDir := filepath.Join(tempDir, "repos", "repo-name")
	require.NoError(t, os.MkdirAll(repoDir, 0755))
	out, err := exec.Command("git", "-C", repoDir, "init", "-q").CombinedOutput()
	require.NoError(t, err, string(out))
	out, err = exec.Command("git", "-C", repoDir, "remote", "add", "origin", "https://github.com/mattermost/repo-name.git").CombinedOutput()
	require.NoError(t, err, string(out))

	scriptsFolder := filepath.Join(tempDir, "scripts")
	require.NoError(t, os.MkdirAll(scriptsFolder, 0755))
	// #nosec G306 -- the test script must be executable because doCherryPick runs it directly.
	require.NoError(t, os.WriteFile(filepath.Join(scriptsFolder, "cherry-pick.sh"), []byte("#!/usr/bin/env bash\nsleep 30\n"), 0755))

	s := Server{
		Config:     &Config{Org: "mattermost", RepoFolder: filepath.Join(tempDir, "repos"), ScriptsFolder: scriptsFolder},
		githubApps: newTestGithubAppsMintingTokens(t, "mattermost", "mattermod[bot]"),
	}
	revoked := recordRevokedTokens()
	pr := &model.PullRequest{RepoOwner: "mattermost", RepoName: "repo-name", Number: 123, MergeCommitSHA: "merge-sha", Ref: "branch"}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	start := time.Now()
	_, err = s.doCherryPick(ctx, "release-5.28", nil, pr)
	require.Error(t, err)
	assert.Less(t, time.Since(start), 10*time.Second, "the script is stopped at the deadline")
	assert.NoDirExists(t, repoDir)
	assert.Equal(t, []string{"Bearer test-token-repo-name"}, *revoked)
}

func TestCleanUpCanceledScriptBeforeStart(t *testing.T) {
	repoDir := filepath.Join(t.TempDir(), "repo-name")
	require.NoError(t, os.MkdirAll(repoDir, 0755))

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	cmd := exec.CommandContext(ctx, "true")
	stopProcessGroupOnCancel(cmd)
	_, err := cmd.CombinedOutput()
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, cmd.Process)

	assert.NotPanics(t, func() { cleanUpCanceledScript(cmd, repoDir) })
	assert.NoDirExists(t, repoDir)
}

func TestGetAssigneeForAppAuthoredPR(t *testing.T) {
	ctrl := gomock.NewController(t)
	pr := &model.PullRequest{RepoOwner: "mattermost", RepoName: "repo", Number: 1, Username: "mattermod[bot]"}
	prs := mocks.NewMockPullRequestsService(ctrl)
	prs.EXPECT().ListReviews(gomock.Any(), pr.RepoOwner, pr.RepoName, pr.Number, nil).
		Return([]*github.PullRequestReview{{User: &github.User{Login: new("reviewer")}}}, nil, nil)
	s := &Server{
		GithubClient: &GithubClient{PullRequests: prs},
		githubApps:   newTestGithubAppsMintingTokens(t, "mattermost", "mattermod[bot]"),
	}

	assert.Equal(t, "reviewer", s.getAssignee(context.Background(), 2, pr))
}

func TestDoCherryPickRejectsInvalidTarget(t *testing.T) {
	s := Server{Config: &Config{Org: "mattermost", RepoFolder: t.TempDir(), ScriptsFolder: t.TempDir()}}
	pr := &model.PullRequest{RepoOwner: "mattermost", RepoName: "repo-name", Number: 123, MergeCommitSHA: "merge-sha"}

	for _, version := range []string{"--upload-pack=touch /tmp/x", "release-5.28..master", "", "release 5.28"} {
		_, err := s.doCherryPick(context.Background(), version, nil, pr)
		require.ErrorContains(t, err, "invalid cherry pick target branch", version)
	}
}

func TestGitEnv(t *testing.T) {
	git := func(t *testing.T, env []string, stdin string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Env = env
		cmd.Stdin = strings.NewReader(stdin)
		out, err := cmd.Output()
		require.NoError(t, err)
		return string(out)
	}

	t.Run("sends the token to github.com", func(t *testing.T) {
		out := git(t, gitEnv("secret-token"), "protocol=https\nhost=github.com\n\n", "credential", "fill")
		assert.Contains(t, out, "username=x-access-token\n")
		assert.Contains(t, out, "password=secret-token\n")
	})

	t.Run("sends no token to another host", func(t *testing.T) {
		cmd := exec.Command("git", "credential", "fill")
		cmd.Env = gitEnv("secret-token")
		cmd.Stdin = strings.NewReader("protocol=https\nhost=example.com\n\n")
		out, _ := cmd.Output()
		assert.NotContains(t, string(out), "secret-token")
	})

	t.Run("runs no hooks and speaks only https", func(t *testing.T) {
		env := gitEnv("")
		assert.Equal(t, "/dev/null\n", git(t, env, "", "config", "--get", "core.hooksPath"))
		assert.Equal(t, "never\n", git(t, env, "", "config", "--get", "protocol.allow"))
		assert.Equal(t, "always\n", git(t, env, "", "config", "--get", "protocol.https.allow"))
	})
}

func TestCherryPickScriptNamesBranchFromSourceAndTarget(t *testing.T) {
	tempDir := t.TempDir()
	binDir := filepath.Join(tempDir, "bin")
	require.NoError(t, os.MkdirAll(binDir, 0700))
	repoRoot := filepath.Join(tempDir, "repo")
	require.NoError(t, os.MkdirAll(repoRoot, 0700))

	pushArgsFile := filepath.Join(tempDir, "push-args")
	t.Setenv("FAKE_REPO_ROOT", repoRoot)
	t.Setenv("GIT_PUSH_ARGS_FILE", pushArgsFile)
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	fakeGit := `#!/usr/bin/env bash
set -e

case "$1" in
  rev-parse)
    echo "$FAKE_REPO_ROOT"
    ;;
  symbolic-ref)
    echo "master"
    ;;
  remote)
    if [[ "$2" == "get-url" ]]; then
      echo "git@github.com:mattermost/repo-name.git"
    fi
    ;;
  log)
    echo "merge-sha"
    ;;
  push)
    printf "%s\n" "$@" > "$GIT_PUSH_ARGS_FILE"
    ;;
esac
`
	writeExecutableTestFile(t, filepath.Join(binDir, "git"), fakeGit)

	cmd := exec.Command(
		"bash",
		filepath.Join("..", "hack", "cherry-pick.sh"),
		"upstream/release-11.7",
		"123",
		"merge-sha",
		"my-branch",
	)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, string(out))
	assert.Contains(t, string(out), "\ncherry-pick-branch: automated-cherry-pick-of-my-branch-release-11.7\n")

	pushArgs, err := os.ReadFile(pushArgsFile)
	require.NoError(t, err)

	args := strings.Split(strings.TrimSpace(string(pushArgs)), "\n")
	require.Len(t, args, 3)
	branchParts := strings.SplitN(args[2], ":", 2)
	require.Len(t, branchParts, 2)
	assert.True(t, strings.HasPrefix(branchParts[0], "automated-cherry-pick-of-my-branch-release-11.7-"))
	assert.Equal(t, "automated-cherry-pick-of-my-branch-release-11.7", branchParts[1])
}

func TestCherryPickScriptRejectsEmptySourceBranch(t *testing.T) {
	tempDir := t.TempDir()
	binDir := filepath.Join(tempDir, "bin")
	require.NoError(t, os.MkdirAll(binDir, 0700))
	repoRoot := filepath.Join(tempDir, "repo")
	require.NoError(t, os.MkdirAll(repoRoot, 0700))

	t.Setenv("FAKE_REPO_ROOT", repoRoot)
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	fakeGit := `#!/usr/bin/env bash
set -e

case "$1" in
  rev-parse)
    echo "$FAKE_REPO_ROOT"
    ;;
  symbolic-ref)
    echo "master"
    ;;
esac
`
	writeExecutableTestFile(t, filepath.Join(binDir, "git"), fakeGit)

	cmd := exec.Command(
		"bash",
		filepath.Join("..", "hack", "cherry-pick.sh"),
		"upstream/release-11.7",
		"123",
		"merge-sha",
		"",
	)
	out, err := cmd.CombinedOutput()
	require.Error(t, err)
	assert.Contains(t, string(out), "error: source branch (argument 4) must not be empty")
}

func writeExecutableTestFile(t *testing.T, path string, content string) {
	t.Helper()

	require.NoError(t, os.WriteFile(path, []byte(content), 0600))
	// #nosec G302 -- these test command shims must be executable to appear in PATH.
	require.NoError(t, os.Chmod(path, 0700))
}

func TestGetMilestone(t *testing.T) {
	title := "v5.20.0"
	milestone := getMilestone(title)
	assert.Equal(t, "release-5.20", milestone)

	title = "v5.1.0"
	milestone = getMilestone(title)
	assert.Equal(t, "release-5.1", milestone)
}

func TestGetCommand(t *testing.T) {
	raw := "PR looks good to go. /cherry-pick release-5.28"
	command := getCommand(raw)
	assert.Equal(t, "/cherry-pick release-5.28", command)

	command = getCommand(command)
	assert.Equal(t, "/cherry-pick release-5.28", command)
}

func TestGetAssigneeForNonOrgMember(t *testing.T) {
	pr := &model.PullRequest{RepoOwner: "owner", RepoName: "repo", Number: 1, Username: "contributor"}

	for name, tc := range map[string]struct {
		reviews  []*github.PullRequestReview
		expected string
	}{
		"no reviews":          {reviews: []*github.PullRequestReview{}, expected: ""},
		"one review":          {reviews: []*github.PullRequestReview{{User: &github.User{Login: new("reviewer")}}}, expected: "reviewer"},
		"review without user": {reviews: []*github.PullRequestReview{{}}, expected: ""},
		"skips review without user": {
			reviews:  []*github.PullRequestReview{{}, {User: &github.User{Login: new("reviewer")}}, {}},
			expected: "reviewer",
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			prs := mocks.NewMockPullRequestsService(ctrl)
			prs.EXPECT().ListReviews(gomock.Any(), pr.RepoOwner, pr.RepoName, pr.Number, nil).Return(tc.reviews, nil, nil)
			s := &Server{GithubClient: &GithubClient{PullRequests: prs}}

			assert.Equal(t, tc.expected, s.getAssignee(context.Background(), 2, pr))
		})
	}
}
