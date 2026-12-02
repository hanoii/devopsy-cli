# Activity

The server's activity log, `/var/log/devopsy/activity.log`, and `--activity`. Code: `internal/activity/` (the line, the kinds' registry, `Append`, the reader), `cmd/devopsy/activity.go` (what every line carries, the setup's item, `--server-setup`'s and `--upgrade`'s lines), `cmd/devopsy/activity_view.go` (`--activity`, `--activity-read`), `internal/setup/activity.go` (the item's facts and the rotation's text), `internal/remote/serversetup.go` (`ActivityRootScript`), `internal/remote/session.go` (the op, `by` and `run` through sessions). User docs: `docs/activity.md`, `docs/servers.md`, `docs/config.md`, `docs/codes.md` (`W0016`).

## Lines

- A line is JSON in `activity.Line`'s key order, the time first, built from typed fields, its `msg` from its kind's words in `activity.Kinds`, never raw text: a reader of a broken server greps it, and JSON escapes what a name could smuggle.
- A kind is written only once it is in `activity.Kinds` and in `docs/activity.md`'s table (`Encode` refuses any other): a reader meeting an unknown kind, from another version's rotated file, shows its `msg`.
- A line is at most 4 KiB (`activity.MaxLine`), its `msg` cut first and said so, then its `changed` list counted in `more`.
- `env` is the environment's directory form, `<project>/[<instance>/]<environment>`, never its compose name (for example `shop-admin-prod` could be three environments), and none for the server's own lines.
- `user` is the login, a fact; `by`, `from` and `run` are the session's claims (`remote.Claims`, `SSH_CONNECTION`), shown as claims and never trusted for a decision.
- `run` is taken only from `DEVOPSY_RUN_URL` in the operator's process environment, `https` and at most 300 bytes, never from a project's `.env`: a URL built by devopsy would be one per CI vendor.

## The op

- A devopsy that resolves an address makes its own op (`remote.Op`, `NewOp`, the sync's id format) and exports it into every session it opens; a devopsy in a session writes the session's (`DEVOPSY_INTERNAL_OP`).
- The session's op is dropped where `DEVOPSY_INTERNAL_COMMAND_TARGET` is set (`SessionFrom`): an outer command's id never reaches an inner one.

## The writer

- Only the server's devopsy writes a line, through `activity.Log.Append`, never a script's `echo`: one writer keeps the format, the caps and the escaping in one place.
- `Append` opens the file `O_WRONLY|O_APPEND` without `O_CREAT` for each line and writes it in one `write`, then `fsync`: concurrent writers never interleave, and the directory is root's.
- The writer never fails, delays or speaks in what it records: a line not taken adds a byte to `activity-unwritten` beside `server.yaml`, removed by the next line taken, which `--server-info` warns of as `W0016`.
- With no `/var/log/devopsy/` the writer skips and counts nothing (a server never set up), and the file missing in a directory that is there is tried again for 100 ms (logrotate's rename before its create).
- The log's path is a constant (`activity.Path`), under `remote.HostRootEnv` in a development build only (`deployUserHost`): a release build reads no variable for where it writes.
- A project user writes nothing (`activityLog`), and its `--activity` is refused, until the door writes and reads for it.

## The setup's item

- The log is two steps of `--server-setup` and `--upgrade`'s apply, `StepActivity` and `StepRotation`, run after Docker's restart and before the firewall, by a root run of their own (`activityRun`), the only one with `CAP_LINUX_IMMUTABLE`: the flag needs it, and no other run gets it.
- The directory is root's, in the deploy user's group, 0751; the log the deploy user's, in `adm` (the deploy user's own group where the server has none, said), 0640, append-only where its filesystem keeps the flag: logrotate refuses a directory a non-root user can write.
- The flag guards against mistakes and tools, never against the deploy user's code (it is off during a rotation); a filesystem that keeps none gets the log without it, said as info, never a refusal.
- The flag is read with `lsattr` (`appendOnly`), a log of another owner's read as no flag, and set again once its owner is put back.
- The deploy user joins `adm` (`usermod -aG`), so it reads the rotated files, which `lastaction` gives to root in `adm`, 0640: the deploy user can neither append to nor remove them.
- Under a host root (the tests', a development build's), root's uid is the user devopsy runs as (`setupHost.rootUID`, the script's `ruid`): no one else can make an owner there.
- Without `chattr` or `logrotate` the rotation alone is refused (`RefusalRotation`), its fix the tools topic, the log made all the same, and the two tools are said by that refusal only, never also as tools missing (`serverTool.activity`).
- The rotation's file is devopsy's text (`setup.LogrotateText`), put by `hostPut` with `logrotate -d` as its check and its temporary file outside `/etc/logrotate.d/`, where logrotate reads any name: `-d` exits 0 on a syntax error, so the text's tests are the guard for its syntax.
- `rotate` counts days as `maxage` does, so `maxage` alone removes and no flood of lines evicts a file younger than `max_age`.
- The settings are the deploy user's `activity:` (`max_size`, `max_age` rounded up to whole days), never a project's.
- What the run did is judged again by `rootRunDid`, as every setup root run's is.

## The setup's lines

- `--server-setup` and `--upgrade` write one line each at the end of their apply (`setupLine`), `upgrade` with the version the record named before it in `was`: their result `ok`, `refused` where a refusal stopped it and nothing changed, else `failed`.

## Reading

- `--activity` reads through the server's hidden `--activity-read <age>` (a feature, so an older server refuses with the gate's words), which prints the lines as they are; the operator's devopsy filters an environment's and lays them out.
- The reader reads the rotated files (`.N`, `.N.gz`, the oldest first) whose time reaches the age, and says those it cannot read, never failing on them; a missing live log is an error.
- Every cell of the view goes through `report.Copyable`, its columns through `internal/layout`.
