# Logs

Two logs per release, never overlapping, neither rewritten, pruned with it. Code: `cmd/devopsy/releaselog.go`, `LogSaveScript` and `LogReadScript` in `internal/remote/logs.go`.

- The session's log (`LogFile`, `devopsy-log-session`, `releaseLog`) holds devopsy's messages but the line a silent session gets (internals/sessions.md), local steps' command lines and exit codes, and the sessions' output up to `SwitchMarker`, saved by `LogSaveScript` once the server was reached, through `releaseLog.save` alone (a session that ran in a release appends its log to that release's).
- A line of the session's log is its UTC time, then `=` for a line of devopsy's (the operator's own, or one the session proved), `>` for one the session's devopsy relayed from a child's (`releaseLog.Relayed`) and a space for any other, then its text (`logKind`): the cap goes by that kind and the words that pick the release a log is saved to (`ownMatch`, for example `rollingBackTo`) by `=` alone, never by `report.Prefix`, since a step prints those words too.
- A line of devopsy's ends a line of the server's left unended first: a step's unended words would otherwise start a line of devopsy's.
- Lines are cleaned before they are logged (`cleanLines`): no terminal codes or empty lines, and only the last frame of a progress display, a `cursorUp` code superseding the lines before it.
- A redraw (`redraw`, the one function `flush` and `cleanLines` call) supersedes only other programs' lines after devopsy's last own one, and never runs on an own line's text: a step printing a cursor-up would otherwise drop devopsy's lines from the log, a warning or the line naming the release it is saved beside among them.
- The session's log keeps at most `maxReleaseLog` of its lines, those a redraw supersedes dropped as they arrive (`redraw`), and past it says it was truncated and keeps only devopsy's own lines, by their kind: a progress display that moves the cursor up (a tool that draws one whatever it writes to) sends many frames for its last, and devopsy's lines carry the release's result and the anchors.
- A rollback's log goes to the restored release's log (its "rolling back to <id>" line), a sync's to the current one's ("syncing into").
- Local steps' output is not piped into the log: it would lose its terminal.
- The server's log (`ServerLogFile`) holds the raw lines from each switch on (internals/sessions.md), each part ending with its end's time and exit code (`fo_end`), written once the tail relayed the rest so the session never shows it.
- Each part of the server's log has its token in `ProofsFile` beside it, the session user's alone, written before the part (`proofsKept`, in `followOutput`, the cancel's part and `releaseTarDetached`), and a script with no token writes none: `--log` proves a line by a token of that file, never by one the log names.
- `LogReadScript` prints each of `LogFiles` (the proofs, the session's log, the server's log) after its size, each copied once first, and `logParts` reads them by those sizes: a line of a log ends no part.
- A frame of the server's log whose token `ProofsFile` lacks shows as its text, unproven (`serverLogLines`): `--log` shows no token.
- The upload's stdout, the release's id, is its answer, never a line of the session's log.
- Neither log carries devopsy's local coloring or marks: a `report.Stream` writes only to a terminal (`remote.Show`), `--log`'s output too.
- `--log` at a terminal shows a line of devopsy's (`=`, or a server log's line a token proved) under the server's second mark, its time after the mark, one relayed (`>`) under both, and any other under the first mark padded to the second's width (`printLog`, `Stream.AlignOwn`); through a pipe each line as its time and text.
- `--log` joins the two by anchors, never by time (`LogReadScript`, `joinLogs`): each server part goes after the session's anchor with its tag, cleaned the same way and indented; two machines' clocks, and lines of the same second, give no order.
- Parts no anchor claims (an operator gone before saving) follow at the end under their `LogSection` time, never under a later anchor; a part with no line shows no heading.
