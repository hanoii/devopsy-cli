package setup

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/hanoii/devopsy-cli/internal/activity"
)

// The activity log's items: the log itself (its directory, the file, its flag, the deploy
// user's group) and its rotation (LogrotateFile).
const (
	ItemActivity = "activity log"
	ItemRotation = "activity log's rotation"
)

// RefusalRotation: no logrotate or chattr, which rotate the log; it stops the rotation alone,
// the log made without them. RefusalActivity: the log's path is no root run's to act on (a part
// others may change, another user's directory, a log that is no file of its own); it stops the
// log and its rotation.
const (
	RefusalRotation = ItemRotation
	RefusalActivity = ItemActivity
)

// LogrotateFile is the log's rotation, which the system's logrotate reads.
const LogrotateFile = "/etc/logrotate.d/devopsy"

// LogrotateTemp starts the rotation's temporary file while it is put, outside
// /etc/logrotate.d/, where logrotate reads any name as a config.
const LogrotateTemp = "/etc/.devopsy-logrotate"

// AdmGroup is the group that reads the system's logs (Debian's, Ubuntu's): the log's, and the
// deploy user's too, so it reads the rotated files, which are root's.
const AdmGroup = "adm"

// The log's modes: its directory root's, the deploy user's group's to enter and read; the log
// the deploy user's, its group's to read; the projects' files' directory (activity.ProjectsDir)
// the deploy user's alone, no project user's to enter.
const (
	ActivityDirMode  = 0o751
	ActivityFileMode = 0o640
	ProjectsDirMode  = 0o700
)

// What the log's append-only flag is (ActivityFact.Flag).
const (
	FlagSet         = "set"
	FlagUnset       = "unset"
	FlagUnsupported = "unsupported" // the server keeps no such flag (activityRead)
)

// ActivityFact is the activity log as the deploy user judges it: each part of it that is not
// as devopsy makes it, what reads it, and what it holds.
type ActivityFact struct {
	// DirMissing: no log directory; DirWrong: its owner, group or mode not devopsy's, or no
	// directory.
	DirMissing bool `json:"dir_missing,omitempty"`
	DirWrong   bool `json:"dir_wrong,omitempty"`
	// FileMissing: no log; FileWrong: its owner, group or mode not devopsy's, or no file.
	FileMissing bool `json:"file_missing,omitempty"`
	FileWrong   bool `json:"file_wrong,omitempty"`
	// Flag is the log's append-only flag (FlagSet, FlagUnset, FlagUnsupported), "" for no log.
	Flag string `json:"flag,omitempty"`
	// Group is the log's group: AdmGroup, else the deploy user's own where the server has none.
	Group string `json:"group"`
	// Joins: the deploy user is to join AdmGroup, so it reads the rotated files.
	Joins bool `json:"joins,omitempty"`
	// Size is the log's size; Unwritten the lines it did not take since it last took one, which
	// an apply's own line shows taken again or counts once more (report.ActivityUnwritten).
	Size      int64 `json:"size,omitempty"`
	Unwritten int64 `json:"unwritten,omitempty"`
	// ProjectsUnwritten are the projects' files that did not take lines since they last took
	// one, each its own count, which only a line that file takes ends: no apply's line does.
	ProjectsUnwritten []ProjectUnwritten `json:"projects_unwritten,omitempty"`
	// ProjectsMissing: no projects' files' directory (activity.ProjectsDir); ProjectsWrong: its
	// owner, group or mode not devopsy's.
	ProjectsMissing bool `json:"projects_missing,omitempty"`
	ProjectsWrong   bool `json:"projects_wrong,omitempty"`
	// DayErrors and DayWarnings are the last day's lines, the server's log's and the projects'
	// files', that are errors and warnings by their syslog copy (activity.Troubles): read for
	// --server-info alone (serverFacts), none in --server-setup's facts.
	DayErrors   int `json:"day_errors,omitempty"`
	DayWarnings int `json:"day_warnings,omitempty"`
	// Syslog is what becomes of the lines' copy to syslog (activity.SyslogState, or
	// activity.SyslogOff): "" from a server before it.
	Syslog string `json:"syslog,omitempty"`
}

// ProjectUnwritten is a project's file's count of lines it did not take (ActivityFact).
type ProjectUnwritten struct {
	// Project is the project's name, else its file's (its id, or its user's login).
	Project string `json:"project"`
	// Path is the project's file that did not take them (activity.ProjectFile), Count the
	// lines not taken, and File the count's file.
	Path  string `json:"path"`
	Count int64  `json:"count"`
	File  string `json:"file"`
}

// Changes says whether an apply changes something of the log, or writes the line that shows
// it takes lines again (Unwritten).
func (a ActivityFact) Changes() bool {
	return a.DirMissing || a.DirWrong || a.FileMissing || a.FileWrong || a.Flag == FlagUnset || a.Joins || a.ProjectsMissing || a.ProjectsWrong || a.Unwritten > 0
}

// Differs are what of the log is not as devopsy makes it, in words, none when in sync.
func (a ActivityFact) Differs() []string {
	var w []string
	switch {
	case a.DirMissing:
		w = append(w, activity.Dir+" does not exist")
	case a.DirWrong:
		w = append(w, activity.Dir+" is not root's directory, its group the deploy user's, mode "+fmt.Sprintf("%o", ActivityDirMode))
	}
	switch {
	case a.FileMissing:
		w = append(w, activity.Path+" does not exist")
	case a.FileWrong:
		w = append(w, activity.Path+" is not the deploy user's file, group "+a.Group+", mode "+fmt.Sprintf("%04o", ActivityFileMode))
	}
	if a.Flag == FlagUnset {
		w = append(w, activity.Path+" is not append-only")
	}
	switch {
	case a.ProjectsMissing:
		w = append(w, activity.ProjectsDir+" does not exist")
	case a.ProjectsWrong:
		w = append(w, activity.ProjectsDir+" is not the deploy user's directory, mode "+fmt.Sprintf("%04o", ProjectsDirMode))
	}
	if a.Joins {
		w = append(w, "the deploy user is not in the "+AdmGroup+" group, which reads the log's rotated files")
	}
	return w
}

// LogrotateText is LogrotateFile's text: the log rotated monthly, or past maxSize bytes at its
// daily run, each rotated file kept maxDays days (rotate counted in days too, so maxage alone
// removes and a flood of lines evicts nothing younger), compressed from the second, so a line
// a writer had the log open for lands in the first; the new log made the deploy user's (user)
// in group, its flag lifted before the rotation and set again after (each a no-op where the
// server keeps none), and the rotated files given to root, so the deploy user can neither
// append to nor remove them. Every directive that names, places, copies, mails or compresses
// the rotated files (extension, by one the log's name does not end with) is set here, so no logrotate.conf of the server's changes what the reader
// finds (activity.ReadSince: path.N, path.N.gz).
func LogrotateText(user, group string, maxSize int64, maxDays int) string {
	var b strings.Builder
	b.WriteString(Header + "\n")
	b.WriteString(activity.Path + " {\n")
	for _, l := range []string{
		"monthly",
		"maxsize " + strconv.FormatInt(maxSize, 10),
		"maxage " + strconv.Itoa(maxDays),
		"rotate " + strconv.Itoa(maxDays),
		"start 1",
		"nodateext",
		// logrotate has no noextension: one the log's name does not end with undoes a global
		// one (extension .log would name the rotated files activity.1.log).
		"extension .devopsy",
		"noolddir",
		"nocopy",
		"nocopytruncate",
		"nomail",
		"missingok",
		"notifempty",
		"compress",
		"delaycompress",
		"compresscmd gzip",
		"uncompresscmd gunzip",
		"compressext .gz",
		"compressoptions -6",
		// Bare: logrotate before 3.22 reads the names with sscanf's %s, quotes kept in them.
		fmt.Sprintf("create %04o %s %s", ActivityFileMode, user, group),
	} {
		b.WriteString("\t" + l + "\n")
	}
	b.WriteString("\tprerotate\n\t\tchattr -a " + activity.Path + " 2>/dev/null || :\n\tendscript\n")
	b.WriteString("\tpostrotate\n\t\tchattr +a " + activity.Path + " 2>/dev/null || :\n\tendscript\n")
	b.WriteString("\tlastaction\n")
	b.WriteString("\t\tfor f in " + activity.Path + ".*; do\n")
	b.WriteString("\t\t\t[ -f \"$f\" ] && [ ! -L \"$f\" ] || continue\n")
	b.WriteString(fmt.Sprintf("\t\t\tchown %s \"$f\" && chmod %04o \"$f\"\n", shellWord("root:"+group), ActivityFileMode))
	b.WriteString("\t\tdone\n")
	b.WriteString("\tendscript\n")
	b.WriteString("}\n")
	return b.String()
}

// shellWord is s as one word of a shell, single-quoted.
func shellWord(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }
