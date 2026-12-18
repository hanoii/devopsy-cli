package setup

import (
	"fmt"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"path/filepath"
	"slices"
	"strings"
)

// ItemShutdown is the ordered shutdown's item: its two units, their links, and the stop's
// unit active.
const ItemShutdown = "ordered shutdown"

// The units of the server's ordered shutdown: the stop's, ordered after docker.service so
// systemd runs its stop before Docker's at a shutdown, and the start's, wanted by docker.service
// so it runs after each start of Docker (internals/server-setup.md, Shutdown).
const (
	ShutdownUnit = "devopsy-shutdown.service"
	BootUnit     = "devopsy-boot.service"
)

// The units' files and the links that enable them: the stop's by multi-user.target, so a boot
// starts it and a shutdown stops it, the start's by docker.service.
const (
	ShutdownUnitPath = unitDir + "/" + ShutdownUnit
	BootUnitPath     = unitDir + "/" + BootUnit
	ShutdownUnitLink = unitDir + "/multi-user.target.wants/" + ShutdownUnit
	// BootUnitLink is also a stop's check that a start follows it: one disabled by hand counts
	// at once.
	BootUnitLink = unitDir + "/docker.service.wants/" + BootUnit
)

// ShutdownLinks are the units' links, each to its unit's file.
var ShutdownLinks = [][2]string{{ShutdownUnitLink, ShutdownUnitPath}, {BootUnitLink, BootUnitPath}}

// ShutdownRecordFile is the record of what a shutdown stopped, beside server.yaml: container
// ids, one a line, which the start after Docker's starts again and then removes.
const ShutdownRecordFile = "shutdown-stopped"

// The shutdown's gate: its directory, the deploy user's (0755), which the setup makes as root,
// and the gate itself, closed while the file is there. The stop closes it before it stops
// anything, the start after it opens it as it ends, and no script takes an environment's
// release lock while it is closed (internals/server-setup.md, Shutdown): a file only the deploy
// user writes and every user reads, so no project user can close it. Beside it, closed.<user> is
// a project user's own hold, which the start opens once it started that user's projects.
const (
	ShutdownGateDir     = activity.Dir + "/shutdown"
	ShutdownGate        = ShutdownGateDir + "/closed"
	ShutdownGateDirMode = 0o755
)

// ShutdownRecordPath is ShutdownRecordFile beside configFile's directory, "" with none.
func ShutdownRecordPath(configFile string) string {
	if configFile == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(configFile), ShutdownRecordFile)
}

// ShutdownFact is the ordered shutdown's state besides its files: Inactive, the stop's unit
// there and not active, so no shutdown runs its stop; Left, the record of a stop that no start
// took, none under way, by its path; Closed, the gate closed with no start under way, so no
// release or other change begins; Held, the project users whose own hold is closed with no start
// under way; GateDir, the gate's directory not the deploy user's with its mode.
type ShutdownFact struct {
	Inactive bool     `json:"inactive,omitempty"`
	Left     string   `json:"left,omitempty"`
	Closed   bool     `json:"closed,omitempty"`
	Held     []string `json:"held,omitempty"`
	GateDir  bool     `json:"gateDir,omitempty"`
}

// Waiting says whether what the last stop left waits for a start: its record, its gate or a
// project user's hold.
func (f *ShutdownFact) Waiting() bool {
	return f != nil && (f.Left != "" || f.Closed || len(f.Held) > 0)
}

// ShutdownInstalled says whether f holds either unit's file: --upgrade keeps an ordered
// shutdown in step, and leaves its first install to --server-setup.
func (f Facts) ShutdownInstalled() bool {
	return slices.ContainsFunc(f.Files, func(x FileFact) bool { return x.Item == ItemShutdown && x.Link == "" && !x.Missing })
}

// ShutdownUnitTexts are the two units' texts: devopsy at path devopsy runs flag (its stop, its
// start) as user, with env (NAME=value each, where its config is as the setup's session has it:
// a unit has no login's environment). A word a unit file would read otherwise (a space, a
// quote, a %, a backslash) is an error.
func ShutdownUnitTexts(devopsy, flag, user string, env []string) (stop, start string, err error) {
	for _, w := range append([]string{devopsy, user}, env...) {
		if err := unitWord(w); err != nil {
			return "", "", err
		}
	}
	service := "User=" + user + "\n"
	for _, e := range env {
		service += "Environment=" + e + "\n"
	}
	stop = Header + `
[Unit]
Description=devopsy: the projects stopped in order at shutdown
After=docker.service
RefuseManualStop=yes

[Service]
Type=oneshot
RemainAfterExit=yes
` + service + `ExecStop=` + devopsy + ` ` + flag + ` stop
TimeoutStopSec=5min

[Install]
WantedBy=multi-user.target
`
	start = Header + `
[Unit]
Description=devopsy: the projects stopped at shutdown started again
After=docker.service ` + ShutdownUnit + `
PartOf=docker.service

[Service]
Type=oneshot
` + service + `ExecStart=` + devopsy + ` ` + flag + ` start
TimeoutStartSec=15min

[Install]
WantedBy=docker.service
`
	return stop, start, nil
}

// unitWord refuses w, a word of a unit's line, unless systemd reads it as it is: letters,
// digits and / . _ - + : = , @ only.
func unitWord(w string) error {
	if w == "" {
		return fmt.Errorf("an empty word, which a unit file cannot hold")
	}
	for _, r := range w {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("/._-+:=,@", r)) {
			return fmt.Errorf("%q: a unit file does not read %q as written", w, r)
		}
	}
	return nil
}
