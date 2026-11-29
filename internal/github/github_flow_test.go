package github

// This file imports internal/sync and internal/status on purpose: the flow test
// drives the real adapter through the engine and the collector, and package
// github is the only place that can point the adapter at a fake GitHub server.
// The dependency is test-only; production github still imports only shared.
import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/nox456/forgesync/internal/shared"
	"github.com/nox456/forgesync/internal/status"
	"github.com/nox456/forgesync/internal/sync"
)

// flowNotion is the Notion boundary of the flow tests: it serves the projects
// and stories the engine and the status collector read, and keeps every Story
// the engine writes so a test can assert on the value that reached Notion.
type flowNotion struct {
	projects []shared.Project
	stories  map[string][]shared.Story
	upserts  []shared.StoryInput
}

func newFlowNotion(repo string) *flowNotion {
	return &flowNotion{
		projects: []shared.Project{{
			PageID:   "page-1",
			Name:     repo,
			Repo:     repo,
			Provider: shared.ProviderGithub,
		}},
		stories: map[string][]shared.Story{},
	}
}

func (f *flowNotion) ListProjects(context.Context, shared.ProjectFilter) ([]shared.Project, error) {
	return f.projects, nil
}

func (f *flowNotion) ListStoriesByProject(_ context.Context, projectID string) ([]shared.Story, error) {
	return f.stories[projectID], nil
}

func (f *flowNotion) FindStoryByIssue(_ context.Context, issue shared.Issue, projectID string) (*shared.Story, error) {
	for _, story := range f.stories[projectID] {
		if story.Issue == issue.Identifier {
			found := story
			return &found, nil
		}
	}
	return nil, nil
}

func (f *flowNotion) UpsertStory(_ context.Context, storyInput shared.StoryInput, _ bool, _ *shared.Story) (*shared.UpsertResult, error) {
	f.upserts = append(f.upserts, storyInput)
	f.stories[storyInput.Project] = append(f.stories[storyInput.Project], shared.Story{
		PageID:       "story-" + storyInput.Issue,
		Issue:        storyInput.Issue,
		Name:         storyInput.Name,
		Status:       storyInput.Status,
		Labels:       storyInput.Labels,
		LastWorkedAt: storyInput.LastWorkedAt,
	})
	return &shared.UpsertResult{Created: true}, nil
}

// githubFlowClient points the real adapter at a fake GitHub that serves pages
// of GET /issues and answers every linked-PR query with no PR.
func githubFlowClient(t *testing.T, pages map[int]issuesPage) *Client {
	t.Helper()

	client, _ := recordingClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/issues":
			serveIssuesPage(t, pages, w, r)
		case r.Method == http.MethodPost && r.URL.Path == "/graphql":
			fmt.Fprint(w, linkedPRsJSON())
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	})

	return client
}

// TestGithubIssueStatusFlow runs the whole path for one sync: the real GitHub
// adapter reading status out of the list response, the real sync rules mapping
// it, the engine writing it to Notion, and the status collector previewing the
// same value. Only the GitHub API and Notion are faked.
func TestGithubIssueStatusFlow(t *testing.T) {
	const repo = "owner/repo"
	inReview := issueJSON(22, "open", "owner", "repo", "", `, "status": {"name": "In review", "category": "InProgress"}`)

	t.Run("happy path", func(t *testing.T) {
		t.Run("an issue in In review creates its Story in In PR", func(t *testing.T) {
			client := githubFlowClient(t, map[int]issuesPage{
				1: {issues: []string{inReview}},
			})
			notion := newFlowNotion(repo)
			engine := sync.NewEngine(notion, []sync.Provider{client})

			report, err := engine.Run(context.Background(), sync.EngineRunOptions{Repo: repo})
			if err != nil {
				t.Fatalf("Run() unexpected error: %v", err)
			}
			if report.Created != 1 {
				t.Errorf("Run() Created = %d, want 1", report.Created)
			}
			if len(notion.upserts) != 1 {
				t.Fatalf("got %d upserts, want 1", len(notion.upserts))
			}

			input := notion.upserts[0]
			if input.Issue != "#22" {
				t.Errorf("upsert Issue = %q, want %q", input.Issue, "#22")
			}
			if input.Status != "In PR" {
				t.Errorf("upsert Status = %q, want %q", input.Status, "In PR")
			}
		})

		t.Run("the status preview matches the value the sync writes", func(t *testing.T) {
			client := githubFlowClient(t, map[int]issuesPage{
				1: {issues: []string{inReview}},
			})
			notion := newFlowNotion(repo)
			collector := status.NewCollector(notion, []sync.Provider{client})
			engine := sync.NewEngine(notion, []sync.Provider{client})

			before, _, err := collector.Collect(context.Background(), shared.ProjectFilter{Repo: repo}, false)
			if err != nil {
				t.Fatalf("Collect() before the sync error = %v", err)
			}
			if len(before) != 1 {
				t.Fatalf("Collect() before the sync returned %d rows, want 1", len(before))
			}
			if before[0].Status != "In PR" {
				t.Errorf("preview Status before the sync = %q, want %q", before[0].Status, "In PR")
			}
			if before[0].IsSynced {
				t.Errorf("preview IsSynced before the sync = true, want false: the Story does not exist yet")
			}

			if _, err := engine.Run(context.Background(), sync.EngineRunOptions{Repo: repo}); err != nil {
				t.Fatalf("Run() unexpected error: %v", err)
			}
			if len(notion.upserts) != 1 {
				t.Fatalf("got %d upserts, want 1", len(notion.upserts))
			}
			written := notion.upserts[0].Status

			after, _, err := collector.Collect(context.Background(), shared.ProjectFilter{Repo: repo}, false)
			if err != nil {
				t.Fatalf("Collect() after the sync error = %v", err)
			}
			if len(after) != 1 {
				t.Fatalf("Collect() after the sync returned %d rows, want 1", len(after))
			}
			if after[0].Status != written {
				t.Errorf("preview Status after the sync = %q, want the written %q", after[0].Status, written)
			}
			if !after[0].IsSynced {
				t.Errorf("preview IsSynced after the sync = false, want true")
			}
		})
	})

	t.Run("edge cases", func(t *testing.T) {
		t.Run("a status on a later page reaches Notion too", func(t *testing.T) {
			client := githubFlowClient(t, map[int]issuesPage{
				1: {
					issues:   []string{issueJSON(1, "open", "owner", "repo", "", `, "status": {"name": "Todo", "category": "Todo"}`)},
					nextPage: 2,
				},
				2: {issues: []string{inReview}},
			})
			notion := newFlowNotion(repo)
			engine := sync.NewEngine(notion, []sync.Provider{client})

			if _, err := engine.Run(context.Background(), sync.EngineRunOptions{Repo: repo}); err != nil {
				t.Fatalf("Run() unexpected error: %v", err)
			}

			got := map[string]string{}
			for _, input := range notion.upserts {
				got[input.Issue] = input.Status
			}
			want := map[string]string{"#1": "Not started", "#22": "In PR"}
			if diff := cmp.Diff(want, got); diff != "" {
				t.Errorf("issue → written Status mismatch (-want +got):\n%s", diff)
			}
		})
	})

	t.Run("error path", func(t *testing.T) {
		t.Run("a failing issues request is reported and nothing is written", func(t *testing.T) {
			client, _ := recordingClient(t, func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusInternalServerError)
			})
			notion := newFlowNotion(repo)
			engine := sync.NewEngine(notion, []sync.Provider{client})

			report, err := engine.Run(context.Background(), sync.EngineRunOptions{Repo: repo})
			if err != nil {
				t.Fatalf("Run() unexpected error: %v", err)
			}
			if report == nil || len(report.Errors) != 1 {
				t.Fatalf("Run() errors = %+v, want one provider error", report)
			}
			if got := report.Errors[0].Provider; got != shared.ProviderGithub {
				t.Errorf("error Provider = %q, want %q", got, shared.ProviderGithub)
			}
			if !strings.Contains(report.Errors[0].Error, "500") {
				t.Errorf("error = %q, want it to carry the HTTP failure", report.Errors[0].Error)
			}
			if len(notion.upserts) != 0 {
				t.Errorf("got %d upserts after a failed fetch, want 0", len(notion.upserts))
			}
		})
	})
}
