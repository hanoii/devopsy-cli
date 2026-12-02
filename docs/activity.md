# Activity

Each server keeps an activity log of what devopsy did on it, one file for
the whole server, `/var/lib/devopsy/activity.log`, which outlives the
environments it names. `--server-setup` makes it ([Servers](servers.md#--server-setup)),
and `--upgrade` makes it on a server set up before it.

What writes to it so far: `--server-setup` and `--upgrade`, a line each
when their apply ends, once the server was set up.

## Reading it

```sh
devopsy @vm1: --activity               # the last day
devopsy @vm1: --activity --since 7d    # the last week, the rotated files included
devopsy @prod --activity               # the lines of that environment alone
devopsy @vm1: --activity --json        # the lines as the log holds them
```

`--since` takes days (`7d`) or a duration (`36h`, `90m`); the default is
a day. The view lists a line a row, the oldest first: its time in the
operator's zone, the environment (`(server)` for the server's own), the
kind, its result, who ran it and what it did. `--json` prints the lines
as they are, one JSON object a line, for agents and log shippers; at a
terminal, a control character in them shows escaped, as in everything
devopsy prints. An environment of a project with instances needs its
instance in the address.

Without a server, `--activity` reads the log of the Linux server it runs
on (in `--shell-host`). The log is the deploy user's to read; a project
user's `--activity` is refused.

## A line

```json
{"t":"2026-12-01T14:02:11.412Z","op":"1764597611.3fa2c1","kind":"upgrade","phase":"end","result":"ok","v":"0.60.0","was":"0.59.2","changed":["activity log","activity log's rotation"],"user":"devopsy","by":"ci@runner","from":"203.0.113.7:51544","run":"https://github.com/example/app/actions/runs/1","msg":"devopsy upgraded from 0.59.2 to 0.60.0, its setup applied: activity log, activity log's rotation","pid":48211,"boot":"5f1c2e9a-0d1e-4c4e-9a43-1b2c3d4e5f60"}
```

Its keys come in this order, each where it has a value:

| Key | What |
|---|---|
| `t` | the server's clock, UTC, to the millisecond |
| `op` | the invocation's id, the same in every session one devopsy opens; a server's devopsy that opens a session of its own (a sync across servers) gives it its own |
| `kind` | what it was, one of the kinds below |
| `phase` | `end`: the line is written as the operation ends |
| `result` | on an end: `ok`, `failed` or `refused` (a check refused it before anything changed) |
| `env` | the environment, as its directory under the release root: `<project>/[<instance>/]<environment>`; none for the server's own |
| `v`, `was` | the server's devopsy, and the one before it on an upgrade |
| `changed` | what it changed, by name, at most 20, the rest counted in `more` |
| `user` | the login that ran it |
| `by` | who the session says runs it: the operator's user and host, or the CI's user |
| `from` | the client's address and port, as the session's SSH connection says |
| `run` | the CI run's URL, from `DEVOPSY_RUN_URL` on the operator's side ([CI](servers.md#ci)) |
| `msg` | the line in words |
| `pid`, `boot` | the process that wrote it, and the kernel's boot id |

`by`, `from` and `run` are what the session claims: the deploy user can
set them. `user` is the login. sshd's log names the key that logged in
from the same address and port.

A line longer than 4 KiB has its words cut, then its `changed` list
counted instead.

## Kinds

| Kind | Written | Its words |
|---|---|---|
| `server-setup` | at the end of `--server-setup`'s apply, and of the apply `--upgrade` runs again on a server whose last apply failed, with no devopsy replaced | `the server's setup applied: <what changed>`, or that it changed nothing, was refused before anything changed, or failed and what it changed before |
| `upgrade` | at the end of the apply `--upgrade` runs after replacing devopsy, on a server `--server-setup` set up | `devopsy upgraded from <was> to <v>`, with what its setup's apply changed, or that it was refused before anything changed, or failed |

`changed` names the setup's items as `--server-setup` shows them (for
example `socket buffers`, `daemon.json's logs`, `Docker's restart`).

A reader shows the words of a kind it does not know, from a rotated file
of another version.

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
- A line the log does not take never fails what devopsy does: it is
  counted, and `--server-info` and `--server-setup` warn with `W0016`
  ([Codes](codes.md#w0016)) until a line goes through: `--server-setup`
  then applies, if only to write its own line, which ends the warning
  once the log takes it. On a server
  `--server-setup` never set up, nothing is written or counted.
- Lines are removed by their age only; devopsy has no command that
  removes or edits them.
