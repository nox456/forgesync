package github

import (
	"context"
	"fmt"
	"log/slog"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/google/go-github/v88/github"
	"github.com/nox456/forgesync/internal/shared"
)

type Client struct {
	Token string
	gh    *github.Client
}

func NewClient(token string) (*Client, error) {
	client, err := github.NewClient(github.WithAuthToken(token))

	if err != nil {
		return nil, err
	}

	return &Client{
		Token: token,
		gh:    client,
	}, nil
}

type issueWithStatus struct {
	*github.Issue
	Status *githubIssueStatus `json:"status"`
}

type githubIssueStatus struct {
	Name     string `json:"name"`
	Category string `json:"category"`
}

func (c *Client) FetchAssignedIssues(ctx context.Context, repoName string) ([]shared.Issue, error) {
	var issues []shared.Issue

	since := time.Now().AddDate(0, 0, -7)
	page := 0
	for {
		issuesResponse, response, err := c.listAssignedIssues(ctx, since, page)
		if err != nil {
			return nil, err
		}

		for _, issueResponse := range issuesResponse {
			if repoName != "" && !strings.EqualFold(issueResponse.Repository.GetFullName(), repoName) {
				continue
			}

			issueLabels := make([]string, len(issueResponse.Labels))
			for i, label := range issueResponse.Labels {
				issueLabels[i] = *label.Name
			}

			if issueResponse.IsPullRequest() {
				continue
			}

			var closedAt *time.Time
			if issueResponse.ClosedAt != nil {
				closedAt = &issueResponse.ClosedAt.Time
			}

			owner := *issueResponse.Repository.Owner.Login
			repo := *issueResponse.Repository.Name

			hasLinkedPR := false

			if *issueResponse.State == "open" {
				hasLinkedPR, err = c.hasLinkedPR(ctx, owner, repo, *issueResponse.Number)
				if err != nil {
					return nil, err
				}
			}

			status := ""
			if issueResponse.Status != nil {
				status = issueResponse.Status.Name
			}

			issue := shared.Issue{
				Identifier:  fmt.Sprintf("#%d", *issueResponse.Number),
				Title:       *issueResponse.Title,
				URL:         *issueResponse.HTMLURL,
				Body:        normalizeGithubBody(issueResponse.GetBody()),
				State:       *issueResponse.State,
				Status:      status,
				Labels:      issueLabels,
				Scope:       fmt.Sprintf("%s/%s", owner, repo),
				Provider:    shared.ProviderGithub,
				UpdatedAt:   (*issueResponse.UpdatedAt).Time,
				CreatedAt:   (*issueResponse.CreatedAt).Time,
				ClosedAt:    closedAt,
				HasLinkedPR: hasLinkedPR,
			}
			slog.Debug(fmt.Sprintf("[GITHUB]: Issue found - Identifier: %s Title: %s Scope: %s", issue.Identifier, issue.Title, issue.Scope))
			issues = append(issues, issue)
		}

		if response.NextPage == 0 {
			break
		}
		page = response.NextPage
	}

	return issues, nil
}

// listAssignedIssues fetches one page of GET /issues, decoding the status field
// the pinned go-github version drops.
func (c *Client) listAssignedIssues(ctx context.Context, since time.Time, page int) ([]*issueWithStatus, *github.Response, error) {
	query := url.Values{
		"filter": {"assigned"},
		"state":  {"all"},
		"since":  {since.Format(time.RFC3339)},
	}
	if page > 0 {
		query.Set("page", strconv.Itoa(page))
	}

	req, err := c.gh.NewRequest(ctx, "GET", "issues", nil)
	if err != nil {
		return nil, nil, err
	}
	req.URL.RawQuery = query.Encode()
	req.Header.Set("Accept", "application/vnd.github.squirrel-girl-preview")

	var issues []*issueWithStatus
	response, err := c.gh.Do(req, &issues)
	if err != nil {
		return nil, response, err
	}

	return issues, response, nil
}

func (c *Client) hasLinkedPR(ctx context.Context, owner, repo string, number int) (bool, error) {
	query := map[string]any{
		"query": `query($owner: String!, $repo: String!, $number: Int!) {
			repository(owner: $owner, name: $repo) {
				issue(number: $number) {
					closedByPullRequestsReferences(first: 100, includeClosedPrs: true) {
						nodes { number isDraft }
					}
				}
			}
		}`,
		"variables": map[string]any{
			"owner":  owner,
			"repo":   repo,
			"number": number,
		},
	}

	req, err := c.gh.NewRequest(ctx, "POST", "graphql", query)
	if err != nil {
		return false, err
	}

	var response struct {
		Data struct {
			Repository struct {
				Issue struct {
					ClosedByPullRequestsReferences struct {
						Nodes []struct {
							Number  int  `json:"number"`
							IsDraft bool `json:"isDraft"`
						} `json:"nodes"`
					} `json:"closedByPullRequestsReferences"`
				} `json:"issue"`
			} `json:"repository"`
		} `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}

	if _, err := c.gh.Do(req, &response); err != nil {
		return false, err
	}

	if len(response.Errors) > 0 {
		return false, fmt.Errorf("github graphql: %s", response.Errors[0].Message)
	}

	for _, pr := range response.Data.Repository.Issue.ClosedByPullRequestsReferences.Nodes {
		if pr.IsDraft {
			slog.Debug(fmt.Sprintf("[GITHUB]: Skipping draft PR #%d linked to %s/%s#%d", pr.Number, owner, repo, number))
			continue
		}
		return true, nil
	}

	return false, nil
}

func (c *Client) Name() shared.Provider {
	return shared.ProviderGithub
}
