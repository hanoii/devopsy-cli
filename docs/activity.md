# Activity

Each server keeps an activity log of what devopsy did on it, one file for
the whole server, `/var/lib/devopsy/activity.log`, which outlives the
environments it names. What the door does for a project user goes to a
file of that project's own beside it
([Behind the door](#behind-the-door)), and `--activity` reads them all
as one. `--server-setup` makes them ([Servers](servers.md#--server-setup)),
and `--upgrade` makes them on a server set up before them.

What writes to it so far, once the server was set up: a release, a
rollback, a full or `--no-code` restore, a reload, a sync and a reset
(on the child, and their copy on the parent), an `--export`, an
`--import` and its `--resolved` on a target, a snapshot's take, a
release snapshot's tars, a snapshot's removal, export and import, a
`--destroy` and a `--releases remove`, a line as each starts and one as
it ends, with notes between them (the upload, the switch, a role taken,
a pruning that failed, a mark written or cleared, services started
again, what a destroy, a `--purge` or a pruning removed, a fetch cut
off recovered); `--inherit` and a `--vars` edit, one line each;
`--server-setup`, `--upgrade` and `--project-users setup`, a line
each when their apply ends; a `--gc` and a project user's
`--project-users add`, `remove` and `remove --destroy`, a line as each
starts and one as it ends, the `--gc` only when it has something to
remove or could not read something (with build cache alone to remove,
only once a prune removed some or it warned that some stays); `--reboot`
writes a line as it asks for the reboot, and a note once the server is
back. What is typed at a target or in a host shell writes a line as it
runs ([What runs on a target](#what-runs-on-a-target)): compose's words,
a project command, a capability, `--shell`, `--shell-host`, `--forward`
and a `--destroy` in place. What only reads (`--vars`, `--env`,
`--debug`, compose's `config`) writes nothing.

## Reading it

```sh
devopsy @vm1: --activity               # the last day
devopsy @vm1: --activity --since 7d    # the last week, the rotated files included
devopsy @prod --activity               # that environment's lines, its project's and instance's
devopsy @vm1: --activity --json        # the lines as the log holds them
```

`--since` takes days (`7d`) or a duration (`36h`, `90m`); the default is
a day.

The view lists one operation a row, the oldest first: its time in the
operator's zone, its environment, its kind, its result, how long it
took, who ran it and its words. The environment is `(server)` for a line
about the server itself, and the project alone (for example `shop`) for
a line about all of a project's environments. An operation's notes on
its own environment (the upload, the switch, a role, a mark written or
cleared) follow its row, indented, without the environment; `--json`
gives each line's environment. An operation of one line (a `--vars`
edit, an SSH key added or removed) takes the notes its command wrote
after it, such as the `project-user-ended` note after a project user's
key is removed.

An operation with no end yet shows `running` while it runs, or `cut`
once it was killed, until the next command that locks its environment
ends it; one whose end was never written shows `no end written`. Lines
from the projects' files take their place among the server's by time.
An upload whose release stopped before its start, waiting for another
release, is a row of its own, and so is each line of what ran on a
target. Rows of one line each, next to each other, that differ only in
their time (for example a job that runs `devopsy exec` every minute) show as
one row, with how many there were and the time of the last. An
operation's `start`, an operation with no end yet and an operation with
notes always keep a row each. The log and `--json` keep every line.

Under the view, the last release, rollback or restore that did not go
live cleanly is named with the `--log` command that shows why, until a
later one goes live in its environment.

[`--server-info`](servers.md#--server-info) counts the last day's errors
and warnings, by the severity their [syslog copies](#the-syslog-copy)
get, and offers `--activity` to see them.

`--json` prints the lines as they are, one JSON object a line, for
agents and log shippers, an operation still open as `{"open":<its
start>,"state":"running"}` (or `"cut"`) after them. A
line that does not parse (for example one cut short) is printed where
the log has it, as `{"unparsed":"<its bytes>"}`, so every line `--json`
prints parses. At a terminal, a control character in any of them shows
escaped, as in everything devopsy prints. An environment of a
project with instances needs its instance in the address.

Without a server, `--activity` reads the log of the Linux server it runs
on (in `--shell-host`). The log and the projects' files are the deploy
user's to read; a project user's `--activity` is refused before anything
is read.

## A line

```json
{"t":"2026-12-01T14:02:11.412Z","op":"1764597611.3fa2c1","kind":"upgrade","phase":"end","result":"ok","v":"0.60.0","was":"0.59.2","changed":["activity log","activity log's rotation"],"user":"devopsy","by":"ci@runner","from":"203.0.113.7:51544","run":"https://github.com/example/app/actions/runs/1","msg":"devopsy upgraded from 0.59.2 to 0.60.0, its setup applied: activity log, activity log's rotation","pid":48211,"boot":"5f1c2e9a-0d1e-4c4e-9a43-1b2c3d4e5f60"}
```

Its keys come in this order, each where it has a value:

| Key | What |
|---|---|
| `t` | the server's clock, UTC, to the millisecond |
| `as` | on a line the door wrote, the login of the project user that asked ([Behind the door](#behind-the-door)) |
| `project` | on a project user's lines, its project's id where the server keeps one |
| `op` | the invocation's id, the same in every session one devopsy opens, and the sync's id: a sync's lines on both servers carry it |
| `kind` | what it was, one of the kinds below |
| `phase` | `start`, `end`, `note` (a line within an operation), or `exec` (what ran on a target, one line with no end); an operation of one line has its `end` alone |
| `result` | on an end, below |
| `step`, `exit`, `step_exit` | on an end that is not `ok`: the step that failed, devopsy's exit code, and the step's own exit code where it differs (for example a run step exits 78 and devopsy exits 1) |
| `at` | on a `cut` end, and on a destroy's `ok` end as below: where it was cut off, `switch` (past its switch), `restart` (bringing the release before back after a failure), `live` (once live, what follows its switch, its after steps and the prune, left), `down` (a first release whose run step failed, cut off as it was taken down: nothing is current), `data` (its data left incomplete, an import's too), `wipe` (a reset in its wipe: only a reset completes it), `copied` (a sync or a reset past its complete copy, before its run step finished, which `--status` says), `stopped` (with what it stopped down), `tars` (a snapshot past its stopped pass, not yet in place: the next snapshot here finishes or removes it), `taken` (a snapshot in place, its pruning left) or `before` (before its switch, or before anything changed); a `--no-code` restore's is `data` or `stopped`, or none; a destroy's, by its own progress, `before` (before it took anything down: before its gate let it on, its lock waits included, or with no environment before it removed what was left of one), `destroying` (past its gate, before the environment's directory went: what it took down may be gone), `removing` (while it removed that directory, or with no environment what was left of one), `moved-aside` (the same, what was left of the directory still moved aside beside where it was) or `removed` (once it went, its uid's claim perhaps left); and on a destroy's `ok` end, `made-again` (the environment made again while it ran, a release since, which keeps its uid) |
| `env` | the environment, as its directory under the release root: `<project>/[<instance>/]<environment>`; a project's or an instance's level, `<project>/` or `<project>/<instance>/`, for a line of that level; none for the server's own |
| `release`, `snapshot` | the release and the snapshot it is on, by id |
| `service` | the service it is on, by name |
| `parent`, `child` | a sync's other side, by its address as the operator named it (`<server>:[<instance>/]<environment>`): where the data came from on the child's lines, where it went on the parent's |
| `mark` | on a `marked` or `cleared` note, and on a `cut` end at `stopped` whose services the data's mark keeps down, why the data is marked: `copy` (a copy cut), `settled` (a sync cut off before it decided), `finish` (a complete copy whose finish failed), `import` or `restore` (one that did not complete) |
| `took` | on an end but a `cut` one, the milliseconds since its start |
| `v`, `was` | the server's devopsy, on a start and on the setup's lines, and the one before it on an upgrade |
| `commit`, `branch`, `dirty`, `mode` | on an upload's note: the commit and branch the release was made from, whether the checkout had changes not committed, and its images' mode |
| `role` | on a role's note, the role |
| `prev` | on an end that went `rolled-back` or `rolled-back-down`, the release current again, and on a cut at its `restart`, the release restarted |
| `down`, `downmore` | on a `left-down` note and the end after it, the services that did not start again: at most 20 by name, and every one not named (past 20, or with a name not of the form devopsy writes) counted in `downmore` |
| `changed`, `more` | what it changed: at most 20 by name, and every one not named (past 20, or with a name not of the form devopsy writes) counted in `more`; on a compose line, the services the command names, when more than one |
| `same`, `same_more` | on a `--vars` edit's line, the keys asked that it left as they were: a set's already so, an unset's not there; at most 20 by name, and every one not named (past 20, or with a name not of the form devopsy writes) counted in `same_more` |
| `verb` | on a compose line, compose's command, where compose's own list of commands has it |
| `command` | on a project command's line, its name, and on a capability's, its name and action |
| `redirected` | on a compose line, compose's flags before its command that pointed it at another project or files (`-p`, `--project-name`, `-f`, `--file`, `--project-directory`, `--workdir`, `--env-file`), by name |
| `interactive` | on a `--shell` line, a shell with no command |
| `tty` | on an `exec` line, whether its stdin was a terminal |
| `port` | on a forward's line, the service's port |
| `what` | on a line the door wrote, the request's class ([Behind the door](#behind-the-door)) |
| `code` | on an `admin-code` note, and on a `door-refused` line whose refusal said a message for the server's admin, that message's code ([Codes](codes.md)) |
| `freed`, `left` | on a `gc` end, the bytes what it removed held, as its listing and Docker counted them, and how many things it left |
| `key`, `comment`, `restricted` | on an SSH key's line, the key's SHA256 fingerprint, its comment (at most 100 bytes) and whether sshd restricts it, its options holding `restrict` in any case with nothing after it that gives back a pty, a forward or `~/.ssh/rc`, as the server wrote it; no other option, since a `command=` or a `from=` is a value |
| `line` | on an `ssh-key-removed` line of a line that holds no key, the line's id, as `--ssh-keys` gives it |
| `for` | on a project user's lines, the user's project by name |
| `asked` | on a `door-refused` line, the request refused: a compose verb (for example `up`), or the door's own word for any other request (for example `firewall`), never an argument |
| `flags` | on a compose line the door wrote, compose's flags after its command, by name, never their values |
| `image`, `digest` | on an `image-fetch`, the image as the compose file names it and the digest fetched |
| `capped` | on a `not-written` line, the kind of the lines not written, its `verb` or `what` their compose verb or request class |
| `user` | the login that ran it |
| `by` | who the session says runs it: the operator's user and host, or the CI's user |
| `from` | the client's address and port, as the session's SSH connection says |
| `run` | the CI run's URL, from `DEVOPSY_RUN_URL` on the operator's side ([CI](servers.md#ci)) |
| `msg` | the line in words |
| `pid`, `boot` | the process that wrote it, and the kernel's boot id; on an operation's end, those of its start, whoever wrote the end |

`by`, `from` and `run` are what the session claims: the deploy user can
set them. `user` is the login. sshd's log names the key that logged in
from the same address and port.

A line longer than 4 KiB has its words cut, then its `same` list
counted instead, then its `changed` list.

An end's `result` is one of:

| Result | What |
|---|---|
| `ok` | it went through |
| `failed` | it failed: for an activation, before its switch, nothing live changed, but a restore whose data step or a `--no-code` restore whose run step failed leaves its mark, which `--status` says |
| `refused` | a check refused it before anything changed; a check that could not tell (for example Docker not answering, or an image's registry that could not be reached or failed) ends it `failed` |
| `cancelled` | the session dropped, went silent or was interrupted before anything live changed |
| `busy` | it gave up waiting for a lock or another process, nothing changed (exit 75) |
| `cut` | it ended with no end of its own (killed outright, a reboot, Docker not answering past its switch): written by the next command that locks the environment, in the words `--status` says it in |
| `live-step-failed` | it went live, then a step after the switch failed (an after step, the start of what it stopped), or a sync's or a reset's run step failed after its copy: it stays live |
| `live-services-down` | it went through, its after steps included, but services a release snapshot, a restore or a sync stopped did not start again, named in `down`: it exits 1, and `devopsy @<env> up -d` starts them |
| `rolled-back` | its run step failed past the switch, and the release before is live again |
| `rolled-back-down` | its run step failed past the switch, and the release before is current again, but its restart failed or could not run, so its services may be down |
| `none-live` | a first release's run step failed: nothing is current |

## An operation's lines

A release, a rollback, a restore and a reload write a `start` once they
hold the environment's lock; a sync and a reset write theirs before they
wait for it. Each writes one `end`, by whoever is left to write it: the
operation itself on any exit; the session's watcher, as `cancelled`,
when the session drops before the switch; or, for an operation killed
outright, the next command that locks the environment, as `cut`.

A release that ends before it holds the environment's lock, refused or
giving up a wait, writes no `start` and no `end`. One that gives up
waiting at its upload's lock (another release uploading) leaves no
line at all, and one that gives up at the environment's lock leaves
only its upload's note. A sync or a reset
waits first to write its inherited variables, then for the
environment's lock. One that gives up the first
wait has no `start` yet, so it writes no line and exits 75, with nothing
changed; one that gives up the wait for the lock has its `start`, and
ends `busy`. In the rare case of a writer killed while it writes the
end, the operation keeps its `start` and no end, and the view shows
`no end written`.

While one runs, a file in the environment's directory,
`.devopsy-activity.<kind>.<pid>`, holds its start's fields, locked for as
long as it runs.

A sync is two operations in one `op`, its id: the `sync` (or `reset`)
on the child's server, from `parent`, and the `push` on the parent's,
to `child`, each with its own end. Its copy into the child is the
child's to decide: the push's `ok` says the copy went, the child's end
what came of it. Interrupted before anything was copied, both end
`cancelled`, but for a push across servers interrupted in a `custom`
service's import: no word of whether the child had started writing
comes back to it, so the push ends `failed` while the sync ends
`cancelled`. Services that either side stopped and that did not start
again are noted `left-down` and named in `down` on that side's end.
After a complete copy the finish accepted, that end is
`live-services-down`; the sync's comes once its run step went through,
`down` naming what did not start after it either, or is `ok` when
everything started then. Otherwise the end is `failed`, in its `start`
step (the push) or its `finish` step (the sync). A release that syncs
is one `release`, its start naming its `parent`, its failure step `sync`
where the sync failed. A push cut off
is ended `cut` by the next push or export from that parent, or the next
command that locks it; with nothing left stopped on the parent, its words leave what reached
the child to the child's own end.

An `--export` on a target is an `export` of the environment it reads,
naming its `service`. It changes no data there, so an interrupt is
`cancelled` wherever it comes; what it stopped that did not start again
is noted `left-down`, its end `live-services-down` once exported, else
`failed` in its `start` step. One cut off is ended `cut` by the next
push or export from that environment, or the next command that locks it.

An `--import` on a target is an `import`, naming its `service`, and
`--resolved` an `import-resolved`; a data hook's own export or import
is one too, in the op of the sync or the command that runs the hook.
Before its first write an import changes nothing: refused, `cancelled`
(interrupted, or its session gone before the data or the go to write
it came), or `failed` with what it stopped started again; what of that
did not start again is noted `left-down`, its end `failed` in its
`start` step. From its first write it marks the environment (a `marked`
note) and a failure is `failed` in its step: `write` while it writes,
`land` when what runs on its data could not be worked out, `start` when
what it brought up for itself did not stop again. Its data in, what did
not start again is noted `left-down` and its end is
`live-services-down`, the mark kept. One cut
off is ended `cut` by its own script, in its write (`data`) where its
mark is there, else with what it stopped left down or before it stopped
anything.

A `--vars set` or `unset` (`--vars-instance` and `--vars-project` too)
writes one line, `vars-set` or `vars-unset`, once the variables' file is
in place: `ok`, with the keys it changed and the keys it left as they
were, never a value. Whatever fails after that (the hints, the session
gone) leaves the line `ok`. An edit that stops before the file is in
place ends `cancelled` when its session went before its values came,
else `failed`, with nothing changed. A refusal before the lock writes no
line. A wait for the lock given up (exit 75) writes the line `busy`, as
it does for an `--inherit`.

A wait for a lock given up writes no line of its own: its error says
what it gave up on, and the operation around it, where there is one,
ends `busy`.

A key's edit (`--ssh-keys add`, `remove`, `--for`) writes a line for
each key it added or removed, on the server, once the keys file is in
place; its refusals (no key, there already, not there, the last key)
write none. Removing a project user's key ends that user's processes,
a `project-user-ended` note once they ended: where the end fails, the
key's line stays and no note comes until the next edit or listing of
those keys ends them.

A `--snapshot` is a `snapshot`, its `release` and `snapshot` set once it
holds its locks. Before its stopped pass ends, a signal or its session
gone cancels it and its services start again. A session gone as they
start, before the take went on, ends it `cancelled` too: what it left is
no snapshot until the next snapshot or release snapshot here finishes
it, a `snapshot-finished` note, or removes it. Past that, the snapshot
finishes on its own. One cut off is ended `cut` by the next snapshot or
release snapshot here, before it finishes or removes what that one
left: `stopped` with what it stopped still down, `tars` with its tars
unfinished, `taken` once in place, `before` with no snapshot yet named.
What the holder finishes or removes is a `snapshot-finished` or
`snapshot-dropped` note, and every snapshot pruning removes a
`snapshot-pruned` note.

A release snapshot's tars, once its release's activation left them
running, are a `release-snapshot` in that release's operation, on the
release it replaced; a pruning after them that fails leaves it `ok`.
A `--snapshots remove` is a `snapshot-remove`, the ids asked in its
start's `changed` and the ids removed in its end's: `refused` when none
went and the server refused each, `busy` when none went and a wait for
the image lock gave up, whatever the server refused besides,
`cancelled` when interrupted before the first went, and `failed` when
one did not go or an interrupt came after one went. Its words, a cut's
too, end with what went: `nothing removed`, or `after it removed
<ids>`. A
`--snapshots export` is a `snapshot-export`, `cancelled` when its
reader went; a `--snapshots import` is a `snapshot-import`, its
`snapshot` the new id, `refused` when what came is no snapshot this
devopsy takes, `cancelled` when it was cut short (nothing stored), and
`failed` in its `receive` when what came is no tar.

A `--destroy` is a `destroy`: `refused` before its locks (a plain
directory where the environment would be, a disk not mounted),
`busy` when a wait for a lock gave up, `cancelled` when its session
was gone by the time it held them (its gate), and `failed` with no
step for any other failure before its gate (Docker not answering, the
environment gone while it waited, a line it could not say), all with
nothing changed; past its gate, any failure is `failed` in its step
(`data`, `images`, `remove`, `snapshots` or `uid`), since what it took
down may be gone, and a `--destroy` again removes the rest. With no
environment there it removes what is left of one (what a cut destroy
left moved aside, its snapshots under the server's snapshot root) and
frees its uid, ending `ok`, or `failed` in its `snapshots` or `uid`
step; it goes on then even with its session gone, since it was
confirmed. An environment made again while it ran (a release since)
keeps its uid, and the destroy ends `ok` at `made-again`, with a
warning to the operator.
While one runs, its file is beside the deploy user's `server.yaml`, in
`activity/<project>.[<instance>.]<environment>/`, since the
environment's directory goes; one cut off is ended `cut`, at `before`,
`destroying`, `removing`, `moved-aside` or `removed`, where its file
says it got, by whatever takes the environment's release lock next (a
release, a rollback, a sync, another `--destroy`, an edit of its
variables or of its project's or instance's, which checks each
environment under its lock), or by the next `--destroy` once the
environment is gone. A cut's words offer no `--destroy`, since a
release may have made the environment again since; what a cut one left
moved aside is a `moved-removed` note in the next. `--destroy --purge` notes each project's or
instance's directory it removes, `leftover-removed`, its `env` that
level and its `changed` what it held, and one it can only empty,
`leftover-emptied`.

A `--releases remove` is a `releases-remove`, the ids asked in its
start's `changed` and the ids removed in its end's, worded as a
snapshot's removal: `refused` when an id is gone or current by the
time the server holds its lock, nothing removed. One the operator's
listing already shows gone or current is refused before the server is
asked, and writes nothing. An activation's pruning past keep notes each release it
removes, `pruned`, as it goes, and a release whose fetch was cut off, marked failed
by whatever takes the image lock next, is a `fetch-recovered` note.

## Kinds

| Kind | Written | Its words |
|---|---|---|
| `server-setup` | at the end of `--server-setup`'s apply, and of the apply `--upgrade` runs again on a server whose last apply failed, with no devopsy replaced | `the server's setup applied: <what changed>`, or that it changed nothing, was refused before anything changed, or failed and what it changed before |
| `upgrade` | at the end of the apply `--upgrade` runs after replacing devopsy, on a server `--server-setup` set up | `devopsy upgraded from <was> to <v>` (`downgraded` for an older release), with what its setup's apply changed, or that it was refused before anything changed, or failed |
| `shutdown` | at the end of the server's ordered stop at a shutdown ([Shutdown](servers.md#shutdown)) | `stopped for the server's shutdown: <projects>`, with what still ran, left for the system to kill, or that nothing was running, or that a check refused the stop |
| `boot` | at the end of the start, after Docker's, of what the shutdown stopped | `started again after the server's shutdown: <projects>`, with what did not start |
| `release` | as a release starts and ends | `release <release> started`, `went live`, or how it ended (its result's words) |
| `rollback` | as a rollback starts and ends | `the rollback to <release> started`, `went through`, or how it ended |
| `restore` | as a full restore (a release made from a snapshot) starts and ends | `the restore of snapshot <snapshot> as <release> started`, `went live`, or how it ended |
| `restore-data` | as a `--no-code` restore starts and ends | `the restore of snapshot <snapshot>'s data started`, `done`, or how it ended |
| `reload` | as a reload starts and ends | `the reload of <release> started`, `done`, or how it ended |
| `upload` | a note, once a release's upload is in place | `release <release> uploaded (<mode> mode), from <branch> at <commit>`, `from <commit>` with no branch, or `with no git commit`, and whether it had changes not committed |
| `switch` | a note, at an activation's switch | `current is now <release>` |
| `role` | a note, at the switch of a release that takes a role no running container held | `role <role> taken by <env>` |
| `prune` | a note, when pruning after a release failed: the release stays live | `pruning after release <release> failed` |
| `left-down` | a note, once services a release snapshot, a restore or a sync stopped did not start again | `<services> did not start again` |
| `sync` | as a sync into an environment (`--sync`) starts and ends, on the child | `the sync from <parent> started`, `data synced from <parent>`, or how it ended |
| `reset` | as a `--reset` starts and ends, on the child | `the reset from <parent> started`, `started over from <parent>'s data`, or how it ended |
| `push` | as a sync's copy starts and ends on the parent, for a `--sync`, a `--reset` or a release that syncs | `the copy to <child> started`, `data copied to <child>`, or how it ended |
| `inherit` | one line, as `--inherit` ends | `inherited from <parent>: <keys>`, or that it inherited nothing, or how it ended |
| `vars-set` | one line, as a `--vars set` (`--vars-instance`, `--vars-project`) ends, on the file's environment, or its level's `env` (`<project>/`, `<project>/<instance>/`) | `variables set: <keys>`, with `; <keys> left as it was`, `nothing changed`, or how it ended |
| `vars-unset` | one line, as a `--vars unset` ends, on the same | `variables removed: <keys>`, with `; <keys> not there`, `nothing changed`, or how it ended |
| `ssh-key-added` | one line, as `--ssh-keys add` (or `--ssh-keys-generate` on a server) authorizes a key, on the server, `for` a project user's | `key <fingerprint> (<comment>) authorized`, `for project <project>'s user`, `, restricted` |
| `ssh-key-removed` | one line for each line of the keys file `--ssh-keys remove` dropped | `key <fingerprint> (<comment>) removed`, as above, or `line <id> removed` for a line that holds no key |
| `project-user-ended` | a note, once a project user's processes were ended, after a key of its removed or by `--project-users remove` | `the processes of project <project>'s user ended` |
| `marked` | a note, when an environment's data is marked as not complete | `marked: <why>`, for example `the copy from <parent> did not complete` |
| `cleared` | a note, when that mark is removed | `mark cleared: <why it was there>` |
| `started-again` | a note, when services an earlier operation left down (cut off, or unable to start or make them) are started or made again | `<services> started again, left down by an earlier operation`, or `left stopped by snapshot <id>, cut off` |
| `writer-ended` | a note, when an import's writer left running is ended | `the writer an import of <service> left running ended` |
| `export` | as an `--export` on a target starts and ends | `the export of <service>'s data started`, `<service>'s data exported`, or how it ended |
| `import` | as an `--import` on a target starts and ends | `the import of <service>'s data started`, `<service>'s data imported`, or how it ended |
| `import-resolved` | as an `--import <service> --resolved` starts and ends | `resolving the import of <service> started`, `the import of <service> resolved: its data accepted as it is`, or how it ended |
| `snapshot` | as a `--snapshot` starts and ends | `a snapshot started`, `snapshot <snapshot> of <release> taken`, or how it ended |
| `release-snapshot` | as a release snapshot's tars and the pruning after them start and end, once its release's activation left them running | `release snapshot <snapshot> of <release>: its tars started`, `done`, or how they ended |
| `snapshot-remove` | as a `--snapshots remove` starts and ends | `removing snapshots <ids>`, `snapshots <ids> removed`, or how it ended and which it removed |
| `snapshot-export` | as a `--snapshots export` starts and ends | `the export of snapshot <snapshot> started`, `snapshot <snapshot> exported`, or how it ended |
| `snapshot-import` | as a `--snapshots import` starts and ends | `the import of a snapshot started`, `a snapshot imported as <snapshot>`, or how it ended |
| `snapshot-finished` | a note, when a snapshot cut off past its stopped pass is finished by the next snapshot or release snapshot | `snapshot <snapshot>, cut off past its stopped pass, finished` |
| `snapshot-dropped` | a note, when a snapshot cut off before it was complete is removed | `snapshot <snapshot>, cut off before it was complete, removed` |
| `snapshot-pruned` | a note, when pruning removes a snapshot past its keep, or a release snapshot whose release is gone | `snapshot <snapshot> pruned past keep`, or `release snapshot <snapshot> pruned: its release <release> is gone` |
| `destroy` | as a `--destroy` starts and ends | `the destroy started`, `the environment destroyed`, or how it ended |
| `releases-remove` | as a `--releases remove` starts and ends | `removing releases <ids>`, `releases <ids> removed`, or how it ended and which it removed |
| `pruned` | a note, when an activation's pruning removes a release past keep, one a release | `release <id> pruned past keep` |
| `fetch-recovered` | a note, when a release whose fetch was cut off is marked failed, what it fetched bookmarked | `the fetch of release <release> was cut off: the release marked failed, what it fetched bookmarked` |
| `moved-removed` | a note, when a `--destroy` removes what one cut off left moved aside | `what a destroy cut off left moved aside removed` |
| `leftover-removed` | a note, when `--destroy --purge` removes a project's or an instance's directory left with no environment, its `env` that level (`<project>/`, `<project>/<instance>/`), its `changed` what it held (`.env`, `images-left`) | `<level> removed with its .env: no environment is left in it` |
| `compose` | `exec`, a compose word typed on a target | `compose <verb> ran on <services>`, `a compose command ran` for a word compose does not list, and `, pointed elsewhere by <flags>` |
| `command` | `exec`, a project command typed on a target | `project command <name> ran` |
| `capability` | `exec`, a `--capability <name> <action>` typed on a target | `capability <name> <action> ran` |
| `shell` | `exec`, a `--shell` on a target | `an interactive shell opened on <service>`, `a command ran on <service> through --shell`, or `a shell opened through the project's shell capability` |
| `shell-host` | `exec`, a `--shell-host`, on its environment or on the server | `a shell opened on the host, in the environment`, or `in the release root` |
| `forward` | `exec`, a `--forward` | `a forward opened to <service>'s port <port>` |
| `destroy-in-place` | `exec`, a `--destroy` or `--destroy-data` typed in a release, before anything goes | `a destroy in place started, of this environment's containers, volumes, built images and data` |
| `leftover-emptied` | a note, when `--destroy --purge` empties such a directory that stays, since the directory it is in is not the deploy user's, its `env` and `changed` as `leftover-removed`'s | `<level> emptied of its .env: no environment is left in it, and it stays, in a directory not this user's` |
| `gc` | as a `--gc` starts and ends, on the server, when it has something to remove or could not read something (with build cache alone to remove, only once a prune removed some or it warned that some stays); its `changed` what went, counted by kind (`3 one-offs`, `the build cache of 2 builders`), its `freed` the bytes freed, its `left` how many things stay | `the server's clean-up started`, `removed <what> (<bytes>)` with `; <n> things stay, for the next --gc`, or how it ended and what it removed before |
| `project-user-add` | as `--project-users add` starts and ends, on the server, `for` the user's project | `adding project <project>'s user started`, `project <project>'s user added`, or how it ended |
| `project-user-remove` | as `--project-users remove` starts and ends, on the server; its `changed` the parts done (`marks`, `keys`, `processes`, `kept`: what the door kept) | `removing project <project>'s user started`, `project <project>'s user removed: its keys dropped, its processes ended`, or how it ended and the parts done before |
| `project-user-destroy` | as `--project-users remove --destroy` starts and ends, on the server; its `changed` the steps done, or for a destroy stopped inside its first step, that step's parts done (as a removal's) | `destroying project <project>'s user started`, `project <project>'s user destroyed, with all it held`, or how it ended and the steps or parts done before |
| `project-users-setup` | one line, as `--project-users setup`'s apply ends | `the project users' setup applied: <what changed>`, or that it changed nothing, was refused before anything changed, did not apply while another setup held the setup lock, or failed and what it changed before |
| `reboot` | one line, as `--reboot` asks systemd for the reboot, or is refused or fails before it | `the reboot asked, systemd took it`, or how it ended: `the server did not reboot` |
| `rebooted` | a note, once the server answers on a new boot after `--reboot` | `the server came back, on a new boot` |
| `still-up` | a note, when the server is still up when `--reboot` stops waiting for it to go down | `the server was still up when --reboot stopped waiting for it to go down` |
| `admin-code` | a note, when devopsy says a message for the server's admin ([Codes](codes.md)) | `said for the admin: <code>: <its description>` |
| `door-request` | `exec`, a request of a project user's other than compose that the door let through and that changes something, before it runs, its `what` the request's class, once an hour for each ([Behind the door](#behind-the-door)) | `a container removed`, or its class's words, or `a util container ran: <form>` |
| `image-fetch` | a note, as the door starts to fetch an image from its registry for a project user, its `image` and `digest` | `fetching <image> from its registry (<digest>)` |
| `sync-key-added` | one line, as the door authorizes a sync's key for a project user's login, before the key is in place, its `env` the child's, its `op` the sync's | `a sync's key <fingerprint> authorized for <env>` |
| `door-refused` | a note, a request the door refused a project user, once an hour for each request and kind of refusal | `the door refused <asked>`, `<asked>` a compose verb (`up`) or the request in words (`reading the firewall`), then `, by a vet's verdict` on a vet's refusal, and its kind: `(to fix)`, `(for now)`, `(a wait ran out)` or `(the door could not tell)` |
| `not-written` | a note on the project's level, as a project's lines first go past its `activity-lines` in an hour, one for each kind and compose verb or request class that goes past it, its `capped` the kind ([Behind the door](#behind-the-door)) | `lines past the hour's activity-lines not written: <kind> <verb>`, or `<kind> (<class's words>)` |

`changed` names the setup's items as `--server-setup` shows them (for
example `kernel settings`, `daemon.json's logs`, `Docker's restart`).

A reader shows the words of a kind it does not know, from a rotated file
of another version.

## What runs on a target

What is typed at a target (`devopsy @prod exec web sh`), in a
`--shell-host` or in a plain `ssh` to the server writes its line on the
server, right before it runs: a project command, a capability,
`--shell`, `--forward`, and compose's words unless they only read
(`ps`, `logs`, `images`, `top`, `config`, `wait` without
`--down-project`, and the like). A `--shell-host` writes its line as its
shell opens. What prints an environment's variables (`--vars`,
`--vars get`, `--env`, `--env-trace`, `--debug`, the `env` capability)
writes nothing, nor does a child's read of its parent's variables.

A `--shell-host`'s line and an SSH key's lines ([Keys on a server](servers.md#keys-on-a-server)) are
written only by a server's devopsy recent enough to write them, and
never refuse what they log on an older one.

What devopsy runs on its own writes nothing of its own: a release's,
a restore's or a sync's compose calls, its steps' words, and what a
project command or a hook calls through `devopsy` are under the
operation or the command that ran them. A project command typed at a
target writes its own line, and none for the `devopsy` calls in it.

Nothing is written for `--dry-run`, compose's `--help`, a plain
`docker compose`, a word typed in a directory that is no release,
`--shell-host --root` or what a project user runs outside devopsy and
the door ([Behind the door](#behind-the-door)), and nothing at all on a server
`--server-setup` never set up; a line never holds a variable's value.
A command typed in a shell a project command or the `shell` capability
opened is that command's own, and writes none. A `--release` or a
`--reload` typed in place in a host shell writes its compose words, and
no operation of its own. Every command typed in one `--shell-host`
shell carries that shell's `op`, so its lines are found by it.

A `--destroy` typed in a release, with no target, writes
`destroy-in-place` before it removes anything; one run as
`devopsy @prod --destroy` is the `destroy` operation alone.

### Behind the door

A project user has no Docker of its own: what it asks of Docker goes
through the door ([Project users](project-users.md)). The door writes
these lines, each from what it checked itself, and each for something
it lets through before it acts:

- for a compose command that changes something (`up`, `run`, `exec`,
  `down`, `pull` and the like), a `compose` line with its `flags` and
  the services it names; one that only reads (`ps`, `logs`, `images`,
  `port`, `top`) writes none;
- for any other request that changes something, a `door-request` line
  that says what the door did (a container removed, a volume made, a
  util container run and the like), the request's class in its `what`;
- for each image it fetches from a registry, an `image-fetch`;
- for each sync's key it adds to the project user's login, a
  `sync-key-added`;
- for each request it refuses, a `door-refused` line, beside the
  refusal's line in `refused.log`
  ([What a compose file may hold](project-users.md#what-a-compose-file-may-hold));
- for each message it says for the server's admin, one about the
  server included, an `admin-code`.

Each line the door writes has:

- `as`, the project user, and `project`, the id of its project;
- `user`, the deploy user, since the door runs as the deploy user;
- `op`, the invocation's id only once `--project-users setup` has run
  with this version;
- `env`, the environment the door read from the request, or the
  project's level where the door read none;
- never `by`, `run` or `from`, which are what the project user's
  session says of who runs it.

The door writes a project's lines to the project's own file,
`/var/lib/devopsy/projects/<project id>.log`, never to the server's
log. A message the door says for the server's admin is a line of the
project's too. The directory is the deploy user's alone (mode 0700)
and each file is mode 0600, so no project user reads them. A project
user with no id yet ([Project users](project-users.md#setting-up-a-server))
has its lines in a file named by its login.

The door writes at most 200 of a project's lines in a clock hour (UTC),
so that no project user can fill the disk; `activity-lines` in the
project user's entry
([Project users](project-users.md#shared-networks-roles-and-vets)) sets
another number. Every line the door writes counts, a refusal's and the
line of a command that finds nothing to do included. Reaching the cap
never refuses a request.

The door writes each of these once an hour: a `compose` line of `exec`,
`run`, `cp`, `attach` or `export`, an `admin-code` note, a
`door-request` and a `door-refused`. The same line again in that hour is
neither written nor counted.

Past the cap, the door writes one `not-written` line for each kind that
goes past it, a `compose` line by its verb and a `door-request` by its
class (`what`), then no more lines of that kind, verb or class that
hour. The `not-written` line is on the project's level and names the
kind in `capped`.

A file past the server's `max_size` (`activity:` in the deploy user's
`~/.config/devopsy/config.yaml`,
[Release settings](config.md#release-settings)) is renamed
`<project id>.log.1` at the first line of an hour, replacing the `.1`
before it. A file not written for `max_age` is removed, its `.1` with
it, the next time the deploy user runs a command that locks an
environment (for example a release, a rollback or a destroy), `--gc`,
`--project-users add` or `--project-users remove`. A compose command
removes none, nor does a project user's request, so a removed project
user's lines stay until then.

A project's lines are kept by size, in the project's file and its `.1`:
about twice `max_size`. At the default 10 MiB, a project writing its
200 lines an hour at 1 KiB a line, the most a line takes, keeps at most
about four days of lines, and a busy project under that cap keeps
weeks. A higher `activity-lines` keeps fewer days.

When the door cannot write a request's line (the disk is full, a write
fails, or the project's file cannot be opened), it adds the line to the
project's own count (`W0016`, [Codes](codes.md#w0016)), which ends only
when the project's file takes a line again. What happens to the request
depends on what the request does:

- a request that starts something or gives access is refused, with
  nothing changed, until the project's file takes lines again, and the
  door tells the project user to report `W0016` to the server's admin;
- a request that stops or removes something goes through (any other
  `stop`, `down` or `rm`, `kill` without `-s`, a container or an image
  removed).

These requests start something or give access:

- compose's `up`, `start`, `run`, `exec`, `kill -s` and the like;
- a `stop` or a `down` given a time with `-t` or `--timeout`;
- a `stop`, a `down` or an `rm -s` when a service in the compose file
  has a `pre_stop` hook, which runs a command in the containers first;
- an image fetched, a sync's key added, data served or written.

A project's requests take turns to write to its file. A request that
waits more than 10 seconds for its turn writes no line: one that starts
something or gives access is refused as a wait that ran out, with
nothing changed, and one that stops or removes something goes through.
`refused.log` has each of these refusals, and none of them counts as a
line the log did not take (`W0016`). A project user can keep its own
door off the processor while the door writes, which holds back only
that project's requests.

### A project user's devopsy

A project user's devopsy writes no line of its own: the door's lines are
the only record of what a project user did. A project user's
`--activity` is refused before anything is read; the server's admin
reads the project's lines with the server's.

## The file

- `/var/lib/devopsy/` is root's, in the deploy user's group, mode 0751;
  the log is the deploy user's, in the `adm` group (the deploy user's own
  group where the server has none), mode 0640, and append-only
  (`chattr +a`) where the server keeps the flag: its filesystem has one,
  and the server is no container whose root the kernel does not take for
  one. The flag keeps a mistake (a `> activity.log`, an editor, a cleanup
  script) from truncating or removing it; it is lifted during a rotation,
  so it is no guard against the deploy user's own code.
- devopsy acts on the log as root only where no other user can change
  its path: every directory above it root's or the deploy user's,
  writable by no one else unless sticky, none of them a link; the
  directory root's and writable by no one else; and the log a file with
  no other name. Otherwise `--server-setup` refuses the log and its
  rotation, saying which part, and changes nothing of them.
- The log is under `/var/lib`, not `/var/log`: `/var/log`'s owner and
  mode differ between systems (with rsyslog, Ubuntu makes it the
  `syslog` group's to write), and only a path no one else can change
  keeps root's steps on the log.
- The system's logrotate rotates it, by `/etc/logrotate.d/devopsy`:
  monthly, or at its daily run once it is past `max_size`, each rotated
  file kept `max_age` (the deploy user's `activity:` settings,
  [Release settings](config.md#release-settings)): `activity.log.1`, then
  `activity.log.2.gz` and on. That file sets every option that names,
  places or compresses the rotated files, so the server's
  `/etc/logrotate.conf` changes none of them. The rotated files are
  root's, in the log's group, mode 0640: the deploy user reads them, as a
  member of `adm`, which `--server-setup` adds it to, or of its own group
  where the server has no `adm`, and can neither append to nor remove
  them.
- `adm` reads the system's logs; it gives no write and no sudo.
- A server without `logrotate` or `chattr` (e2fsprogs) gets the log
  without its rotation, and `--server-setup` refuses the rotation with
  its fix (`devopsy --server-setup-howto tools`): the log grows until
  they are installed.
- `/var/lib/devopsy/projects/` is the deploy user's, mode 0700, and holds
  each project's file ([Behind the door](#behind-the-door)), rotated and
  removed by devopsy itself, not logrotate.
- A line the log does not take fails nothing devopsy does, except a
  project user's request that starts something or gives access
  ([Behind the door](#behind-the-door)). The line is counted, and `--server-info` and `--server-setup` warn with `W0016`
  ([Codes](codes.md#w0016)) until a line goes through: `--server-setup`
  then applies, if only to write its own line, which ends the warning
  once the log takes it. A project's file has a count of its own,
  which `--server-info` names by the project. The count ends only when
  that file takes a line: once the cause is fixed, the project's next
  request ends it. A count nothing is added to for `max_age` is
  removed. On a server
  `--server-setup` never set up, nothing is written or counted.
- The log's lines are removed by age only, and a project's lines also by
  the size of the project's file ([Behind the door](#behind-the-door));
  devopsy has no command that removes or edits either.

## The syslog copy

As each line is written, devopsy also sends a copy to syslog through
the socket at `/dev/log`: the deploy user's lines and the lines the
door writes for project users. The copy is on by default, and
`activity: syslog: false` in the deploy user's config stops it
([Release settings](config.md#release-settings)). Forwarding the copy
and alerting on it are for your own tools (journald, rsyslog, Vector,
fluent-bit, a shipper to Loki): devopsy runs none of them.

`--server-info` says whether the lines are copied, and warns with
[W0019](codes.md#w0019) when a socket is at `/dev/log` and nothing
listens on it.

A copy reads:

```
devopsy[48347]: release 20261201140158 failed (its run step) {"t":"2026-12-01T14:02:11.412Z","op":"1764597611.3fa2c1","kind":"release","phase":"end","result":"failed","step":"run","env":"shop/prod","release":"20261201140158","user":"devopsy","pid":48213}
```

- The tag is `devopsy`. The copy carries no time or host: journald
  and rsyslog add their own.
- The pid in brackets after the tag is the process that wrote the
  copy, and the JSON's `pid` is the process that started the
  operation, so the two can differ on an operation's end. Find the
  lines of one operation by their `op`, never by either pid or
  journald's `_PID`.
- The words are the line's `msg`, escaped as `--activity` shows them.
  A deploy user's line the log did not take
  ([W0016](codes.md#w0016)) starts `unwritten: `, and its copy is the
  only record of that line.
- The JSON is the line as the log holds it, byte for byte, without its
  `msg`. To find where it starts, take the last ` {"t":"` of the
  message: `t` is every line's first key, no line nests an object, and
  every quote inside a string is escaped.
- A copy is at most 8000 bytes, so rsyslog, which keeps about 8 KiB of
  a message, cuts none. To fit, words too long are replaced whole,
  never cut, and the JSON is never cut.
- The facility is `user`, and the severity comes from the line:

| severity | lines |
| --- | --- |
| `err` | an end `failed`, `rolled-back-down`, `none-live` or `live-services-down` |
| `warning` | an end `cut`, `rolled-back` or `live-step-failed`; an `admin-code` note; a `door-refused` line with a `code`; a `not-written` line; a line the log did not take |
| `info` | every other line, the ends `refused`, `cancelled` and `busy` included, since they changed nothing |

A project user can make the door write a `warning`, within the
project's hourly cap: a `not-written` line, by asking past
`activity-lines`, or a line with a code the door says about that
user's request (`W0011`, `W0012`, `W0013`). A project user can never
make an `err`: a line the door writes carries no result but `ok`.

Every line of what ran on a target (`"phase":"exec"`) is copied as
`info`; a forwarder that wants operations alone drops them by that key.

An operation killed outright gets its `cut` end only from the next
command that locks its environment; until then, its sign in the copy
is a `start` with no `end`.

### Reading the copy

Read the copy by the deploy user's uid, never by the tag alone. Any
local user of the server, a project user included, can send to syslog
under the tag `devopsy`, but journald records each sender's uid, which
no sender can change:

```sh
journalctl -t devopsy _UID=$(id -u deploy)          # deploy is the deploy user
journalctl -t devopsy _UID=$(id -u deploy) -p warning --since today
journalctl -t devopsy _UID=$(id -u deploy) -o json --all
```

With `-o json`, add `--all`: without it, `journalctl` prints a field
past 4096 bytes as `null`.

A line the door wrote has the deploy user's uid too, since the door
runs as the deploy user; its `as` names the project user that asked.
journald keeps the copy in the deploy user's own journal, so no
project user can read it.

To forward the copy, ship the journal with its fields
(`systemd-journal-upload`, or a shipper that reads the journal) and
keep only the lines with the deploy user's `_UID`, on the server or
where they arrive. A plain rsyslog forward carries the tag and no uid,
so whoever reads it trusts every local user of the server.

The record is the log; the copy is only a copy. syslog drops what it
cannot take and says nothing, and any local user can make it drop
lines (by filling the socket's queue, or by sending past journald's
rate limit), so a line the log has and the copy lacks means nothing. A
line the copy has and the log lacks either was not taken by the log
when it was written (`W0016`), or the log was changed since.

### Examples

To mail each warning and error as it comes, run a watcher of your
own, since devopsy installs none:

```sh
journalctl -t devopsy _UID=$(id -u deploy) -p warning -f -n 0 -o cat --all |
  while IFS= read -r line; do
    printf '%s\n' "$line" | mail -s "devopsy on $(hostname)" ops@example.com
  done
```

A watcher must treat every string in a line as data, never as a
command or a format: any of them may be a project user's words (a
service's name, an image).

A timeline across servers, made on the operator by merging each
server's `--activity --json` by time:

```sh
for s in vm1 vm2; do
  devopsy "@$s:" --activity --json --since 1d | jq -c --arg s "$s" '. + {server: $s}'
done | jq -s 'sort_by(.t)'
```

Each server's `t` is from its own clock, so the order across servers
is only as good as the clocks agree.
