package main

import (
	"fmt"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/activity"
)

// Review 1 (Opus), a bug: a --vars edit's same names are kept whole and put whole in its words,
// where changed is capped at MaxList and counted, so a set of many keys, most as they were (a
// whole .env set again), makes a line over MaxLine: its words are cut, and the view shows
// neither the keys it changed nor any other; past that, Encode drops the changed names before
// the same ones. The line of a set that changed two keys of 120 must still say which.
func TestReview1OpusVarsLineKeepsWhatChanged(t *testing.T) {
	t.Parallel()
	env, host := activityHost(t)
	var same []string
	for i := range 120 {
		same = append(same, fmt.Sprintf("APP_SETTING_NUMBER_%03d", i))
	}
	if out, code := activityWrite(t, env, "line", activity.KindVarsSet, "--env", "shop/prod", "--pid", "42", "--result", activity.ResultOK, "--exit", "0",
		"--changed", "DB_URL API_KEY", "--same", strings.Join(same, " ")); code != 0 {
		t.Fatalf("%d: %s", code, out)
	}
	ls := activityLines(t, host)
	if len(ls) != 1 || strings.Join(ls[0].Changed, " ") != "DB_URL API_KEY" || !strings.Contains(ls[0].Msg, "DB_URL") {
		t.Errorf("the line of a set that changed DB_URL and API_KEY: changed %q, more %d, %d same, words %q", ls[0].Changed, ls[0].More, len(ls[0].Same), ls[0].Msg)
	}
}
