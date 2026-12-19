package remote

import (
	"regexp"
	"slices"
	"strings"

	"github.com/hanoii/devopsy-cli/internal/activity"
)

// featureFlags and namedFeatures are what a script may need from the
// server's devopsy: every devopsy flag a script calls, by
// its name (release-id for --release-id), and named behaviors of a flag
// that came later. The server's devopsy reports its own in
// --release-settings (features=), and a script's prelude refuses only on
// one it needs and the server lacks, naming it (basePrelude): an older
// server still runs every command that needs nothing new. A change every
// script depends on (the prelude itself, --say) is a named feature found
// in the prelude's text, which every script carries.
//
// A script's needs are found in its text (Needs), so they never drift
// from what it calls; TestFeaturesCoverScripts fails on a flag a script
// calls that is not listed here.
var featureFlags = []string{
	"activity-read", "activity-write", "check-images", "check-mounts", "check-names", "check-start", "deploy-user-check", "destroy-data", "end-project-user", "env-trace", "export", "forward-serve", "free-uids", "gc-step", "images",
	"import", "missing-vars", "mnt-owners", "mnt-ready", "prepare-release", "project-users-step", "reboot-step",
	"release-id", "release-inherit", "release-settings", "release-steps", "run-step",
	"say", "server-facts", "server-ready", "server-setup-step", "shutdown-gate",
	"snapshot-step", "status-facts", "stdin-guard", "sync-key", "sync-push",
	"sync-services", "upgrade", "util-image", "watch-session",
}

// namedFeatures are behaviors of a flag that came after it, each found
// in a script by what it calls (for example a new word of
// --sync-services): add one when a script starts calling it.
var namedFeatures = []struct {
	Name string
	Uses *regexp.Regexp
}{
	// The data labels, devopsy.data=true|false and devopsy.data.copy: an
	// older devopsy refuses them or reads them as no data (a parent's
	// "nothing to sync", a child's first release live on empty data), so
	// every script copying data needs it. Not an activation's: an older
	// mounts check refuses the new values before the switch, and a
	// project without data labels releases there as before. Not settle,
	// which every activation calls (partialGuard), and which tolerates
	// labels it cannot read.
	{DataCopyFeature, regexp.MustCompile(`devopsy[ '\\]{1,8}--(sync-push|export|import)\b|devopsy[ '\\]{1,8}--sync-services[ '\\]{1,8}(prepare|finish|import|list)\b`)},
	// A sync across servers through a key made for it: the push takes it
	// on its stdin (--sync-push's key word), and the holder authorizes it
	// (--sync-key, a flag of its own). An older parent would wait for an
	// agent and read the key as its session's beats.
	{SyncKeyFeature, regexp.MustCompile(`devopsy[ '\\]{1,8}--sync-push([ '\\]{1,8}reset)?[ '\\]{1,8}key\b`)},
	// A sync's receive over its session, its key with no forward: the push relays each
	// entry's session to its daemon, and the holder's key runs a child that receives so.
	// An older parent would ask for a forward, an older child for a port.
	{SyncSessionFeature, regexp.MustCompile(`devopsy[ '\\]{1,8}--sync-push([ '\\]{1,8}reset)?[ '\\]{1,8}key\b|devopsy[ '\\]{1,8}--sync-key[ '\\]{1,8}add\b`)},
	// --reset: the parent's push wipes the child at its first write,
	// through the child's --sync-services wipe. An older parent would
	// sync without wiping, an older child refuse the word.
	{ResetFeature, regexp.MustCompile(`devopsy[ '\\]{1,8}--sync-push[ '\\]{1,8}reset\b|devopsy[ '\\]{1,8}--sync-services[ '\\]{1,8}wipe\b`)},
	// A sync whose finish left services down goes on to its run step, then starts what the
	// record still names (--sync-services start-left). An older child would refuse the word
	// as usage past its run step.
	{SyncStartLeftFeature, regexp.MustCompile(`devopsy[ '\\]{1,8}--sync-services[ '\\]{1,8}start-left\b`)},
	// The images' history and holds: a release's img record, names, ran
	// and restore against the release it replaces, a sync's data,
	// sync-check and sync-done, and every script defining img (its
	// '--images' line, found by its '--name': it passes --address too,
	// which an older devopsy refuses as usage, removals included, after
	// taking the locks).
	{DataImagesFeature, regexp.MustCompile(`\bimg(_checked)? (record|restore|ran|data|sync-check|sync-done)\b|'--images' '--name'`)},
	// Data following its version (devopsy.data.version) and tag: a
	// release's img check before its fetch, a rollback's checks
	// (rollback-target, restore), the restart's restore --restart and a
	// full restore's --restore, the words whose history lines carry a
	// version and a tag (ran, data, sync-check, sync-done), the restart's
	// last resort (hold, once get_images failed: an older server's held
	// its data on the newest image by other arguments), --export and
	// --import, whose header carries them, and a --no-code restore's
	// --check-images --restore. An older server would check by image
	// identity, hold every data service by digest, and read or write the
	// lines without their versions.
	{DataVersionFeature, regexp.MustCompile(`\bimg(_checked)? (check|rollback-target|ran|data|sync-check|sync-done|hold)\b|\bimg(_checked)? restore --(restart|restore)\b|devopsy[ '\\]{1,8}--(export|import)\b|devopsy[ '\\]{1,8}--check-images[ '\\]{1,8}--restore\b`)},
	// The server's own images settings: each release's mode from its
	// record (images.ModeOf), the image lock and the project's record
	// from the release root, found by the server's devopsy itself
	// (cmd/devopsy's serverImages) for --images, --export, --import and
	// --snapshot-step, which the scripts told before (--mode and --left of
	// --images, three variables exported around the others). An older
	// server, told nothing, would take build mode for every release
	// (restoring a release made in image mode as if it had built its
	// images) and hold no lock and no record.
	{RecordModeFeature, regexp.MustCompile(`devopsy[ '\\]{1,8}--(images|export|import|snapshot-step)\b`)},
	// devopsy.mnt.owner in copies: the child's list gains each entry's
	// owner, which the parent's rsync applies (--chown), and an mnt
	// import gives what it extracted to its owner. An older parent would
	// copy the parent's owners, an older child list none, an older
	// server's import keep the tar's.
	{MntOwnerFeature, regexp.MustCompile(`devopsy[ '\\]{1,8}--(sync-push|import)\b|devopsy[ '\\]{1,8}--sync-services[ '\\]{1,8}list\b`)},
	// The images that ran on a volumes service's data, in its export's tar
	// (images.ExportKey), which an import checks and holds the service
	// on. An older server would export without them and import as if
	// none were there, unchecked.
	{ExportImagesFeature, regexp.MustCompile(`devopsy[ '\\]{1,8}--(export|import)\b`)},
	// Release snapshots: an activation taking the snapshot of the release
	// it replaces calls --snapshot-step's release words, which a devopsy
	// with manual snapshots only refuses as usage once the locks are held.
	{ReleaseSnapshotsFeature, regexp.MustCompile(`devopsy[ '\\]{1,8}--snapshot-step[ '\\]{1,8}release-`)},
	// What came with release snapshots, under their name: the mounts
	// check's words after restored, restart (the restart after a failed
	// run step) and a restore's snapshot, which a devopsy without them
	// refuses as usage after the switch.
	{ReleaseSnapshotsFeature, regexp.MustCompile(`devopsy[ '\\]{1,8}--check-mounts[ '\\]{1,8}restored[ '\\"]{1,8}(restart|\$snap)`)},
	// The util image a script runs, devopsy.internal/util:5 (setfacl, for the door's
	// grants), whose tag a devopsy without it never readies, where a sync's
	// receive runs it after its claim (the copy then counted as cut).
	// childNeeds carries it to the child's first session, so a child
	// lacking it refuses before anything stops. A new tag of UtilImage is a
	// named feature of its own.
	{UtilImageFeature, regexp.MustCompile(regexp.QuoteMeta(UtilImage))},
	// devopsy's containers found by their labels (ContainerLabels): the
	// receive script a push writes runs the child's rsync, which the
	// child's holder removes by its labels once it decides. An older
	// parent would start it unlabeled, and a write could outlive its
	// sync; an older child finds it by its name, still the same.
	{ContainerLabelsFeature, regexp.MustCompile(`devopsy[ '\\]{1,8}--sync-push\b`)},
	// --project-users remove <project> --destroy: an older server's step refuses the modifier
	// as usage, naming no upgrade.
	{ProjectUserDestroyFeature, regexp.MustCompile(`devopsy[ '\\]{1,8}` + ProjectUsersFlag + `[ '\\]{1,8}remove[ '\\]{1,8}[a-z0-9-]+[ '\\]{1,8}--destroy\b`)},
	// --say --since (sayTook): an older --say would print "--since" as
	// the message, and the rest as details.
	{SaySinceFeature, regexp.MustCompile(`devopsy[ '\\]{1,8}` + SayFlag + `[ '\\]{1,8}info[ '\\]{1,8}` + SaySinceFlag + `\b`)},
	// --say's remedies (sayRemedies): an older --say would print
	// "--fix" and each word after it as details.
	{SayRemediesFeature, regexp.MustCompile(`devopsy[ '\\]{1,8}` + SayFlag + `\b[^\n]* (` + SayFixFlag + `|` + SayHintFlag + `) "`)},
	// The image lock in the directory --release-settings names (images=): an older server
	// names none, and the lock would be taken at the filesystem's root.
	{ImagesDirFeature, regexp.MustCompile(`\$images_dir/`)},
	// --server-ready <server> refuse: an older server's devopsy would read the word as a usage
	// error, and a first release's write of what it inherits would fail on it.
	{ServerReadyRefuseFeature, regexp.MustCompile(`devopsy[ '\\]{1,8}` + ServerReadyFlag + `[ '\\]{1,8}\S+?[ '\\]{1,8}` + ServerReadyRefuseWord + `\b`)},
	// --release-inherit takes: an older server's devopsy would read the word as a usage
	// error, and a child's check would fail on it.
	{InheritTakesFeature, regexp.MustCompile(`devopsy[ '\\]{1,8}--release-inherit[ '\\]{1,8}takes\b`)},
	// --project-users setup: an older server's step would read the word as a usage error.
	{ProjectUsersSetupFeature, regexp.MustCompile(`devopsy[ '\\]{1,8}` + ProjectUsersFlag + `[ '\\]{1,8}setup\b`)},
	// --release-steps' check phase: an older server's devopsy would read the word as a usage
	// error, and a rollback would fail before anything changed.
	{StepsCheckFeature, regexp.MustCompile(`devopsy[ '\\]{1,8}--release-steps[ '\\]{1,8}\S+?[ '\\]{1,8}check\b`)},
	// The activity of syncs: a holder's sync or reset, an --inherit's line, a mark's note, a
	// release's start naming its parent, and the sweep skipping its script's own record
	// (--self), which every script taking the release lock exclusively runs. An older writer
	// refuses each as usage, which the scripts silence, so their lines would go unwritten.
	{ActivitySyncsFeature, regexp.MustCompile(`devopsy[ '\\]{1,8}` + ActivityWriteFlag + `[ '\\]{1,8}(start[ '\\]{1,8}(sync|reset)\b|line[ '\\]{1,8}inherit\b|note[ '\\]{1,8}(marked|cleared)\b|sweep\b[^\n]*--self\b)|\bact_start\b[^\n]*--parent\b`)},
	// The activity of the data's operations a script writes: a take's, a snapshot's export's
	// and import's starts, a take's snapshot set in its record. An older writer refuses each
	// as usage, which the scripts silence, so their lines would go unwritten.
	{ActivityDataFeature, regexp.MustCompile(`devopsy[ '\\]{1,8}` + ActivityWriteFlag + `[ '\\]{1,8}start[ '\\]{1,8}(` + activity.KindSnapshot + `|` + activity.KindSnapshotExport + `|` + activity.KindSnapshotImport + `)[ '\\]|\bact_set[ '\\]{1,8}snapshot\b`)},
	// The activity of the removals: a destroy's and a removal of releases' starts, a destroy's
	// records beside server.yaml, its places set as it goes, and the notes of what a destroy
	// removes. An older writer refuses each as usage, which the scripts silence, so their lines
	// would go unwritten. The sweep of those records is none of it:
	// the writer finds them itself, from the base it sweeps.
	{ActivityRemovalsFeature, regexp.MustCompile(`devopsy[ '\\]{1,8}` + ActivityWriteFlag + `[ '\\]{1,8}(start[ '\\]{1,8}(` + activity.KindDestroy + `|` + activity.KindReleasesRemove + `)[ '\\]|records\b|note[ '\\]{1,8}(` + activity.KindLeftoverRemoved + `|` + activity.KindLeftoverEmptied + `)\b)|\bact_note[ '\\]{1,8}` + activity.KindMovedRemoved + `\b|\bact_set[ '\\]{1,8}at\b`)},
	// A step's own exit on an end, where its operator's exit is another (act_end): an older
	// writer refuses it as usage, which the scripts silence, so every operation's end would go
	// unwritten.
	{ActivityStepExitFeature, regexp.MustCompile(StepExitFlag + `\b`)},
	// The activity of who reached an environment's values and the server: a --vars edit's line,
	// which changes what a release sees and so is never left unwritten in silence. Its reads, the
	// keys' lines and a script's lock wait given up are optional (act_try), never a need.
	{ActivityAccessFeature, regexp.MustCompile(`devopsy[ '\\]{1,8}` + ActivityWriteFlag + `[ '\\]{1,8}line[ '\\]{1,8}(` + activity.KindVarsSet + `|` + activity.KindVarsUnset + `)\b`)},
}

// ActivityAccessFeature is the named feature of the activity of access: a --vars edit's line
// (a need), and the optional lines of reads, keys and lock waits given up (act_try).
const ActivityAccessFeature = "activity-access"

// ActivityStepExitFeature is the named feature of an end's step exit (StepExitFlag).
const ActivityStepExitFeature = "activity-step-exit"

// StepExitFlag is --activity-write end's step's own exit, where the operator's is another.
const StepExitFlag = "--step-exit"

// ActivitySyncsFeature is the named feature of the activity of syncs, their marks and the
// sweep's --self.
const ActivitySyncsFeature = "activity-syncs"

// ActivityDataFeature is the named feature of the activity of snapshots' takes, exports and
// imports.
const ActivityDataFeature = "activity-data"

// ActivityRemovalsFeature is the named feature of the activity of destroys and removals of
// releases.
const ActivityRemovalsFeature = "activity-removals"

// ServerReadyRefuseFeature is --server-ready's refuse word's named feature.
const ServerReadyRefuseFeature = "server-ready-refuse"

// StepsCheckFeature is --release-steps' check phase's named feature.
const StepsCheckFeature = "release-steps-check"

// InheritTakesFeature is --release-inherit takes's named feature.
const InheritTakesFeature = "inherit-takes"

// ProjectUserDestroyFeature is --project-users remove <project> --destroy's named feature.
const ProjectUserDestroyFeature = "project-user-destroy"

// UIDsFeature is the server's devopsy giving every release's load its uids
// (DEVOPSY_UID, DEVOPSY_PROJECT_UID) from its claims. No script calls it:
// a release needs it when its compose files read either (Call's AlsoNeeds),
// since an older server leaves them unset and compose refuses after the
// upload.
const UIDsFeature = "uids"

// InstanceEnvFeature is the server's devopsy reading instances: as a map of instances and
// their env in a release's config. No script calls it: a release needs it when its
// config.yaml writes instances: as a map (InstancesMap, Call's AlsoNeeds), since an older
// server's devopsy fails on that config in every command of the release, after the upload.
const InstanceEnvFeature = "instance-env"

// projectFeatures are named features a release needs for what its project
// reads or its config writes, never found in a script's text; sessionFeatures
// what every session but a -t one needs (Call.Run).
var (
	projectFeatures = []string{UIDsFeature, InstanceEnvFeature}
	sessionFeatures = []string{ProvenLinesFeature}
	// optionalFeatures are listed and never needed: a script's line of them goes through act_try
	// (headDevopsy), which runs nothing on a server that does not list them, so a shell or a read
	// is never refused for the log.
	optionalFeatures = []string{ActivityExecFeature, ActivityServerFeature}
)

// ActivityExecFeature is the named feature of the activity of what devopsy runs on a target: its
// writer takes a --shell-host's line.
const ActivityExecFeature = "activity-exec"

// ActivityServerFeature is the named feature of the activity of the server's own operations: its
// writer takes a reboot's rebooted note.
const ActivityServerFeature = "activity-server"

// ImagesDirFeature is --release-settings naming where the user's image lock is (images=).
const ImagesDirFeature = "images-dir"

// ProjectUsersSetupFeature is the named feature of --project-users setup.
const ProjectUsersSetupFeature = "project-users-setup"

// SayRemediesFeature is the named feature of --say --fix and --hint.
const SayRemediesFeature = "say-remedies"

// SaySinceFeature is the named feature of --say --since.
const SaySinceFeature = "say-since"

// ContainerLabelsFeature is the named feature of devopsy's containers'
// labels (EnvLabel, TaskLabel).
const ContainerLabelsFeature = "container-labels"

// RecordModeFeature is the named feature of the server finding its
// images' settings itself, each release's mode from its record first.
const RecordModeFeature = "record-mode"

// UtilImageFeature is UtilImage's tag's named feature: devopsy.internal/util:5.
const UtilImageFeature = "util-image-5"

// ReleaseSnapshotsFeature is release snapshots' named feature.
const ReleaseSnapshotsFeature = "release-snapshots"

// ExportImagesFeature is the export's images' named feature.
const ExportImagesFeature = "export-images"

// MntOwnerFeature is devopsy.mnt.owner's named feature, for copies.
const MntOwnerFeature = "mnt-owner"

// DataImagesFeature is the images' history and holds' named feature.
const DataImagesFeature = "data-images"

// DataVersionFeature is the named feature of data following its version
// (devopsy.data.version) and tag.
const DataVersionFeature = "data-version"

// SyncStartLeftFeature is --sync-services start-left's named feature.
const SyncStartLeftFeature = "sync-start-left"

// ResetFeature is --reset's named feature.
const ResetFeature = "reset"

// SyncKeyFeature is the push's named feature for a sync's key, in place of
// the operator's forwarded agent.
const SyncKeyFeature = "sync-push-key"

// SyncSessionFeature is the named feature of a sync's receive over its session.
const SyncSessionFeature = "sync-session"

// DataCopyFeature is the data labels' named feature: devopsy.data=true
// and devopsy.data.copy (the data-labels before it read devopsy.data as
// the copy's method).
const DataCopyFeature = "data-copy"

// flagUse finds a devopsy flag a script calls, quoted or not (inside
// a quoted command too, the fetch's).
var flagUse = regexp.MustCompile(`devopsy[ '\\]{1,8}--([a-z][a-z-]*)`)

// FeaturesList is the features this devopsy has, space-separated, for
// --release-settings.
func FeaturesList() string {
	names := slices.Concat(featureFlags, projectFeatures, sessionFeatures, optionalFeatures)
	for _, f := range namedFeatures {
		if !slices.Contains(names, f.Name) {
			names = append(names, f.Name)
		}
	}
	slices.Sort(names)
	return strings.Join(names, " ")
}

// flagsCalled is every flag script puts after a devopsy, once each, in
// order: devopsy's own, and compose's that a step or the operator's
// command starts with (--profile web up).
func flagsCalled(script string) []string {
	var flags []string
	for _, m := range flagUse.FindAllStringSubmatch(script, -1) {
		if !slices.Contains(flags, m[1]) {
			flags = append(flags, m[1])
		}
	}
	return flags
}

// Needs is the features script calls, sorted: its devopsy flags that are
// features (never compose's, which no devopsy reports: a step starting
// with one would be refused everywhere), then the named features it uses.
// TestFeaturesCoverScripts checks devopsy's own scripts call no flag
// outside featureFlags.
func Needs(script string) []string {
	var needs []string
	for _, f := range flagsCalled(script) {
		if slices.Contains(featureFlags, f) {
			needs = append(needs, f)
		}
	}
	for _, f := range namedFeatures {
		if f.Uses.MatchString(script) && !slices.Contains(needs, f.Name) {
			needs = append(needs, f.Name)
		}
	}
	slices.Sort(needs)
	return needs
}

// needsEnv names, for basePrelude's check, what the script needs: set by
// Call.Run in front of every script it sends.
const needsEnv = "devopsy_needs"

// needsLine is the line Call.Run puts in front of script, with also's needs.
func needsLine(script string, also ...string) string {
	needs := Needs(script)
	for _, n := range also {
		if !slices.Contains(needs, n) {
			needs = append(needs, n)
		}
	}
	return needsEnv + "=" + Quote(strings.Join(needs, " ")) + "\n"
}

// NeedsOf are what scripts need (Needs), for a session that checks what later sessions'
// scripts need too (Call.AlsoNeeds).
func NeedsOf(scripts ...string) []string {
	var needs []string
	for _, s := range scripts {
		needs = append(needs, Needs(s)...)
	}
	return needs
}
