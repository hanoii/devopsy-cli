package report

import (
	"slices"

	"github.com/hanoii/devopsy-cli/internal/vocab"
)

// Code names a condition a message is said with, so whoever can only pass the message on (a
// project user) and whoever acts on it (the server's admin) name it the same: W and four
// digits, each with one meaning, never reused or renumbered once released. Desc is what the
// message's first line says after the code (Msg). Only what is said for an admin has a code.
type Code struct {
	ID, Desc string
}

// FirewallNotLoaded: devopsy's firewall on the server is not as devopsy loads it (a reload of
// the server's own firewall, an iptables -F, a failed load).
var FirewallNotLoaded = Code{"W0001", "the server's firewall is not loaded as devopsy loads it"}

// SpaceUnguarded: the door's space, the directory where devopsy keeps project users' data, is
// not on a mount with nosuid and nodev (none, or one without them), so the door refuses every
// request.
var SpaceUnguarded = Code{"W0002", "the project users' directory is not on a mount with nosuid and nodev"}

// What --server-info warns of that only the server's admin can fix: the server's devopsy
// older than the operator's, a reboot the system asks for, a clock out of sync, Kexec
// HandOver's CMA, a snapshot root with no volume of its own, a tool missing.
var (
	OlderDevopsy   = Code{"W0003", "the server's devopsy is older than " + vocab.Operator.Poss}
	RebootNeeded   = Code{"W0004", "the server needs a reboot"}
	ClockUnsynced  = Code{"W0005", "the server's clock is not synchronized"}
	KexecHandOver  = Code{"W0006", "Kexec HandOver keeps memory as CMA, which only movable pages may use"}
	SnapshotOnData = Code{"W0007", "the snapshot root is on the release root's filesystem"}
	ToolMissing    = Code{"W0008", "the server lacks a tool devopsy uses"}
)

// NotDeployUser: a session logged in as another user than the one the server records as its
// deploy user (/etc/devopsy/deploy-user), neither root nor a project user, which every
// session's devopsy refuses: two docker users would share one daemon's compose names and uids.
var NotDeployUser = Code{"W0009", "this login is not the server's deploy user"}

// DeployUserUnread: the server's record of its deploy user (/etc/devopsy/deploy-user) cannot be
// read, or names no one user, so every session but root's and a project user's is refused: only
// root writes it, and devopsy never guesses who it names.
var DeployUserUnread = Code{"W0010", "the server's record of its deploy user cannot be read"}

// VetFailed: the admin's program for a label (door: vets:) did not judge a project's
// file: it did not start, refused as the admin's (exit 2, its words above), exited with another
// status than its own, or printed what no vet prints; VetTimedOut: it did not end within its
// bound, and was killed. Either refuses the start.
var (
	VetFailed   = Code{"W0011", "the server's check of the project's labels failed"}
	VetTimedOut = Code{"W0012", "the server's check of the project's labels did not end in time"}
)

// LabelUnchecked: a project's label, in its compose file or its image, is one the server
// neither checks (door: vets:) nor lets through (door: labels:), which refuses the start: a
// tool reading labels could take it (a proxy routing by it), and only the admin can say
// which are harmless.
var LabelUnchecked = Code{"W0013", "a project's label is one the server neither checks nor lets through"}

// DoorConfigUnread: the deploy user's config of the door (config.yaml's door:, its users'
// entries) does not read (a key it does not know, a label that overlaps another), so the door
// answers no project user's request.
var DoorConfigUnread = Code{"W0014", "the server's settings for project users cannot be read, so every project user is refused"}

// DoorRecordsUnwritten: the door could not write what it keeps for its project users at a
// request's start (the live users' list, a project's record of its starts, the request's run),
// for another cause than a wait or settings that do not read (a disk full, a mode changed), so
// it refuses, a run unrecorded only what starts something or gives access.
var DoorRecordsUnwritten = Code{"W0015", "the server could not update its records of project users"}

// ActivityUnwritten: the server's activity log did not take devopsy's last lines (its file gone
// from its directory, a disk full, an owner or a mode changed), counted beside the deploy
// user's server.yaml until a line goes through, or a project's file its project's lines, counted
// apart until that file takes one: its words true of either file.
var ActivityUnwritten = Code{"W0016", "an activity file on the server does not take devopsy's lines"}

// ShutdownLeft: the server's last shutdown stopped containers in order, and no start after
// Docker's took its record (the start's unit failed, was disabled, or Docker did not start), so
// they are still down.
var ShutdownLeft = Code{"W0017", "what the server's last shutdown stopped was not started again"}

// ActivityUncopied: the activity log's lines are copied to syslog (activity: syslog), and the
// socket at /dev/log refuses them, nothing listening there (under systemd, journald's socket
// units stopped): each copy is dropped. W0018 is retired.
var ActivityUncopied = Code{"W0019", "nothing listens at /dev/log, so the activity log is not copied to syslog"}

// Codes is the registry, every code once, which docs/codes.md lists.
var Codes = []Code{FirewallNotLoaded, SpaceUnguarded, OlderDevopsy, RebootNeeded, ClockUnsynced, KexecHandOver, SnapshotOnData, ToolMissing, NotDeployUser, DeployUserUnread, VetFailed, VetTimedOut, LabelUnchecked, DoorConfigUnread, DoorRecordsUnwritten, ActivityUnwritten, ShutdownLeft, ActivityUncopied}

// CodeOf is the registry's code by its ID.
func CodeOf(id string) (Code, bool) {
	for _, c := range Codes {
		if c.ID == id {
			return c, true
		}
	}
	return Code{}, false
}

// Msg is a coded message's first line, the same for every reader: the code, a colon, its
// description.
func (c Code) Msg() string { return c.ID + ": " + c.Desc }

// ForAdmin is a coded message's detail for a reader who can only pass it on, the code
// repeated in it, and no way out: what the admin does is the admin's (docs/codes.md).
func (c Code) ForAdmin() string { return "report " + c.ID + " to the server's admin" }

// SayCode says c at lv, its first line Msg, with the details and remedies of a reader who acts
// on it.
func (l *Logger) SayCode(lv Level, c Code, details []string, remedies ...Remedy) {
	l.codeSaid(c)
	l.Say(lv, c.Msg(), details, remedies...)
}

// codeSaid tells OnCode of c, where it is set.
func (l *Logger) codeSaid(c Code) {
	if l.OnCode != nil && c.ID != "" {
		l.OnCode(c)
	}
}

// SayForAdmin says c at lv to a reader who can only pass it on: Msg, its details, then ForAdmin,
// and no remedy (a warning of what goes on, an error of what the reader's command could not do).
func (l *Logger) SayForAdmin(lv Level, c Code, details ...string) {
	l.codeSaid(c)
	l.Say(lv, c.Msg(), append(slices.Clip(details), c.ForAdmin()))
}
