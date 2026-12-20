package activity_test

import (
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/door"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/uids"
)

// The forms that copy a pattern another package owns, which imports this one, take what it
// takes: a name (remote.ValidName), an invocation's id (remote.SyncIDPattern), a release's id
// (remote.ReleaseIDFormat), a project user's id (door.ValidProjectID), a login (remote.LoginName,
// within the form's cap, in UTF-8), an environment's directory form (uids.EnvOwner, which caps no
// name, only a claim's whole name).
func TestFormsTakeWhatTheirOwnersTake(t *testing.T) {
	t.Parallel()
	words := []string{"shop", "a-b", "a--b", "-a", "A", "a_b", "a1", "1764597611.3fa2c1", "1764597611.3FA2C1", "1.abcdef",
		"20261201120000", "2026120112000", "00000000000000aa", "00000000000000AA", "0000000000000aa", "",
		"Deploy", "deploy.User", "1deploy", "déploy", "a b", "a@b", "a:b", "a\x01b", strings.Repeat("d", 64), strings.Repeat("d", 250)}
	for _, w := range words {
		if activity.Fits("user", w) != remote.LoginName(w) {
			t.Errorf("login %q: %v", w, activity.Fits("user", w))
		}
		for _, env := range [][3]string{{"shop", "", w}, {"shop", w, "prod"}, {w, "", "prod"}} {
			if w == "" {
				break
			}
			_, err := uids.EnvOwner(env[0], env[1], env[2])
			dir := strings.Join(slicesCompact(env[:]), "/")
			if activity.EnvForm(dir) != (err == nil) {
				t.Errorf("env %q: %v, its owner's: %v", dir, activity.EnvForm(dir), err)
			}
		}
		if activity.Fits("for", w) != remote.ValidName(w) {
			t.Errorf("name %q: %v", w, activity.Fits("for", w))
		}
		if activity.Fits("op", w) != remote.SyncIDPattern.MatchString(w) {
			t.Errorf("op %q: %v", w, activity.Fits("op", w))
		}
		if activity.Fits("release", w) != remote.ReleaseIDFormat.MatchString(w) {
			t.Errorf("release %q: %v", w, activity.Fits("release", w))
		}
		if activity.Fits("project", w) != door.ValidProjectID(w) {
			t.Errorf("project %q: %v", w, activity.Fits("project", w))
		}
	}
}

// slicesCompact is parts without their empty ones.
func slicesCompact(parts []string) []string {
	var out []string
	for _, p := range parts {
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}
