package setup

import (
	"strings"
	"testing"
)

// The units run the server's devopsy as the deploy user, with where its config is, the stop's
// at a shutdown and the start's after each start of Docker; a word a unit file would read
// otherwise (a space, a %, a quote) refuses both, rather than run another command.
func TestShutdownUnitTexts(t *testing.T) {
	t.Parallel()
	stop, start, err := ShutdownUnitTexts("/usr/local/bin/devopsy", "--step", "deploy", []string{"DEVOPSY_HOME=/srv/devopsy"})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name, text string
		want       []string
	}{
		{"stop", stop, []string{Header + "\n", "After=docker.service\n", "RefuseManualStop=yes\n", "RemainAfterExit=yes\n", "User=deploy\n",
			"Environment=DEVOPSY_HOME=/srv/devopsy\n", "ExecStop=/usr/local/bin/devopsy --step stop\n", "WantedBy=multi-user.target\n"}},
		{"start", start, []string{Header + "\n", "After=docker.service " + ShutdownUnit + "\n", "PartOf=docker.service\n", "User=deploy\n",
			"Environment=DEVOPSY_HOME=/srv/devopsy\n", "ExecStart=/usr/local/bin/devopsy --step start\n", "WantedBy=docker.service\n"}},
	} {
		for _, w := range c.want {
			if !strings.Contains(c.text, w) {
				t.Errorf("%s: no %q in:\n%s", c.name, w, c.text)
			}
		}
		if strings.Contains(c.text, "ExecStart=") == (c.name == "stop") {
			t.Errorf("%s: ExecStart= wrong:\n%s", c.name, c.text)
		}
	}
	for _, bad := range [][]string{{"/opt/my bin/devopsy", "deploy"}, {"/usr/bin/devopsy", ""}, {"/usr/bin/devopsy", "deploy", "DEVOPSY_HOME=/srv/50%"}, {"/usr/bin/devopsy", "de\"ploy"}} {
		if _, _, err := ShutdownUnitTexts(bad[0], "--step", bad[1], bad[2:]); err == nil {
			t.Errorf("%q: no error", bad)
		}
	}
}
