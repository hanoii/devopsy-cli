# Codes

A message devopsy says for a server's admin carries a code, so a project
user who sees it on a release, a `docker` command or its `--server-info`
can pass it on, and
the admin finds the same code in `--server-info` and in their own
commands. A project user's line
reads:

```
devopsy: warning: W0001: the server's firewall is not loaded as devopsy loads it
devopsy: | report W0001 to the server's admin
```

For each message with a code that the deploy user's devopsy says, the
server's [activity log](activity.md) keeps only the code, in an
`admin-code` note. A code the door says is an `admin-code` note too,
written once an hour
([Behind the door](activity.md#behind-the-door)).

| Code | Says | What the admin does |
|------|------|---------------------|
| W0001 | the server's firewall is not loaded as devopsy loads it | Run `devopsy @devopsy@<server>: --server-setup`, which loads devopsy's firewall again; `--server-info` says what differs. |
| W0002 | the project users' directory is not on a mount with nosuid and nodev | Run `devopsy @devopsy@<server>: --project-users setup`, which mounts it again; `--server-info` says why. |
| W0003 | the server's devopsy is older than the operator's | Run `devopsy @devopsy@<server>: --upgrade`. |
| W0004 | the server needs a reboot | Reboot it at a quiet time (`devopsy @<server> --reboot`): its containers come back with Docker. `--server-info` names the packages that asked for it. |
| W0005 | the server's clock is not synchronized | Turn its time service on (`timedatectl set-ntp true`, as root), or name a time server its network answers; `--server-info` says which. |
| W0006 | Kexec HandOver keeps memory as CMA, which only movable pages may use | Put `kho=off` on the kernel's command line and reboot; `devopsy --server-setup-howto kexec-handover` prints the steps. |
| W0007 | the snapshot root is on the release root's filesystem | Mount the volume meant for snapshots on the snapshot root, which `--server-info` names. |
| W0008 | the server lacks a tool devopsy uses | Install it with the system's packages; `--server-info` names it, with the topic whose steps install it. |
| W0009 | this login is not the server's deploy user | Run the command again as the deploy user the error names; the error offers it with that address (for example `devopsy @devopsy@<server>: --upgrade`); `devopsy --server-setup-howto deploy-user` prints the steps to make another user the deploy user. |
| W0010 | the server's record of its deploy user cannot be read | Open root's shell (`devopsy @<server>: --shell-host --root`) and write the deploy user's name in `/etc/devopsy/deploy-user`, on a line by itself (owner root, mode 644). |
| W0011 | the server's check of the project's labels failed | Read the lines above it, the check's own; `<space>/refused.log` says what failed. Fix the program `door: vets:` names, or what it says it lacks. |
| W0012 | the server's check of the project's labels did not end in time | Find what the program `door: vets:` names waits on (`<space>/refused.log` names it), and fix it: it runs for two minutes at most. |
| W0013 | a project's label is one the server neither checks nor lets through | Read the label in the line above it, or in `<space>/refused.log`. Either give it a vet (`door: vets:`, for a service's label: a vet's label on an image is refused), or, when nothing on the server acts on it, list it under `door: labels:`, as the key or as its namespace with a trailing `*`, or have the project remove the label. |
| W0014 | the server's settings for project users cannot be read, so every project user is refused | Run `devopsy @devopsy@<server>: --project-users`, which says what does not read: fix the deploy user's `~/.config/devopsy/config.yaml` (`door:`, `releases:`) or its `door/users/` entries, give `door:` its `space:` (`--project-users setup`), in the deploy user's `~/.docker/config.json` take the login out of the proxy's address or fix what the line says does not read, mount or make the release root again, or, for a project's id that does not read, remove that file and add the user again. |
| W0015 | the server could not update its records of project users | Look in `<space>/refused.log` for what failed (a disk full, a file's owner or mode changed) under the deploy user's `~/.config/devopsy/door/`, and fix it there. |
| W0016 | an activity file on the server does not take devopsy's lines | Run `devopsy @<server> --server-setup`. It puts back the log's directory and file and the projects' directory, with their owners and modes, unless their path is refused, which it says. It then writes a line of its own, and the warning ends once the log takes that line. If it warns again, the log did not take that line either: where the log was put back, free the disk that holds `/var/lib/devopsy`; otherwise fix what kept the log from being put back, said above the warning. The warning for a project's file ends with the next line that file takes, at the project's next request after the cause is fixed. |
| W0017 | what the server's last shutdown stopped was not started again | Run `devopsy @devopsy@<server>: --server-setup`, which starts `devopsy-boot.service` again (`--upgrade` starts it too). The unit starts the containers listed in `shutdown-stopped`, beside the deploy user's `server.yaml`, keeps in that file only the containers it could not start (for example because compose and Docker both refused one), and removes the file when none are left. It also ends the shutdown's hold on new changes: while the file `/var/lib/devopsy/shutdown/closed` exists, no release or other change begins on the server, and while `closed.<user>` beside it exists, none of that project user's begins. To see why the containers were not started before, run `journalctl -u devopsy-boot.service` as root. For a container meant to stay down, remove the container or `shutdown-stopped`: either clears the code once the shutdown's hold on new changes has ended. |
| W0019 | nothing listens at /dev/log, so the activity log is not copied to syslog | Start the server's syslog daemon: under systemd, `systemctl start systemd-journald-dev-log.socket` as root. To stop the copy instead, set `activity: syslog: false` in the deploy user's `~/.config/devopsy/config.yaml`. |

## W0001

`--server-info` and `--server-setup` say `W0001` for any of these, each
named on a line of its own:

- the firewall's chains are not as devopsy loads them (a reload of the
  server's own firewall, an `iptables -F`), read as root;
- its last load failed, so no load is marked in `/run`, or the mark says
  the other kind's (the containers' chain alone where the door's is
  wanted);
- one of its files is missing, differs from devopsy's, or is of another
  mode;
- its unit's boot link is gone, so no boot loads it;
- a timer an older install put is still there.

A release sees two of them: chains not as devopsy loads them, read as root
by the kind its mark says, and a last load that failed. A mark of the
other kind, the files, the boot link and the timer are for `--server-info`
and `--server-setup`, which judge the setup against what is wanted. A
release reads the chains only through this host's Docker, never another
host's (`DOCKER_HOST`, a context).

## W0002

The project users' directory (`door: space:` in the deploy user's
config) is where devopsy keeps their data. On a mount without `nosuid`
and `nodev`, a container's setuid file or a crafted archive there could
cross projects or reach root, so the door refuses every request of
every project user until it is mounted with both again. A project user
sees it as an error on any `docker` command; `--server-info` and
`--project-users add` say it with why: the directory missing, or its
mount gone (a boot where it failed) or without the two options.

## W0009

`--server-setup` records the user it runs as in `/etc/devopsy/deploy-user`,
a file root owns, and from then on devopsy refuses any login other than
that user, root or a project user, before it reads or changes anything,
`--shell-host` included (`--shell-host --root` and
`--match-server-version` aside). Whoever sees it is another member of the
`docker` group, often an admin logged in under their own account. Two
such users would each have a release root, uid claims and a setup of their
own on one Docker, sharing its compose names: a release of one target from
the second would take over the first one's containers and volumes. A server
set up before the record gets it at its next `--server-setup` or
`--upgrade`; until then nothing is refused.

## W0010

The record of the deploy user is there but cannot be read, or names no one
user: no line, several, a name no login could have, or a user the server
does not have. devopsy does not guess who
it names, so it refuses every login but root and project users, the deploy
user's and `--shell-host`'s too, until root corrects the file from root's own
shell, `--shell-host --root`.

## W0011 and W0012

The door runs the programs `door: vets:` names on every file that
starts containers and carries their labels ([Project
users](project-users.md#shared-networks-roles-and-vets)). A project user
sees `W0011` when one could not judge its file: it did not start (not
there, not executable), it exited 2, refusing for a reason of the
server's own after saying it, it exited with another status than 0, 1,
2 or 3, or it printed on stdout a line that is no `bump`, `problems` or
`again` line, more than 64 KiB, or a line cut short. It sees `W0012` when one
did not end within two minutes and was killed, with all it started.
Either refuses the start; `<space>/refused.log` keeps the program's
words and why.

## W0013

At a start, the door accepts a project user's label only if it is under
`devopsy.`, matches a vet (`door: vets:`), is listed in `door: labels:`,
or is image metadata. An image's own labels pass only as image metadata,
if `door: labels:` lists them, or as compose's own ([Project
users](project-users.md#shared-networks-roles-and-vets) lists image
metadata). Any other label
refuses the start, the label named on the line above the code, since a
tool on the server could act on it: Traefik routes by its labels, and
others run commands by theirs. A server with project users sets a vet
for Traefik's `traefik.*`.

## W0014

The door reads, at every request, what it needs of the server before it
answers any project user, and answers none while one of these does not
read:

- its settings, `door:` in the deploy user's config (a key it does not
  know, a vet with no label or no command, a label of `door: vets:` or
  `door: labels:` written as [Project
  users](project-users.md#shared-networks-roles-and-vets) refuses, or one
  that overlaps another) and each project user's
  entry in `door/users/` (a key it does not know, a name not its
  project's);
- a `door:` with project users and no `space:`, which
  `--project-users setup` writes;
- the server's proxy, `proxies` in the deploy user's
  `~/.docker/config.json` (a login in an address of `proxies.default`, a
  file that is not JSON or cannot be opened, a value of another type
  than Docker reads);
- the release settings, `releases:` in the same config;
- the release root, which holds the server's projects (a disk not
  mounted, a directory gone);
- a project's id in `door/ids/`, which no longer holds one.

A project user sees the code alone, the config being the deploy user's;
the deploy user's own `--project-users`, whose listing then fails,
`--server-info` and a release's first step say what does not read.

While `door:` does not read, the deploy user's sessions on an
environment refuse with `W0014`, since they cannot tell its names from a
project user's, and `--shell-host` on one opens with it as a warning.
Its sessions on the server alone (`--shell-host`, `--server-info`,
`--project-users`) run, and so does whatever it runs in a shell there.

## W0015

At a request's start, the door writes the list of the live project
users, the record of each project's starts and the record of the
request's own process, which is how removing the project user ends
that process. When a write fails for a reason other than a wait (a
disk full, a file's owner or mode changed under the deploy user's
`~/.config/devopsy/door/`), the door refuses the request with `W0015`
and writes the error in `<space>/refused.log`. When only the process's
record fails, the door refuses for now only a request that starts
something or gives access: a stop or a read goes on.

## W0016

A line was not written to the server's activity log
(`/var/lib/devopsy/activity.log`), where devopsy appends a line for
each operation, or to a project's file under
`/var/lib/devopsy/projects/`, where the door appends a line for each
project user's request.

The log or a project's file stops taking lines when it is gone from its
directory, when its owner or mode changed, or when the disk is full.

A line not taken fails no operation, with one exception: the door
refuses a project user's request that starts something or gives access,
saying `W0016`, until the project's file takes lines again
([Behind the door](activity.md#behind-the-door)).

devopsy counts the lines the log did not take in `activity-unwritten`,
beside the deploy user's `server.yaml`, and the lines a project's file
did not take in `activity-unwritten-<project id>`, in the same
directory. A refused request counts two lines there, its own and its
refusal's. `--server-info` warns while a count is there, naming the
project and its file for a project's count, and a count is removed once the file it
counts for takes a line. What ends the warning is in
[The file](activity.md#the-file).

## W0019

devopsy copies each line of the activity log and of the projects' files
to syslog through the socket at `/dev/log`
([The syslog copy](activity.md#the-syslog-copy)). `--server-info` and
`--server-setup` say `W0019` when a socket is there and nothing listens
on it. Each copy is then dropped, and the log itself keeps taking lines.

Under systemd, the unit `systemd-journald-dev-log.socket` listens at
`/dev/log`: stopping `systemd-journald.service` alone leaves the socket
listening, and stopping the socket unit leaves `/dev/log` with nothing
listening. A socket another syslog daemon left behind is the same case.

No socket at `/dev/log`, or one that takes no datagrams, is no warning:
the server has no syslog to copy to, and `--server-info` says so as
info.
