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

The server's [activity log](activity.md) keeps only the code of each
coded message the deploy user's devopsy says: on the line of the
operation that said it, else in an `admin-code` note. The door's codes
are `admin-code` notes too, counted by the hour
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
| W0014 | the server's settings for project users cannot be read, so every project user is refused | Run `devopsy @devopsy@<server>: --project-users`, which says what does not read: fix the deploy user's `~/.config/devopsy/config.yaml` (`door:`, `releases:`) or its `door/users/` entries, give `door:` its `space:` (`--project-users setup`), mount or make the release root again, or, for a project's id that does not read, remove that file and add the user again. |
| W0015 | the server could not update its records of project users | Look in `<space>/refused.log` for what failed (a disk full, a file's owner or mode changed) under the deploy user's `~/.config/devopsy/door/`, and fix it there. |
| W0016 | the server's activity log does not take devopsy's lines | Run `devopsy @<server> --server-setup`, which puts back the log's directory and file, their owners and modes (unless their path is refused, which it says), and writes its own line, which ends the warning once the log takes it; it warns again when the log does not take that line either: where the log was put back, free the disk that holds `/var/lib/devopsy`; else fix what kept it from being put back, said above it. |
| W0017 | what the server's last shutdown stopped was not started again | Run `devopsy @devopsy@<server>: --server-setup`, which starts `devopsy-boot.service` again (`--upgrade` starts it too). The unit starts the containers listed in `shutdown-stopped`, beside the deploy user's `server.yaml`, keeps in that file only the containers it could not start (for example because compose and Docker both refused one), and removes the file when none are left. It also ends the shutdown's hold on new changes: while the file `/var/lib/devopsy/shutdown/closed` exists, no release or other change begins on the server, and while `closed.<user>` beside it exists, none of that project user's begins. To see why the containers were not started before, run `journalctl -u devopsy-boot.service` as root. For a container meant to stay down, remove the container or `shutdown-stopped`: either clears the code once the shutdown's hold on new changes has ended. |
| W0018 | a file of the server's activity log cannot be read | Run `devopsy @<server> --server-setup`, which adds the deploy user to `adm`, the group that reads the log's rotated files, and puts back the log's directory and file, their owners and modes (unless their path is refused, which the setup says). Then run `devopsy @<server>: --activity` with the project user's `--since`: it names each rotated file it cannot read. A session of the deploy user's opened before the setup is not in `adm` until its next login, so a file named from such a session is not proven damaged. A file still named after that login is damaged, so move it out of `/var/lib/devopsy/`, unless its owner or mode was changed by hand, which the next rotation puts back. |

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

devopsy appends a line to the server's activity log
(`/var/lib/devopsy/activity.log`) for each operation. A line the log
does not take fails no operation, except a project user's request that
starts something or gives access: the door refuses that request for
now, saying `W0016` ([Behind the door](activity.md#behind-the-door)).
devopsy counts the lines the log does not take in `activity-unwritten`
beside the deploy user's `server.yaml`, and removes the count once a
line goes through: `--server-info` warns while the count is there. It
also warns for each project user whose last line the log did not take,
naming the user, until the door writes a line for that user again, or
until the deploy user's next command that writes the door's counts (a
sweep of the log, `--gc`) finds that the log and that user's state take
writes again.

The log stops taking lines when its file is gone from its directory,
the file's owner or mode changed, or the disk is full. The door also
refuses a project user's request that starts something or gives access
when it cannot write the project's state under `door/activity` beside
the deploy user's `server.yaml`, so the disk that holds `server.yaml`
needs room too. `--server-info` warns while `door/activity` takes no
file, or, where `door/activity` was never made, while the door's own
directory takes none. The warning's fix names a disk to free only when
that disk is full; otherwise it says to find and undo what keeps the
log or `door/activity` from taking writes (for example an immutable
attribute, an owner or a mode).

## W0018

A project user's `--activity` reads the server's activity log through
the door, as the deploy user. The door says `W0018` when it cannot read
a rotated file of the log within `--since` (the deploy user is not in
`adm`, or the file is a damaged `.gz`), or cannot list the log's
directory. It then shows only the lines newer than those it could not
read
([A project user's `--activity`](activity.md#a-project-users---activity)).
