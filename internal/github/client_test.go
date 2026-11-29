package github

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	gh "github.com/google/go-github/v88/github"
	"github.com/nox456/forgesync/internal/shared"
)

// requestRecord is one request the fake GitHub server received, kept so a test
// can assert on the query the client built rather than only on its output.
type requestRecord struct {
	method string
	path   string
	query  url.Values
}

// requestLog collects the requests a fake server received. The server handles
// each request on its own goroutine, so every access goes through the lock.
type requestLog struct {
	mu       sync.Mutex
	requests []requestRecord
}

func (l *requestLog) add(record requestRecord) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.requests = append(l.requests, record)
}

// all returns a copy of the requests received so far.
func (l *requestLog) all() []requestRecord {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]requestRecord(nil), l.requests...)
}

// issuesPage is one page of a paged GET /issues response: the issue JSON to
// return and, when nextPage is non-zero, the page its Link header points at.
type issuesPage struct {
	issues   []string
	nextPage int
}

// issueJSON renders one entry of GitHub's GET /issues response.
func issueJSON(number int, state, repoOwner, repoName, body string, extra string) string {
	closedAt := "null"
	if state == "closed" {
		closedAt = `"2026-05-25T18:00:00Z"`
	}
	return fmt.Sprintf(`{
		"number": %d,
		"title": "Issue %d",
		"html_url": "https://github.com/%s/%s/issues/%d",
		"body": %q,
		"state": %q,
		"labels": [{"name": "bug"}],
		"repository": {"name": %q, "full_name": "%s/%s", "owner": {"login": %q}},
		"created_at": "2026-05-01T09:00:00Z",
		"updated_at": "2026-05-20T10:30:00Z",
		"closed_at": %s
		%s
	}`, number, number, repoOwner, repoName, number, body, state, repoName, repoOwner, repoName, repoOwner, closedAt, extra)
}

// linkedPRsJSON renders the GraphQL answer hasLinkedPR reads.
func linkedPRsJSON(drafts ...bool) string {
	nodes := make([]string, len(drafts))
	for i, draft := range drafts {
		nodes[i] = fmt.Sprintf(`{"number": %d, "isDraft": %t}`, 100+i, draft)
	}
	return fmt.Sprintf(`{"data":{"repository":{"issue":{"closedByPullRequestsReferences":{"nodes":[%s]}}}}}`,
		strings.Join(nodes, ","))
}

// recordingClient points a Client at a local server, silences the adapter's
// logs, and records every request so a test can assert on pagination and the
// query the client sends.
func recordingClient(t *testing.T, handler http.HandlerFunc) (*Client, *requestLog) {
	t.Helper()

	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	log := &requestLog{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		log.add(requestRecord{method: r.Method, path: r.URL.Path, query: r.URL.Query()})
		w.Header().Set("Content-Type", "application/json")
		handler(w, r)
	}))
	t.Cleanup(server.Close)

	baseURL := server.URL + "/"
	ghClient, err := gh.NewClient(gh.WithURLs(&baseURL, &baseURL))
	if err != nil {
		t.Fatalf("github.NewClient() error: %v", err)
	}

	return &Client{Token: "token", gh: ghClient}, log
}

// serveIssuesPage writes one page of GET /issues from pages, linking it to the
// next page its issuesPage names.
func serveIssuesPage(t *testing.T, pages map[int]issuesPage, w http.ResponseWriter, r *http.Request) {
	t.Helper()

	page := 1
	if raw := r.URL.Query().Get("page"); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil {
			t.Errorf("page query = %q, want an integer", raw)
		}
		page = parsed
	}

	current, ok := pages[page]
	if !ok {
		t.Errorf("requested unexpected page %d", page)
		w.WriteHeader(http.StatusNotFound)
		return
	}

	if current.nextPage != 0 {
		w.Header().Set("Link", fmt.Sprintf("<http://%s/issues?page=%d>; rel=\"next\"", r.Host, current.nextPage))
	}
	fmt.Fprintf(w, "[%s]", strings.Join(current.issues, ","))
}

// pagedIssuesClient serves pages of GET /issues keyed by the page number the
// client asks for (1 when it sends no page parameter), linking each page to the
// next one named in its issuesPage.
func pagedIssuesClient(t *testing.T, pages map[int]issuesPage) (*Client, *requestLog) {
	t.Helper()

	return recordingClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/issues" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		serveIssuesPage(t, pages, w, r)
	})
}

// testClient points a Client at a local server that answers GET /issues with
// issues and POST /graphql with graphql. An empty graphql fails the test if
// the client asks for linked PRs at all.
func testClient(t *testing.T, issuesStatus int, issues []string, graphql string) *Client {
	t.Helper()

	client, _ := recordingClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/issues":
			w.WriteHeader(issuesStatus)
			fmt.Fprintf(w, "[%s]", strings.Join(issues, ","))
		case r.Method == http.MethodPost && r.URL.Path == "/graphql":
			if graphql == "" {
				t.Errorf("unexpected linked-PR query")
			}
			fmt.Fprint(w, graphql)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	})

	return client
}

func TestClientName(t *testing.T) {
	if got := (&Client{}).Name(); got != shared.ProviderGithub {
		t.Errorf("Name() = %q, want %q", got, shared.ProviderGithub)
	}
}

func TestFetchAssignedIssues(t *testing.T) {
	t.Run("happy path", func(t *testing.T) {
		t.Run("a closed issue maps to a provider-aware shared.Issue", func(t *testing.T) {
			client := testClient(t, 200,
				[]string{issueJSON(12, "closed", "Nox456", "ForgeSync", "Fix it\n\nplease", "")},
				"")

			got, err := client.FetchAssignedIssues(context.Background(), "")
			if err != nil {
				t.Fatalf("FetchAssignedIssues() unexpected error: %v", err)
			}

			closedAt := time.Date(2026, 5, 25, 18, 0, 0, 0, time.UTC)
			want := []shared.Issue{{
				Provider:    shared.ProviderGithub,
				Identifier:  "#12",
				Title:       "Issue 12",
				URL:         "https://github.com/Nox456/ForgeSync/issues/12",
				Body:        "Fix it\nplease",
				State:       "closed",
				Labels:      []string{"bug"},
				Scope:       "Nox456/ForgeSync",
				CreatedAt:   time.Date(2026, 5, 1, 9, 0, 0, 0, time.UTC),
				UpdatedAt:   time.Date(2026, 5, 20, 10, 30, 0, 0, time.UTC),
				ClosedAt:    &closedAt,
				HasLinkedPR: false,
			}}
			if diff := cmp.Diff(want, got); diff != "" {
				t.Errorf("FetchAssignedIssues() mismatch (-want +got):\n%s", diff)
			}
		})

		t.Run("an open issue with a ready PR has a linked PR", func(t *testing.T) {
			client := testClient(t, 200,
				[]string{issueJSON(7, "open", "owner", "repo", "", "")},
				linkedPRsJSON(false))

			got, err := client.FetchAssignedIssues(context.Background(), "")
			if err != nil {
				t.Fatalf("FetchAssignedIssues() unexpected error: %v", err)
			}

			if len(got) != 1 {
				t.Fatalf("got %d issues, want 1", len(got))
			}
			if !got[0].HasLinkedPR {
				t.Errorf("HasLinkedPR = false, want true")
			}
			if got[0].Identifier != "#7" {
				t.Errorf("Identifier = %q, want %q", got[0].Identifier, "#7")
			}
		})

		t.Run("an issue's status name is carried into the shared issue", func(t *testing.T) {
			// The category deliberately differs from the name, so a decode that
			// reads the wrong field fails here.
			client := testClient(t, 200,
				[]string{issueJSON(12, "closed", "owner", "repo", "", `, "status": {"name": "In review", "category": "InProgress"}`)},
				"")

			got, err := client.FetchAssignedIssues(context.Background(), "")
			if err != nil {
				t.Fatalf("FetchAssignedIssues() unexpected error: %v", err)
			}

			if len(got) != 1 {
				t.Fatalf("got %d issues, want 1", len(got))
			}
			if got[0].Status != "In review" {
				t.Errorf("Status = %q, want %q", got[0].Status, "In review")
			}
		})

		t.Run("the page loop follows every next link and merges the pages in order", func(t *testing.T) {
			client, requests := pagedIssuesClient(t, map[int]issuesPage{
				1: {issues: []string{issueJSON(1, "closed", "owner", "repo", "", "")}, nextPage: 2},
				2: {issues: []string{issueJSON(2, "closed", "owner", "repo", "", "")}},
			})

			got, err := client.FetchAssignedIssues(context.Background(), "")
			if err != nil {
				t.Fatalf("FetchAssignedIssues() unexpected error: %v", err)
			}

			gotIDs := make([]string, len(got))
			for i, issue := range got {
				gotIDs[i] = issue.Identifier
			}
			if diff := cmp.Diff([]string{"#1", "#2"}, gotIDs); diff != "" {
				t.Errorf("identifiers mismatch (-want +got):\n%s", diff)
			}

			gotRequests := requests.all()
			if len(gotRequests) != 2 {
				t.Fatalf("got %d requests, want 2: one per page", len(gotRequests))
			}
			if page := gotRequests[0].query.Get("page"); page != "" {
				t.Errorf("first request page = %q, want none so the API's default page size applies", page)
			}
			if page := gotRequests[1].query.Get("page"); page != "2" {
				t.Errorf("second request page = %q, want %q", page, "2")
			}
		})

		t.Run("the issues request keeps the assigned, all-state, last-week scope", func(t *testing.T) {
			client, requests := pagedIssuesClient(t, map[int]issuesPage{
				1: {issues: []string{issueJSON(1, "closed", "owner", "repo", "", "")}},
			})

			if _, err := client.FetchAssignedIssues(context.Background(), ""); err != nil {
				t.Fatalf("FetchAssignedIssues() unexpected error: %v", err)
			}

			gotRequests := requests.all()
			if len(gotRequests) != 1 {
				t.Fatalf("got %d requests, want 1", len(gotRequests))
			}
			if req := gotRequests[0]; req.method != http.MethodGet || req.path != "/issues" {
				t.Errorf("request = %s %s, want GET /issues", req.method, req.path)
			}
			query := gotRequests[0].query

			if len(query) != 3 {
				t.Errorf("query = %v, want exactly filter, state and since", query)
			}
			if got := query.Get("filter"); got != "assigned" {
				t.Errorf("filter = %q, want %q", got, "assigned")
			}
			if got := query.Get("state"); got != "all" {
				t.Errorf("state = %q, want %q", got, "all")
			}
			if got := query.Get("per_page"); got != "" {
				t.Errorf("per_page = %q, want none so the API's default page size applies", got)
			}

			// The window comes from the wall clock at call time, so allow a
			// few minutes of slack instead of pinning an instant.
			since, err := time.Parse(time.RFC3339, query.Get("since"))
			if err != nil {
				t.Fatalf("since = %q, want an RFC 3339 timestamp: %v", query.Get("since"), err)
			}
			want := time.Now().AddDate(0, 0, -7)
			if drift := since.Sub(want); drift > 5*time.Minute || drift < -5*time.Minute {
				t.Errorf("since = %v, want seven days before now (%v), drift %v", since, want, drift)
			}
		})
	})

	t.Run("edge cases", func(t *testing.T) {
		t.Run("a draft-only PR does not count as linked", func(t *testing.T) {
			client := testClient(t, 200,
				[]string{issueJSON(7, "open", "owner", "repo", "", "")},
				linkedPRsJSON(true))

			got, err := client.FetchAssignedIssues(context.Background(), "")
			if err != nil {
				t.Fatalf("FetchAssignedIssues() unexpected error: %v", err)
			}

			if len(got) != 1 || got[0].HasLinkedPR {
				t.Errorf("issues = %+v, want one issue without a linked PR", got)
			}
		})

		t.Run("pull requests in the list are skipped", func(t *testing.T) {
			client := testClient(t, 200,
				[]string{
					issueJSON(1, "closed", "owner", "repo", "", ""),
					issueJSON(2, "closed", "owner", "repo", "", `, "pull_request": {"url": "https://api.github.com/repos/owner/repo/pulls/2"}`),
				},
				"")

			got, err := client.FetchAssignedIssues(context.Background(), "")
			if err != nil {
				t.Fatalf("FetchAssignedIssues() unexpected error: %v", err)
			}

			gotIDs := make([]string, len(got))
			for i, issue := range got {
				gotIDs[i] = issue.Identifier
			}
			if diff := cmp.Diff([]string{"#1"}, gotIDs); diff != "" {
				t.Errorf("identifiers mismatch (-want +got):\n%s", diff)
			}
		})

		t.Run("the repo filter keeps only that repo, ignoring case", func(t *testing.T) {
			client := testClient(t, 200,
				[]string{
					issueJSON(1, "closed", "Owner", "Repo-A", "", ""),
					issueJSON(2, "closed", "owner", "repo-b", "", ""),
				},
				"")

			got, err := client.FetchAssignedIssues(context.Background(), "owner/repo-a")
			if err != nil {
				t.Fatalf("FetchAssignedIssues() unexpected error: %v", err)
			}

			if len(got) != 1 || got[0].Identifier != "#1" || got[0].Scope != "Owner/Repo-A" {
				t.Errorf("issues = %+v, want only #1 with scope Owner/Repo-A", got)
			}
		})

		t.Run("a status outside the seven defaults is carried verbatim", func(t *testing.T) {
			client := testClient(t, 200,
				[]string{issueJSON(12, "closed", "owner", "repo", "", `, "status": {"name": "Triage", "category": "Todo"}`)},
				"")

			got, err := client.FetchAssignedIssues(context.Background(), "")
			if err != nil {
				t.Fatalf("FetchAssignedIssues() unexpected error: %v", err)
			}

			if len(got) != 1 {
				t.Fatalf("got %d issues, want 1", len(got))
			}
			if got[0].Status != "Triage" {
				t.Errorf("Status = %q, want the adapter to pass %q through untouched", got[0].Status, "Triage")
			}
		})

		t.Run("the loop asks for the page the next link names, not the one after the current page", func(t *testing.T) {
			client, requests := pagedIssuesClient(t, map[int]issuesPage{
				1: {issues: []string{issueJSON(1, "closed", "owner", "repo", "", "")}, nextPage: 3},
				3: {issues: []string{issueJSON(3, "closed", "owner", "repo", "", "")}},
			})

			got, err := client.FetchAssignedIssues(context.Background(), "")
			if err != nil {
				t.Fatalf("FetchAssignedIssues() unexpected error: %v", err)
			}

			if len(got) != 2 || got[0].Identifier != "#1" || got[1].Identifier != "#3" {
				t.Errorf("issues = %+v, want #1 and #3", got)
			}
			gotRequests := requests.all()
			if len(gotRequests) != 2 {
				t.Fatalf("got %d requests, want 2", len(gotRequests))
			}
			if page := gotRequests[1].query.Get("page"); page != "3" {
				t.Errorf("second request page = %q, want %q", page, "3")
			}
		})

		t.Run("every page keeps the same scope parameters", func(t *testing.T) {
			client, requests := pagedIssuesClient(t, map[int]issuesPage{
				1: {issues: []string{issueJSON(1, "closed", "owner", "repo", "", "")}, nextPage: 2},
				2: {issues: []string{issueJSON(2, "closed", "owner", "repo", "", "")}},
			})

			if _, err := client.FetchAssignedIssues(context.Background(), ""); err != nil {
				t.Fatalf("FetchAssignedIssues() unexpected error: %v", err)
			}

			gotRequests := requests.all()
			if len(gotRequests) != 2 {
				t.Fatalf("got %d requests, want 2", len(gotRequests))
			}
			first, second := gotRequests[0].query, gotRequests[1].query

			if got, want := second.Get("filter"), first.Get("filter"); got != want {
				t.Errorf("page 2 filter = %q, want the first page's %q", got, want)
			}
			if got, want := second.Get("state"), first.Get("state"); got != want {
				t.Errorf("page 2 state = %q, want the first page's %q", got, want)
			}
			if got, want := second.Get("since"), first.Get("since"); got != want {
				t.Errorf("page 2 since = %q, want the first page's %q", got, want)
			}
		})
	})

	t.Run("error path", func(t *testing.T) {
		t.Run("a failed issues request is returned as an error", func(t *testing.T) {
			client := testClient(t, 500, nil, "")

			got, err := client.FetchAssignedIssues(context.Background(), "")
			if err == nil {
				t.Fatalf("FetchAssignedIssues() = %+v, want an error", got)
			}
			if got != nil {
				t.Errorf("FetchAssignedIssues() issues = %+v, want nil", got)
			}
		})

		t.Run("a GraphQL error while checking linked PRs is returned", func(t *testing.T) {
			client := testClient(t, 200,
				[]string{issueJSON(7, "open", "owner", "repo", "", "")},
				`{"errors":[{"message":"rate limited"}]}`)

			got, err := client.FetchAssignedIssues(context.Background(), "")
			if err == nil {
				t.Fatalf("FetchAssignedIssues() = %+v, want an error", got)
			}
			if !strings.Contains(err.Error(), "rate limited") {
				t.Errorf("error = %q, want it to carry the GraphQL message", err)
			}
		})
	})
}
