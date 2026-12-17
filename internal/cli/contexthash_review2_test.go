package cli

import (
	"strings"
	"testing"
)

// BUG (review round 2): --context-hash outside a repository says its own name twice: Build
// wraps every ContextHash error in "--context-hash: ", and the refusal ContextHash returns
// starts "--context-hash hashes the files git tracks", so the operator reads
// "error: --context-hash: --context-hash hashes the files git tracks, and ... is in no git
// repository".
func TestContextHashOutsideARepositoryNamesItselfOnce(t *testing.T) {
	t.Parallel()
	outside := &gitRepo{t: t, root: t.TempDir()}
	outside.write(map[string]string{".devopsy/compose.yaml": "services:\n  a:\n    build: ..\n", "Dockerfile": "FROM busybox\n"})
	_, err := outside.hashErr("")
	if err == nil {
		t.Fatal("no error outside a repository")
	}
	if n := strings.Count(err.Error(), "--context-hash"); n != 1 {
		t.Errorf("--context-hash named %d times: %v", n, err)
	}
}
