# Activity

The server's activity log, `/var/lib/devopsy/activity.log`, and `--activity`. Code: `internal/activity/` (the line, the kinds' registry, `Append`, the reader), `cmd/devopsy/activity.go` (what every line carries, the setup's item, `--server-setup`'s and `--upgrade`'s lines), `cmd/devopsy/activity_view.go` (`--activity`, `--activity-read`), `cmd/devopsy/activity_write.go` (`--activity-write`), `internal/activity/record.go` (an operation's record), `internal/remote/activityscript.go` (the scripts' helpers), `internal/setup/activity.go` (the item's facts and the rotation's text), `internal/remote/serversetup.go` (`ActivityRootScript`), `internal/remote/session.go` (the op, `by` and `run` through sessions). User docs: `docs/activity.md`, `docs/servers.md`, `docs/config.md`, `docs/codes.md` (`W0016`).

## Lines

- A line is JSON in `activity.Line`'s key order, the time first, built from typed fields, its `msg` from its kind's words in `activity.Kinds`, never raw text: a reader of a broken server greps it, and JSON escapes what a name could smuggle.
- A kind is written only once it is in `activity.Kinds` and in `docs/activity.md`'s table (`Encode` refuses any other): a reader meeting an unknown kind, from another version's rotated file, shows its `msg`.
- A line is at most 4 KiB (`activity.MaxLine`), its `msg` cut first and said so, then its `changed` list counted in `more`.
- `env` is the environment's directory form, `<project>/[<instance>/]<environment>`, never its compose name (for example `shop-admin-prod` could be three environments), and none for the server's own lines.
- `user` is the login, a fact; `by`, `from` and `run` are the session's claims (`remote.Claims`, `SSH_CONNECTION`), shown as claims and never trusted for a decision.
- `run` is taken only from `DEVOPSY_RUN_URL` in the operator's process environment, `https` and at most 300 bytes, never from a project's `.env`: a URL built by devopsy would be one per CI vendor.

## The op

- A devopsy that resolves an address makes its own op (`remote.Op`, `NewOp`, the sync's id format) and exports it into every session it opens; a devopsy in a session writes the session's (`DEVOPSY_INTERNAL_OP`).
- A `## Needs:` command's environment has no session's op, `by` or `run` (`cli.Build`): its devopsy calls are invocations of their own, and an outer command's id never reaches them.

## The writer

- Only the server's devopsy writes a line, through `activity.Log.Append`, never a script's `echo`: one writer keeps the format, the caps and the escaping in one place.
- `Append` opens the file `O_WRONLY|O_APPEND` without `O_CREAT` for each line and writes it in one `write`, then `fsync`: concurrent writers never interleave, and the directory is root's.
- The writer and the reader open the log with `O_NONBLOCK` and `O_NOFOLLOW` and take a regular file only (`openRegular`): a pipe at its path would hold them, and a link would lead the lines into whatever file it names.
- Every read of a line, the log's, a rotated file's, `Follow`'s and a record's, goes through one `lineReader`, which keeps a line's first 64 KiB and drops the rest as it reads: one line no writer of devopsy's wrote costs only those bytes.
- A read of the log holds every file it reads, the live log opened first, one rotated file per number, the plain one while gzip writes its `.gz`, and reads them all again when a rotation moved any of them meanwhile, the rotated ones included (`readSince`, `rotatedMoved`); `Follow` holds the file it reads across its polls (`tail`): a rotation moves the files' names, never the files.
- The writer never fails, delays or speaks in what it records: a line not taken adds a byte to `activity-unwritten` beside `server.yaml`, removed by the next line taken, which the item warns of as `W0016` in `--server-info` and `--server-setup`.
- The count makes the item's step go (`ActivityFact.Changes`), so `--server-setup`, `W0016`'s fix, applies and writes its line, which ends the count or adds to it: a count no line can end would warn of a log that takes lines.
- A server with no setup record, the one sign of a server `--server-setup` set up, has no log (`activityLog`) and counts nothing; on any other, a line not taken is counted, at once with no directory, else after the file is tried again for 100 ms while a rotation may be under way (`openPast`, a reader's open too: the log gone, or a new one empty and not yet the writer's, logrotate's create making it root's before giving it to its owner).
- The log's path is a constant (`activity.Path`), under `remote.HostRootEnv` in a development build only (`deployUserHost`): a release build reads no variable for where it writes.
- A project user writes nothing (`activityLog`), and its `--activity` is refused, until the door writes and reads for it.

## The setup's item

- The log is two steps of `--server-setup` and `--upgrade`'s apply, `StepActivity` and `StepRotation`, run after Docker's restart and before the firewall, by a root run of their own (`activityRun`), the only one with `CAP_LINUX_IMMUTABLE`: the flag needs it, and no other run gets it.
- The log is under `/var/lib`, never `/var/log`: `/var/log`'s owner and mode are the system's and differ (rsyslog makes it a group's to write), and devopsy depends on no system default it does not own.
- The directory is root's, in the deploy user's group, 0751; the log the deploy user's, in `adm` (the deploy user's own group where the server has none, said), 0640, append-only where the server keeps the flag: logrotate refuses a directory a non-root user can write.
- A path a root step could be led elsewhere through is refused before anything changes (`RefusalActivity`, stopping the log and its rotation): a directory above it others may write or a link (`swappable`), the directory no directory, not root's or others' to write, the log no regular file or one with other names. The root run judges the same again (`safe_path` and its own tests) and touches nothing when it fails.
- Only root's directory no one else may write is taken: another's, the deploy user's included, or one others may write, may hold names they put there.
- The flag guards against mistakes and tools, never against the deploy user's code (it is off during a rotation); a server that keeps none gets the log without it, said as info, never a refusal.
- Whether the server keeps the flag (`flagKept`) is read with `lsattr` on the nearest directory of the log's filesystem the deploy user may read, from the log's directory up, and taken as kept with none or with no `chattr` (its refusal says so): only a filesystem read to have none is one without it. It holds only where devopsy's root is the kernel's (`kernelRoot`, its uid map the whole range): a server that is itself a container's sets none. Elsewhere a `chattr +a` refused is a failure, said.
- The log's own flag is read with `lsattr` (`appendOnly`) only when the log is the deploy user's, and set again once its owner is put back.
- The deploy user joins `adm` (`usermod -aG`), so it reads the rotated files, which `lastaction` gives to root in `adm`, 0640: the deploy user can neither append to nor remove them.
- Under a host root (the tests', a development build's), root's uid is the user devopsy runs as (`setupHost.rootUID`, the script's `ruid`): no one else can make an owner there.
- Without `chattr` or `logrotate` the rotation alone is refused (`RefusalRotation`), its fix the tools topic, the log made all the same, and the two tools are said by that refusal only, never also as tools missing (`serverTool.activity`).
- The rotation's file is devopsy's text (`setup.LogrotateText`), put by `hostPut` with `logrotate -d` as its check and its temporary file outside `/etc/logrotate.d/`, where logrotate reads any name: `-d` exits 0 on a syntax error, so the text's tests are the guard for its syntax.
- The rotation's `create` line names its user and group bare: logrotate before 3.22 keeps quotes in a name, takes the user for unknown and skips the log.
- The text sets every directive that names, places, copies, mails or compresses the rotated files (`nodateext`, `noolddir`, `start 1`, gzip and `.gz`, and `extension` by one the log's name does not end with, since logrotate has no `noextension`), so the server's `logrotate.conf` changes nothing the reader finds (`path.N`, `path.N.gz`).
- The text lifts and sets the flag always, each a no-op where the server keeps none: it never follows a read of the flag, which the deploy user may not make.
- `delaycompress` leaves the newest rotated file plain: a writer that opened the log just before its rename writes into it, never into a file already compressed.
- `lastaction` gives root only the rotated files that are files, never what a link names.
- A failure inside the log's step (its directory or the log not made or given back, the flag, `adm`) leaves what of the log comes after it, and the join to `adm` and the rotation go on; only a path refused before anything changes stops the run (`refuse`).
- Each failure of the root run is said once, by the run, at the apply's level (`failLine`, a warning under `--upgrade`), which marks it per step (`ActivityLogFailed`, `ActivityRotateFailed`) and exits `remote.RootSaid`, the one code of a root run's failure said, shared with `--project-users setup`'s run (`scriptExit`): no second error for its exit, and a step that failed is not judged again, the other one is.
- An apply whose own line the log does not take either says `W0016` again, with the disk as its fix only where the log's step went or had nothing to do (`activityLeft`): a step refused, not applied or failed was said above with its own fix.
- `rotate` counts days as `maxage` does, so `maxage` alone removes and no flood of lines evicts a file younger than `max_age` where logrotate runs daily, as the systems run it.
- The settings are the deploy user's `activity:` (`max_size`, `max_age` rounded up to whole days), never a project's.
- What the run did is judged again by `rootRunDid`, as every setup root run's is.

## The setup's lines

- Every apply writes one line at its end, whatever exit it takes (`setupLine`, from `applySetup`'s `end`): its result `ok`, `refused` where a refusal stopped it and nothing changed (under `--upgrade` too, whose refusals are warnings), else `failed`.
- The line is `upgrade` only after an upgrade that replaced devopsy, which passes the version it replaced (`--upgraded-from`, `upgradeApply`) as `was`; an `--upgrade` that replaced none and applies again (the last apply failed) writes `server-setup`'s.
- An upgrade's apply is judged by the version now in place, the new one once replaced: the record names the old one after a clean apply.
- A `--server-setup` with nothing to change runs no apply and writes no line.

## Operations

- A release, a rollback, a restore of either kind and a reload write a `start` once they hold the environment's release lock and one `end`, through the hidden `--activity-write` and the shell helpers of `activityHelpers`, defined only in those scripts: every other script would need the writer as a feature.
- The activity of syncs is the named feature `activity-syncs`, found by a holder's `sync` or `reset` start, an `inherit` line, a `marked` or `cleared` note, an `act_start` naming `--parent` and the sweep's `--self`, which every script taking the release lock exclusively runs: an older writer refuses each as usage, which the scripts silence, so the lines would go unwritten.
- `--activity-write` ignores INT, TERM, HUP and PIPE, prints nothing and exits 0 whatever the log did, but a `start` where no log is written (`ActivityOffExit`, the script then writing none): a group kill never cuts a line, and a script never fails for its log.
- An operation's record, `.devopsy-activity.<kind>.<pid>` in its environment's directory, holds its start's fields and is locked on fd 4 for the script's life, made under its `.new` name, 0600 whatever the session's umask (it holds the session's claims), which the start renames once filled: a record without its lock is one whose operation ended.
- Every call of the writer closes fd 4: the lock is the script's alone, and a writer outliving it would keep its operation running.
- An end is written by whoever first renames the record to `.taken.<pid>` (`Log.End`), then the record removed: one rename wins, so an end is written at most once whoever races for it.
- `Log.End` opens the record before its rename and reads it through that: a sweep may remove the taken name as soon as its lock is free.
- The script sets its result where it decides it (`act_result`, its step with it), and `on_exit` writes the end (`act_end`); with none set, the end comes from its exit and its phase (`actByState`), and an activation between its mark and its complete (`act_ph=live`) writes none, for the sweep's `cut`, as `--status` says.
- A result is set before what the script says of it, then its exit (`act_result`, `{ act_result refused; devopsy --say ...; exit 1; }`), a shared refusal taking it as an argument (`markRefusal`, `wipingRefusal`, empty in a script that writes no activity): a say that fails, its session gone, ends it so all the same.
- A result is set only once its outcome is known (`rolled-back` once the restart ran, `none-live` once nothing is current): set before, a death in between writes an outcome that never happened, where none leaves the end to the sweep.
- A result names where an operation ended, then what is wrong (`live-step-failed`, `live-services-down`, `rolled-back`, `rolled-back-down`, `none-live`), never the operation's kind: a rollback and a full restore end them too, and the row's kind stands beside it.
- Services an operation stopped that did not start again are noted once found (`left-down`, its `down`), and its end carries them too, whatever its result (`act_down`): a cut before the end keeps them in the log.
- A check a release's, reload's or restore's script runs exits by its error's kind (`failCheck`, `kindExit`, the marks `doorKindOf` reads, the door's judge's and its load's ask's included), `remote.CheckRefusedExit` only for a refusal (a `report.Refusal` in its error, or the door's refusal of its load, by its kind) and only on a call that reads it and asks (`checkCall`, `img_checked`, `remote.CheckCodesEnv`, taken out of the environment first thing by `takeCheckCodes`), 1 otherwise, and the script reads its exit through `act_checked` (`not_live <exit> checked` in an activation, `fr_checked` in its fetch's chain): that code `refused`, the lock's `busy` (`remote.LockGaveUpExit`, also a check's for a wait that gave up, `kindExit`), 130 `cancelled`, any other `failed`, its step the phase; the script then exits 1, or 75 for `busy` (`checkedExit`).
- An error is marked a check's refusal where it is made (for example `cli.SyncServices` for the data labels, `cli.ProjectRoles` for roles), never by a caller, which passes it on to `failCheck` as it is: what keeps a check from telling (no project, compose's output unread) is no refusal.
- A refusal is what the check judges wrong in what it checks (a role held, a variable missing, a bind leaving its entry, a tar's members, too little space); what keeps it from telling (Docker not answering, a file unreadable, the util image not had, a door that did not run) is a failure.
- A refusal the script decides itself (`markRefusal`, the keep of 1) sets `refused` before it says why and ends through `not_live 1 said`.
- `failed` is for a step or a check that ran and failed, its step from `act_step` or the phase.
- `not_live` naming what failed sets `failed` (`notLive`): a step's exit code is the project's, never read by `actByState` as devopsy's own (75, 130).
- `on_exit` keeps the status off 255 before its parts run: the end's `exit` is the one the session gets.
- The watcher ends the record as `cancelled` once it took the armed file and before its kill (`--record`): from there the script can no longer disarm, and a script killed with it still has its end.
- `act_end` writes nothing where the watcher's `.fired` is there and is not the script's own (`ws_own`, set by `waitBeat` taking it with no watcher): the watcher's `cancelled` wins over the script's failing write to the gone session.
- Whatever takes the release lock exclusively first sweeps the records (`heldAlone`, `remote.ActivitySweep`, in `releaseLock` and `va_apply`, behind a glob so no devopsy starts where none is): a record whose lock it gets is ended as `cut`; a `.new` or `.taken.` name whose lock is free is removed with no line, whatever pid its name has, a `.new` only once older than a minute (`activity.NewAge`), its age read before its lock is tested: a record made outside the release lock (a holder's) may be between its name and its lock, and the test's own lock would make its maker's `flock -n 4` fail.
- A mark is a cut operation's own only where its kind is one the operation leaves and its file was written since the operation started (`ownMark`), never by its since, which keeps the first mark's (`markIncomplete`): a full restore runs on an import's mark, a syncing release on a restore's, and a restore again on its own earlier one.
- The sweep, and its removal of leftovers, take a record's lock tried for up to `readerHold` (`activity.Locked`): a reader's test holds it shared for a moment, and a flock cannot tell it from the operation's own.
- The sweep reads where an operation was cut from the lines `--status` reads (`remote.SweepState`, `CutLines` and the current release), by running `SweepState` through `sh` with `base` in its environment, once per sweep that found a record to end, parsed by `parseStatus` (`sweepState`, `sweptAt`), reading itself only what `--status` has no line for (a mark's file time, the activating mark where its release is not current, `SyncWipingFile`), and words it with `activity.CutWords`, which `remote.Activating.Cut` says a cut activation with too: two readings or two wordings drift apart.
- `CutLines` prints what was left stopped by its owner (`left` the record's stop lines, `left-snapshot` a take's, `left-own` a sync's own by its id), which `parseStatus` joins for `--status`, each service once, and the sweep reads apart; its test of a sync from the environment is a parameter, false for the sweep, whose caller may hold that sync lock itself.
- One Go function sweeps (`sweepHeld`), for `--activity-write sweep` and for a push under the parent's sync lock, skipping its caller's own record (`--self`, the script's pid, a holder's record made before its lock; a push's own pid), and `ActivitySweep` closes fd 4 for the writer: `activity.Locked` would try a record its caller holds for its whole hold and take it for live.
- A sync's holder is cut in its wipe (a reset, `SyncWipingFile`), in its copy (its files no holder settled, or a mark it wrote), with what it stopped itself left down (its `own` lines, by its op), else before anything was copied; a push with the parent's stop lines left, else before.
- The sweep runs before `staleHolders`: its words come from the marks those remove.
- An upload, a switch, a failed prune and a role taken with nothing holding it are notes in their operation's op.
- The role is found free by `--prepare-release` (`taken`), the only place that knows no holder was there, which prints it on stdout (`pr_role`), and noted right after the switch: a release that stops before it takes nothing.

## Reading

- `--activity` reads through the server's hidden `--activity-read <age>` (a feature, so an older server refuses with the gate's words), which prints the lines as they are; the operator's devopsy filters an environment's and lays them out.
- An open record is printed with its start's words (`activity.OpenLine`): a record holds no `msg`, and one whose start was not read is shown alone.
- `--activity-read` prints, after the lines, one JSON line per open record of the deploy user's environments (`openRecords`, `activity.OpenLine`), its state `running` while its lock is held and `cut` once it is free: the view never judges an environment's state a second way.
- The view pairs a start with its end by op, kind, environment and pid (`activityOps`), a start with neither an end nor an open record shown as `no end written`; notes go under their op's operation on their environment, an upload with none a row of its own.
- `--activity-read` and `--activity` without a server read through one `activitySnapshot`: the log, then the open records (taken names included), then the log's rest (`activity.ReadOn`), of which only the ends of starts read are shown, the rest left to `--follow` or the next read: a record is in place before its start is written and its taken name until its end is, so no operation reads as `no end written` by a race with its writers.
- An open record is read and its lock tested through one open file, under its taken name when taken since it was listed (`activity.OpenRecord`): a path read twice reads a record taken between as gone or cut.
- An open record whose end the rest holds is dropped, in `--json` too, its start read or older than the age, and the view drops one whose end the log holds.
- `--follow` polls the live log each second in Go (`activity.Follow`, a loop over `ReadOn`), waiting out a rotation's two moments as the writer does (`rotationGap`), a new inode taken as a rotation once the old file, found as `.1` by its inode, is read past where the read stopped, and ends on the server with its session (`SyncWatchEnv`, `watchSession` on its stdin with the heartbeat): a silently dead session leaves no reader behind.
- With `--follow`, `--activity-read` prints `--` once it printed what it read and the open records: the operator shows what came before it as one view, then a row a line.
- The reader reads the rotated files (`.N`, `.N.gz`, the oldest first) whose time reaches the age, and says those it cannot read, never failing on them; a missing live log is an error.
- Every cell of the view goes through `report.Copyable`, its columns through `internal/layout`.
