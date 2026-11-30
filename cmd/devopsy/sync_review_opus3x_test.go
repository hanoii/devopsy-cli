package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Review round 3 (opus3x), a bug: a release that syncs from a sibling and would drop what the
// child inherits ran its local before steps (a build, an image pushed) and only then refused,
// since the check moved into inheritVars, after them; round 1 refused right after the
// preflight. The keys the source's inherit: leaves out are known there already (job.inherit,
// cur.Inherited), so a refusal of those must come before any step runs.
func TestReviewOpus3xInheritLossBeforeLocalSteps(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	mark := filepath.Join(s.project, "before-ran")
	write(t, filepath.Join(s.dot, "commands", "mark"), "#!/bin/sh\n## Run: local\n: >"+mark+"\n", 0o755)
	write(t, filepath.Join(s.dot, "config.yaml"), "project: shop\ndefaults:\n  mode: image\n  release: deploy\nenvironments:\n  prod: {inherit: [SHARED_KEY]}\n  dev: {parent: prod}\n  qa: {parent: prod, release: {before: [local: mark], run: deploy}}\n", 0o644)
	s.releaseProd(nil)
	write(t, filepath.Join(s.root, "shop", "prod", "shared", ".env"), "SHARED_KEY=from-prod\n", 0o644)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("dev (%d):\n%s", code, out)
	}
	if out, code := s.run(nil, "@qa", "--release"); code != 0 {
		t.Fatalf("qa (%d):\n%s", code, out)
	}
	if err := os.Remove(mark); err != nil {
		t.Fatal(err)
	}
	out, code := s.run(nil, "@qa", "--release-sync", "--from", "@dev", "--yes")
	_, err := os.Stat(mark)
	if code == 0 || !strings.Contains(out, "@qa would lose SHARED_KEY") || err == nil {
		t.Errorf("--release-sync --from a sibling that names nothing (%d), the before step ran: %v:\n%s", code, err == nil, out)
	}
}
