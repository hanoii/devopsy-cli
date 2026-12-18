package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/cli"
	"github.com/hanoii/devopsy-cli/internal/door"
	"github.com/hanoii/devopsy-cli/internal/howto"
	"github.com/hanoii/devopsy-cli/internal/layout"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/report"
	"github.com/hanoii/devopsy-cli/internal/uids"
)

// runProjectUsers implements devopsy @<server> --project-users [list | add <project> |
// remove <project> | setup [<directory>] [--yes]]: the server's project users, which have no
// Docker socket and ask the deploy user's devopsy through the door. Its session runs the
// server's devopsy as the deploy user (ProjectUsersFlag), which does the work there; setup
// has two (runProjectUsersSetup).
func runProjectUsers(t *remote.Target, args []string) int {
	if len(args) > 0 && args[0] == "setup" {
		return runProjectUsersSetup(t, args[1:])
	}
	if u := projectUsersArgs("--project-users", args, false); u != nil {
		return usage(t, *u)
	}
	if len(args) > 2 {
		return runDestroyProjectUser(t, args, len(args) == 4)
	}
	code, err := projectUsersSession(t, args, args, nil)
	if err != nil {
		return failErr(err)
	}
	return code
}

// projectUsersSession runs --project-users' step with words on t and prints what it printed,
// unless it was asked as a project user, which it refuses (exit 1), naming the deploy user's
// address with typed, the words as the operator typed them.
func projectUsersSession(t *remote.Target, words, typed, alsoNeeds []string) (int, error) {
	var out bytes.Buffer
	code, err := remote.Call{Target: t, Script: remote.ProjectUsersScript(t, words), Stdin: bytes.NewReader(nil), Stdout: &out, AlsoNeeds: alsoNeeds}.Run(context.Background())
	if err != nil {
		return code, err
	}
	if code == remote.AskedAsProjectUser {
		refuseProjectUser(t, out.String(), "manage the server's project users", strings.Join(append([]string{"--project-users"}, typed...), " "))
		return 1, nil
	}
	printServers(t, out.String())
	return code, nil
}

// runDestroyProjectUser is --project-users remove <project> --destroy [--yes]: a first session
// lists what it removes, asked by the project's name typed (--yes: neither), and a second
// removes, deciding everything again.
func runDestroyProjectUser(t *remote.Target, typed []string, yes bool) int {
	project := typed[1]
	words := []string{"remove", project, "--destroy"}
	act := remote.ProjectUsersScript(t, words)
	if !yes {
		// An older server refuses in this first session, before anything.
		code, err := projectUsersSession(t, append(slices.Clone(words), "--list"), typed, remote.NeedsOf(act))
		if err != nil {
			return failErr(err)
		}
		if code != 0 {
			return code
		}
		if err := typeToGoOn("this removes "+door.UserOf(project)+" with all it holds, as listed: its keys, its environments' containers, volumes and data, its images, its tree, its home and its Unix user, and runs no destroy: step of "+project+"'s", nil,
			projectWord(project), "nothing removed", false, yesFix(commandWith(nil), false)); err != nil {
			return failErr(err)
		}
	}
	code, err := projectUsersSession(t, words, typed, nil)
	if err != nil {
		return failErr(err)
	}
	if code == sshLost {
		// Each step stands alone, the user held by the destroy's mark meanwhile.
		lostRerun(t, "the destroy may have stopped halfway there, "+door.UserOf(project)+" held by its mark", "--project-users remove "+project+" --destroy")
	}
	return code
}

// projectNameRule says what a project's name may hold (remote.ValidName), for a usage error
// that refuses one.
const projectNameRule = "a project's name: lowercase letters, digits and dashes"

// projectUsersArgs is what is wrong with args, flag's words but setup's, nil when nothing is:
// the first word it does not take, else what it misses. Its destroy takes --yes from the
// operator (step false), --list on the server (step), which only lists.
func projectUsersArgs(flag string, args []string, step bool) *cli.UsageError {
	last := "--yes"
	if step {
		last = "--list"
	}
	// The words each subcommand takes, in order: a project's name where it says <project>.
	takes := map[string][]string{"list": nil, "add": {"<project>"}, "remove": {"<project>", "--destroy", last}}
	switch {
	case len(args) == 0:
		return nil
	case takes[args[0]] == nil && args[0] != "list":
		return &cli.UsageError{Flag: flag, Word: args[0]}
	}
	sub, want := flag+" "+args[0], takes[args[0]]
	for i, a := range args[1:] {
		switch {
		case i >= len(want):
			return &cli.UsageError{Flag: sub, Word: a}
		case want[i] == "<project>" && !remote.ValidName(a):
			return &cli.UsageError{Flag: sub, Word: a, Details: []string{projectNameRule}}
		case want[i] != "<project>" && a != want[i]:
			return &cli.UsageError{Flag: sub, Word: a}
		}
	}
	if len(args) == 1 && len(want) > 0 {
		return &cli.UsageError{Flag: sub, Needs: want[0]}
	}
	return nil
}

// runProjectUsersStep is ProjectUsersFlag, on the server as the deploy user, the server as
// its session names it (sessionServer) for the fixes it offers ("" without).
func runProjectUsersStep(args []string) int {
	ref := sessionServer()
	if len(args) > 0 && args[0] == "setup" {
		return runProjectUsersSetupStep(args[1:], ref)
	}
	if u := projectUsersArgs(remote.ProjectUsersFlag, args, true); u != nil {
		u.Usage = remote.ProjectUsersFlag + " [list | add <project> | remove <project> [--destroy [--list]] | setup ...]"
		return usage(nil, *u)
	}
	d, err := remote.ServerDoor()
	if err != nil {
		sayDoorUnread(report.Default(), report.ErrorLevel, err)
		return 1
	}
	// What the door's refusal of every project user would be: said first, the listing failing on
	// it, an add or a removal going on.
	if err := doorServes(); err != nil {
		if len(args) == 0 || args[0] == "list" {
			sayDoorUnread(report.Default(), report.ErrorLevel, err)
			listProjectUsers(d)
			return 1
		}
		sayDoorUnread(report.Default(), report.WarnLevel, err)
	}
	if len(args) == 0 || args[0] == "list" {
		return listProjectUsers(d)
	}
	if d == nil || d.Space == "" {
		report.Fail(errors.New("this server is not ready for project users: "+remote.UserConfigFile()+" has no \"door: space:\""),
			projectUsersSetup(report.Fix, ref, howto.ProjectUsers)...)
		return 1
	}
	project := args[1]
	who := door.UserOf(project)
	entry := door.EntryFileOf(remote.DoorDir(), project)
	if args[0] == "remove" && len(args) > 2 {
		return runUserDestroy(d, project, who, entry, len(args) == 4)
	}
	if args[0] == "remove" {
		return removeProjectUser(d, project, who, entry, endUser)
	}
	return addProjectUser(d, project, who, entry, ref)
}

// listProjectUsers prints each project user: its project, whether its Unix user is there,
// how many keys it has and its project id; says each id that does not read, and each user with
// no key that still holds something (keylessUsers).
func listProjectUsers(d *remote.Door) int {
	if d == nil || len(d.Users) == 0 {
		report.Info("no project users on this server")
	} else {
		g := &layout.Grid{}
		var unread []error
		for _, name := range slices.Sorted(maps.Keys(d.Users)) {
			exists := "no Unix user"
			if _, err := user.Lookup(name); err == nil {
				exists = "user there"
			}
			id := "no id"
			if got, ok, err := readProjectID(door.ProjectIDFileOf(remote.DoorDir(), d.Users[name].Project)); err != nil {
				id, unread = "id unread", append(unread, err)
			} else if ok {
				id = "id " + got
			}
			g.Rows = append(g.Rows, layout.Row{Cells: layout.Cells(report.Copyable(name), "project "+report.Copyable(d.Users[name].Project), exists, plural(keysOf(name), "key"), id)})
		}
		fmt.Print(g.String())
		for _, err := range unread {
			report.Say(report.WarnLevel, report.Default().Words(err), []string{"the door refuses every project user's request while it does not read"},
				report.Fix("remove that file, then add the user again, which gives it a new id"))
		}
		for _, k := range keylessUsers(d) {
			report.Default().Say(report.InfoLevel, keptUserLine(k), k.Held, keptUserHints(k.Project, sessionServer())...)
		}
	}
	// An end a key's or a user's removal began and did not see through (remote.DoorEndingFile),
	// the user listed or not: the door answers it nothing until it completes.
	ending, _ := filepath.Glob(remote.DoorEndingFile("*"))
	removing, _ := filepath.Glob(remote.DoorRemovingFile("*"))
	destroying := destroysPending()
	pending := map[string]bool{}
	for _, f := range append(ending, removing...) {
		if who := strings.TrimSuffix(strings.TrimSuffix(filepath.Base(f), ".ending"), ".removing"); destroying[who] == "" {
			pending[who] = true
		}
	}
	for _, who := range slices.Sorted(maps.Keys(pending)) {
		report.Warn(who+": a removal it had did not complete, and the door answers it nothing until it does",
			"a removal asked again completes it, as does a listing or an edit of its keys while its Unix user is there")
	}
	for _, who := range slices.Sorted(maps.Keys(destroying)) {
		report.Default().Say(report.WarnLevel, who+": the destroy of "+destroying[who]+"'s project user did not complete, and the door answers it nothing", nil,
			destroyPendingHint(sessionServer(), destroying[who]))
	}
	return 0
}

// destroysPending are the project users whose --project-users remove --destroy did not
// complete (remote.DoorDestroyingFile), each with its project ("?" when its mark does not read).
func destroysPending() map[string]string {
	marks, _ := filepath.Glob(remote.DoorDestroyingFile("*"))
	out := map[string]string{}
	for _, f := range marks {
		who := strings.TrimSuffix(filepath.Base(f), ".destroying")
		out[who] = "?"
		if m, ok, err := readDestroyMark(f); err == nil && ok {
			out[who] = m.project
		}
	}
	return out
}

// projectNameClash is the refusal of project beside the others (root the release root), with
// its rule's fix, nil when it may be added: a name of devopsy's own, or compose names shared
// (they are flat, so project a's environment b-c and project a-b's environment c are one
// name, and whichever came first would hold the other's networks, volumes and containers).
func projectNameClash(project string, others []string, root string, live func(string) bool) *report.Failure {
	rename := report.Fix("give the project another name (project: in its .devopsy/config.yaml)")
	// devopsy's own names are under it: the util image's old names (devopsy-util),
	// the project users, their group, the builders.
	if project == "devopsy" || door.Extends(project, "devopsy") {
		return &report.Failure{Msg: project + " is under devopsy's own names: no project user made", Remedies: []report.Remedy{rename}}
	}
	// useradd gives a user a group of its own name, which would be one of devopsy's: the
	// project users' (sshd's Match, the firewall) or the door's (what the door runs under).
	if u := door.UserOf(project); u == remote.DoorGroup || u == remote.DoorRunGroup {
		return &report.Failure{Msg: project + " is one of devopsy's own names: its user, " + u + ", would be one of devopsy's groups: no project user made", Remedies: []report.Remedy{rename}}
	}
	for _, o := range others {
		if namesClash(project, o) == "" {
			continue
		}
		// The longer name is the shorter's followed by a dash and more: its environment prod is
		// one of the shorter's.
		long, short := project, o
		fix := report.Fix("give the project a name that does not start with " + o + "- (project: in its .devopsy/config.yaml)")
		if door.Extends(o, project) {
			long, short = o, project
			fix = report.Fix("give the project a name that no other project's starts with followed by a dash (project: in its .devopsy/config.yaml)")
		}
		env := strings.TrimPrefix(long, short+"-") + "-prod"
		f := &report.Failure{Msg: project + " would share compose names with " + o + ": " + long + "-prod would also be " + short + "'s environment " + env + ": no project user made",
			Remedies: []report.Remedy{fix}}
		// A project nothing runs of may be one gone, its directory left.
		if !live(o) {
			f.Remedies = append(f.Remedies, report.Fix("if "+o+" is gone from this server, its directory in "+root+" still holds its name: its last environment's --destroy --purge removes it"))
		}
		return f
	}
	return nil
}

// namesClash is why projects a and b share compose names, "" when they do not: one's name is
// the other's followed by a dash, so a's environment c-d and a-c's d are one name.
func namesClash(a, b string) string {
	switch {
	case door.Extends(a, b):
		return a + " extends " + b + "'s name"
	case door.Extends(b, a):
		return b + " extends " + a + "'s name"
	}
	return ""
}

// doorProjectClash is the project user whose project shares compose names with the deploy
// user's project (namesClash), and why, "" for none: --project-users add refuses a project
// user beside such a project, and a project the deploy user releases after the user is
// refused the same, whichever environments it has, since a name of its own could be one the
// user runs as an instance's.
func doorProjectClash(d *remote.Door, project string) (string, string) {
	if d == nil {
		return "", ""
	}
	for _, who := range slices.Sorted(maps.Keys(d.Users)) {
		if why := namesClash(project, d.Users[who].Project); why != "" {
			return who, why
		}
	}
	return "", ""
}

// serverProjects are the projects a name could clash with: the door's users' (door), and the
// release root's, which holds every project released here, running or not, a link there
// included, its disk mounted or not: its name is what holds its names. A root that does not
// read, a missing one included, is an error, never a root with no project: a deploy
// project's names would read as free.
func serverProjects(door []string, root string) ([]string, error) {
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil, fmt.Errorf("the release root, which holds the server's projects, does not read: %w", err)
	}
	ps := slices.Clone(door)
	for _, e := range entries {
		if (e.IsDir() || e.Type()&os.ModeSymlink != 0) && projectDir(e.Name()) {
			ps = append(ps, e.Name())
		}
	}
	return ps, nil
}

// projectLive says whether a project of the server's is live: a project user's, or one with
// an environment under root that has a current release.
func projectLive(root string, door []string) func(string) bool {
	return func(p string) bool {
		if slices.Contains(door, p) {
			return true
		}
		live, _ := envsUnder(root, p, func(dir string) bool { return fileExists(filepath.Join(dir, "current")) })
		return len(live) > 0
	}
}

// doorProjects are the door's users' projects, none without a door.
func doorProjects(d *remote.Door) []string {
	var ps []string
	if d != nil {
		for _, u := range d.Users {
			ps = append(ps, u.Project)
		}
	}
	return ps
}

// doorNameOwner is the project user whose names compose project name sits under, by the
// door's rule (door.Policy.OwnName) among the server's projects (serverProjects, root the
// release root, and project, the target's own, whose directory a first release has yet to
// make), "" for none or no door: the door acts only on containers it made, and refuses
// that user's every compose command while another's are under its names. With no project
// user nothing is read: the root may not be there yet (a server before its first release),
// and nothing of it changes the answer. With one, the root is there (--project-users add
// makes it first), and one that does not read is an error.
func doorNameOwner(d *remote.Door, root, project, name string) (string, error) {
	if d == nil || len(d.Users) == 0 {
		return "", nil
	}
	projects, err := serverProjects(doorProjects(d), root)
	if err != nil {
		return "", err
	}
	projects = append(projects, project)
	for who, u := range d.Users {
		if (door.Policy{Project: u.Project, User: who, Others: projects}).OwnName(name) {
			return who, nil
		}
	}
	return "", nil
}

// addProjectUser adds project's user, who, its entry entry, as the server's operation
// project-user-add (userOp).
func addProjectUser(d *remote.Door, project, who, entry, ref string) int {
	return userOp(activity.KindProjectUserAdd, project, "no project user made", nil, func(ctx context.Context, op *goOp) (int, error) {
		return addUser(ctx, op, d, project, who, entry, ref)
	})
}

// userOp runs act as the server's operation kind on project's user (startServerOp, its for and
// its project's id where the server keeps one: setFor), its interrupts taken (interruptible),
// ended once by what act returns (resultOf): refused where a check refused it, busy where a
// wait gave up, cancelled for an interrupt before its first change, else failed in the step it
// was in (op.phase). act returns its exit with an error it said itself (a refusal, its own
// words), or 0 with one it leaves to userOp, said here by whether anything changed: before the
// first change with the kind's nothing (what did not happen, "nothing removed"), past it with
// again's detail ("" for none) and fixes (again nil for none), told whether it was an
// interrupt (run it again) or a failure (once that is fixed) and whether a mark holds the
// user, as its record says (activity.MarkHolds); its exit failErr's.
func userOp(kind, project, nothing string, again func(interrupted, holds bool) (detail string, fixes []report.Remedy), act func(ctx context.Context, op *goOp) (int, error)) int {
	ctx, stop := interruptible()
	defer stop()
	op := startServerOp(kind, func(l *activity.Line) { setFor(l, project) })
	code, err := act(ctx, op)
	if err != nil && code == 0 {
		switch {
		case !op.changed:
			code = failErr(fmt.Errorf("%w: %s", err, nothing))
		case again != nil:
			detail, fixes := again(errors.Is(err, errInterrupted), activity.MarkHolds(kind, op.went))
			said := report.Wrapf(fixes, "%w", err)
			if detail != "" {
				said.Details = []string{detail}
			}
			code = failErr(said)
		default:
			code = failErr(err)
		}
	}
	return op.exit(err, code)
}

// offerAgain is kind offering the operator's command (remote.CommandEnv), which a session on
// the server carries, under text, else command, the server's own (remote.ServerCommand) by the
// server the session names: the one way a removal or a destroy offers itself run again.
func offerAgain(kind func(string, ...string) report.Remedy, text string, command func(server string) report.Offered) report.Remedy {
	s := remote.SessionFrom(os.Getenv)
	return report.Offer(kind, text, s.Again(command(s.Server)))
}

// addUser is addProjectUser's checks and steps, said: its exit and its error, nil when it went,
// report.Refused for a refusal, errSaid for a failure said in its words, each step in op's phase
// and its first change marked before the firewall's load.
func addUser(ctx context.Context, op *goOp, d *remote.Door, project, who, entry, ref string) (int, error) {
	refused, said := report.Refused(errSaid), errSaid
	// A removal of the user's, or a key's removal's end, not seen through: what settles it
	// would take what add writes now (its entry), so it goes first, its own refusal before any
	// other's.
	if fileExists(remote.DoorDestroyingFile(who)) {
		report.Fail(errors.New("the destroy of "+project+"'s project user did not complete, and adding the user would undo it"),
			remote.DestroyAgainFix(sessionServer(), project, ", then add the user"))
		return 1, refused
	}
	if fileExists(remote.DoorRemovingFile(who)) || fileExists(remote.DoorEndingFile(who)) {
		report.Fail(errors.New("a removal of "+who+"'s did not complete, and finishing it would undo this add"),
			report.Fix("ask for the removal again, which finishes it, or list the user's keys if only a key was being removed, then add it"))
		return 1, refused
	}
	// The door's tools, before anything else: without them the host's pieces fail halfway
	// (visudo's check, a setfacl of the tree).
	if missing := missingTools(doorTool); len(missing) > 0 {
		report.Fail(errors.New("no "+strings.Join(missing, " or ")+" on this server, which project users need: no project user made"),
			toolFix(true))
		return 1, refused
	}
	// The release root a project user's tree goes in, as every release needs it.
	r, err := remote.ReleaseSettings()
	if err != nil {
		return 0, err
	}
	if err := releaseRootReady(r.Root, "no project user made", ref); err != nil {
		report.Fail(err)
		return 1, refused
	}
	if err := spaceGuarded(d.Space); err != nil {
		report.Fail(&report.Failure{Msg: report.SpaceUnguarded.Msg(), Code: report.SpaceUnguarded, Details: []string{report.Default().Words(err) + ": no project user made"}}, projectUsersSetup(report.Fix, ref, howto.ProjectUsers)...)
		return 1, refused
	}
	if err := staticSelf(); err != nil {
		report.Fail(err, report.Fix("install a release of devopsy, which is static (install.sh)"))
		return 1, refused
	}
	if errs := dockerReady("no project user made"); len(errs) > 0 {
		for _, err := range errs {
			report.Fail(err)
		}
		return 1, refused
	}
	// The door's pieces on the host as this devopsy writes them (--project-users setup's): a
	// user made beside an older devopsy's would be served by rules this one does not write.
	host, unread := doorPiecesStale(setupHost{root: os.Getenv(remote.HostRootEnv)}, true, false)
	if unread != "" {
		report.Fail(&report.Failure{Msg: "the door's pieces on the host could not be read: no project user made", Details: []string{unread}})
		return 1, said
	}
	if len(host.Stale) > 0 {
		report.Fail(&report.Failure{Msg: "the door's pieces on the host differ from this devopsy's: no project user made", Details: doorPiecesNames(host.Stale)}, doorPiecesFix(ref))
		return 1, refused
	}
	// sshd checks the user's settings as it resolves them before the entry is written
	// (doorSSHDTakes), which a config it refuses fails: said before anything changes.
	if host.SSHDRefuses != "" {
		lines, fix := sshdRefusesWarning(host.SSHDRefuses)
		report.Fail(&report.Failure{Msg: lines[0] + ": no project user made", Details: lines[1:]}, fix)
		return 1, refused
	}
	if u, ok := d.Users[who]; ok && u.Project != project {
		return fail(who + " is " + u.Project + "'s already"), refused
	}
	projects, err := serverProjects(doorProjects(d), r.Root)
	if err != nil {
		return 0, err
	}
	if f := projectNameClash(project, projects, r.Root, projectLive(r.Root, doorProjects(d))); f != nil {
		report.Fail(f)
		return 1, refused
	}
	// What runs under the project's names stays out of the door's reach (foreignUnder), so a
	// project the deploy user runs moves only once it is down.
	if err := foreignUnder(door.Policy{Project: project, User: who, Others: projects}, dockerCommand); err != nil {
		return 0, err
	}
	me, err := currentUser()
	if err != nil {
		return 0, err
	}
	// With releases: root elsewhere than the deploy user's home (a block volume, say), the
	// project's tree is there too, which only root may make the project user's.
	tree, root := "", ""
	if r.Root != me.HomeDir {
		tree, root = filepath.Join(r.Root, project), r.Root
	}
	// The first change: an interrupt before it changed nothing.
	if ctx.Err() != nil {
		return 0, errInterrupted
	}
	op.changed, op.phase = true, "firewall"
	// The project users' firewall, loaded and checked before any project user can log in.
	wrong, err := doorFirewallLoad(firewallRun(remote.FirewallInstall(true), true))
	if err != nil {
		return 0, interrupted(ctx, err)
	}
	if len(wrong) > 0 {
		report.Error("the project users' firewall did not load as devopsy's: nothing else changed", wrong...)
		return 1, said
	}
	// The deploy user's own projects, closed to project users: none reads another's.
	op.phase = "close"
	closed, err := closeDeployProjects(r.Root, d.Space, os.Getuid())
	if err != nil {
		return 0, interrupted(ctx, err)
	}
	if len(closed) > 0 {
		report.Info("closed to project users the deploy user's projects in " + r.Root + ": " + strings.Join(closed, ", "))
	}
	// An id given once (takeProjectID), and only to a user the host step makes: one there is
	// taken as it is, and so is the group of its name an add cut after it left (leftGroupID),
	// so that a failed or cut add takes no id again.
	op.phase = "uid"
	id := ""
	_, had := d.Users[who]
	if _, err := user.Lookup(who); errors.As(err, new(user.UnknownUserError)) {
		had = false
		h := setupHost{root: os.Getenv(remote.HostRootEnv)}
		n, left, err := leftGroupID(h.path("/etc/group"), who)
		if err == nil && !left {
			n, err = takeProjectID(projectIDsGiven(), h.path("/etc/passwd"), h.path("/etc/group"))
		}
		if err != nil {
			return 0, interrupted(ctx, fmt.Errorf("%w: no project user made", err))
		}
		id = strconv.Itoa(n)
	} else if err != nil {
		return 0, interrupted(ctx, err)
	}
	// The project's id is its Unix user's: a new one, before its entry, for a user the host step
	// makes now (given a uid above), whatever one of that name before left; else the one it has,
	// one made if it has none.
	op.phase = "id"
	users := serverDoorUsers()
	pid, made, err := users.idOf(project, id != "")
	if err != nil {
		report.Fail(err, report.Fix("remove that file, then add the user again, which gives it a new id"))
		return 1, said
	}
	// The project's id, given here to a project that had none: its end carries it.
	op.set(func(l *activity.Line) { l.Project = pid })
	op.phase = "user"
	var out bytes.Buffer
	if err := addUserRun(me.Username, who, tree, root, id).run(&out, func(err error) error {
		return fmt.Errorf("making %s failed: %w", who, err)
	}); err != nil {
		return 0, interrupted(ctx, err)
	}
	op.phase = "entry"
	if _, ok := d.Users[who]; !ok {
		body := "project: " + project + "\n"
		if tree != "" {
			body += "tree: " + tree + "\n"
		}
		if err := os.MkdirAll(filepath.Dir(entry), 0o700); err != nil {
			return 0, interrupted(ctx, err)
		}
		if err := os.WriteFile(entry, []byte(body), 0o600); err != nil {
			return 0, interrupted(ctx, err)
		}
	}
	if err := users.rewrite(); err != nil {
		return 0, interrupted(ctx, err)
	}
	gave := ""
	if had && made {
		gave = pid
	}
	sayAdded(report.Default(), who, project, entry, ref, had, remote.KeysLeft(remote.DoorKeysFile(who)), gave)
	if _, ok := d.Users[who]; !ok {
		// A first add: what the deploy user's releases of the project left is its now.
		if claims, err := projectClaims(claimsStore(r.Root), project); err == nil {
			// With the release root elsewhere than the deploy user's home, the project's
			// directory there is the user's tree now.
			dirs := filepath.Join(r.Root, project)
			if tree != "" {
				dirs = ""
			}
			sayTakenOver(report.Default(), who, project, dirs, claims)
		}
	}
	if host.SSHDBehind {
		lines := sshdBehindLines()
		report.Say(report.WarnLevel, lines[0], lines[1:], sshdReloadFix(ref, systemdHere(setupHost{root: os.Getenv(remote.HostRootEnv)})))
	}
	warnProcesses(report.Default(), setupHost{root: os.Getenv(remote.HostRootEnv)}, ref, groupOf)
	return 0, nil
}

// sayTakenOver says the uid claims of project a first add of its user who takes over, which
// the deploy user's releases of it left, nothing for none: they are by the project's name, so
// the user's removal lists them as its own; dirs is where the deploy user's directories of the
// project stay, "" when they are the user's tree now.
func sayTakenOver(log *report.Logger, who, project, dirs string, claims []uids.Claim) {
	if len(claims) == 0 {
		return
	}
	var names []string
	for _, c := range claims {
		names = append(names, fmt.Sprintf("%s (%d)", c.Owner, c.UID))
	}
	var details []string
	if dirs != "" {
		details = []string{"their directories stay the deploy user's, in " + dirs + ", until --destroy of each environment, from its checkout, removes them"}
	}
	log.Say(report.InfoLevel, who+" takes over the uid claims the deploy user's releases of "+project+" left here: "+strings.Join(names, ", "), details)
}

// projectIDsGiven is the deploy user's record of the highest id --project-users add gave a
// project user, in DoorDir.
func projectIDsGiven() string { return filepath.Join(remote.DoorDir(), "uids-given") }

// takeProjectID is the id the next project user and its group take, one number: past both the
// highest the record gives and the highest of the project users' range (door.ProjectIDMin to
// ProjectIDMax) that passwd and group hold, recorded before anything makes the user, under the
// record's lock, its wait said and bounded. An id is never given twice: a project added after
// another's removal would own what the removed user left on the host under its uid (a file
// outside its tree, a snapshot root of its own). It refuses once the range is spent.
func takeProjectID(record, passwd, group string) (int, error) {
	if err := os.MkdirAll(filepath.Dir(record), 0o700); err != nil {
		return 0, err
	}
	lock, err := takeLock(context.Background(), record+".lock", syscall.LOCK_EX, boundedWait{what: "another --project-users add", lock: activity.LockProjectUsers, bound: time.Minute}, report.Default())
	if err != nil {
		return 0, err
	}
	defer lock.Close()
	highest := door.ProjectIDMin - 1
	data, err := os.ReadFile(record)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return 0, err
	}
	if s := strings.TrimSpace(string(data)); s != "" {
		n, err := strconv.Atoi(s)
		if err != nil {
			return 0, fmt.Errorf("%s, the ids given to project users, does not read: %q", record, s)
		}
		highest = max(highest, n)
	}
	for _, f := range []string{passwd, group} {
		data, err := os.ReadFile(f)
		if err != nil {
			return 0, err
		}
		for _, line := range strings.Split(string(data), "\n") {
			if fields := strings.Split(line, ":"); len(fields) >= 3 {
				if n, err := strconv.Atoi(fields[2]); err == nil && n >= door.ProjectIDMin && n <= door.ProjectIDMax {
					highest = max(highest, n)
				}
			}
		}
	}
	next := highest + 1
	if next > door.ProjectIDMax {
		return 0, fmt.Errorf("every id of the project users' range, %d to %d, was given once already", door.ProjectIDMin, door.ProjectIDMax)
	}
	tmp := record + ".tmp"
	if err := os.WriteFile(tmp, []byte(strconv.Itoa(next)+"\n"), 0o600); err != nil {
		return 0, err
	}
	return next, os.Rename(tmp, record)
}

// leftGroupID is the gid of the group of who's name in group (a group file) that a project
// user's add left with no user (one cut between its groupadd and its useradd, or a removal on
// a host that keeps a user's group), left false when there is none. One with a member, or a gid
// out of the project users' range, is no project user's, and refused.
func leftGroupID(group, who string) (gid int, left bool, err error) {
	data, err := os.ReadFile(group)
	if err != nil {
		return 0, false, err
	}
	for _, line := range strings.Split(string(data), "\n") {
		f := strings.Split(line, ":")
		if len(f) < 4 || f[0] != who {
			continue
		}
		n, err := strconv.Atoi(f[2])
		if err != nil || n < door.ProjectIDMin || n > door.ProjectIDMax || f[3] != "" {
			return 0, false, fmt.Errorf("a group %s is there already (gid %s), and no project user's left: a project user's group is one --project-users add made", who, f[2])
		}
		return n, true, nil
	}
	return 0, false, nil
}

// sayAdded says on l that add made project's user who, its entry at entry, or that it was there
// already (had: its entry and its Unix user), or, gave not "", that it gave one there its id
// gave (it had none, added before devopsy gave ids), with the ways to its keys while it has none
// (keys), by ref, the deploy user's address as typed, or the server's placeholder with none:
// adding a key, its file the operator's to name (its placeholder), then keyWays' and a
// restricted one for CI.
func sayAdded(l *report.Logger, who, project, entry, ref string, had, keys bool, gave string) {
	msg := "project user " + who + " for " + project + ", its entry in " + entry
	switch {
	case had && gave != "":
		msg = "gave project user " + who + " for " + project + " its id " + gave + ", its entry in " + entry
	case had:
		msg = "project user " + who + " for " + project + " is there already, its entry in " + entry
	}
	var remedies []report.Remedy
	if !keys {
		// The ways to a key: each public key's file added (userKeyHint), keyWays', then CI's.
		remedies = append(remedies, userKeyHint(ref, project, "it has no key yet: add each person's public key"))
		remedies = append(remedies, keyWays(project, ref, nil, true)...)
		remedies = append(remedies, asDeployUser(report.Hint, ref, "or make and add a restricted key, for CI", "--ssh-keys-generate --for "+project+" --restricted"))
	}
	l.Say(report.InfoLevel, msg, nil, remedies...)
}

// projectDir says whether a directory named name in a release root is a project's: none
// starting with a dot (a home's .cache, .config) or a removal cut off (removing).
func projectDir(name string) bool {
	return !strings.HasPrefix(name, ".") && !removing.MatchString(name)
}

// closeDeployProjects closes to everyone else each project directory in root (projectDir)
// that the deploy user (uid) owns and others may enter, the door's space aside, and says
// which: its projects, made before the server had project users with the session's umask (a
// release closes its own since, remote's prelude), while a project user enters root to reach
// its own tree when root is not the deploy user's home.
func closeDeployProjects(root, space string, uid int) ([]string, error) {
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil, err
	}
	var closed []string
	for _, e := range entries {
		fi, err := e.Info()
		if err != nil || !fi.IsDir() || fi.Mode().Perm()&0o077 == 0 || !projectDir(e.Name()) || filepath.Join(root, e.Name()) == filepath.Clean(space) {
			continue
		}
		if st, ok := fi.Sys().(*syscall.Stat_t); !ok || int(st.Uid) != uid {
			continue
		}
		if err := os.Chmod(filepath.Join(root, e.Name()), 0o700); err != nil {
			return closed, err
		}
		closed = append(closed, e.Name())
	}
	return closed, nil
}

// removeKept removes what the door kept for project's user in space (door.LoginsDirOf,
// door.ImagesFileOf): its logins, its record of claimed images, and the record's lock last,
// under that lock.
func removeKept(space, project string) error {
	record := door.ImagesFileOf(space, project)
	lock, err := recordLock(report.Default(), project, record, nil)
	if errors.Is(err, os.ErrNotExist) {
		// No record was ever written, so no lock: only its logins, if any.
		return os.RemoveAll(door.LoginsDirOf(space, project))
	}
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := os.RemoveAll(door.LoginsDirOf(space, project)); err != nil {
		return err
	}
	for _, f := range []string{record, record + ".lock"} {
		if err := os.Remove(f); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

// removeProjectUser takes who's keys, then ends its processes (end): the door answers it no
// more first, so nothing it runs meanwhile gets a new call through. Its entry stays: a removed
// project user is one with no key, as a fresh add leaves it, its names its own
// (doorNameOwner), so no deploy project takes them while what it left is there, and its tree
// known; a key added takes it back. Asked again, it does it all again. It is the server's
// operation project-user-remove (userOp), its first change marked inside the keys' lock
// (markRemoval), the parts that went its line's (activity.PartKeys and the others), each once it
// went.
func removeProjectUser(d *remote.Door, project, who, entry string, end func(who string) error) int {
	// Run again, it finishes only while a mark or an entry is left (a door: users: line too):
	// a removal finishing a cut one whose entry went since, past its marks, finds neither.
	again := func(interrupted, holds bool) (string, []report.Remedy) {
		inConfig := false
		if d != nil {
			_, inConfig = d.Users[who]
		}
		if !holds && !fileExists(entry) && !inConfig {
			return "", nil
		}
		text := "to finish the removal, run it again once that is fixed:"
		if interrupted {
			text = "to finish the removal, run it again:"
		}
		fixes := []report.Remedy{offerAgain(report.Fix, text, func(server string) report.Offered { return remote.RemoveCommand(server, project) })}
		if !holds {
			return "", fixes
		}
		return "until the removal finishes, its marks hold " + who + " and the door answers " + who + " nothing", fixes
	}
	return userOp(activity.KindProjectUserRemove, project, "nothing removed", again, func(ctx context.Context, op *goOp) (int, error) {
		return removeUser(ctx, op, d, project, who, entry, end)
	})
}

// removeUser is removeProjectUser's checks and steps, said: its exit and its error, nil when it
// went (userOp), 0 with an error userOp says. An interrupt (ctx) ends it at its next check, the
// keys' lock wait of its first stretch included, never between that stretch and its user's end
// (endRemoval).
func removeUser(ctx context.Context, op *goOp, d *remote.Door, project, who, entry string, end func(who string) error) (int, error) {
	removing, keys := remote.DoorRemovingFile(who), remote.DoorKeysFile(who)
	// A destroy holds its marks until its last step: only it completes them.
	if fileExists(remote.DoorDestroyingFile(who)) {
		report.Fail(errors.New("the destroy of "+project+"'s project user did not complete"),
			remote.DestroyAgainFix(sessionServer(), project, ""))
		return 1, report.Refused(errSaid)
	}
	// A user the config names, under door: users:, has no entry file (remote.ServerDoor).
	inConfig := false
	if d != nil && !fileExists(entry) {
		_, inConfig = d.Users[who]
	}
	if !fileExists(entry) && !inConfig {
		// A removal that did not see itself through, whose user's door: users: line went since:
		// asked again, it does what is left, its keys first.
		if _, err := os.Lstat(removing); err == nil {
			if ctx.Err() != nil {
				return 0, errInterrupted
			}
			if err := lockedKeys(ctx, keys, func([]string) ([]string, error) { return nil, nil }); err != nil {
				return 0, err
			}
			op.wentPart(activity.PartKeys, "keys")
			return finishRemoval(ctx, op, d, project, who, end)
		}
		return fail("no project user for " + project + " here"), report.Refused(errSaid)
	}
	// The first change: an interrupt before it removed nothing.
	if ctx.Err() != nil {
		return 0, errInterrupted
	}
	if err := markRemoval(ctx, op, project, who, nil); err != nil {
		return 0, err
	}
	if code, err := finishRemoval(ctx, op, d, project, who, end); err != nil || !inConfig {
		return code, err
	}
	op.phase = "entry"
	// A user the config names: its entry is the admin's to drop, everything else of a removal
	// (its keys, which sshd takes from the keys file alone, its end, what the door kept) done
	// here the same. Its line is the one record of its names: dropped while something is under
	// them, nothing would destroy it any more.
	if held, err := heldBy(d, project, who); err != nil || len(held) > 0 {
		f := &report.Failure{Msg: who + "'s keys and processes are gone, and it still holds what is under its names, which its door: users: line in " + remote.UserConfigFile() + " is the one record of",
			Details: held, Remedies: []report.Remedy{remote.DestroyAgain(report.Fix, sessionServer(), project, "run its destroy first, which removes it and what it holds, then drop the line:")}}
		if err != nil {
			f.Err = fmt.Errorf("what it holds did not read: %w", err)
		}
		return failErr(f), f
	}
	report.Fail(errors.New(who+"'s keys and processes are gone, nothing is under its names, and door: users: in "+remote.UserConfigFile()+" still names it"),
		report.Fix("remove it there"))
	return 1, errSaid
}

// wentPart is a removal's part gone (activity.PartKeys and the others), its first change: kept
// in its record, as it goes, with the step it was in (phase), so a cut or a failure says what
// went.
func (op *goOp) wentPart(part, phase string) {
	op.changed, op.phase = true, phase
	op.changes(func(went []string) []string {
		if slices.Contains(went, part) {
			return went
		}
		return append(went, part)
	})
}

// heldBy is what of project's is still on the server, in words, as its destroy finds it and
// checks at its end (userDestroy.left): what a plain remove of a door: users: line refuses for,
// and a project user with no key is said to hold (keylessUsers).
func heldBy(d *remote.Door, project, who string) ([]string, error) {
	r, err := remote.ReleaseSettings()
	if err != nil {
		return nil, err
	}
	x := newUserDestroy(d, project, who, "", r.Root)
	if err := x.withPolicy(); err != nil {
		return nil, err
	}
	return x.left()
}

// markRemoval is a removal's first stretch, under the keys' lock: also first (a destroy's own
// mark, nil for none), the removal's mark (remote.DoorRemovingFile, with its project) and its
// end's, and the keys emptied, so a key's removal meanwhile, which holds that lock for its end,
// finds them all or none, and clears only its own mark. A failure or a cut session past here
// leaves the marks, which a removal asked again, or the next edit or listing of the user's
// keys, finish, the door answering the user nothing meanwhile. op, the removal's operation or
// the destroy's, learns each as it is written (wentPart: activity.PartMarks, then
// activity.PartKeys once the lock gave the keys up emptied); ctx's end ends the wait for that
// lock.
func markRemoval(ctx context.Context, op *goOp, project, who string, also func() error) error {
	err := lockedKeys(ctx, remote.DoorKeysFile(who), func([]string) ([]string, error) {
		if also != nil {
			if err := also(); err != nil {
				return nil, err
			}
			op.wentPart(activity.PartMarks, "keys")
		}
		if err := os.WriteFile(remote.DoorRemovingFile(who), []byte(project+"\n"), 0o600); err != nil {
			return nil, err
		}
		op.wentPart(activity.PartMarks, "keys")
		return nil, os.WriteFile(remote.DoorEndingFile(who), nil, 0o600)
	})
	if err == nil {
		op.wentPart(activity.PartKeys, "keys")
	}
	return err
}

// finishRemoval is endRemoval, then says what stays: its exit and its error, 0 with one userOp
// says.
func finishRemoval(ctx context.Context, op *goOp, d *remote.Door, project, who string, end func(who string) error) (int, error) {
	if err := endRemoval(ctx, op, d, project, who, end); err != nil {
		return 0, err
	}
	// Its entry stays, and so it stays a live user, its containers still there.
	op.phase = "live-users"
	if err := serverDoorUsers().rewrite(); err != nil {
		return 0, err
	}
	stays, hints := "its entry, Unix user, home and tree stay, holding its names", keptUserHints(project, sessionServer())
	if _, err := user.Lookup(who); err != nil {
		stays, hints = "its entry stays, holding its names; its Unix user was gone already", nil
	}
	report.Default().Say(report.InfoLevel, "removed "+who+"'s keys and ended its processes: it logs in no more, and the door answers it no more", []string{stays}, hints...)
	return 0, nil
}

// endRemoval ends who's processes (end), clears the end's mark, and removes what the door
// kept for it: the part of a removal that a failure lets it ask again. op, its operation (the
// removal's or the destroy's), learns each part as it goes (wentPart). Its errors carry no
// remedy: its caller's (userOp's again) knows whose run to ask again. The end comes whatever
// came before it, an interrupt included, its wait bounded (endProjectUser): what the removal
// left running must not outlive a removal that stopped halfway; an interrupt (ctx) stops it
// after the end, and a step that failed as it came is its interrupt (interrupted).
func endRemoval(ctx context.Context, op *goOp, d *remote.Door, project, who string, end func(who string) error) error {
	op.phase = "end"
	if err := endProjectUser(who, 0, end); err != nil {
		return fmt.Errorf("removed %s's keys, but %w", who, err)
	}
	op.wentPart(activity.PartProcesses, "kept")
	if ctx.Err() != nil {
		return errInterrupted
	}
	// What the door kept for it: its registry logins and the record of the images it claimed,
	// under the record's lock (doorSide.whileAUser), so a door request past its sudo before
	// the removal, which writes them only while the user has a key, brings neither back.
	if d != nil && d.Space != "" {
		if err := removeKept(d.Space, project); err != nil {
			return err
		}
		op.wentPart(activity.PartKept, "kept")
	}
	// Its marks last, the removal's after the end's: what is left until then is done again.
	for _, f := range []string{remote.DoorEndingFile(who), remote.DoorRemovingFile(who)} {
		if err := os.Remove(f); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	op.wentPart(activity.PartMarksCleared, op.phase)
	return nil
}
