package remote

import (
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/testfile"
)

// BUG (review round 2): ciOf takes GITHUB_HEAD_REF, a pull request's source branch, for the
// name of the commit GITHUB_SHA whenever it is set, and GitHub sets it for two events:
// pull_request, whose GITHUB_SHA is the pull request's merge commit (GITHUB_REF
// refs/pull/<n>/merge), and pull_request_target, whose GITHUB_SHA is the last commit of the
// base branch (GITHUB_REF refs/heads/<base>, GITHUB_REF_NAME the base branch). A
// pull_request_target job that checks out its own commit detached (a checkout by github.sha)
// has HEAD at GITHUB_SHA, so the record reads <source branch>@<base branch's commit>: a branch
// the checkout is not on, which no commit of it need hold. The name of GITHUB_SHA there is
// GITHUB_REF_NAME; GITHUB_HEAD_REF names it only when GITHUB_REF is the pull request's own
// (refs/pull/).
func TestNewRecordNamesTheBaseBranchOfAPullRequestTarget(t *testing.T) {
	t.Parallel()
	root := gitProject(t)
	sha := strings.TrimSpace(testfile.Git(t, root, "rev-parse", "HEAD"))
	testfile.Git(t, root, "checkout", "-q", "--detach")
	vars := map[string]string{
		"GITHUB_ACTOR": "a", "GITHUB_EVENT_NAME": "pull_request_target",
		"GITHUB_REF": "refs/heads/main", "GITHUB_REF_NAME": "main", "GITHUB_BASE_REF": "main",
		"GITHUB_HEAD_REF": "feature", "GITHUB_SHA": sha,
	}
	r, err := NewRecord(repoAt(root), ModeImage, func(k string) string { return vars[k] })
	if err != nil || r.Commit != sha || r.Branch != "main" {
		t.Errorf("a pull_request_target job at its base branch's commit: %+v, %v, want branch main", r, err)
	}
}
