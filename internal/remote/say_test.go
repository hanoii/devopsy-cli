package remote

import (
	"os/exec"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/report"
)

// A script writes a list of names as Go does (report.Names), whatever spaces the variable holds.
func TestNamesSaidAsGoSaysThem(t *testing.T) {
	t.Parallel()
	for _, v := range []string{"db", "db app", " db  app files ", "db app files queue"} {
		out, err := exec.Command("sh", "-c", `v=$1; printf '%s' "`+namesSaid("v")+`"`, "sh", v).Output()
		if want := report.Names(strings.Fields(v)).String(); err != nil || string(out) != want {
			t.Errorf("%q said %q (%v), want %q", v, out, err, want)
		}
	}
}
