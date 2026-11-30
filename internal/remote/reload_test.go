package remote

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// What starts the current release's services again (a reload's step, a sync's holder, its own
// up included with no run step, a --no-code restore's step) is judged by the server's door
// before anything stops (--check-start, beside --check-images where a run step runs): refused
// there, the script says nothing changed and ends, nothing after it run. Each needs the
// server's devopsy to have --check-start, as every activation does, so an older one refuses
// before anything changes.
func TestStartsJudgedBeforeStops(t *testing.T) {
	t.Parallel()
	for name, script := range map[string]string{
		"release":  ActivateScript(&Target{Name: "prod", Path: "app/prod"}, "1", false, "app-prod", Phases{Run: []string{"deploy"}}, nil),
		"rollback": ActivateScript(&Target{Name: "prod", Path: "app/prod"}, "", true, "app-prod", Phases{Run: []string{"deploy"}}, nil),
		"restore":  RestoreScript(&Target{Name: "prod", Path: "app/prod"}, "app-prod", &RestoreOptions{Snapshot: "20261025000000"}),
	} {
		if !slices.Contains(Needs(script), CheckStartFlag[2:]) {
			t.Errorf("a %s needs %v", name, Needs(script))
		}
	}
	if _, err := exec.LookPath("flock"); err != nil {
		t.Skip("no flock")
	}
	tg := &Target{Name: "prod", Path: "app/prod", Mode: ModeImage}
	for name, c := range map[string]struct {
		script, says string
		after        []string // what the script runs once the judge passes
	}{
		"reload":    {ReloadScript(tg, "app-prod"), "nothing reloaded", []string{"--mnt-owners", "--release-steps"}},
		"holder":    {HolderScript(tg, "app-prod", &SyncOptions{From: "vm1:prod", ID: "1.2"}, true), "nothing changed", []string{"--sync-services"}},
		"holder up": {HolderScript(tg, "app-prod", &SyncOptions{From: "vm1:prod", ID: "1.2"}, false), "nothing changed", []string{"--sync-services"}},
		"--no-code": {RestoreDataScript(tg, "app-prod", &RestoreOptions{Snapshot: "20261025000000"}), "nothing restored", []string{"restore-data"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			bin, root := t.TempDir(), t.TempDir()
			write(t, filepath.Join(bin, "devopsy"), "#!/bin/sh\n"+sayCase()+`if [ "$1" = --release-settings ]; then printf 'root=%s\nimages=%s\nkeep=5\nmax_keep=5\n' "$FAKE_ROOT" "$FAKE_ROOT"; exit; fi
echo "$*" >>"$FAKE_ROOT/calls"
case "$*" in --check-start) exit 1 ;; esac
exit 0
`)
			if err := os.Chmod(filepath.Join(bin, "devopsy"), 0o755); err != nil {
				t.Fatal(err)
			}
			base := filepath.Join(root, tg.Path)
			write(t, filepath.Join(base, "releases", "1", CodeDir, ".devopsy", "compose.yaml"), "services: {}\n")
			if err := os.Symlink("releases/1/"+CodeDir, filepath.Join(base, "current")); err != nil {
				t.Fatal(err)
			}
			write(t, filepath.Join(base, "snapshots", "20261025000000", SnapshotManifest), "format\t1\nkind\tmanual\n")
			if !slices.Contains(Needs(c.script), CheckStartFlag[2:]) {
				t.Errorf("needs %v", Needs(c.script))
			}
			cmd := exec.Command("sh", "-c", c.script)
			cmd.Env = []string{"PATH=" + bin + ":/usr/bin:/bin", "FAKE_ROOT=" + root}
			out, err := cmd.CombinedOutput()
			calls := readFile(filepath.Join(root, "calls"))
			if err == nil || !strings.Contains(string(out), "devopsy: error: "+c.says) || !strings.Contains(calls, "--check-start\n") {
				t.Fatalf("exit %v, calls:\n%s\nsaid:\n%s", err, calls, out)
			}
			_, past, _ := strings.Cut(calls, "--check-start\n")
			for _, a := range c.after {
				if strings.Contains(past, a) {
					t.Errorf("ran %s past the judge's refusal:\n%s", a, calls)
				}
			}
			if strings.HasPrefix(name, "holder up") == strings.Contains(calls, "--check-images") {
				t.Errorf("--check-images and a run step: %v, calls:\n%s", !strings.HasPrefix(name, "holder up"), calls)
			}
		})
	}
}
