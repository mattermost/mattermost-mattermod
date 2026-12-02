// Copyright (c) 2015-present Mattermost, Inc. All Rights Reserved.
// See License.txt for license information.

package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/die-net/lrucache"
	"github.com/google/go-github/v93/github"
	"github.com/m4ns0ur/httpcache"
	"golang.org/x/time/rate"
)

type ChecksService interface {
	ListCheckRunsForRef(ctx context.Context, owner, repo, ref string, opts *github.ListCheckRunsOptions) (*github.ListCheckRunsResults, *github.Response, error)
}

type IssuesService interface {
	AddAssignees(ctx context.Context, owner, repo string, number int, assignees []string) (*github.Issue, *github.Response, error)
	AddLabelsToIssue(ctx context.Context, owner string, repo string, number int, labels []string) ([]*github.Label, *github.Response, error)
	CreateComment(ctx context.Context, owner string, repo string, number int, body github.IssueCommentRequest) (*github.IssueComment, *github.Response, error)
	Get(ctx context.Context, owner string, repo string, number int) (*github.Issue, *github.Response, error)
	ListByRepo(ctx context.Context, owner string, repo string, opts *github.IssueListByRepoOptions) ([]*github.Issue, *github.Response, error)
	ListComments(ctx context.Context, owner string, repo string, number int, opts *github.IssueListCommentsOptions) ([]*github.IssueComment, *github.Response, error)
	ListLabelsByIssue(ctx context.Context, owner string, repo string, number int, opt *github.ListOptions) ([]*github.Label, *github.Response, error)
	RemoveLabelForIssue(ctx context.Context, owner string, repo string, number int, label string) (*github.Response, error)
	Update(ctx context.Context, owner string, repo string, number int, body github.UpdateIssueRequest) (*github.Issue, *github.Response, error)
}

type GitService interface {
	GetRef(ctx context.Context, owner string, repo string, ref string) (*github.Reference, *github.Response, error)
}

type OrganizationsService interface {
	ListMembers(ctx context.Context, org string, opts *github.ListMembersOptions) ([]*github.User, *github.Response, error)
}

type PullRequestsService interface {
	Create(ctx context.Context, owner, repo string, body github.CreatePullRequest) (*github.PullRequest, *github.Response, error)
	Get(ctx context.Context, owner string, repo string, number int) (*github.PullRequest, *github.Response, error)
	List(ctx context.Context, owner string, repo string, opts *github.PullRequestListOptions) ([]*github.PullRequest, *github.Response, error)
	ListFiles(ctx context.Context, owner string, repo string, number int, opts *github.ListOptions) ([]*github.CommitFile, *github.Response, error)
	ListReviewers(ctx context.Context, owner, repo string, number int) (*github.Reviewers, *github.Response, error)
	ListReviews(ctx context.Context, owner, repo string, number int, opts *github.ListOptions) ([]*github.PullRequestReview, *github.Response, error)
	Merge(ctx context.Context, owner string, repo string, number int, commitMessage string, options *github.PullRequestOptions) (*github.PullRequestMergeResult, *github.Response, error)
	RequestReviewers(ctx context.Context, owner, repo string, number int, reviewers github.ReviewersRequest) (*github.PullRequest, *github.Response, error)
	UpdateBranch(ctx context.Context, owner, repo string, number int, body github.UpdatePullRequestBranchRequest) (*github.PullRequestBranchUpdateResponse, *github.Response, error)
	CreateReview(ctx context.Context, owner, repo string, number int, review *github.PullRequestReviewRequest) (*github.PullRequestReview, *github.Response, error)
}

type RepositoriesService interface {
	CreateStatus(ctx context.Context, owner, repo, ref string, status github.RepoStatus) (*github.RepoStatus, *github.Response, error)
	Get(ctx context.Context, owner, repo string) (*github.Repository, *github.Response, error)
	GetCombinedStatus(ctx context.Context, owner, repo, ref string, opts *github.ListOptions) (*github.CombinedStatus, *github.Response, error)
	ListTeams(ctx context.Context, owner string, repo string, opts *github.ListOptions) ([]*github.Team, *github.Response, error)
}

type TeamsService interface {
	ListTeamMembersBySlug(ctx context.Context, org, slug string, opts *github.TeamListTeamMembersOptions) ([]*github.User, *github.Response, error)
}

// GithubClient wraps the github.Client with relevant interfaces.
type GithubClient struct {
	client *github.Client

	Checks        ChecksService
	Git           GitService
	Issues        IssuesService
	Organizations OrganizationsService
	PullRequests  PullRequestsService
	Repositories  RepositoriesService
	Teams         TeamsService
}

// NewGithubClientWithLimiter returns a new Github client with the provided limit and burst tokens
// that will be used by the rate limit transport. auth adds the credentials to each request.
func NewGithubClientWithLimiter(auth http.RoundTripper, limit rate.Limit, burstTokens int, metricsProvider MetricsProvider) (*GithubClient, error) {
	const (
		lruCacheMaxSizeInBytes  = 1000 * 1000 * 1000 // 1GB
		lruCacheMaxAgeInSeconds = 2629800            // 1 month
	)

	limiterTransport := NewRateLimitTransport(limit, burstTokens, auth, metricsProvider)
	httpCache := lrucache.New(lruCacheMaxSizeInBytes, lruCacheMaxAgeInSeconds)
	httpCacheTransport := httpcache.NewTransport(httpCache)
	httpCacheTransport.Transport = limiterTransport
	metricsTransport := NewMetricsTransport(httpCacheTransport, metricsProvider)
	client, err := github.NewClient(github.WithHTTPClient(metricsTransport.Client()))
	if err != nil {
		return nil, fmt.Errorf("failed to create github client: %w", err)
	}

	return &GithubClient{
		client:        client,
		Checks:        client.Checks,
		Git:           client.Git,
		Issues:        client.Issues,
		Organizations: client.Organizations,
		PullRequests:  client.PullRequests,
		Repositories:  client.Repositories,
		Teams:         client.Teams,
	}, nil
}

// NewGithubClient returns a new Github client that will use a fixed 10 req/sec / 10 burst
// tokens rate limiter configuration
func NewGithubClient(auth http.RoundTripper, limitTokens int, metrics MetricsProvider) (*GithubClient, error) {
	if limitTokens <= 0 {
		return nil, errors.New("rate limit tokens for github client must be greater than 0")
	}
	limit := rate.Every(time.Second / time.Duration(limitTokens))
	return NewGithubClientWithLimiter(auth, limit, limitTokens, metrics)
}

func (c *GithubClient) RateLimits(ctx context.Context) (*github.RateLimits, *github.Response, error) {
	return c.client.RateLimit.Get(ctx)
}
