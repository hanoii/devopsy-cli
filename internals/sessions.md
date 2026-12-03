# Sessions, drops and signals

How a release notices its operator gone, what a signal may stop, how a release goes on past its switch whatever happens to its session, and the line a silent session gets. Code: `cmd/devopsy/watch.go`, `cmd/devopsy/silence.go`, `internal/report/silence.go`, `cmd/devopsy/heartbeat.go`, `internal/remote/heartbeat.go`, and `watchSession` and `followOutput` in `internal/remote/activate.go`, `Call` in `internal/remote/ssh.go`, and the signal traps in `internal/remote/activate.go`.

## The session

- Activations and holders are always `-T`, at a terminal too, with a pipe devopsy keeps open as stdin (`WatchEnv`): a `-t` session's hangup reaches only the shell, and dash runs a trap only once the command it waits for ends.
- Steps, the fetch and the run step run with no terminal, from a terminal as in CI, their stdin `/dev/null` (`watchSession`): their progress is plain, and the operator's side marks, escapes and paints it (`report.Stream`).
- The fetch's pulls are `--quiet` (`fetchImages`): without a terminal compose writes a line for every message of every layer.
- Compose's colors are never forced (`--ansi always`), by a session's `remote.ColorEnv` nor a person's `FORCE_COLOR` (`loadedProject.compose`): compose 5.0 to 5.5 fails a build with it and no terminal.
- Every session's script starts by exporting the operator's command as typed (`remote.CommandEnv`, each word as `QuoteWord` writes it) and the address of the target that session is on, as typed and as a release's hint names it, with that environment's compose name (`AddressEnv`, `HintAddressEnv`, `EnvironmentEnv`, none for a server named alone), and that address as typed for a server's command, a server named alone included (`ServerEnv`, `Session.OnServer`), and the server's SSH destination, its login and port included (`HostEnv`, which `remote.AsUser` turns into the server as another login), in `sessionExports`, a command with a control character (for example an argument of several lines) not carried, since a hint offers it as one line (`carried`), and a devopsy running in a session passes the command on to the sessions it opens (`OperatorCommand`): a hint said on a server can only name what the operator typed if the session brings it.
- A shell's session (`--shell-host`) carries no command: what runs in it is the operator's typing, and a hint there to run it again would open another shell.
- Activations and holders print on one stream (`exec 1>&2`): on two pipes a line on stdout could reach the log after the marker and be cut.
- Every session, and the parent's to a child, bounds its connection in one place (`connectOptions`, in `SSHOptions` and `ChildSSH`) with `ConnectTimeout=30`, a `ServerAliveInterval` of 3 beats and `ServerAliveCountMax=3`: a session left unbounded waits on a dead host until TCP gives up.
- A release is pending from its upload until right before `make_current`: one cut off anywhere before is never rolled back to nor kept, and `prelude` removes stale `releases/*.tmp` and `.devopsy-watch.*` under the lock.

## The operator's terminal

- A sync's two servers never share a mark (`remote.MarkApart`, `report.MarkNamesApart`): the mark is how the operator tells them apart.
- One writer per terminal only appends to it (`report.Terminal`), under one lock, shared by every session's streams and the operator's lines, keeping no position but whose row is unended: the operator's line ends a server's row first, and a server's row continued after anyone else's turn, or in a later write, starts a new marked row.
- A server's bytes at a terminal show escaped by the one escaper `report.Copyable` uses (`escapeRune`), and every byte from 0x80 up outside a UTF-8 locale, but for colors (an allow list, `report.sgrAllowed`, none with the operator's colors off, each row's author's own, ending with the row), and a carriage return, a move to the first column or a line's erasing starts the server's own row again, erased, with its next cell: any cursor move would act on rows another wrote.
- A server's row too wide for the terminal is broken by its stream, autowrap off for each write: a row the terminal wrapped itself would start unmarked.
- A sync's push relays its child's rows through one writer with its own lines (`report.Relay`, `childErr`), each side's unended row ended before the other writes, and the operator's stream of the push keeps the relay's mark, which it knows by the child's name (`remote.RelayName`, `Stream.Relays`), on every row such a row goes on to, cut to fit, never in a server's colors, a row taken for relayed only on the relay's whole mark: a child's words never read as the parent's.
- A large write's unended tail, a line a read cut, waits for the next write or `heldTail` (`report.Stream`), and `--log` hands the stream parts cut at their last newline: a stream starts each write's first row anew, so a line cut would show as two rows.
- A server's stream into a pipe or a file is painted only when color is forced (`remote.ColorForced`): a dump typed at a terminal into a file lands as it was.

## A silent session

- A runner of live sessions (`liveSession`, `runSyncSession`) says one info line once nothing came from any of its sessions for `SilenceBeats` (12, 60 seconds), naming each session open by its address as typed and the silence's length (`report.Silence`, `silenceSays`).
- A runner has one clock for all its sessions (`Call.Silence`), never one a session: a sync's holder says nothing through its copy, and its own clock would say so while the push's rows come.
- The clock hears every byte a session's ssh writes on stdout and stderr, a marker's included, and counts again from a session's opening.
- The line is said again at twice the silence each time, `SilenceMostBeats` (96, 8 minutes) at most between two lines: a CI that ends a job printing nothing for 10 minutes would end a long copy's release.
- `SilenceBeats` stays above the 9 beats the keepalive takes to end a dead connection (`connectOptions`): a line said of a connection already lost would read as a server still working.
- The line says that nothing came and nothing else, never what the server does or what a Ctrl-C would do: the operator's devopsy sees neither, and the second can change before the key is pressed.
- The line goes through the logger without a log's tee (`newSilence`), so neither log holds it: the session's log ends at the switch, and its lines' times show a silence already.
- The first interrupt stops the clock for good before the runner says what it does (`interrupts`), and so does the runner's end.
- Only the two runners pass a clock, never the upload, a `-t` session or a session whose stdout is a result: the upload is the operator sending, with a progress line of its own at a terminal.

## The proof

- A frame is a start (RS and the token), a kind, one line of text escaped first, and an end (US, the token, a newline) (`report.Frames`), one write of at most 4096 bytes (`report.maxFrame`), frames put together in a write while they fit, a longer line going as parts: a pipe keeps a write whole only up to `PIPE_BUF`, and bytes another writer put inside a frame would show as devopsy's.
- A frame ends with the token as it starts with it, and one cut short is plain output: the next writer would otherwise finish a line devopsy began.
- A line's first, middle and last parts have kinds of their own, and a middle or last part with no first pending is plain output: two writers at once, or one killed between its writes, would otherwise show a line's middle, which may be words devopsy quotes, as a line of its own.
- The reader (`report.ProofReader`) shows no frame's start or end and no token, a cut frame's taken out with its ends, and holds what may still be a frame no longer than `heldTail`: a frame cut short never hides what follows.
- The reader takes out and holds what follows a frame's start or end by its shape only, up to 32 hex digits whatever they are, and reads it otherwise only for a whole token, compared with `subtle.ConstantTimeCompare`: what shows or waits of a guess would otherwise tell a program that sees the operator's output the token's digits one at a time.
- Every session that is not `-t` starts by making its token on the server, 32 hex digits from `/dev/urandom`, and saying it on stderr before anything of a project runs (`proofHead`), and a server that makes none says so and runs nothing; a `-t` session's head holds none.
- The reader takes a stream's first announcement only, a token or none, and a later one is plain output: a step's or a container's announcement would otherwise name the token.
- The token is never in a script's text nor in a command's arguments (for example an `env` before a call): `/proc/<pid>/cmdline` is every host user's to read.
- A script keeps the token in a shell variable, `dv_proof`, never exported, handed to a devopsy it calls by the head's `devopsy` function, or by `devopsyCall` (`proofAssign`) for a call with variables of its own or an `exec` (`TestScriptsDevopsyCalls`): an exported one reaches every tool the script runs, and an assignment before a function call may stay set in the shell.
- The head's function is never called in the background with redirections of its own (for example the watcher, exec'd from a subshell instead): dash keeps the session's stderr open in that job, saved for after the call, as long as it runs.
- A script looks a devopsy binary up past the head's function (`unset -f devopsy` in a subshell): `command -v devopsy` names the function.
- A script says its own lines and markers through `framedLines` (`echoLine`, `failLine`, the markers), a frame each where it holds a token and plain where it holds none (a `-t` session, a root run).
- The server's devopsy takes the token out of its environment first thing in `run()` (`takeProof`), only as 32 hex digits, for `errOut` and `--say`: nothing it runs or execs gets it.
- A script whose output turns anywhere but the session or the server's log drops its token first (for example a holder's `.devopsy-sync.log`): that file is other users' to read.
- Every session that sends a token needs `proven-lines` (`ProvenLinesFeature`, added by `Call.Run`): an older server's devopsy would leave the variable to what it runs.
- The tests' fakes fail a run that hands the token on (`proofKept` in the fake dockers and the shared project commands) or shows a frame or an announcement past a session's reader (`proofLeaks`, set in the tests' builds; `ProofForgedEnv` for a test forging them): compose passes a variable a compose file names into a container.
- A writer that proves (`report.Prover`, errOut) frames only devopsy's own lines, given whole by a Logger, never painted, and its copy in a file (`quietWriter.keep`) holds no frame: the file is other users' to read.
- `Call.Run` reads a session's stderr through the reader, but a `-t` session's, and its writers take proven lines as sinks (`report.Sink`, the stream, `report.Painted`, the markers, a pair through `report.Sinks`), a writer that is no sink their text (`report.AsSink`).
- Both streams into one writer go through the reader together: exec gives them one pipe, and two would write to that writer at once and out of the order the script wrote them.
- A proven line shows as rows of its own (`Stream.Proven`), the row open ended first, under `devopsy@<name>: ` in place of its own `devopsy: `, painted by the operator (`report.PaintOwn`) and escaped whole, and nothing continues its last row.
- A proven line too wide goes on under `devopsy@<name>+ `, never its first mark: the words devopsy quotes could start that row.
- A child's line the push's devopsy passed on proven shows under both marks (`Stream.Relayed`, `devopsy@vm1: devopsy@vm2:dev: `), its frame's text the relay's mark then the line, so a pipe gets it as before.
- A detail or a remedy's text that starts as a command does is written with `\$ ` (`report.Rows`): only a remedy's commands are offered to copy, and a detail may quote a server's words.
- A marker steers only as a line the session proved, wherever its frame starts (the gate's, the beat's, the switch's and a caller's own, `Call.Marks`), and `ErrorSeen` counts a proven error only (`marks`, `errorWatch`): the same words as plain output or relayed from another server pass on as they came, and nothing happens.

## The watcher

- The watcher (`runWatchSession`, the hidden `--watch-session`; `watchSession` on the script side) reads the session's stdin in the background and, when it ends, takes the armed file (renamed to `.fired`) and sends SIGTERM to the script's group, or to the script alone when neither it nor its login shell leads one, so a fetch is undone through `fetch_sig` at once rather than at its next write.
- Armed for releases and rollbacks (`WatchEnv`), for a release that syncs always (its stdin is the answer's pipe), and for a sync's holder only while it waits for the release lock: past it a SIGTERM would stop it halfway through restoring.
- The script disarms the watcher by taking the file first (`mv` to `.off`) in `fetch_release`, under the image lock, before its last `fetch_sig` check: one rename decides between the watcher and the switch, so a SIGTERM never lands past a switch.
- With a heartbeat the disarm takes the file to `.next`, prints `BeatMarker` and goes on only once the watcher sees the session's next byte (`waitBeat`), which devopsy sends at once on the marker (`remote.Call`'s `Beat`); the holder past its lock wait does the same: the watcher counts its quiet time from past the lock, so a session that died silently during the lock wait or before a quick fetch would see its release go live.
- Only a zero byte before any answer disarms: an answer that early is an abort, with the session's end right behind it.
- `prelude` removes a watcher's file only once its script is gone (`kill -0` on the pid in its name): a holder arms its own before it waits for the lock.
- `waitBeat` gives up two beats past the longest quiet time, takes the file itself and goes the way of a session gone: a watcher killed outright never answers and must not hold a script.
- With `--record`, the watcher ends the operation's activity record as `cancelled` once it took the armed file, before its SIGTERM (internals/activity.md).
- `TestWaitBeatWithoutWatcher` takes 20 s by design, two beats past the longest quiet time: never shorten it.
- When the watcher won, the undo writes to `ServerLogFile` (a `cancel.<pid>` part, shown by `--log` at the end), never to the session and never through a signal: nobody reads the session, a write into its full buffers blocks with the lock held, and a signal sent before the watcher handled it would kill it.

## The heartbeat

- Every pipe devopsy keeps as a session's stdin (an activation, a holder, a push, the push's import, `--export`) gets a zero byte every 5 seconds (`HeartbeatEvery`), and the server's readers, told by `HeartbeatEnv`, take a silence for EOF: a connection that dies silently (a laptop asleep, a network gone) reaches the server only when TCP gives up, minutes to hours later, and devopsy-server never sets sshd's `ClientAliveInterval`.
- A devopsy on a server beats as its own session does (`HeartbeatEvery` falls back to `HeartbeatEnv`), so the push's import on another server is counted in the beats it gets.
- Quiet times count in beats and are ordered, `QuietBeats` (6, 30 seconds) for a push, an import, an export and a release before its switch, `HolderQuietBeats` (18, 90 seconds) for a holder or a release that syncs, behind an answer's fifo, so a push still copying is usually cancelled before its holder decides, the operator's ssh noticing in between; the order only shapes the messages, since a late write is settled by the record the holder takes and the writers it ends (`endWriters`, internals/syncs.md).
- A forward's relay ends with its target by sharing its pid namespace; in one not the target's own (a `pid:` of the host's or another service's) the relay is given the target's process there and its start (`door.Relay`'s `TargetPID`, `nsProcess`) and kills itself once it is gone (`watchTarget`), 137 either way: the kernel ends no relay there, which outlives its target's restart with every connection refused.
- A forward refuses a target its inspect finds with no process (pid 0, stopped or restarting since its listing): a relay started then joins it once it runs again, with nothing to watch.
- A forward's stdin carries frames, so its beat is a ping frame, not a zero byte, at the session's beat bounded by `door.RelayMaxBeat`, and its relay counts `QuietBeats` of it (`internal/forward`).
- Data carries no beat: the upload's tar through `--stdin-guard` and a server's `--import` are bounded by `DataQuietBeats` (24, 2 minutes), with or without a heartbeat, and a remote `--import` opens its session with the data's first byte, so a slow writer never trips it.
- Sync hooks never get `SyncWatchEnv` or `HeartbeatEnv`: a hook running `devopsy --export` would take its own `/dev/null` stdin for a session gone.

## Ctrl-C and signals

- Every interrupt a devopsy exits on, Ctrl-C, a TERM or a hangup, on the operator's machine or a server, exits 130: its error carries `errInterrupted` (`failErr`), never words of its own, and a script that reads its devopsy's exit takes 130 for an interrupt it said, never for a kill (`wasKilled`).
- A session devopsy ends itself (`remote.Call`'s `NoInterrupt`, for example a sync's holder and push, a gated session or a forward) runs its ssh with `remote.InterruptSignals` ignored, which ssh keeps: a signal to the whole group (a terminal's Ctrl-C or hangup, timeout(1), a job's cancel) reaches ssh too, which would quit first, its 255 read as a connection lost.
- A `NoInterrupt` session's caller takes the same signals (`interruptSignals`), a hangup ignored at start left ignored.
- A `NoInterrupt` session is cancelled with SIGKILL: SIGQUIT kills a connecting ssh or a mux client with a core dump.
- After its cancel `Run` puts the terminal's mode back and ends the prompt's line (`report.SaveTerminalMode`), only when devopsy is the terminal's foreground: ssh killed at a passphrase prompt leaves its echo off, and a background devopsy's write would stop it (SIGTTOU).
- A `NoInterrupt` session's output streams are devopsy's own pipes (`runDrained`), each cut once silent for `OutputWait` past ssh's end, a write of devopsy's under way never counted: a ControlMaster, or a proxy that inherited the ignored HUP, holds them past ssh's exit.
- A `NoInterrupt` session uses a connection a ControlMaster has up but never starts one (`ControlMaster=no`), since a master born of it ignores the signals for its whole life (a ProxyJump hop's master aside, which no option of devopsy's reaches).
- A session that goes on past an interrupt with devopsy still steering it (`Steered`, which makes it `NoInterrupt`, for example a sync's holder and push, a watched activation or an import) never shares a connection (`ControlPath=none`): a mux client takes the signals whatever it inherited, and would end the session before devopsy does, as the `ssh -W` of a ProxyJump through a hop that shares connections still does.
- A `NoInterrupt` session's 255 is its caller's interrupt's end, `InterruptedExit` (130), when the caller took that interrupt within `InterruptGrace` of ssh's end, before or after, through `Interrupted` (`interrupts`' for a caller that reads its own signals, the context's by default): an ssh that does not keep the ignores (a mux client, a Go program as `DEVOPSY_SSH_COMMAND` for SIGTERM, a ProxyJump through a hop that shares connections, an operator's own `ControlPath`, which comes first) ends of the same signal, and its 255 may come first.
- devopsy takes Ctrl-C itself (`session` in `runRemote`; ssh ignores it): the first closes the pipe, and before the switch the watcher cancels the release while devopsy waits, saying so after 5 seconds; after the switch devopsy says the release goes on, and a second Ctrl-C ends the session; the log is saved either way.
- "After the switch" is `remote.Call`'s one flag (`Live`), set on `SwitchMarker` or on the disarm's byte answered, never the release log, which stops at its cap: from the byte the script goes on to its switch on its own, so a Ctrl-C or a session lost between the two says the release goes on, never that nothing went live.
- During the upload (`interruptibleSession`) a Ctrl-C ends the progress line, and nothing changed.
- A signal during the fetch only sets `fetch_sig` (INT, TERM, HUP); the fetch's child gets it too and fails, and the same path undoes it under the image lock with signals ignored from there on, exit 130, so a second Ctrl-C cannot stop the undo.
- PIPE is ignored from the fetch on: dash writes "Terminated" to the dead session.
- `FetchingFile` marks a new release's fetch until a line says its images are ready, and until then the release counts as failed.
- `img recover` (`recoverFetch`), run after the lock by every activation, a sync's holder, a `--no-code` restore, `--destroy` and `--releases remove`, marks such a release failed and bookmarks its images by its fetch's tags.
- A rollback never writes `FetchingFile`: it would mark a good release failed.
- From the end of a fetch that went through, INT, TERM and HUP are ignored to the script's end, the run step included: a trapped signal still kills the foreground child (the `ln` and `mv` of `make_current`), which `set -e` turns into the script's end halfway through the switch.
- What kills the shell past the switch leaves `ActivatingFile` (`$base/.devopsy-activating`: id, kind, the release replaced, a restore's snapshot), written right before the pending file goes and `make_current`, and removed wherever the activation ends, its failure paths included.
- An `ActivatingFile` naming current while nothing holds the release lock is an activation cut off past its switch (the OOM killer, a reboot), whose run step may not have run; one naming another release was cut before its switch and is still pending.
- `--releases` marks a cut activation `CUT`, and `--status` says so with what finishes it, the words and the fix in one place (`remote.Activating`'s `Cut`, as `ImportFixes` and `RestoreFixes` for the marks); nothing finishes it by itself.
- A `--rollback` finishes a cut rollback (its target current; the release it left, `rb_from`, is what it marks and goes back to; `$prev` stays current until the switch), never going one further back; a release or a restore over it marks that release rolled back, as the rollback would have; the current release's run step run again, a sync's or a `--no-code` restore's, clears a cut release's, full restore's or restart's mark (`clearCut`, the run step they skipped); any activation replaces it.
- A script's own status passes through ssh, so activations and holders never exit 255 (`NoExit255`, `followOutput`'s trap, 254 instead): 255 is ssh's.
- ssh exits 255 for a connection that failed or was lost and for a script killed outright (SIGKILL, the OOM killer), so every message on `sshLost` says both in one wording (`lostSays`), only what holds for both, with what shows it; a script that runs devopsy as its child sees the kill and says it itself in the same words (`killedLine`, `killedSays`).
- A step a cancel interrupts on the server says so (`interrupted`), since what ran under its context (docker, zstd, rsync) is killed with it and says only "signal: killed".
- The operator's words name what runs (`releaseWords`: release, rollback, restore; `goesOnSays` past the point of no return).
- An ssh killed by a signal devopsy did not send reads as 255 too (`remote.Call.Run`), and `DEVOPSY_SSH_COMMAND` runs through `exec`, so signals reach the command, never only a shell around it.

## From the switch on

- Right after `make_current` (after the sync, in a release that syncs) `followOutput` sends the script's output, both streams, to `ServerLogFile` (the deploy user's alone, umask 077; each activation's part after a `LogSection` line with its time and a tag) and `tail -f` (GNU's or uutils', one that answers `--version`) copies it to the session: a session gone then kills only the tail, never the shell, compose mid-`up` or the switch back.
- `SwitchMarker`, printed just before, tells the operator's devopsy to stop logging the session and log `LogAnchor` there (`cutLog`, on logged sessions only; a session not logged passes the marker on as a line).
- The tail ends once it has copied everything, watching with `tail --pid` a sleeper the shell ends and reaps, never the shell, which an unreaped zombie keeps alive to `--pid`; the EXIT trap, or a helper that finds the shell gone without it, ends the sleeper and waits for the tail at most five seconds: a fixed wait lost the last lines on a loaded server.
- A release that syncs and a sync's holder follow from the run step: the sync has its own way through a drop (internals/syncs.md), and the copy's lines reach the session's log through the push.
- Without a `tail` that answers `--version` (macOS's, in tests) only the traps apply (`TestAfterSwitchSurvives` skips).
- A session of an operator with `NO_COLOR` set exports `NO_COLOR=1` first (`sessionExports`): on a `-t` session's terminal the server's devopsy and compose would color what the operator asked plain.
