// Copyright (c) 2017-present Mattermost, Inc. All Rights Reserved.
// See License.txt for license information.

package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime/debug"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/mattermost/mattermost/server/public/shared/mlog"

	"github.com/mattermost/mattermost-mattermod/model"

	"github.com/google/go-github/v93/github"
)

const (
	cherryPickScheduledMsg = "Cherry pick is scheduled."
	tooManyCherryPickMsg   = "There are too many cherry picking requests. Please do this manually or try again later."
	cherryPickFailedMsg    = "Error trying doing the automated Cherry picking. Please do this manually\n\n```\n%s\n```\n"
	cherryPickHandedOffMsg = "Automated cherry pick to %s failed; handed off to an agent to complete it."
	cherryPickPRFailedMsg  = "The cherry pick branch was pushed, but the pull request could not be created."
	milestoneCloud         = "cloud"

	cherryPickAgentTimeout        = 30 * time.Second
	cherryPickAgentMaxOutputBytes = 16 * 1024
)

var errCherryPickAgentNotConfigured = errors.New("cherry pick agent webhook is not configured")

type cherryPickRequest struct {
	pr        *model.PullRequest
	milestone *int
	version   string
}

type cherryPickAgentPayload struct {
	Repository      string `json:"repository"`
	PRNumber        int    `json:"pr_number"`
	PRURL           string `json:"pr_url"`
	MergeCommitSHA  string `json:"merge_commit_sha"`
	SourceRef       string `json:"source_ref"`
	TargetBranch    string `json:"target_branch"`
	MilestoneNumber *int   `json:"milestone_number"` // nil when triggered by /cherry-pick
	OriginalAuthor  string `json:"original_author"`
	FailureOutput   string `json:"failure_output"`
}

func (s *Server) listenCherryPickRequests() {
	defer func() {
		close(s.cherryPickStoppedChan)
	}()

	for job := range s.cherryPickRequests {
		func() {
			ctx, cancel := context.WithTimeout(context.Background(), defaultRequestTimeout*10*time.Second)
			defer cancel()
			defer func() {
				if x := recover(); x != nil {
					mlog.Error("recovered from a panic while cherry picking",
						mlog.Int("PR", job.pr.Number),
						mlog.String("Repo", job.pr.RepoName),
						mlog.Any("error", x),
						mlog.String("stack", string(debug.Stack())))
				}
			}()
			pr := job.pr
			cmdOut, err := s.doCherryPick(ctx, strings.TrimSpace(job.version), job.milestone, pr)
			if err != nil {
				mlog.Error("Error while cherry picking", mlog.Err(err))
				s.handleCherryPickFailure(job, cmdOut)
			}
		}()
	}
}

// handleCherryPickFailure hands a failed cherry-pick.sh run off to the agent webhook,
// falling back to posting the script output on the PR.
func (s *Server) handleCherryPickFailure(job *cherryPickRequest, cmdOut string) {
	// The job's context may already be used up by a long script run. The budget covers the
	// webhook call plus a full request timeout for the fallback comment.
	ctx, cancel := context.WithTimeout(context.Background(), defaultRequestTimeout*time.Second+cherryPickAgentTimeout)
	defer cancel()

	pr := job.pr
	msg := fmt.Sprintf(cherryPickFailedMsg, cmdOut)
	// An empty cmdOut means cherry-pick.sh never ran (setup or clone error), which an agent can't fix.
	if cmdOut != "" {
		err := s.dispatchCherryPickToAgent(ctx, job, cmdOut)
		if err == nil {
			msg = fmt.Sprintf(cherryPickHandedOffMsg, strings.TrimSpace(job.version))
		} else if !errors.Is(err, errCherryPickAgentNotConfigured) {
			mlog.Warn("Failed to hand off cherry pick to agent, posting the error instead",
				mlog.Err(err),
				mlog.String("repo", pr.RepoName),
				mlog.Int("PR", pr.Number),
			)
		}
	}

	if err := s.sendGitHubComment(ctx, pr.RepoOwner, pr.RepoName, pr.Number, msg); err != nil {
		mlog.Warn("Error while commenting", mlog.Err(err))
	}
}

func (s *Server) dispatchCherryPickToAgent(ctx context.Context, job *cherryPickRequest, cmdOut string) error {
	if s.Config.CherryPickAgentWebhookURL == "" || s.Config.CherryPickAgentWebhookToken == "" {
		return errCherryPickAgentNotConfigured
	}

	pr := job.pr
	payload := cherryPickAgentPayload{
		Repository:      pr.RepoOwner + "/" + pr.RepoName,
		PRNumber:        pr.Number,
		PRURL:           fmt.Sprintf("https://github.com/%s/%s/pull/%d", pr.RepoOwner, pr.RepoName, pr.Number),
		MergeCommitSHA:  pr.MergeCommitSHA,
		SourceRef:       pr.Ref,
		TargetBranch:    strings.TrimSpace(job.version),
		MilestoneNumber: job.milestone,
		OriginalAuthor:  pr.Username,
		FailureOutput:   trimCherryPickOutput(cmdOut),
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("failed to marshal cherry pick agent payload: %w", err)
	}

	ctx, cancel := context.WithTimeout(ctx, cherryPickAgentTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.Config.CherryPickAgentWebhookURL, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("failed to create cherry pick agent request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+s.Config.CherryPickAgentWebhookToken)
	req.Header.Set("Content-Type", "application/json")

	r, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("failed to call cherry pick agent webhook: %w", err)
	}
	closeBody(r)

	if r.StatusCode < http.StatusOK || r.StatusCode >= http.StatusMultipleChoices {
		return fmt.Errorf("cherry pick agent webhook returned status %d", r.StatusCode)
	}
	return nil
}

// trimCherryPickOutput keeps the tail of the script output, where the failure is reported.
func trimCherryPickOutput(out string) string {
	if len(out) <= cherryPickAgentMaxOutputBytes {
		return out
	}
	return out[len(out)-cherryPickAgentMaxOutputBytes:]
}

func (s *Server) finishCherryPickRequests() {
	close(s.cherryPickStopChan)
	close(s.cherryPickRequests)
	select {
	case <-time.After(5 * time.Second):
		ctx, cancel := context.WithTimeout(context.Background(), defaultRequestTimeout*time.Second)
		defer cancel()
		// While consuming requests here, listenCherryPickRequests routine will continue
		// to listen as well. We're just trying to cancel requests as much as we can.
		msg := "Cherry picking is canceled due to server shutdown."
		for job := range s.cherryPickRequests {
			if err := s.sendGitHubComment(ctx, job.pr.RepoOwner, job.pr.RepoName, job.pr.Number, msg); err != nil {
				mlog.Warn("Error while commenting", mlog.Err(err))
			}
		}
	case <-s.cherryPickStoppedChan:
	}
}

func (s *Server) handleCherryPick(ctx context.Context, commenter, body string, pr *model.PullRequest) error {
	var msg string
	defer func() {
		if msg != "" {
			if err := s.sendGitHubComment(ctx, pr.RepoOwner, pr.RepoName, pr.Number, msg); err != nil {
				mlog.Warn("Error while commenting", mlog.Err(err))
			}
		}
	}()

	if !s.IsOrgMember(commenter) || s.IsInBotBlockList(commenter) {
		msg = msgCommenterPermission
		return nil
	}
	command := getCommand(body)
	args := strings.Split(command, " ")
	mlog.Info("Args", mlog.String("Args", body))
	if !pr.GetMerged() {
		return nil
	}

	if len(args) < 2 {
		return nil
	}

	select {
	case <-s.cherryPickStopChan:
		return errors.New("server is closing")
	default:
	}

	select {
	case s.cherryPickRequests <- &cherryPickRequest{
		pr:      pr,
		version: strings.TrimSpace(args[1]),
	}:
		msg = cherryPickScheduledMsg
	default:
		msg = tooManyCherryPickMsg
		return errors.New("too many requests")
	}

	return nil
}

func getCommand(command string) string {
	index := strings.Index(command, "/cherry-pick")
	return command[index:]
}

func (s *Server) checkIfNeedCherryPick(pr *model.PullRequest) {
	// We create a new context here instead of using the parent one because this is being called from a goroutine.
	// Ideally, the entire request needs to be handled asynchronously.
	// See: https://github.com/mattermost/mattermost-mattermod/pull/166.
	ctx, cancel := context.WithTimeout(context.Background(), defaultRequestTimeout*time.Second)
	defer cancel()

	if !pr.GetMerged() {
		mlog.Info("PR not merged, not cherry picking", mlog.Int("PR Number", pr.Number), mlog.String("Repo", pr.RepoName))
		return
	}

	if pr.GetMilestoneNumber() == 0 || pr.GetMilestoneTitle() == "" {
		mlog.Info("PR milestone number not available", mlog.Int("PR Number", pr.Number), mlog.String("Repo", pr.RepoName))
		return
	}

	labels, _, err := s.GithubClient.Issues.ListLabelsByIssue(ctx, pr.RepoOwner, pr.RepoName, pr.Number, nil)
	if err != nil {
		mlog.Error("Error listing the labels for PR", mlog.Err(err))
		return
	}
	prLabels := labelsToStringArray(labels)
	for _, prLabel := range prLabels {
		if prLabel == "CherryPick/Approved" {
			milestoneNumber := int(pr.GetMilestoneNumber())
			milestone := getMilestone(pr.GetMilestoneTitle())

			select {
			case <-s.cherryPickStopChan:
				return
			default:
			}

			var msg string
			select {
			case s.cherryPickRequests <- &cherryPickRequest{
				pr:        pr,
				version:   strings.TrimSpace(milestone),
				milestone: &milestoneNumber,
			}:
				msg = cherryPickScheduledMsg
			default:
				msg = tooManyCherryPickMsg
			}
			if err := s.sendGitHubComment(ctx, pr.RepoOwner, pr.RepoName, pr.Number, msg); err != nil {
				mlog.Warn("Error while commenting", mlog.Err(err))
			}
		}
	}
}

func getMilestone(title string) string {
	milestone := strings.TrimSpace(title)
	milestone = strings.Trim(milestone, "v")
	milestone = strings.TrimSuffix(milestone, ".0")
	if title != milestoneCloud {
		milestone = fmt.Sprintf("release-%s", milestone)
	}
	return milestone
}

func (s *Server) doCherryPick(ctx context.Context, version string, milestoneNumber *int, pr *model.PullRequest) (cmdOutput string, err error) {
	if pr.MergeCommitSHA == "" {
		return "", fmt.Errorf("can't get merge commit SHA for PR: %d", pr.Number)
	}

	if s.Config.RepoFolder == "" {
		return "", errors.New("path to folder containing local checkout of repositories is not set in the config")
	}
	if s.Config.ScriptsFolder == "" {
		return "", errors.New("path to folder containing the cherry-pick.sh script is not set in the config")
	}
	if !cherryPickTargetRegex.MatchString(version) || strings.Contains(version, "..") {
		return "", fmt.Errorf("invalid cherry pick target branch %q", version)
	}
	owner := pr.RepoOwner
	app, err := s.githubApps.installation(owner)
	if err != nil {
		return "", err
	}
	reposRoot, err := filepath.Abs(s.Config.RepoFolder)
	if err != nil {
		return "", fmt.Errorf("failed to resolve the repository folder: %w", err)
	}
	repoFolder := filepath.Join(reposRoot, pr.RepoName)
	if !strings.EqualFold(owner, s.Config.Org) {
		repoFolder = filepath.Join(reposRoot, owner, pr.RepoName)
	}
	token, err := app.repoToken(ctx, pr.RepoName)
	if err != nil {
		return "", err
	}
	defer app.revokeToken(token)
	authEnv := gitEnv(token)
	localEnv := gitEnv("")
	repoURL := fmt.Sprintf("https://github.com/%s/%s.git", owner, pr.RepoName)

	if _, err = os.Stat(repoFolder); os.IsNotExist(err) {
		if err = runCommand(exec.CommandContext(ctx, "git", "clone", repoURL, repoFolder), reposRoot, authEnv); err != nil {
			removeCheckout(repoFolder)
			return "", fmt.Errorf("error while cloning repo %s/%s: %w", owner, pr.RepoName, err)
		}
	}
	if err = configureRepo(ctx, repoFolder, repoURL, app, s.Config.GitConfigMergeRenameLimit, localEnv); err != nil {
		return "", fmt.Errorf("error while configuring repo %s/%s: %w", owner, pr.RepoName, err)
	}

	cherryPickScript := filepath.Join(s.Config.ScriptsFolder, "cherry-pick.sh")
	releaseBranch := fmt.Sprintf("upstream/%s", version)
	cmd := exec.CommandContext(ctx, cherryPickScript, releaseBranch, strconv.Itoa(pr.Number), pr.MergeCommitSHA, pr.Ref)
	cmd.Dir = repoFolder
	cmd.Env = authEnv
	stopProcessGroupOnCancel(cmd)
	out, err := cmd.CombinedOutput()
	if err != nil {
		mlog.Error("cmd.Run() failed",
			mlog.Err(err),
			mlog.String("cmdOut", string(out)),
			mlog.String("repo", pr.RepoName),
			mlog.Int("PR", pr.Number),
		)
		if ctx.Err() != nil {
			cleanUpCanceledScript(cmd, repoFolder)
		} else if err2 := returnToMaster(repoFolder, localEnv); err2 != nil {
			mlog.Error("Failed to return to master", mlog.Err(err2))
		}
		return string(out), err
	}

	newPRNumber, err := s.createCherryPickPR(ctx, owner, pr, version, string(out))
	if err != nil {
		if err2 := returnToMaster(repoFolder, localEnv); err2 != nil {
			mlog.Error("Failed to return to master", mlog.Err(err2))
		}
		return string(out) + "\n" + cherryPickPRFailedMsg, err
	}
	assignee := s.getAssignee(ctx, newPRNumber, pr)

	if milestoneNumber != nil {
		s.addMilestone(ctx, newPRNumber, pr, milestoneNumber)
	}
	s.updateCherryPickLabels(ctx, newPRNumber, pr)
	if assignee != "" {
		s.addReviewers(ctx, newPRNumber, pr, []string{assignee})
		s.addAssignee(ctx, newPRNumber, pr, []string{assignee})
	}
	if err = returnToMaster(repoFolder, localEnv); err != nil {
		mlog.Error("Failed to return to master", mlog.Err(err))
	}
	return "", nil
}

var (
	cherryPickBranchRegex = regexp.MustCompile(`(?m)^cherry-pick-branch: (\S+)$`)
	// A branch name that cannot be read as a git option or a revision range.
	cherryPickTargetRegex = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]*$`)
)

func (s *Server) createCherryPickPR(ctx context.Context, owner string, pr *model.PullRequest, version, scriptOut string) (int, error) {
	match := cherryPickBranchRegex.FindStringSubmatch(scriptOut)
	if match == nil {
		return 0, errors.New("cherry-pick.sh did not report the pushed branch")
	}

	title := fmt.Sprintf("Automated cherry pick of #%d", pr.Number)
	body := fmt.Sprintf("Cherry pick of #%d on %s.\n\n/cc @%s\n\n```release-note\nNONE\n```\n", pr.Number, version, pr.Username)
	newPR, _, err := s.GithubClient.PullRequests.Create(ctx, owner, pr.RepoName, github.CreatePullRequest{
		Title: &title,
		Head:  match[1],
		Base:  version,
		Body:  &body,
	})
	if err != nil {
		return 0, fmt.Errorf("failed to create the cherry pick PR: %w", err)
	}
	return newPR.GetNumber(), nil
}

func (s *Server) getAssignee(ctx context.Context, newPRNumber int, pr *model.PullRequest) string {
	var assignee string
	if s.IsOrgMember(pr.Username) && !s.githubApps.isBot(pr.Username) {
		// He/She can review the PR herself/himself
		assignee = pr.Username
	} else {
		// We have to get a random reviewer from the original PR
		// Get the reviewers from the cherry pick PR
		mlog.Debug("not org member", mlog.String("user", pr.Username))
		reviewersFromPR, _, err := s.GithubClient.PullRequests.ListReviews(ctx, pr.RepoOwner, pr.RepoName, pr.Number, nil)
		if err != nil {
			mlog.Error("Error getting the reviewers from the original PR", mlog.Err(err), mlog.Int("PR", pr.Number), mlog.String("Repo", pr.RepoName))
			return ""
		}

		var reviewers []string
		for _, review := range reviewersFromPR {
			if login := review.GetUser().GetLogin(); login != "" {
				reviewers = append(reviewers, login)
			}
		}
		if len(reviewers) == 0 {
			mlog.Info("There are no reviewers on the original PR to pick from", mlog.Int("PR", pr.Number), mlog.String("Repo", pr.RepoName))
			return ""
		}

		assignee = reviewers[rand.Intn(len(reviewers))] // nolint
	}

	return assignee
}

func (s *Server) updateCherryPickLabels(ctx context.Context, newPRNumber int, pr *model.PullRequest) {
	// Add the AutomatedCherryPick/Done in the new pr
	labelsNewPR := []string{"AutomatedCherryPick", "Changelog/Not Needed", "Docs/Not Needed"}
	_, _, err := s.GithubClient.Issues.AddLabelsToIssue(ctx, pr.RepoOwner, pr.RepoName, newPRNumber, labelsNewPR)
	if err != nil {
		mlog.Error("Error applying the automated label in the new pr ", mlog.Err(err), mlog.Int("PR", newPRNumber), mlog.String("Repo", pr.RepoName))
		return
	}

	// remove the CherryPick/Approved and add the CherryPick/Done
	_, _, err = s.GithubClient.Issues.AddLabelsToIssue(ctx, pr.RepoOwner, pr.RepoName, pr.Number, []string{"CherryPick/Done"})
	if err != nil {
		mlog.Error("Error applying the automated label in the cherry pick pr ", mlog.Err(err), mlog.Int("PR", pr.Number), mlog.String("Repo", pr.RepoName))
		return
	}

	_, err = s.GithubClient.Issues.RemoveLabelForIssue(ctx, pr.RepoOwner, pr.RepoName, pr.Number, "CherryPick/Approved")
	if err != nil {
		mlog.Error("Error removing the automated label in the cherry pick pr ", mlog.Err(err), mlog.Int("PR", pr.Number), mlog.String("Repo", pr.RepoName))
		return
	}
}

func (s *Server) addMilestone(ctx context.Context, newPRNumber int, pr *model.PullRequest, milestoneNumber *int) {
	// Add the milestone to the new PR
	request := github.UpdateIssueRequest{
		Milestone: milestoneNumber,
	}
	_, _, err := s.GithubClient.Issues.Update(ctx, pr.RepoOwner, pr.RepoName, newPRNumber, request)
	if err != nil {
		mlog.Error("Error applying the milestone in the new pr", mlog.Err(err), mlog.Int("PR", newPRNumber), mlog.String("Repo", pr.RepoName))
	}
}

func (s *Server) addReviewers(ctx context.Context, newPRNumber int, pr *model.PullRequest, reviewers []string) {
	reviewReq := github.ReviewersRequest{
		Reviewers: reviewers,
	}
	_, _, err := s.GithubClient.PullRequests.RequestReviewers(ctx, pr.RepoOwner, pr.RepoName, newPRNumber, reviewReq)
	if err != nil {
		mlog.Error("Error setting the reviewers ", mlog.Err(err), mlog.Int("PR", newPRNumber), mlog.String("Repo", pr.RepoName))
		return
	}
}

func (s *Server) addAssignee(ctx context.Context, newPRNumber int, pr *model.PullRequest, assignees []string) {
	_, _, err := s.GithubClient.Issues.AddAssignees(ctx, pr.RepoOwner, pr.RepoName, newPRNumber, assignees)
	if err != nil {
		mlog.Error("Error setting the reviewers ", mlog.Err(err), mlog.Int("PR", newPRNumber), mlog.String("Repo", pr.RepoName))
		return
	}
}

// returnToMaster leaves the checkout clean for the next run. It has its own deadline because
// the job's context may already be canceled, for example after the script timed out.
func returnToMaster(dir string, env []string) error {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	_ = runCommand(exec.CommandContext(ctx, "git", "cherry-pick", "--abort"), dir, env)
	return runCommand(exec.CommandContext(ctx, "git", "checkout", "-f", "master"), dir, env)
}

// configureRepo points both remotes at repoURL over HTTPS and commits as the App bot.
// It runs on every cherry-pick, so checkouts cloned over SSH from a fork are converted too.
func configureRepo(ctx context.Context, dir, repoURL string, app *githubAppInstallation, renameLimit string, env []string) error {
	settings := [][2]string{
		{"user.name", app.botLogin},
		{"user.email", app.botEmail},
	}
	if renameLimit != "" {
		settings = append(settings, [2]string{"merge.renameLimit", renameLimit})
	}
	for _, setting := range settings {
		if err := runCommand(exec.CommandContext(ctx, "git", "config", setting[0], setting[1]), dir, env); err != nil {
			return fmt.Errorf("git config %s: %w", setting[0], err)
		}
	}

	if err := runCommand(exec.CommandContext(ctx, "git", "remote", "set-url", "origin", repoURL), dir, env); err != nil {
		return fmt.Errorf("git remote set-url origin: %w", err)
	}
	if err := runCommand(exec.CommandContext(ctx, "git", "remote", "set-url", "upstream", repoURL), dir, env); err != nil {
		return runCommand(exec.CommandContext(ctx, "git", "remote", "add", "upstream", repoURL), dir, env)
	}
	return nil
}

// gitEnv is the entire environment of the git commands and cherry-pick.sh; nothing else from
// mattermod's environment reaches them. Git ignores the system and global config, runs no hooks
// and speaks only HTTPS. With a token, git sends it to github.com alone, through a helper that
// reads it from the environment, so it is never in a file, a remote URL or a command line.
func gitEnv(token string) []string {
	env := []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + os.Getenv("HOME"),
		"GIT_TERMINAL_PROMPT=0",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=/dev/null",
	}
	config := [][2]string{
		{"core.hooksPath", "/dev/null"},
		{"protocol.allow", "never"},
		{"protocol.https.allow", "always"},
		// An empty helper drops any helper set in the repository's own config.
		{"credential.helper", ""},
	}
	if token != "" {
		config = append(config, [2]string{
			"credential.https://github.com.helper",
			`!f() { if [ "$1" = get ]; then echo username=x-access-token; echo "password=$MATTERMOD_GIT_TOKEN"; fi; }; f`,
		})
		env = append(env, "MATTERMOD_GIT_TOKEN="+token)
	}

	env = append(env, fmt.Sprintf("GIT_CONFIG_COUNT=%d", len(config)))
	for i, setting := range config {
		env = append(env, fmt.Sprintf("GIT_CONFIG_KEY_%d=%s", i, setting[0]), fmt.Sprintf("GIT_CONFIG_VALUE_%d=%s", i, setting[1]))
	}
	return env
}

// stopProcessGroupOnCancel makes a canceled context stop cmd and every process it started, so a
// git process the script spawned cannot outlive the job holding the token. SIGTERM lets git
// remove its lock files; whatever is still running after WaitDelay is killed.
func stopProcessGroupOnCancel(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
	}
	cmd.WaitDelay = 10 * time.Second
}

// cleanUpCanceledScript kills what is left of a script stopped by its deadline and removes the
// checkout, since a killed git can leave lock files behind that break every later run on it.
// cmd.Process is nil when the deadline passed before the script started.
func cleanUpCanceledScript(cmd *exec.Cmd, repoFolder string) {
	if cmd.Process != nil {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	removeCheckout(repoFolder)
}

// removeCheckout deletes a checkout that may be left unusable, so the next run clones it again.
func removeCheckout(dir string) {
	if err := os.RemoveAll(dir); err != nil {
		mlog.Error("Failed to remove the repository checkout", mlog.String("dir", dir), mlog.Err(err))
	}
}

func runCommand(cmd *exec.Cmd, dir string, env []string) error {
	cmd.Dir = dir
	cmd.Env = env
	return cmd.Run()
}
