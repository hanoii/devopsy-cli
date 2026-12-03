package remote

import (
	"os/exec"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/report"
)

// BUG (review round 2, failing): the head assigns the session's token to dv_proof (proofVar,
// "never exported") without unsetting the name first, and a shell keeps a variable's export
// across an assignment (POSIX: a variable in the shell's environment at its start is exported,
// and stays so until unset; dash, bash as sh and busybox ash alike). In a session that starts
// with dv_proof in its environment (sshd's SetEnv or an AcceptEnv that takes it,
// ~/.ssh/environment, pam_env, an export in a file the login shell reads), the token is then
// in the environment of every tool the script runs: docker, compose, which puts ${dv_proof}
// into a container when a compose file asks, a step, their children. Whoever reads it there
// frames lines the operator takes for devopsy's, markers included.
//
// TestProofHead checks that no tool gets the token by ProofEnv; this is the head's own
// variable. The head must own its names: unset dv_proof before the assignment.
func TestReview2HeadKeepsItsTokenFromAnExportedName(t *testing.T) {
	t.Parallel()
	for _, start := range [][]string{nil, {proofVar + "=x"}} {
		cmd := exec.Command("sh", "-c", proofHead(false)+"env\nsh -c 'echo \"inner ${"+proofVar+":-none}\"'\n")
		cmd.Env = append([]string{"PATH=/usr/bin:/bin"}, start...)
		var out, errs strings.Builder
		cmd.Stdout, cmd.Stderr = &out, &errs
		if err := cmd.Run(); err != nil {
			t.Fatalf("%v:\n%s", err, errs.String())
		}
		token := strings.TrimSpace(strings.TrimPrefix(errs.String(), report.ProofAnnounce))
		if !report.ValidToken(token) {
			t.Fatalf("no token announced: %q", errs.String())
		}
		if strings.Contains(out.String(), token) {
			t.Errorf("a session started with %q: what the script runs got the session's token in its environment, as %s", start, proofVar)
		}
	}
}
