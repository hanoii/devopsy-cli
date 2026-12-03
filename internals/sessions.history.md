History, not rules: `internals/sessions.md` wins where they differ.

## The session

- Activations always `-T` (decided), one path for terminals and CI: a `-t` session's hangup reached only the shell, and dash runs a trap only once the command it waits for ends, so a build ran on and then compose hung on the gone terminal.
- The pseudo-terminal from `with_tty` rather than a `-t` session: BuildKit draws its live progress and colors through the pipe only under a terminal, and a `-t` session would have made the session a second path for terminals.
- The pseudo-terminal gone (2026-11-30): with the terminal's append-only writer (internals/conventions.history.md), no cursor move reaches the operator, so BuildKit's live progress, the pseudo-terminal's one job, could no longer show. `with_tty`, `script`, its fifo and its own session (`setsid`, `tty_detach`) went, with the terminal's size sent to the server; the fifo and `setsid` served `script` alone. Nothing else rode on it: the watcher reads the session's stdin, moved off the script's before any step runs; the heartbeat is that stdin's; devopsy takes Ctrl-C itself; NO_COLOR stops `remote.ColorEnv` on the operator's side; and steps already ran without it in CI. Compose's `--ansi always` in a session went too: compose 5.0 to 5.5 fails `build` with it and no terminal ("failed to get console"), 2.33 and 5.6 do not. The fetch's pulls became `--quiet`, a plain pull writing a line per layer's message.
- `KeepAlive` and `Bounded`: a log's save, `--export` and `--import` once waited minutes on a dead connection before ssh gave up.
- On 2026-11-01 `KeepAlive` (the `ServerAlive*` options) and `Bounded` (`KeepAlive` plus `ConnectTimeout=30`), chosen per call site while the rest passed none, became `connectOptions` in `SSHOptions`, which every session gets, and `ChildSSH` took the same instead of its own `ConnectTimeout`: a session devopsy forgot to bound waited on a dead host for the TCP timeout. `DEVOPSY_SSH_COMMAND`'s options stay first, so they win.

## A silent session

- Built 2026-12-03. BuildKit's live progress, its running timer with it, went with the pseudo-terminal (2026-11-30), and a step that waited silently then showed nothing moving, at a terminal as in CI. Of a live progress view of devopsy's own, weighed and rejected, the maintainer kept this one line: it hides nothing, moves no cursor and changes no row already written. In 40 recorded releases and syncs the longest silence was 18.5 seconds, so it rarely prints.
- The hook is `Call`'s, beside `Log` and `Beat`: the runners pass no writer of their own for a live session (`Call.Run` makes them, the push's too), so `Call.Run` wraps both streams in one place for every session.
- The clock is a goroutine of its own rather than a case in the runners' selects: `liveSession` has a tick, but `runSyncSession` is several selects in a row, one per stage, and a case in each would have been one pattern written that many times.
- One clock per runner, not per session: no command runs two runners at once, and in a sync the holder says nothing through the copy by design, so a clock of its own would have said so while the push's rows came.
- 12 beats keeps the first line above the 9 beats the keepalive takes to end a dead connection, both counted in beats, so a test's shorter beat keeps the order. Plain doubling left gaps of 16 and 32 minutes, and some CI services end a job that printed nothing for 10 minutes, hence the most of 96 beats.
- No words on what a Ctrl-C would do: the runners say it at the interrupt, of the state at that instant, and a line saying a minute early that Ctrl-C cancels is wrong once the switch passes, invites interrupting a healthy wait, and means nothing in CI.
- The line stays on during a lock wait and while ssh asks at a session's start (a passphrase, a key's touch): turning it off would need a marker pair from the server around every wait and an upgrade of every server, to save a few lines that are true; a line on a prompt's row is cosmetic, and counting from a session's first byte instead would lose real silences, a holder and a push saying nothing for a minute.

## The watcher

- Without a watcher (OrbStack's own SSH, which keeps stdin open and leads no process group) the fetch runs to its end; the watcher needs a real sshd, which is why the end-to-end tests run one.
- The switch waits for a byte from the session: the watcher starts past the lock and counts its quiet time from there, so a session that died silently during the lock wait, or shortly before a quick fetch, saw its release go live. Now a silent session waits until the quiet time ends it, as gone, and nothing goes live.
- Only a zero byte before any answer disarms: an answer's bytes once disarmed a release that syncs, which then switched, when devopsy had been interrupted before the sync's marker and sent its abort with the session's end right behind it.
- The undo writes to a file rather than the session or a signal: nobody reads the session once the watcher won, a write to one whose buffers are full would block with the lock held, and a signal sent before the watcher could handle it would kill it.

## The heartbeat

- Measured: a laptop asleep or a network gone is seen by the server only when TCP gives up, 16 minutes with writes pending and hours for a quiet holder. devopsy-server never sets sshd's `ClientAliveInterval`, and the client's `ServerAlive*` only help the client, hence the zero byte every 5 seconds on every pipe devopsy keeps open.
- A busy operator (a laptop asleep, Ctrl-Z) is taken for gone and cancels, cleanly; accepted.
- The quiet times were ordered when one timeout for both let a holder restore while the push still wrote into it; since the record the holder takes and `endWriters` settle a late write whatever the timing, the order only shapes the messages.
- `DataQuietBeats` is 2 minutes with or without a heartbeat because an export piped into an import may stop services first and write nothing meanwhile.

## Ctrl-C and signals

- "After the switch" includes the disarm's byte answered (review round 9): a Ctrl-C or a session lost between the beat and `SwitchMarker` said nothing went live while the script went on to its switch on its own. A switch already under way when the pipe closed goes on, said. The two markers first set two flags (`WithSwitched`, `WithBeaten`), only ever read together, which became one, `WithLive`, on 2026-11-01.
- PIPE is ignored from the fetch on because dash wrote "Terminated" to the dead session and died of it.
- `img recover` by every lock-taker (review of 2026-10-25): a sync's holder and a `--no-code` restore ran current's images without recovering a release left fetching.
- Signals are ignored from the end of a fetch (decided): stopping the run step restarted the previous release while `script`'s compose ran on, two `up`s on one project.
- `ActivatingFile` (decided 2026-10-27): nothing finishes a cut activation by itself, since a run step started by whatever takes the lock next would surprise more than help. A release or a restore over a cut rollback marks the release it left rolled back (review round 9): it stayed live before and became the next rollback's target.
- `clearCut` (2026-11-29): a sync's holder cleared a cut release's, full restore's or restart's mark after its run step, while a `--no-code` restore, running the same run step, cleared only a cut release's, so a cut restart or full restore stayed `CUT` after it and a `--reload` was refused. Both now use one helper. The data's restore mark (`SyncIncompleteFile`) is another file, which neither touches.
- `script`'s stdin a fifo (decided 2026-11-16): with `/dev/null`, a project user's release showed one `^@` as its fetch started, the end of input `script` typed into its terminal read as a NUL by sudo's `use_pty` and echoed; compose `run` and `exec` showed it too. `/dev/null` as the command's own stdin was tried and refused, since compose `exec` then fails and `run` gives its container no tty. A bounded read draining the one EOF was weighed and dropped: it relies on `script` typing exactly one, soon, else every step waits silently. A step that reads its stdin on the server now waits rather than getting one EOF; a second read already waited, as does any read in a container.
- `script` in a session of its own (`setsid -w`): it reads the terminal's signals through a signalfd, ignored ones too, and exits 0 when signaled, which a restart's `get_images` took for a fetch.
- One wording for a connection lost and a devopsy killed (decided 2026-10-27, over scripts that never exec): ssh exits 255 for both, so every message says both and only what holds for both; "once the server notices" was dropped because after a kill it is the next lock-taker that settles. drush on a PHP error exits 255, which is why scripts never exit 255 of their own.
- A step interrupted by a cancel says so because what ran under its context (docker, zstd, rsync) said only "signal: killed", which read as a broken snapshot.
- Every interrupt exits 130 (2026-11-30): the design review turned the failures said by their text into errors said whole, and with `failErr` an interrupt at those sites exited 130 where it had exited 1; its four review rounds found the scripts reading 130 as a kill and the interrupts said in words of their own still exiting 1 (an import's stdin read and write, an export's and a take's cancel, the push's). Decided with the maintainer: one exit for every interrupt, through `errInterrupted`, and the scripts' kill test leaves 130 out.

## From the switch on

- The output goes to a file and a tail copies it to the session: before, a session gone killed the shell, compose mid-`up` or the switch back; now it kills only the tail.
- One stream (`exec 1>&2`): on two pipes a line on stdout reached the log after the marker and was cut.
- The tail ends by traps rather than `tail --pid` because `tail --pid` takes an unreaped zombie for alive.
- The tail ended half a second after the shell until 2026-11-12, a wait parked as costing only test time. On the GitHub runner of v0.67.1's release workflow, under `go test -parallel 16 ./...`, the tail fell further behind than that, and restart tests lost the restart's lines past `current is back to 1` (two tests in the first run, a third like them in the rerun); a busy server would cut an operator's session the same way, its server log keeping the lines. Now the tail watches a sleeper with `--pid`, so the zombie reason still holds for the shell, and copies everything before it ends; the wait for it is bounded (five seconds) so a session that stalls keeps neither the shell nor its locks, and in the usual case it is shorter than the half second was.
