package sync

import (
	"github.com/nox456/forgesync/internal/shared"
)

const (
	statusNotStarted = "Not started"
	statusInProgress = "In progress"
	statusInPR       = "In PR"
	statusDone       = "Done"
	statusCancelled  = "Cancelled"
)

func ComputeStatus(issue shared.Issue, previousStatus string) string {
	switch issue.Provider {
	case shared.ProviderGithub:
		return computeGithubStatus(issue, previousStatus)
	case shared.ProviderLinear:
		return computeLinearStatus(issue)
	}

	return statusNotStarted
}

// githubStatusToStory returns the Notion status for a GitHub status name and
// whether the name is one of the seven defaults.
func githubStatusToStory(status string) (string, bool) {
	switch status {
	case "Backlog", "Todo":
		return statusNotStarted, true
	case "In progress":
		return statusInProgress, true
	case "In review":
		return statusInPR, true
	case "Done":
		return statusDone, true
	case "Not planned", "Duplicate":
		return statusCancelled, true
	}

	return "", false
}

func computeGithubStatus(issue shared.Issue, previousStatus string) string {
	if status, ok := githubStatusToStory(issue.Status); ok {
		return status
	}

	switch issue.State {
	case "open":
		if previousStatus == "" || previousStatus == statusNotStarted {
			if issue.HasLinkedPR {
				return statusInPR
			}
			return statusNotStarted
		}
		if previousStatus == statusInProgress && issue.HasLinkedPR {
			return statusInPR
		}
		return previousStatus
	case "closed":
		if previousStatus == statusCancelled {
			return statusCancelled
		}
		return statusDone
	}

	return statusNotStarted
}

func computeLinearStatus(issue shared.Issue) string {
	switch issue.State {
	case "started":
		if issue.HasLinkedPR {
			return statusInPR
		}
		return statusInProgress
	case "completed":
		return statusDone
	case "canceled":
		return statusCancelled
	}

	return statusNotStarted
}
