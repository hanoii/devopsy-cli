package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/cli"
	"github.com/hanoii/devopsy-cli/internal/door"
	"github.com/hanoii/devopsy-cli/internal/howto"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/report"
	"github.com/hanoii/devopsy-cli/internal/setup"
	"github.com/hanoii/devopsy-cli/internal/uids"
	"github.com/hanoii/devopsy-cli/internal/update"
	"github.com/hanoii/devopsy-cli/internal/vocab"
)

// serverInfoWarned is --server-info's exit code when it warned: 0 says
// nothing needs attention, anything else that it could not tell.
const serverInfoWarned = 3

// The thresholds of a disk's warning: this much used, or this little
// free.
const (
	diskUsedWarn = 90
	diskFreeWarn = 5_000_000_000
)

// serverTools are the tools a server needs beyond Docker and devopsy
// (internals/releases.md), with what goes without each; a release refuses a server without
// a required one (toolsRefusal), and the others degrade. The door's (door) are project users',
// which --project-users add refuses without; an sbin one is looked for in /usr/sbin and /sbin
// too, outside a deploy user's PATH. Every lookup of them is missingTools.
var serverTools = []serverTool{
	{name: "tar", without: "no release can be uploaded", required: true},
	{name: "flock", without: "nothing that changes an environment runs", required: true},
	{name: "setsid", without: "a release snapshot's archive is not detached from the release's script"},
	{name: "mkfifo", without: "no sync runs"},
	{name: "tail", without: "only the traps protect a release after its switch (a tail that answers --version)"},
	{name: "sudo", without: "no project user can be added, nor reach Docker through the door", door: true},
	{name: "visudo", without: "no project user can be added: the door's sudo rules are checked with it", door: true, sbin: true},
	{name: "setfacl", without: "no project user can be added, nor given its files", door: true},
	{name: "chattr", without: "the activity log is neither append-only nor rotated", activity: true},
	{name: "logrotate", without: "the activity log is not rotated", activity: true, sbin: true},
}

// serverTool is one of serverTools: its name, what goes without it, whether a release refuses
// without it, whether project users need it, whether the activity log's rotation needs it
// (said as its refusal alone, never also as a tool missing), whether it lives in sbin.
type serverTool struct {
	name, without        string
	required             bool
	door, activity, sbin bool
}

// Which tools a lookup takes (missingTools): all but the activity log's rotation's (said as
// its refusal), the required ones, the door's, the rotation's.
func toolsSaid(t serverTool) bool    { return !t.activity }
func requiredTool(t serverTool) bool { return t.required }
func doorTool(t serverTool) bool     { return t.door }
func activityTool(t serverTool) bool { return t.activity }

// toolWithout is what goes without the tool name, as serverTools says.
func toolWithout(name string) string {
	for _, t := range serverTools {
		if t.name == name {
			return t.without
		}
	}
	return ""
}

// missingTools are the tools of serverTools that which takes and that are not there, in
// order: one not in PATH, nor in /usr/sbin or /sbin for an sbin one, and a tail that does not
// answer --version, as the scripts tell (followOutput: GNU's, or uutils').
func missingTools(which func(serverTool) bool) []string {
	var out []string
	for _, t := range serverTools {
		if which(t) && !toolThere(t) {
			out = append(out, t.name)
		}
	}
	return out
}

// toolThere says whether t is there, as missingTools looks.
func toolThere(t serverTool) bool {
	if _, err := exec.LookPath(t.name); err == nil {
		return t.name != "tail" || exec.Command("tail", "--version").Run() == nil
	}
	if t.sbin {
		for _, dir := range []string{"/usr/sbin", "/sbin"} {
			if fi, err := os.Stat(filepath.Join(dir, t.name)); err == nil && !fi.IsDir() && fi.Mode()&0o111 != 0 {
				return true
			}
		}
	}
	return false
}

// toolMissingWords is how --server-info and --server-setup say a tool of serverTools missing
// (name), "" for a name that is none of them, and whether it is the door's, which matters
// only on a server with project users.
func toolMissingWords(name string) (msg string, door bool) {
	for _, t := range serverTools {
		if t.name == name {
			return "the server has no " + t.name + ": " + t.without, t.door
		}
	}
	return "", false
}

// toolsFixText is the way out of a tool missing, its package, by the tools topic's steps
// (howto.Tools): the tools' refusal's fix (fixWords), a missing one's where it is warned of,
// a hint where the door's is only noted. The refusal's and the warnings' are one text, so a
// run says it once after the last of them (sharedLater).
const toolsFixText = "install what is missing with the system's packages"

// toolsFix is toolsFixText as a fix, as fixWords words the tools' refusal's.
var toolsFix = stepsFix(toolsFixText, howto.Tools)

// doorToolsFixText is the way out of a door's tool missing (sudo, visudo, setfacl), which
// only project users need, so by their topic's steps (howto.ProjectUsers), never the tools':
// a fix where it is warned of or refused, a hint where it is only noted.
const doorToolsFixText = "install sudo and acl with the system's packages"

// toolFix is the fix of a missing tool: the door's by doorToolsFixText, any other by toolsFix.
func toolFix(door bool) report.Remedy {
	if door {
		return stepsFix(doorToolsFixText, howto.ProjectUsers)
	}
	return toolsFix
}

// doorFacts are the server's door, nil with none: its space's mount, its users, whether its
// builders' config leaves their RUN steps with no DNS (buildersNoDNS), the host's
// listeners from read, the root read of the firewall ("" when none was made), and, with
// pieces, which of its host pieces differ from this devopsy's and sshd's state
// (doorPiecesStale).
func doorFacts(read string, pieces bool) *remote.DoorFacts {
	d, err := remote.ServerDoor()
	if err != nil || d == nil || d.Space == "" {
		return nil
	}
	f := &remote.DoorFacts{Space: d.Space, Users: len(d.Users), BuildersNoDNS: buildersNoDNS(d.Space)}
	if err := spaceGuarded(d.Space); err != nil {
		f.Unguarded = err.Error()
	}
	if read != "" {
		f.Listeners = remote.DoorListeners(read)
	}
	if pieces {
		h := setupHost{root: os.Getenv(remote.HostRootEnv)}
		host, unread := doorPiecesStale(h, false, false)
		f.Stale, f.SSHDBehind, f.SSHDRefuses, f.StaleUnread = doorPiecesNames(host.Stale), host.SSHDBehind, host.SSHDRefuses, unread
		f.NoSystemd = !systemdHere(h)
	}
	return f
}

// doorPiecesStale is what the host, under h's root, has of the door's pieces: those it has
// otherwise than this devopsy, its deploy user's, writes them (remote.DoorPieces), and sshd's
// state, read as root (hostRun.read), or why they could not be read. With build the util image
// is readied first (setup, add); without, they are read only where it is there already
// (--server-info). With check sshd's check of devopsy's drop-in runs too (remote.DoorHost's
// DropIn fields), which only the setup decides by. --project-users setup writes them.
func doorPiecesStale(h setupHost, build, check bool) (remote.DoorHost, string) {
	me, err := currentUser()
	if err != nil {
		return remote.DoorHost{}, err.Error()
	}
	pieces := remote.DoorPieces(me.Username, devopsyPath())
	var out, errOut bytes.Buffer
	// SYS_PTRACE and no AppArmor profile, or a /proc hiding other users' processes (the setup's
	// own) hides sshd's; SYS_ADMIN only for the drop-in's check, in a mount namespace of its own.
	run := hostRun{Ptrace: true, Mounts: check, Unconfined: true, Script: remote.DoorPiecesRead, Args: remote.DoorPiecesArgs(h.root, check, pieces), Stderr: &errOut}
	if err := run.read(context.Background(), build, "building devopsy's util image, to read the door's pieces on the host as root", &out, func(err error) error {
		return fmt.Errorf("its run as root: %w %s", err, strings.TrimSpace(errOut.String()))
	}); err != nil {
		return remote.DoorHost{}, err.Error()
	}
	host, err := remote.DoorPiecesStale(pieces, out.String())
	if err != nil {
		return remote.DoorHost{}, err.Error()
	}
	return host, ""
}

// doorPiecesNames are the names of pieces, as devopsy says them (remote.DoorPiece.Name).
func doorPiecesNames(pieces []remote.StalePiece) []string {
	names := make([]string, len(pieces))
	for i, p := range pieces {
		names[i] = p.Name()
	}
	return names
}

// doorStaleLines is the warning of the door's pieces stale on the host, each named, and what a
// sudo rule other than this devopsy's loses until it is written again: the op it keeps for the
// door's lines (remote.OpEnv).
func doorStaleLines(stale []string) []string {
	lines := append([]string{"the door's pieces on the host differ from this devopsy's"}, stale...)
	if slices.Contains(stale, remote.DoorSudoers) {
		lines = append(lines, "while the sudo rule differs, the door's lines in the activity log can lack their op: the rule on the host might not pass it to the door")
	}
	return lines
}

// buildersNoDNSWarning is what the builders' config in space, which sets the network mode mode
// with no dns setting (buildersNoDNS), leaves project users' builds without, and its fix: the
// setting, then the builders removed, since a builder keeps the config it was made with. Only
// the stopped ones are, never one a build runs on.
func buildersNoDNSWarning(space, mode string) ([]string, report.Remedy) {
	config := buildersConfigOf(space)
	return []string{"the RUN steps of project users' builds have no DNS",
			config + " sets networkMode to " + mode + ", where Docker's DNS does not answer, and has no [dns] section",
			"a builder already made keeps the config it was made with, and one removed is made again by its project's next build, with an empty cache"},
		report.Fix("in that file, add a [dns] section whose nameservers the builds can reach (for example nameservers = [\"192.0.2.53\"]), then, as the deploy user and between builds, remove the builders, which skips any with a build running:",
			"env "+remote.QuoteWord("BUILDX_CONFIG="+door.BuildxConfigOf(space))+" docker buildx rm --all-inactive --force")
}

// sshdBehindLines is the warning of an sshd that has not read its config since it last changed
// (remote.DoorHost.SSHDBehind), as --server-info and --project-users add say it.
func sshdBehindLines() []string {
	return []string{remote.SSHDBehindMsg + ": " + remote.SSHDConfig + " or a file in " + path.Dir(remote.DoorSSHDropIn),
		"until it does, project users log in by the settings it read before, or not at all where it read none"}
}

// sshdRefusesWarning is the warning of an sshd that refuses its config (remote.DoorHost.
// SSHDRefuses, said what it said), as --server-info and --project-users add say it, and its fix.
func sshdRefusesWarning(said string) ([]string, report.Remedy) {
	return []string{remote.SSHDRefusesMsg(said), "its next reload or start ends every new login, and devopsy reloads it for none of the door's changes"},
		report.Fix(remote.SSHDRefusesFix, remote.SSHDRefusesCommand)
}

// sshdReloadFix is the way to have sshd read the door's drop-in: the setup, which reloads it
// through systemd, or by hand on a host whose init is not systemd.
func sshdReloadFix(ref string, systemd bool) report.Remedy {
	if !systemd {
		return report.Fix(remote.SSHDReloadByHand)
	}
	return setupOffer(report.Fix, ref, "have devopsy reload sshd, which keeps open sessions:")
}

// doorPiecesFix is the way to write the door's pieces as this devopsy does: the setup.
func doorPiecesFix(ref string) report.Remedy {
	return setupOffer(report.Fix, ref, "write them as this devopsy does:")
}

// procMounts is the file a host's mounts are read from, /proc's options among them, under the
// host root (setupHost) in tests.
const procMounts = "/proc/mounts"

// mountEntry is one line of a /proc/mounts text: where it is mounted, its type and options.
type mountEntry struct {
	point, fstype string
	opts          []string
}

// parseMounts is a /proc/mounts text's mounts, in its order, each mount point as the kernel
// escapes it (\040 a space, \011 a tab, \012 a newline, \134 a backslash) read back.
func parseMounts(text string) []mountEntry {
	var ms []mountEntry
	for _, line := range strings.Split(text, "\n") {
		f := strings.Fields(line)
		if len(f) < 4 {
			continue
		}
		ms = append(ms, mountEntry{point: unescapeMount(f[1]), fstype: f[2], opts: strings.Split(f[3], ",")})
	}
	return ms
}

// unescapeMount reads back a field of /proc/mounts, whose \ooo is the byte of that octal.
func unescapeMount(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+4 <= len(s) {
			if n, err := strconv.ParseUint(s[i+1:i+4], 8, 8); err == nil {
				b.WriteByte(byte(n))
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// mountOf is the mount path p is on: the last listed of the longest mount point holding it,
// which a path there reaches.
func mountOf(ms []mountEntry, p string) (mountEntry, bool) {
	var found mountEntry
	ok := false
	for _, m := range ms {
		in := m.point == "/" || p == m.point || strings.HasPrefix(p, strings.TrimSuffix(m.point, "/")+"/")
		if in && (!ok || len(m.point) >= len(found.point)) {
			found, ok = m, true
		}
	}
	return found, ok
}

// opt is the mount's option key: its value after = ("" for a flag), and whether it is there.
func (m mountEntry) opt(key string) (string, bool) {
	for _, o := range m.opts {
		if o == key {
			return "", true
		}
		if v, ok := strings.CutPrefix(o, key+"="); ok {
			return v, true
		}
	}
	return "", false
}

// procMount is the proc mount on /proc in a /proc/mounts text, false with none.
func procMount(mounts string) (mountEntry, bool) {
	m, ok := mountOf(parseMounts(mounts), "/proc")
	return m, ok && m.point == "/proc" && m.fstype == "proc"
}

// procHidePID is /proc's hidepid in mounts, a /proc/mounts text, as the kernel prints it
// (invisible, noaccess or ptraceable since Linux 5.8, 2 or 1 before it), "off" for a /proc
// with none, which the kernel then leaves out, and "" with no proc mount on /proc. The last
// mount on /proc is the one a path there reaches.
func procHidePID(mounts string) string {
	m, ok := procMount(mounts)
	if !ok {
		return ""
	}
	if v, ok := m.opt("hidepid"); ok {
		return v
	}
	return "off"
}

// processesHidden says whether hidepid keeps a user from what other users' processes run, by
// the one judgment (setup.Hiding).
func processesHidden(hidepid string) bool { return setup.Hiding(hidepid) }

// processesShown says whether hidepid, as procHidePID reads it, shows a project user every other
// user's processes; "" is unknown (an older server's facts, no /proc mount), never said.
func processesShown(hidepid string) bool { return hidepid != "" && !processesHidden(hidepid) }

// projectUsersSetup is what --project-users setup sets offered as kind (report.Fix, else
// report.Hint): the setup on ref, the server as typed, its placeholder where it is "", then topic's
// steps as a hint for doing it by hand.
func projectUsersSetup(kind func(string, ...string) report.Remedy, ref string, topic howto.Name) []report.Remedy {
	return []report.Remedy{setupOffer(kind, ref, "set the server up for project users:"),
		byHandHint("set it up", topic)}
}

// setupCommand is --server-setup on ref, the server's address, its placeholder with none known:
// the one form of the setup a fix or a refusal offers (setupFix).
func setupCommand(ref string) report.Offered { return remote.ServerCommand(ref, "--server-setup") }

// setupFix is kind offering --server-setup on ref (setupCommand) under text, what it does there.
func setupFix(kind func(string, ...string) report.Remedy, ref, text string) report.Remedy {
	return report.Offer(kind, text, setupCommand(ref))
}

// setupOffer is the one offer of --project-users setup on ref, the server's address, its
// placeholder with none known, its text what it does there.
func setupOffer(kind func(string, ...string) report.Remedy, ref, text string) report.Remedy {
	return report.Offer(kind, text, remote.ServerCommand(ref, "--project-users setup"))
}

// processesShownWarning is the one wording, in --server-info and --project-users add, of a host
// that shows project users every other user's processes (processesShown), its fixes on ref
// (projectUsersSetup).
func processesShownWarning(ref string) (msg, detail string, fixes []report.Remedy) {
	return "/proc shows project users every other user's processes (no hidepid)",
		"their command lines can hold a secret",
		projectUsersSetup(report.Fix, ref, howto.Processes)
}

// processesShownNote is the same on a server with no project user, where it only matters once
// one is added: the setup a hint.
func processesShownNote(ref string) (msg string, hints []report.Remedy) {
	return "/proc shows every user's processes (no hidepid), which matters once the server has project users",
		projectUsersSetup(report.Hint, ref, howto.Processes)
}

// warnProcesses says on l what --project-users setup would of /proc at h (procHidingAt, groups
// the group lookup): processesShownWarning where it shows project users every other user's
// processes, the setup's refusal where it hides them another way the setup refuses, in the
// setup's words, nothing where it hides them as the setup leaves them or cannot tell.
func warnProcesses(l *report.Logger, h setupHost, ref string, groups groupLookup) {
	p, refused := procHidingAt(h, groups)
	switch {
	case processesShown(p.HidePID):
		msg, detail, fixes := processesShownWarning(ref)
		l.Say(report.WarnLevel, msg, []string{detail}, fixes...)
	case refused != nil:
		l.Say(report.WarnLevel, refused.Message, nil, fixWords(*refused)...)
	}
}

// doorFirewallLoad loads the project users' firewall through run (remote.FirewallInstall's, as
// root on the host through the util image) and says what of the chains it read is not as
// devopsy loads them. A failure the run said itself (scriptExit) comes back as the outcome
// alone (saidAbove): one error per failure.
func doorFirewallLoad(run hostRun) ([]string, error) {
	_, wrong, err := firewallJudged(context.Background(), run, true, true)
	if scriptExit(err) {
		return nil, saidAbove{msg: "the project users' firewall did not load: nothing else changed"}
	}
	return wrong, err
}

// refusedOffLinux refuses flag without a server (reading what, of the server it runs on) off
// Linux, true when it did: servers are Linux, and elsewhere (the operator's Mac) what it reads
// is half missing or another machine's (Docker's VM).
func refusedOffLinux(flag, what string) bool {
	if runtime.GOOS == "linux" {
		return false
	}
	report.Default().Say(report.ErrorLevel, flag+" without a server reads "+what+", and this is "+runtime.GOOS, nil,
		report.Fix("name the server before it "+report.Example("@vm1:")))
	return true
}

// runServerInfo implements devopsy [@<server>] --server-info [--json |
// --borders | --no-borders]:
// the facts the server's devopsy reports, or this machine's without a
// target, each with what needs attention in it, warned with its fix;
// serverInfoWarned when anything was.
func runServerInfo(t *remote.Target, args []string) int {
	mode, code := reportArgs(t, "--server-info", args, os.Stdout, nil)
	if code >= 0 {
		return code
	}
	if t == nil {
		if refusedOffLinux("--server-info", "the Linux server it runs on") {
			return 1
		}
		info, err := serverFacts()
		if err != nil {
			return failErr(err)
		}
		r := serverReport{Facts: info, Entries: serverInfoReport(info, "", "", version, time.Now())}
		head := "this machine"
		if name, err := os.Hostname(); err == nil {
			head += " (" + name + ")"
			r.Host = name
		}
		return r.print(os.Stdout, styleFor(os.Stdout), head, mode)
	}
	// The facts' first byte is when the server's clock is compared: the
	// session's end comes after.
	out := &firstWrite{}
	code, err := remote.Call{Target: t, Script: remote.ServerInfoScript(t), Stdin: bytes.NewReader(nil), Stdout: out}.Run(context.Background())
	if err != nil {
		return failErr(err)
	}
	if code != 0 {
		return code
	}
	var info remote.ServerInfo
	if err := json.Unmarshal(out.buf.Bytes(), &info); err != nil {
		report.Fail(fmt.Errorf("the server's devopsy answered what this one cannot read: %w", err))
		return 1
	}
	ref := remote.ServerRef(t)
	head := "@" + ref
	if ref != t.Host+":" {
		head += " (" + t.Host + ")"
	}
	r := serverReport{Server: ref, Host: t.Host, Facts: info, Entries: serverInfoReport(info, t.Host, ref, version, out.at)}
	return r.print(os.Stdout, styleFor(os.Stdout), head, mode)
}

// firstWrite is a buffer that keeps when its first write came. The buffer
// is a named field: embedded, its ReadFrom would take exec.Cmd's io.Copy
// around Write.
type firstWrite struct {
	buf bytes.Buffer
	at  time.Time
}

func (w *firstWrite) Write(p []byte) (int, error) {
	if w.at.IsZero() {
		w.at = time.Now()
	}
	return w.buf.Write(p)
}

// syslogWords are --server-info's line of the activity log's copy to syslog, by its state
// (setup.ActivityFact.Syslog): none where nothing listens, which W0019 says (setupItems), and
// none from a server before the copy.
var syslogWords = map[string]string{
	activity.SyslogCopied:     "activity log copied to syslog (" + activity.SyslogPath + ")",
	activity.SyslogNone:       "activity log not copied to syslog: no socket at " + activity.SyslogPath,
	activity.SyslogNoDatagram: "activity log not copied to syslog: the socket at " + activity.SyslogPath + " takes no datagrams",
	activity.SyslogOff:        "activity log not copied to syslog: the deploy user's config.yaml sets activity: syslog: false",
}

// serverReport is what --server-info shows and --server-info --json
// prints.
type serverReport struct {
	// Server is the server as typed (remote.ServerRef), empty for this
	// machine; Host where it is, this machine's name.
	Server string            `json:"server,omitempty"`
	Host   string            `json:"host,omitempty"`
	Facts  remote.ServerInfo `json:"facts"`
	// Entries are what --server-info shows of the facts, in order, each
	// warning under its key, after its facts (orderWarnings) or under the row it is about.
	Entries []remote.StatusEntry `json:"entries"`
	// Attention says something is at StatusWarning: it exits 3.
	Attention bool `json:"attention"`
}

// print shows r on w in st under heading, or prints it as JSON:
// serverInfoWarned when something needs attention.
func (r *serverReport) print(w io.Writer, st style, heading string, mode reportMode) int {
	r.Attention = entriesWarn(r.Entries)
	code := 0
	if r.Attention {
		code = serverInfoWarned
	}
	if mode == jsonReport {
		// In the order the text prints them (ordered), which orders the
		// entries as the report built them.
		r.Entries = copyableEntries(orderWarnings(r.Entries))
		if err := printJSON(w, r); err != nil {
			return failErr(err)
		}
		return code
	}
	fmt.Fprintln(w, st.name(report.Copyable(heading)))
	tab := newEntryTable(w, st)
	tab.borders, tab.wide = mode == boxedReport, terminalWidth(w)
	tab.print(r.Entries)
	return code
}

// serverInfoReport is what --server-info shows of info, for the server
// host (as an address's server part) and ref (as typed, for fixes:
// remote.ServerRef), both empty for this machine's; local is this
// devopsy's version, now when the facts came: what ages count from and
// the server's clock (info.Time) is compared with. Its entries are in
// four sections: the server's own and devopsy's install (ownSections'
// keys and order), its projects (projectEntries, with what leftEntries
// finds of each), and the leftovers that are the server's.
func serverInfoReport(info remote.ServerInfo, host, ref, local string, now time.Time) []remote.StatusEntry {
	// ref is "" on the server itself (onServerRemedy), where a server's command takes the
	// session's address.
	server := serverOr(ref)
	var es []remote.StatusEntry
	key := ""
	// row adds a line under k, more one under the last row's key.
	row := func(k, value string) {
		key = k
		es = append(es, remote.StatusEntry{Level: remote.StatusInfo, Key: k, Lines: []string{value}})
	}
	more := func(value string) { row(key, value) }
	// warn adds a warning under the last row's key, with its fixes; note
	// a line said with its fixes, never warned.
	warn := func(msg string, fixes ...report.Remedy) {
		es = append(es, remote.StatusEntry{Level: remote.StatusWarning, Key: key, Lines: []string{msg}, Remedies: fixes})
	}
	// A project user's (its docker the door's) is read by who can only pass on what the
	// server's admin fixes.
	projectUser := info.Docker.Door
	note := func(msg string, fixes ...report.Remedy) {
		if projectUser {
			fixes = nil
		}
		es = append(es, remote.StatusEntry{Level: remote.StatusInfo, Key: key, Lines: []string{msg}, Remedies: fixes})
	}
	// forAdmin warns of what only the server's admin fixes, by its code: with its fixes to
	// the admin, to a project user with the code to pass on and no remedy.
	forAdmin := func(c report.Code, details []string, fixes ...report.Remedy) {
		lines := append([]string{c.Msg()}, details...)
		if projectUser {
			lines, fixes = append(lines, c.ForAdmin()), nil
		}
		es = append(es, remote.StatusEntry{Level: remote.StatusWarning, Key: key, Lines: lines, Remedies: fixes})
	}

	// devopsy and the release settings.
	v := info.Version
	if local != info.Version {
		v += " (" + vocab.Operator.Poss + " " + local + ")"
	}
	row("version", v)
	if ref != "" && update.Newer(local, info.Version) {
		forAdmin(report.OlderDevopsy, []string{"the server's " + info.Version + ", " + vocab.Operator.Poss + " " + local},
			report.Fix("", "devopsy @"+ref+" --upgrade"), report.Fix("", "devopsy @"+ref+" --match-server-version"))
	}
	// The facts are judged here: an older local devopsy reads a field it does not know (a
	// renamed one) as missing, and warns of what the server has. The fix is the operator's own,
	// a project user's too.
	if ref != "" && update.Newer(info.Version, local) {
		es = append(es, remote.StatusEntry{Level: remote.StatusWarning, Key: key,
			Lines:    []string{"the devopsy " + vocab.Operator.On + " is older than the server's", "the server's " + info.Version + ", " + vocab.Operator.Poss + " " + local + ": what it does not know of the server's facts reads as missing"},
			Remedies: []report.Remedy{report.Fix("", "devopsy @"+ref+" --match-server-version")}})
	}
	row("releases", fmt.Sprintf("%s, keep %d (at most %d)", info.Root, info.Keep, info.MaxKeep))
	snaps := "in each environment's directory"
	if info.SnapshotRoot != "" {
		snaps = info.SnapshotRoot
	}
	snaps += fmt.Sprintf(", keep at most %d", info.SnapshotMaxKeep)
	if info.MirrorsOff {
		snaps += ", no mirrors"
	}
	row("snapshots", snaps)

	// The machine.
	var sys []string
	for _, s := range []string{info.OS, info.Kernel, info.Arch} {
		if s != "" {
			sys = append(sys, s)
		}
	}
	row("system", strings.Join(sys, ", "))
	var hw []string
	hw = append(hw, plural(info.CPUs, "CPU"))
	if info.MemTotal > 0 {
		hw = append(hw, fmt.Sprintf("%s memory (%s available)", report.Bytes(info.MemTotal), report.Bytes(info.MemAvailable)))
	}
	if info.SwapTotal > 0 {
		hw = append(hw, report.Bytes(info.SwapTotal)+" swap")
	} else {
		hw = append(hw, "no swap")
	}
	if info.Load != "" {
		hw = append(hw, "load "+info.Load)
	}
	if info.Uptime > 0 {
		hw = append(hw, "up "+duration(time.Duration(info.Uptime*float64(time.Second))))
	}
	more(strings.Join(hw, ", "))
	// Against the operator's clock, which a laptop or CI keeps
	// synchronized: off by the way's one-way time at most.
	clock := map[string]string{"yes": "synchronized", "no": "not synchronized"}[info.NTP]
	off := ""
	if info.Time != 0 {
		off = clockOffset(time.Unix(0, info.Time).Sub(now))
		clock = strings.TrimPrefix(clock+", "+off, ", ")
	}
	if clock != "" {
		more("clock: " + clock)
	}
	if info.NTP == "no" {
		why := "certificates and logs need it synchronized"
		if off != "" {
			why = off + ": " + why
		}
		fixes := []report.Remedy{report.Fix("as root:", "timedatectl set-ntp true")}
		if info.NTPService == "yes" {
			// Its time service runs and no server answers it: a network
			// that blocks NTP (UDP 123) out.
			ntp := "NTP=" + report.TimeServerPlaceholder.Word
			fixes = []report.Remedy{
				report.Hint("its time service runs and no time server answers (UDP 123 blocked out?); what it tried:", "timedatectl timesync-status"),
				report.Fix(report.Naming("as root, write this line under [Time] in a .conf file in /etc/systemd/timesyncd.conf.d/:", report.TimeServerPlaceholder) + " " + ntp + " (one the network reaches; with chrony, in its sources instead)"),
			}
		}
		forAdmin(report.ClockUnsynced, []string{why}, fixes...)
	}
	// Memory the kernel keeps from the rest, which MemTotal leaves out
	// (kdump's) or counts (Kexec HandOver's).
	var kept []string
	if info.KHOScratch > 0 {
		kept = append(kept, report.Bytes(info.KHOScratch)+" for Kexec HandOver")
	}
	if info.CrashKernel > 0 {
		kept = append(kept, report.Bytes(info.CrashKernel)+" for kdump")
	}
	if len(kept) > 0 {
		more("kernel keeps " + strings.Join(kept, ", "))
	}
	if info.KHOScratch > 0 {
		forAdmin(report.KexecHandOver, []string{"it keeps " + report.Bytes(info.KHOScratch) + ": the kernel's own allocations can run out with memory free (an initramfs out of memory, a deadlocked kernel)"},
			stepsFix("kho=off on the kernel's command line, then a reboot", howto.KexecHandOver))
	}
	if info.CrashKernel > 0 {
		note("kdump keeps "+report.Bytes(info.CrashKernel)+" of memory for its crash kernel, which nothing else may use",
			stepsHint("without crash dumps: crashkernel= taken off the kernel's command line and kdump's service disabled, then a reboot", howto.Kdump))
	}
	if info.RebootRequired {
		// Named by its flag, as what waits for it says it (pendingWords): devopsy among the
		// packages when the setup asked for it.
		why := remote.RebootRequired
		if len(info.RebootPackages) > 0 {
			why += ", for " + strings.Join(info.RebootPackages, ", ")
		}
		forAdmin(report.RebootNeeded, []string{why}, rebootFix(server))
	}

	if dr := info.Door; dr != nil {
		row("door", dr.Space+", "+plural(dr.Users, "project user"))
		if dr.Unguarded != "" {
			es = append(es, remote.StatusEntry{Level: remote.StatusWarning, Key: key, Lines: []string{report.SpaceUnguarded.Msg(), dr.Unguarded + ", so the door refuses every request"},
				Remedies: projectUsersSetup(report.Fix, server, howto.ProjectUsers)})
		}
		if dr.SSHDRefuses != "" {
			lines, fix := sshdRefusesWarning(dr.SSHDRefuses)
			es = append(es, remote.StatusEntry{Level: remote.StatusWarning, Key: key, Lines: lines, Remedies: []report.Remedy{fix}})
		}
		if dr.SSHDBehind {
			es = append(es, remote.StatusEntry{Level: remote.StatusWarning, Key: key, Lines: sshdBehindLines(), Remedies: []report.Remedy{sshdReloadFix(server, !dr.NoSystemd)}})
		}
		if len(dr.Stale) > 0 {
			es = append(es, remote.StatusEntry{Level: remote.StatusWarning, Key: key, Lines: doorStaleLines(dr.Stale), Remedies: []report.Remedy{doorPiecesFix(server)}})
		}
		if dr.StaleUnread != "" {
			warn("the door's pieces on the host were not checked: " + dr.StaleUnread)
		}
		if dr.BuildersNoDNS != "" && dr.Users > 0 {
			lines, fix := buildersNoDNSWarning(dr.Space, dr.BuildersNoDNS)
			es = append(es, remote.StatusEntry{Level: remote.StatusWarning, Key: key, Lines: lines, Remedies: []report.Remedy{fix}})
		}
		if len(dr.Listeners) > 0 {
			es = append(es, remote.StatusEntry{Level: remote.StatusWarning, Key: key, Lines: append([]string{"every container reaches what the host listens on beyond loopback"}, dr.Listeners...),
				Remedies: []report.Remedy{report.Fix("make each listen on 127.0.0.1, which no container reaches")}})
		}
	}

	// Docker, and what the setup refuses of what it answers (dockerAnswers), said here only.
	d := info.Docker
	sayDocker := func() {
		for _, r := range dockerAnswers(d) {
			warn(r.Message, fixWords(r)...)
		}
	}
	switch {
	case d.Door:
		key = "docker"
		more("the server's admin's, through the door")
	case d.Error != "":
		key = "docker"
		sayDocker()
	default:
		parts := []string{d.Version}
		if d.Compose != "" {
			parts = append(parts, "compose "+d.Compose)
		}
		if d.Buildx != "" {
			parts = append(parts, "buildx "+d.Buildx)
		}
		store := "classic image store"
		if d.Containerd {
			store = "containerd image store"
		}
		parts = append(parts, store+" ("+d.Driver+")")
		if d.Cgroup != "" {
			parts = append(parts, "cgroup "+d.Cgroup)
		}
		row("docker", strings.Join(parts, ", "))
		sayDocker()
		// Docker lists apparmor whenever the kernel has it, and then loads
		// its profile with apparmor_parser: without it no container
		// starts ("the docker-default profile could not be loaded").
		security := "security: " + strings.Join(d.Security, " ")
		if !info.AppArmor {
			security += " (no AppArmor in this kernel)"
		}
		more(security)
		if info.AppArmor && !info.AppArmorParser {
			warn("the kernel has AppArmor and the server has no apparmor_parser: Docker cannot load its profile, so containers fail to start",
				report.Fix("install the apparmor package, as root"))
		}
		logs := "logs: " + d.LogDriver
		if d.LogOptsKnown {
			for _, k := range sortedKeysOf(d.LogOpts) {
				logs += " " + k + "=" + d.LogOpts[k]
			}
		} else {
			logs += " (daemon.json unreadable)"
		}
		more(logs)
		// The setup's logs part covers it where it was judged, and stays silent on a value kept.
		judged := info.Setup != nil && info.Setup.DaemonError == ""
		if !judged && d.LogDriver == "json-file" && d.LogOptsKnown && d.LogOpts["max-size"] == "" {
			warn("containers' logs grow without a limit (json-file without max-size) until the disk is full",
				report.Fix(`"log-opts": {"max-size": "20m", "max-file": "5"} in /etc/docker/daemon.json, then restart Docker, as root: containers created after it get it`))
		}
		// Where Docker keeps its data, which disks then names alone: before the proxies, whose
		// notes end the key's facts.
		var data []string
		for _, disk := range info.Disks {
			for _, p := range disk.Paths {
				switch what, path, _ := strings.Cut(p, "="); what {
				case "docker":
					data = append(data, "data: "+path)
				case "containerd":
					data = append(data, what+": "+path)
				}
			}
		}
		if len(data) > 0 {
			more(strings.Join(data, ", "))
		}
		if d.Proxy != "" {
			more("proxy: " + d.Proxy)
		}
		// The proxy containers get, and the loopback a request to the container itself would send
		// there: curl and libcurl do unless noProxy names it (an app calling itself on localhost).
		// A note, not a warning: Go and most checks never do, and nothing devopsy runs needs it.
		for _, p := range d.ClientProxies {
			line := "containers' proxy: " + p.Proxy
			if p.For != "default" {
				line += " (for " + p.For + ")"
			}
			more(line)
			if left := loopbackProxied(p.NoProxy); len(left) > 0 {
				note("its noProxy leaves "+strings.Join(left, ", ")+" to the proxy: an app's request to itself there goes through it (curl and libcurl send localhost unless noProxy names it)",
					stepsHint("add "+strings.Join(left, ",")+" to noProxy in "+p.File+", as the deploy user: containers created after it get it", howto.Proxy))
			}
		}
		// One proxy without the other: the containers' requests out going direct while Docker's
		// pulls go through it, or the reverse. On a network whose only way out is the proxy,
		// what goes direct fails. The containers' is config.json's proxies.default: an entry for
		// another daemon gives this server's none.
		containers := slices.ContainsFunc(d.ClientProxies, func(p remote.ClientProxy) bool { return p.For == "default" })
		switch {
		case d.Proxy != "" && !containers:
			warn("Docker's daemon pulls through a proxy and the deploy user's containers get none: their requests to the Internet go direct",
				stepsFix("give the deploy user's Docker client the proxy (config.json's proxies)", howto.Proxy))
		case d.Proxy == "" && containers:
			warn("the deploy user's containers get a proxy and Docker's daemon none: its pulls go direct",
				stepsFix("give Docker's daemon the proxy, as root", howto.Proxy))
		}
	}

	// The server's setup, as --server-setup judges it.
	if info.Setup != nil {
		es = append(es, setupInfoEntries(*info.Setup, d, server)...)
	}

	// /proc's processes, under setup: --project-users setup sets them. A warning only where a
	// project user is there to read them: without one every login is the deploy user's or an
	// admin's, and it is a line to know before adding one.
	key = "setup"
	users := info.Door != nil && info.Door.Users > 0
	switch r := info.ProcRefused; {
	case processesShown(info.HidePID) && users:
		msg, detail, fixes := processesShownWarning(server)
		es = append(es, remote.StatusEntry{Level: remote.StatusWarning, Key: key, Lines: []string{msg, detail}, Remedies: fixes})
	case processesShown(info.HidePID):
		msg, hints := processesShownNote(server)
		note(msg, hints...)
	// /proc hidden another way, judged as --project-users setup judges it, in its words.
	case r != nil && users:
		warn(r.Message, fixWords(*r)...)
	case r != nil:
		note(r.Message, report.Hint(r.Fix))
	}

	// The door's settings that do not read: no project user's request is answered.
	if info.DoorUnread != "" {
		key = "door"
		forAdmin(report.DoorConfigUnread, []string{info.DoorUnread})
	}

	// What a project user can only pass on: by its code, no remedy it could take.
	for _, id := range info.ForAdmin {
		if c, ok := report.CodeOf(id); ok {
			es = append(es, remote.StatusEntry{Level: remote.StatusWarning, Key: "admin", Lines: []string{c.Msg(), c.ForAdmin()}})
		}
	}

	// The disks.
	release := -1
	snapshotDisk := -1
	for i, disk := range info.Disks {
		for _, p := range disk.Paths {
			what, _, _ := strings.Cut(p, "=")
			if what == "releases" {
				release = i
			}
			if what == "snapshots" {
				snapshotDisk = i
			}
		}
		reflinks := map[string]string{"yes": "reflinks", "no": "no reflinks"}[disk.Reflinks]
		key = "disks"
		es = append(es, judgeDisk(disk, info.SnapshotRoot, ref).entries("", reflinks, false)...)
		if disk.Reflinks == "no" {
			// The mirror is the project's to take, data on XFS the admin's.
			fixes := []report.Remedy{reflinkFix(info.MirrorsOff)}
			if !projectUser {
				fixes = append(fixes, stepsHint("what data on XFS takes", howto.XFS))
			}
			warn("the release root's filesystem ("+disk.Type+") makes no reflinks: a snapshot, and a release snapshot, keep its services stopped for the whole copy", fixes...)
		}
	}
	if info.SnapshotRoot != "" && snapshotDisk >= 0 && snapshotDisk == release {
		forAdmin(report.SnapshotOnData, []string{info.SnapshotRoot + ": a volume meant for it is not mounted, or the snapshots go down with the data's disk"},
			report.Fix("mount the backup volume on "+info.SnapshotRoot))
	}

	// Tools. The door's, with no project user, are a line to know before adding one, as a
	// /proc without hidepid is: --project-users add refuses without them.
	key = "tools"
	projectUsers := info.Door != nil && info.Door.Users > 0
	for _, name := range info.Missing {
		switch msg, door := toolMissingWords(name); {
		case msg == "":
		case door && !projectUsers && !projectUser:
			note(msg, stepsHint(doorToolsFixText, howto.ProjectUsers))
		default:
			forAdmin(report.ToolMissing, []string{msg}, toolFix(door))
		}
	}

	// The server's own and devopsy's, in their sections' order, each key's entries kept in theirs.
	for i := range es {
		es[i].Section = ownSection(es[i].Key)
	}
	slices.SortStableFunc(es, func(a, b remote.StatusEntry) int { return cmp.Compare(ownKeyRank(a.Key), ownKeyRank(b.Key)) })
	groups, top := projectEntries(info, host, ref, now)
	leftGroups, leftovers := leftEntries(info, host, ref)
	if len(top) == 0 && len(groups) == 0 && len(leftGroups) == 0 {
		top = append(top, remote.StatusEntry{Level: remote.StatusInfo, Section: "projects", Lines: []string{"none"}})
	}
	es = append(es, top...)
	for _, p := range slices.SortedFunc(maps.Keys(mergeKeys(groups, leftGroups)), byName) {
		es = append(es, projectRows(append(groups[p], leftGroups[p]...))...)
	}
	return append(es, leftovers...)
}

// byName orders names as people count them, projects' and environments'
// alike: ignoring case, a run of digits by its number (pr-7 before
// pr-24), then as they are written.
func byName(a, b string) int {
	x, y := strings.ToLower(a), strings.ToLower(b)
	for x != "" && y != "" {
		cx, restX := nameChunk(x)
		cy, restY := nameChunk(y)
		digits := cx[0] >= '0' && cx[0] <= '9' && cy[0] >= '0' && cy[0] <= '9'
		if digits {
			nx, ny := strings.TrimLeft(cx, "0"), strings.TrimLeft(cy, "0")
			if c := cmp.Or(cmp.Compare(len(nx), len(ny)), cmp.Compare(nx, ny)); c != 0 {
				return c
			}
		} else if c := cmp.Compare(cx, cy); c != 0 {
			return c
		}
		x, y = restX, restY
	}
	return cmp.Or(cmp.Compare(len(x), len(y)), cmp.Compare(a, b))
}

// nameChunk is s's first run of digits, or of anything else, and the rest.
func nameChunk(s string) (chunk, rest string) {
	digit := func(r byte) bool { return r >= '0' && r <= '9' }
	i := 1
	for i < len(s) && digit(s[i]) == digit(s[0]) {
		i++
	}
	return s[:i], s[i:]
}

// envParents are the environments of envs whose parent is one of envs, by path, each its
// parent's name, in its project and instance. When the child's last sync was from the parent
// its current release names (DEVOPSY_PARENT_TARGET), the sync's own finding decides: on this
// server, the environment of that address's [<instance>/]<environment>, however the server was
// spelled; on another, none. Else the one whose current release was made for that address
// (DEVOPSY_TARGET), as the two releases resolved it. A chain that comes back on itself, which
// no config resolves but a project user's tree can say, nests none of its environments.
func envParents(envs []remote.Environment) map[string]string {
	at := map[string]string{} // <project>/<address>: the path released for it
	for _, e := range envs {
		project, _, _ := strings.Cut(e.Path, "/")
		if h := parseStatus(e.Status); h.target != "" {
			at[project+"/"+h.target] = e.Path
		}
	}
	up := map[string]string{} // path: its parent's path
	for _, e := range envs {
		project, _, _ := strings.Cut(e.Path, "/")
		h := parseStatus(e.Status)
		p, ok := at[project+"/"+h.parent]
		if h.parent != "" && h.syncedFrom == h.parent {
			// An address's environment part follows its last colon: none is in a name.
			p, ok = project+"/"+h.parent[strings.LastIndex(h.parent, ":")+1:], h.syncedWhere == "same"
			ok = ok && slices.ContainsFunc(envs, func(o remote.Environment) bool { return o.Path == p })
		}
		if ok && h.parent != "" && p != e.Path && path.Dir(p) == path.Dir(e.Path) {
			up[e.Path] = p
		}
	}
	out := map[string]string{}
	for child, p := range up {
		seen := map[string]bool{child: true}
		for q := p; q != ""; q = up[q] {
			if seen[q] {
				p = ""
				break
			}
			seen[q] = true
		}
		if p != "" {
			out[child] = path.Base(p)
		}
	}
	return out
}

// projectRows are a project's entries in the order it shows them: its
// heading's first, then each row and each instance by name, an
// instance's heading first in it and its rows by name, what is left of
// a gone environment among the live ones, each row's entries (its
// warning, what is left beside it) kept together and in their order.
func projectRows(es []remote.StatusEntry) []remote.StatusEntry {
	// A row is its name's, else its key's, in its instance.
	rowOf := func(e remote.StatusEntry) string { return cmp.Or(e.Name, e.Key) }
	// A block is an instance's (its heading and rows), else one row of no instance's.
	type block struct {
		instance bool
		name     string // the instance's, else the row's
		heads    []remote.StatusEntry
		rows     [][]remote.StatusEntry
	}
	var head []remote.StatusEntry
	var blocks []*block
	blockOf := func(e remote.StatusEntry) *block {
		in, name := e.Instance != "", cmp.Or(e.Instance, rowOf(e))
		if i := slices.IndexFunc(blocks, func(b *block) bool { return b.instance == in && b.name == name }); i >= 0 {
			return blocks[i]
		}
		blocks = append(blocks, &block{instance: in, name: name})
		return blocks[len(blocks)-1]
	}
	for _, e := range es {
		if e.Head && e.Instance == "" {
			head = append(head, e)
			continue
		}
		b := blockOf(e)
		if e.Head {
			b.heads = append(b.heads, e)
			continue
		}
		if i := slices.IndexFunc(b.rows, func(r []remote.StatusEntry) bool { return rowOf(r[0]) == rowOf(e) }); i >= 0 {
			b.rows[i] = append(b.rows[i], e)
			continue
		}
		b.rows = append(b.rows, []remote.StatusEntry{e})
	}
	slices.SortStableFunc(blocks, func(a, b *block) int { return byName(a.name, b.name) })
	for _, b := range blocks {
		slices.SortStableFunc(b.rows, func(x, y []remote.StatusEntry) int { return byName(rowOf(x[0]), rowOf(y[0])) })
	}
	// Each row with its children's after it (Parent), in its instance or out of any, a row
	// whose parent has no row there at the top: out of an instance each row is a block.
	var rows [][]remote.StatusEntry
	for _, b := range blocks {
		if !b.instance {
			rows = append(rows, b.rows...)
		}
	}
	for _, b := range blocks {
		if b.instance {
			head = append(head, b.heads...)
			head = append(head, underParents(b.rows, rowOf)...)
			continue
		}
		if r := b.rows[0]; !slices.ContainsFunc(rows, func(o []remote.StatusEntry) bool { return rowOf(o[0]) == r[0].Parent }) {
			head = append(head, b.heads...)
			head = append(head, underParents(slices.Insert(childrenOf(rows, rowOf(r[0]), rowOf), 0, r), rowOf)...)
		}
	}
	return head
}

// childrenOf are rows' descendants of the row named parent (Parent), at any depth.
func childrenOf(rows [][]remote.StatusEntry, parent string, rowOf func(remote.StatusEntry) string) [][]remote.StatusEntry {
	var out [][]remote.StatusEntry
	for _, r := range rows {
		if r[0].Parent == parent {
			out = append(out, r)
			out = append(out, childrenOf(rows, rowOf(r[0]), rowOf)...)
		}
	}
	return out
}

// underParents are rows, in their order, each followed by its children's (Parent), a row
// whose parent is not among them at the top.
func underParents(rows [][]remote.StatusEntry, rowOf func(remote.StatusEntry) string) []remote.StatusEntry {
	named := map[string]bool{}
	for _, r := range rows {
		named[rowOf(r[0])] = true
	}
	var out []remote.StatusEntry
	var under func(parent string)
	under = func(parent string) {
		for _, r := range rows {
			if p := r[0].Parent; p == parent && parent != "" || parent == "" && !named[p] {
				out = append(out, r...)
				under(rowOf(r[0]))
			}
		}
	}
	under("")
	return out
}

// ownSections are --server-info's sections before its projects, each
// with its keys in their order: the server's (the machine, Docker, the
// disks and the tools), then devopsy's install (its version, the
// release settings, the setup with /proc's processes, the door, what a
// project user passes on to the admin).
var ownSections = []struct {
	name string
	keys []string
}{
	{"server", strings.Fields("system docker disks tools")},
	{"devopsy", strings.Fields("version releases snapshots setup door admin")},
}

// ownSection is the section of key, devopsy's for a key no section lists.
func ownSection(key string) string {
	for _, s := range ownSections {
		if slices.Contains(s.keys, key) {
			return s.name
		}
	}
	return ownSections[len(ownSections)-1].name
}

// ownKeyRank is key's place in ownSections' keys, any other's after them.
func ownKeyRank(key string) int {
	rank := 0
	for _, s := range ownSections {
		if i := slices.Index(s.keys, key); i >= 0 {
			return rank + i
		}
		rank += len(s.keys)
	}
	return rank
}

// mergeKeys is a set of the keys of maps.
func mergeKeys[V any](ms ...map[string]V) map[string]bool {
	keys := map[string]bool{}
	for _, m := range ms {
		for k := range m {
			keys[k] = true
		}
	}
	return keys
}

// projectEntries are --server-info's projects, by project: its heading
// (its project uid claims), then each environment's row (its release,
// its containers, its uid claim, what runs there) with the role it
// holds and its one warning under it, then the environments only a
// claim is left of; top the section's own (the roles no environment
// holds, what did not read), for the server host (an address's server
// part, empty for this machine's) and ref (as typed), now when the
// facts came.
func projectEntries(info remote.ServerInfo, host, ref string, now time.Time) (groups map[string][]remote.StatusEntry, top []remote.StatusEntry) {
	const section = "projects"
	groups = map[string][]remote.StatusEntry{}
	entry := func(level, group, key string, lines []string, rs ...report.Remedy) remote.StatusEntry {
		return remote.StatusEntry{Level: level, Section: section, Group: group, Key: key, Lines: lines, Remedies: rs}
	}
	topAdd := func(level, key, line string, rs ...report.Remedy) {
		top = append(top, entry(level, "", key, []string{line}, rs...))
	}

	// Roles: who holds each, what they export, from the containers docker
	// ps lists, as a release's check and imports see them (cli.Running,
	// RoleHoldersScript): a restarting one holds its role too.
	holders := map[string][]string{}
	exports := map[string]map[string]string{}
	for _, c := range info.Containers {
		if !slices.Contains([]string{"running", "restarting", "paused"}, c.State) || c.Project == "" {
			continue
		}
		if role := c.Labels[cli.RoleLabel]; role != "" && !slices.Contains(holders[role], c.Project) {
			holders[role] = append(holders[role], c.Project)
		}
		for k, v := range c.Labels {
			if key, ok := strings.CutPrefix(k, cli.ExportPrefix); ok {
				if exports[c.Project] == nil {
					exports[c.Project] = map[string]string{}
				}
				exports[c.Project][key] = v
			}
		}
	}
	envNames := map[string]bool{}
	for _, env := range info.Environments {
		envNames[composeNameOf(env.Path)] = true
	}
	// roleLine is what compose name holds: its roles and what it exports,
	// after what it is (a sub-label).
	roleLine := func(label, name string, roles []string) string {
		line := label + ": " + strings.Join(roles, ", ")
		var ex []string
		for _, k := range sortedKeysOf(exports[name]) {
			ex = append(ex, k+"="+exports[name][k])
		}
		if len(ex) > 0 {
			line += ", exports: " + strings.Join(ex, ", ")
		}
		return line
	}
	held := map[string][]string{}
	if info.ContainersUnread != "" {
		topAdd(remote.StatusWarning, "roles", "the roles are unknown: the containers could not be listed: "+report.OnOneLine(info.ContainersUnread))
	}
	for _, role := range sortedKeysOf(holders) {
		for _, p := range holders[role] {
			held[p] = append(held[p], role)
		}
		if len(holders[role]) > 1 {
			topAdd(remote.StatusWarning, "roles", "role "+role+" is held by "+strings.Join(holders[role], " and ")+": a role is one compose project's on a host, and imports read either")
		}
	}
	// A role held by no environment (the admin's own compose project) is the section's.
	for _, p := range sortedKeysOf(held) {
		if !envNames[p] {
			topAdd(remote.StatusInfo, "roles", roleLine(p, p, held[p]))
		}
	}

	// The uid claims: a project's on its heading, an environment's on its row, one whose
	// environment is gone in its project, one that does not read the section's.
	envUID := map[string]remote.UIDClaim{}
	// A project's claim on its heading, an instance's on its instance's (by project, then
	// instance, "" for the project's own).
	projectUIDs := map[string]map[string][]string{}
	staleProject := map[string][]remote.StatusEntry{}
	for _, c := range info.UIDs {
		rm := func(kind func(string, ...string) report.Remedy) []report.Remedy {
			return claimRemoval(kind, ref, info, c)
		}
		switch {
		case c.Bad != "" && c.Name == info.UIDsDir:
			// The directory itself: nothing in it to remove.
			topAdd(remote.StatusWarning, "uids", "the uid claims could not be read: "+report.OnOneLine(c.Bad))
			continue
		case c.Bad != "":
			topAdd(remote.StatusWarning, "uids", c.Name+" in "+info.UIDsDir+" is no claim: "+c.Bad, rm(report.Fix)...)
			continue
		}
		o, err := uids.ParseOwner(c.Owner)
		if err != nil {
			topAdd(remote.StatusWarning, "uids", c.Owner+"'s uid claim is left: "+report.OneLine(err), rm(report.Fix)...)
			continue
		}
		uid := strconv.FormatUint(uint64(c.UID), 10)
		if o.Env != "" {
			envUID[o.ComposeName()] = c
		} else {
			if projectUIDs[o.Project] == nil {
				projectUIDs[o.Project] = map[string][]string{}
			}
			projectUIDs[o.Project][o.Instance] = append(projectUIDs[o.Project][o.Instance], "project uid "+uid)
		}
		// A claim left harms nothing: its uid stays reserved, and only freeing it could hand
		// its files to another environment. An environment's is what is left of it
		// (leftEntries); a project's is said under its heading.
		if why := staleUID(c, info.UIDs, info.Environments, info.EnvironmentsUnread != "", info.DoorProjects); why != "" && o.Env == "" {
			e := entry(remote.StatusInfo, o.Project, o.Project, []string{c.Owner + "'s uid claim " + uid + " is left: " + why}, rm(report.Hint)...)
			e.Head, e.Instance = true, o.Instance
			staleProject[o.Project] = append(staleProject[o.Project], e)
		}
	}

	// Environments. Without flock every lock reads held: no environment
	// is busy then, nothing can run there (warned above).
	noFlock := slices.Contains(info.Missing, "flock")
	if info.EnvironmentsUnread != "" {
		topAdd(remote.StatusWarning, "environments", "not every environment could be read: "+report.OnOneLine(info.EnvironmentsUnread))
	}
	parents := envParents(info.Environments)
	for _, env := range info.Environments {
		project, rest, _ := strings.Cut(env.Path, "/")
		instance, name := instanceOf(rest)
		h := parseStatus(env.Status)
		h.busy = h.busy && !noFlock
		// A first release that failed is its warning's to say.
		release := ""
		switch {
		case h.none:
			release = "not released yet"
		case h.record == nil:
			release = "release " + h.id
		default:
			release = "released"
			if when, err := time.Parse(time.RFC3339, h.record.Time); err == nil {
				release += " " + agoAt(when, now)
			}
			if h.record.By != "" {
				release += " by " + h.record.By
			}
		}
		compose := composeNameOf(env.Path)
		running, all := 0, 0
		var bad []string
		for _, c := range info.Containers {
			// A one-off (a run, an import's run --rm) is no service's
			// container.
			if c.Project != compose || c.OneOff {
				continue
			}
			all++
			if c.State == "running" {
				running++
			}
			if trouble := containerTrouble(c.State, c.Health, c.ExitCode); trouble != "" {
				bad = append(bad, c.Service+" "+trouble)
			}
		}
		cells := []string{release, "", "", ""}
		if all > 0 {
			cells[1] = fmt.Sprintf("%d of %d running", running, all)
		}
		if c, ok := envUID[compose]; ok {
			cells[2] = "uid " + strconv.FormatUint(uint64(c.UID), 10)
		}
		switch {
		case h.syncing:
			cells[3] = "syncing"
		case h.importing:
			cells[3] = "importing"
		case h.snapshotting:
			cells[3] = "taking a snapshot"
		case h.source:
			cells[3] = "a sync or an export from it"
		case h.busy:
			cells[3] = "an operation running"
		}
		e := entry(remote.StatusInfo, project, name, []string{remote.CellsJoined(cells...)})
		e.Instance, e.Cells, e.Parent = instance, cells, parents[env.Path]
		// A parent not here (on another server, not released, or named otherwise) is said.
		if h.parent != "" && e.Parent == "" {
			e.Lines = append(e.Lines, "parent @"+h.parent)
		}
		if roles := held[compose]; len(roles) > 0 {
			e.Lines = append(e.Lines, roleLine("role", compose, roles))
		}
		groups[project] = append(groups[project], e)
		// --status's warnings (envState.entries), whose fixes --status
		// gives: this names the environment by its row.
		var problems [][]string
		for _, w := range h.entries(envAt{}) {
			if w.Level == remote.StatusWarning {
				problems = append(problems, w.Lines)
			}
		}
		if len(bad) > 0 {
			problems = append(problems, []string{strings.Join(bad, ", ")})
		}
		if line := noneRunning(all, running); line != "" && h.id != "" && !h.stopSaid() {
			problems = append(problems, []string{line})
		}
		// A warning per problem, its message and its details, each with the --status that
		// shows them, said once after the last (sharedLater).
		for _, lines := range problems {
			w := entry(remote.StatusWarning, project, name, lines, statusHint(host, info.Root, env))
			w.Instance, w.Parent = instance, e.Parent
			groups[project] = append(groups[project], w)
		}
	}
	// An environment claim with no row of its own and none of what is left (a project user's
	// tree that answered nothing, an environment that did not read): said under its project,
	// every claim somewhere.
	rows := map[string]bool{}
	for _, env := range info.Environments {
		rows[composeNameOf(env.Path)] = true
	}
	left := staleClaims(info)
	for _, c := range info.UIDs {
		o, err := uids.ParseOwner(c.Owner)
		if _, stale := left[o.ComposeName()]; err != nil || o.Env == "" || rows[o.ComposeName()] || stale {
			continue
		}
		project, key := claimKey(c)
		e := placed(project, key, []string{"uid " + strconv.FormatUint(uint64(c.UID), 10) + ", its environment not read"}, report.Remedy{})
		e.Remedies = nil
		groups[project] = append(groups[project], e)
	}
	// Each project's heading first, whose project user it is and its project uid claim, each
	// instance's its own, and under them those left.
	users := map[string]string{}
	for _, p := range info.DoorProjects {
		users[p] = door.UserOf(p)
	}
	if p := door.ProjectOfUser(info.ProjectUser); p != "" {
		users[p] = info.ProjectUser
	}
	headed := mergeKeys(projectUIDs)
	for p := range users {
		headed[p] = true
	}
	for p := range headed {
		var heads []remote.StatusEntry
		head := func(instance string, words []string) {
			if len(words) > 0 {
				e := entry(remote.StatusInfo, p, p, []string{strings.Join(words, ", ")})
				e.Head, e.Instance = true, instance
				heads = append(heads, e)
			}
		}
		var own []string
		if u := users[p]; u != "" {
			own = append(own, "project user "+u)
		}
		head("", append(own, projectUIDs[p][""]...))
		for _, i := range slices.SortedFunc(maps.Keys(projectUIDs[p]), byName) {
			if i != "" {
				head(i, projectUIDs[p][i])
			}
		}
		groups[p] = append(append(heads, staleProject[p]...), groups[p]...)
	}
	return groups, top
}

// instanceOf is an environment's path in its project, [<instance>/]<environment>, as its
// instance ("" for none) and its environment.
func instanceOf(rest string) (instance, env string) {
	if i, e, ok := strings.Cut(rest, "/"); ok {
		return i, e
	}
	return "", rest
}

// clockOffset says d, the server's clock less the local one, as
// --server-info shows it: about 0.8 s behind local.
func clockOffset(d time.Duration) string {
	way := "ahead of"
	if d < 0 {
		way, d = "behind", -d
	}
	switch {
	case d < 100*time.Millisecond:
		return "matching " + vocab.Operator.Poss
	case d < 10*time.Second:
		return fmt.Sprintf("about %.1f s %s %s", d.Seconds(), way, vocab.Operator.Poss)
	case d < 2*time.Minute:
		return fmt.Sprintf("about %d s %s %s", int(d.Seconds()), way, vocab.Operator.Poss)
	}
	return "about " + duration(d) + " " + way + " " + vocab.Operator.Poss
}

// reflinkFix is the way to keep services up through a snapshot's copy
// on a filesystem without reflinks: a mirror, unless the server's
// snapshots: {mirror: false} refuses every one, or XFS.
func reflinkFix(mirrorsOff bool) report.Remedy {
	mirror := "snapshots: {mirror: true} for the environments with large data, in their project's .devopsy/config.yaml (a kept mirror copies most while they run)"
	if mirrorsOff {
		mirror = "the server's snapshots: {mirror: false} (its devopsy config) lifted, then " + mirror
	}
	return report.Fix(mirror + ", or data on XFS")
}

// diskUse is a disk as --server-info and --status say it: its row's
// cells (where it is mounted, its filesystem, what is free, how full it
// is), what lives there by name and with its path, a line instead when
// it did not read, and past the thresholds warn and the ways to free it.
type diskUse struct {
	cells, names, paths []string
	line, warn          string
	fixes               []report.Remedy
}

// entries are the disk's row under disks in section, reflinks its cell
// after its use (empty when not tried, kept for the next cells to
// align), what lives there last, with its paths when withPaths (a
// report with no other line naming them), then its warning, an entry
// of its own with its fixes.
func (u diskUse) entries(section, reflinks string, withPaths bool) []remote.StatusEntry {
	e := remote.StatusEntry{Level: remote.StatusInfo, Section: section, Key: "disks", Lines: []string{u.line}}
	if u.line == "" {
		holds := u.names
		if withPaths {
			holds = u.paths
		}
		e.Cells = append(slices.Clone(u.cells), reflinks, strings.Join(holds, ", "))
		e.Lines = []string{remote.CellsJoined(e.Cells...)}
	}
	es := []remote.StatusEntry{e}
	if u.warn != "" {
		es = append(es, remote.StatusEntry{Level: remote.StatusWarning, Section: section, Key: "disks", Lines: []string{u.warn}, Remedies: u.fixes})
	}
	return es
}

// diskWarnEnv off judges no disk full, for tests whose disk may be.
const diskWarnEnv = "DEVOPSY_INTERNAL_DISK_WARN"

// judgeDisk is disk's row and warning, for a server with snapshotRoot,
// ref the server as typed for its fixes (remote.ServerRef), empty for
// this machine (serverOr, onServerRemedy).
func judgeDisk(disk remote.Disk, snapshotRoot, ref string) diskUse {
	var u diskUse
	mount, root := disk.Mount, false
	var named []string
	for _, p := range disk.Paths {
		what, path, _ := strings.Cut(p, "=")
		named = append(named, path)
		if what == "/" {
			// / is named for the disk it is on: its mount says it.
			root = true
			continue
		}
		u.names = append(u.names, what)
		u.paths = append(u.paths, what+" "+path)
	}
	if disk.Error != "" {
		// What it is by its paths, its mount only when it is one they do not name.
		where := u.paths
		if root {
			where = append(where, "/")
		}
		if mount != "" && !slices.Contains(named, mount) {
			where = append(where, mount)
		}
		u.line = strings.Join(where, ", ") + ": " + disk.Error
		return u
	}
	// Facts with no mount (an older server's): / when it is there, else what lives there first.
	switch {
	case mount != "":
	case root:
		mount = "/"
	case len(named) > 0:
		mount = named[0]
	}
	// As df counts it: of what the deploy user could use, rounded up.
	pct := int64(0)
	if total := disk.Used + disk.Free; total > 0 {
		pct = (disk.Used*100 + total - 1) / total
	}
	u.cells = []string{mount, disk.Type, report.Bytes(disk.Free) + " free of " + report.Bytes(disk.Size), fmt.Sprintf("%d%% used", pct)}
	if (pct < diskUsedWarn && disk.Free >= diskFreeWarn) || os.Getenv(diskWarnEnv) == "off" {
		return u
	}
	u.warn = fmt.Sprintf("%s is %d%% full, %s free: builds, pulls, uploads, logs and databases fail once it is full", mount, pct, report.Bytes(disk.Free))
	has := func(what string) bool {
		return slices.ContainsFunc(disk.Paths, func(p string) bool { return strings.HasPrefix(p, what+"=") })
	}
	if has("docker") || has("containerd") {
		// --gc, the one removal of what nothing on the server owns (old build cache, one-offs,
		// dangling images), by the server's address (serverOr).
		u.fixes = append(u.fixes, report.Offer(report.Fix, "remove what nothing on the server owns, which --gc lists with its sizes before it removes anything:", remote.ServerCommand(serverOr(ref), "--gc")))
	}
	if has("snapshots") || (has("releases") && snapshotRoot == "") {
		u.fixes = append(u.fixes, report.Fix("remove snapshots an environment no longer needs, from its project's checkout: --snapshots lists them, --snapshots remove removes one"))
	}
	if len(u.fixes) == 0 {
		u.fixes = append(u.fixes, onServerRemedy(report.Hint, ref, "see what fills it"))
	}
	return u
}

// composeNameOf is the compose name of the environment at path,
// <project>/[<instance>/]<environment>, as Target.ComposeName makes it:
// the environment's name lowercased.
func composeNameOf(path string) string {
	parts := strings.Split(path, "/")
	parts[len(parts)-1] = strings.ToLower(parts[len(parts)-1])
	return strings.Join(parts, "-")
}

// statusHint is the --status of the environment at path, which says
// how to fix what it warns of, in its project, or in its current release
// under root on this machine (no host).
func statusHint(host, root string, env remote.Environment) report.Remedy {
	project, _, _ := strings.Cut(env.Path, "/")
	if env.User != "" {
		// A project user's: its --status runs as that user, from the project's checkout, never
		// as whoever reads this in that user's tree, where devopsy would run its programs.
		return report.Offer(report.Hint, "as "+env.User+", in "+project+"'s checkout:", environmentAt(host, env.User, env.Path, "--status"))
	}
	if host == "" {
		return report.Hint("", "cd "+remote.QuoteWord(filepath.Join(root, env.Path, "current"))+" && devopsy --status")
	}
	return report.Offer(report.Hint, "in "+project+"'s checkout:", environmentAt(host, "", env.Path, "--status"))
}

// removing is a directory a --destroy cut off while removing it left
// (removeBase: <base>.rm.<pid>).
var removing = regexp.MustCompile(`\.rm\.[0-9]+$`)

func plural(n int, what string) string {
	if n == 1 {
		return "1 " + what
	}
	return strconv.Itoa(n) + " " + what + "s"
}

// duration is d in days, else hours, else minutes.
func duration(d time.Duration) string {
	switch {
	case d >= 48*time.Hour:
		return plural(int(d.Hours()/24), "day")
	case d >= time.Hour:
		return plural(int(d.Hours()), "hour")
	default:
		return plural(int(d.Minutes()), "minute")
	}
}

func sortedKeysOf[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

// setupInfoEntries are --server-info's lines on the server's setup (f): under setup, whether
// devopsy set it up and what refuses releases there, then its items (setupItems), each not
// devopsy's fixed by --server-setup on ref (the server's placeholder without one, ref ""). What Docker
// (d) answers itself is said under docker (dockerAnswers), and the tools under tools, never
// again here.
func setupInfoEntries(f setup.Facts, d remote.DockerFacts, ref string) []remote.StatusEntry {
	fix := setupFix(report.Fix, ref, "run the server's setup:")
	// With every step refused, --server-setup applies nothing: the way out is the refusal's,
	// the deploy user's by name, whose own fixes say what to run.
	if f.NoneGoes() {
		fix = report.Fix("fix what refuses every step of the setup first, then run --server-setup")
		if slices.ContainsFunc(f.Refusals, func(r setup.Refusal) bool { return r.Item == setup.RefusalDeployUser }) {
			fix = report.Fix("fix the deploy user first, then run --server-setup")
		}
	}
	var es []remote.StatusEntry
	line := func(level, msg string, fixes ...report.Remedy) {
		es = append(es, remote.StatusEntry{Level: level, Key: "setup", Lines: []string{msg}, Remedies: fixes})
	}
	if f.Record == "" && f.Activity != nil {
		// No copy to speak of (its line, W0019) where the server writes no log, never set up
		// (activityLog), whatever is at /dev/log.
		a := *f.Activity
		a.Syslog, f.Activity = "", &a
	}
	if f.Record == "" {
		line(remote.StatusWarning, "never set up by devopsy: --upgrade applies nothing here", fix)
	} else {
		line(remote.StatusInfo, "by devopsy, its record "+f.Record)
	}
	// The deploy user, by name once recorded. Not recorded yet, on a server set up before the
	// record or never set up, the next setup records whoever runs it, which the reader learns
	// before it does: said, and no warning, as nothing it refuses differs from before.
	if i := slices.IndexFunc(f.Files, func(x setup.FileFact) bool { return x.Item == setup.ItemDeployUser }); i >= 0 {
		x := f.Files[i]
		// The login named where the read knew it.
		here, record := "", report.Hint("to record the deploy user, run --server-setup as that user")
		if x.User != "" {
			here = " (" + x.User + " here)"
			record = report.Hint("to record " + x.User + " as the deploy user, run --server-setup as " + x.User)
			record = setupFix(report.Hint, ref, record.Text+":")
		}
		switch {
		case x.Missing && f.Record != "":
			f.Files = slices.Delete(slices.Clone(f.Files), i, i+1)
			line(remote.StatusInfo, "no deploy user recorded yet ("+setup.DeployUserFile+"), so any user in the docker group can act as one; the next --server-setup records the login it runs as"+here, record)
		case x.Missing:
			f.Files = slices.Delete(slices.Clone(f.Files), i, i+1)
			line(remote.StatusInfo, "no deploy user recorded yet: the first --server-setup records the login it runs as"+here+", and from then on refuses every other login")
		case x.InSync && x.User != "":
			line(remote.StatusInfo, "deploy user "+x.User+" ("+setup.DeployUserFile+")")
		}
	}
	var docker []string
	for _, r := range dockerAnswers(d) {
		docker = append(docker, r.ID())
	}
	for _, r := range f.Refusals {
		// The tools are said once, with the others the server needs (serverTools).
		if r.Item != toolsItem && !slices.Contains(docker, r.ID()) {
			// Said to a reader who runs no setup, where the refusal has words for one.
			r.Message = cmp.Or(r.Info, r.Message)
			msg, fixes := refusalWords(r)
			line(remote.StatusWarning, msg, fixes...)
		}
	}
	if f.RootAction != "" {
		line(remote.StatusWarning, rootWords(f.Root, f.RootAction)+": releases refuse it", fix)
	}
	if f.DaemonError != "" {
		msg, fixes := daemonWords(f.DaemonError)
		line(remote.StatusWarning, msg, fixes...)
	}
	// Its size, of a log there and taken: a refused one (a link, a pipe) has none to show.
	if a := f.Activity; a != nil && !a.FileMissing && !slices.Contains(f.Refused(), setup.RefusalActivity) {
		line(remote.StatusInfo, "activity log "+activity.Path+", "+size(a.Size))
	}
	// Info, never a warning: a monitor runs --server-info on a timer, and its exit 3 would hold
	// for a day after a failure fixed in a minute.
	if a := f.Activity; a != nil && a.DayErrors+a.DayWarnings > 0 {
		var counts []string
		if a.DayErrors > 0 {
			counts = append(counts, plural(a.DayErrors, "error"))
		}
		if a.DayWarnings > 0 {
			counts = append(counts, plural(a.DayWarnings, "warning"))
		}
		line(remote.StatusInfo, "activity log: "+strings.Join(counts, " and ")+" in the last day",
			report.Offer(report.Hint, "to see them:", remote.ServerCommand(ref, "--activity")))
	}
	if a := f.Activity; a != nil {
		if w := syslogWords[a.Syslog]; w != "" {
			line(remote.StatusInfo, w)
		}
	}
	sooner := soonerHint(ref)
	es = append(es, setupItems(f, setup.ShowInfo, &fix, &sooner, "setup")...)
	return append(es, volumeEntries(f, ref, "setup")...)
}
