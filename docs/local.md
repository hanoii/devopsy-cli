# Working without a target

A project is a `.devopsy/` directory beside its code. Every devopsy
command finds it from the directory you run it in, or the nearest parent
that has one, and runs it only when it is yours or root's (root runs
one of the user that called `sudo` too): a `.devopsy/` another user put
in a parent directory refuses, naming its owner, rather than running
its `.env` as you. `DEVOPSY_SAFE_PROJECTS`, read from your environment
only (never a `.env`), names projects to run whoever owns them, their
directories `:`-separated, each with what is below it, for example
a checkout another user made that you trust. Git has its own list,
`safe.directory`: a release from a checkout that git refuses for
dubious ownership fails until the checkout is in that list too.

```
my-project/.devopsy/
├── compose.yaml            # required
├── compose.override.yaml   # optional, usually not committed
├── .env                    # optional, not committed
├── config.yaml             # for servers: devopsy --init
└── commands/               # optional: executable project commands
```

```sh
devopsy up -d          # docker compose -f .devopsy/compose.yaml [-f ...override.yaml] up -d
devopsy deploy         # .devopsy/commands/deploy
devopsy --release      # a release in place: defaults:' prepare, images, run
devopsy --destroy      # containers, volumes, built images and mnt's data, after asking
devopsy                # help: devopsy's own, the project's commands, the rest
devopsy --env          # the variables devopsy loads and computes, secrets masked (--show)
devopsy --shell [<service>] [-- <command>...]   # a shell, or a command, in a container
devopsy -- <args>      # docker compose <args>, even if a project command has that name
devopsy -v deploy      # what devopsy found and runs (-vv: more)
```

## Words

A word after `devopsy` is a project command when `.devopsy/commands/`
has it, else a compose command (devopsy asks compose which ones exist),
else an error.

Arguments that start with a flag go to compose unchecked (`devopsy
--profile x up`). A flag on its own is different. Compose has none that
stand alone, so a lone flag devopsy does not know is an error, with
the nearest of its own flags as a hint (`devopsy --ssh-host`: did you
mean `--shell-host`?). This holds without a target and with one.

## Project commands

Any executable in `.devopsy/commands/` is a project command. It runs with
the project's `.env` loaded, `DEVOPSY_PROJECT_DIR` (the `.devopsy/` path)
and `DEVOPSY_COMMAND_NAME` set. A `## Description:` line near the top
shows in help, and two more lines say where it runs:

- `## Run: local` runs it only on the operator's machine (for example a
  build that pushes an image); on a server it fails. `## Run: target` runs
  it only on the server, through `devopsy @<target>` (for example a
  deploy); outside a release it fails. Without the line it runs where it
  is called: without a target, in place, or on the target when one is
  given.
- `## Needs: target` or `## Needs: server`, with `## Run: local`, makes a
  local command that takes an address: `devopsy @prod <command>`, or
  `devopsy @vm1 <command>` for a server (any target gives its server).
  The command gets the address as typed in `DEVOPSY_COMMAND_TARGET`, to
  call devopsy with, and nothing else of the target's. As a release's
  `local:` step it gets the release's address.

```sh
#!/bin/sh
## Description: Copy a target's database into the local environment
## Run: local
## Needs: target
devopsy @"$DEVOPSY_COMMAND_TARGET" drush sql-dump > .devopsy/mnt/dump.sql
devopsy drush sql-cli < .devopsy/mnt/dump.sql
```

A command can print messages the way devopsy does ([Output](#output)),
with `devopsy --say info|warning|error <message> [<detail>...]`. After
the details, each `--fix` or `--hint` takes a text, which can be empty,
and the commands to copy:

```sh
devopsy --say error "shop.example.com is blocked" \
  --fix "" "devopsy domains unblock shop.example.com"
```

Write a `devopsy` command there without an address. When your command
runs on a target (`devopsy @prod domains`), devopsy adds the address as
typed:

```
devopsy: error: shop.example.com is blocked
devopsy: | to fix it:
devopsy: | $ devopsy @prod domains unblock shop.example.com
```

When it runs in a release over plain `ssh`, devopsy adds the release's
own address. A command to copy stays as written when it already has an
address, takes none (`devopsy --version`, a `## Run: local` command
without `## Needs:`) or does not start with `devopsy `, and when your
command runs without a target. In a `## Needs:` command, which runs on
the operator's machine, devopsy adds none: write the address yourself
(`devopsy @$DEVOPSY_COMMAND_TARGET domains unblock shop.example.com`).
devopsy never changes the message, the details or the texts.

Help shows where each command runs, as it shows a flag's scope (`(Run:
local)` after a local command that takes an address), and completion
offers each command only where it runs. A release refuses, before
anything changes, a step whose command runs in the wrong place (`local:`
steps run on the operator's machine, the rest on the server). devopsy detects a release on
a server by its `devopsy-target.env`, so a `target` command does not run
in a plain directory on a server either.

A command can wrap the compose command of the same name: a `commands/up`
that calls `devopsy up` reaches compose, not itself.

## Variables

devopsy reads `.env` with compose's own parser, and your environment wins
over it, as in compose. It adds, for the compose files and commands:

- `COMPOSE_PROJECT_NAME`, always (Project name, below);
- `DEVOPSY_PROJECT_DIR`;
- `DEVOPSY_UID` and `DEVOPSY_PROJECT_UID`, the uids a server would give
  ([Variables on a server](config.md#variables-on-a-server)), here a hash
  of the local project name and of `config.yaml`'s `project:`. Yours win
  (`DEVOPSY_UID=$(id -u)` in `.devopsy/.env`): on Linux for a bind mount
  you edit that a container writes, or for rootless Docker or Podman,
  which run no uid above 65535;
- whatever the project's [env capability](capabilities.md#env) computes,
  which is how projects derive values like their hosts.

A checkout is trusted as a Makefile is: its `.env` and its env
capability take effect in every command but the bare help and shell
completion, which run nothing of it. Completion asks compose with
your environment and devopsy's own values alone, never the `.env`'s.

To run plain compose with the same values, write them to a file (compose
reads `--env-file` more than once, so a pipe does not work):

```sh
devopsy --env --show > /tmp/env && docker compose -f .devopsy/compose.yaml --env-file /tmp/env config
```

## Project name

devopsy always sets `COMPOSE_PROJECT_NAME`. Without a target it is the config's
`project:`, else compose's top-level `name:`, else the name of the
directory holding `.devopsy/`, normalized; your own `COMPOSE_PROJECT_NAME`
wins over all three. On a server it is always the environment's compose
name ([Where an environment lives](config.md#where-an-environment-lives)),
regardless of `name:` or your environment, since nothing of your local
environment goes to a server.

## A release in place

`devopsy --release` without a target runs a release in the local project
the way a server runs one:

1. the release steps under `defaults:` in `config.yaml` (an error without
   them);
2. `prepare`;
3. the variables check;
4. the images, always as in build mode: services with a `build:` are built
   with `--pull`, the others pulled (a local image-mode project has no tag
   of its own in a registry);
5. `run`.

There is no upload and no switch, and a failure stops the release with
nothing to go back to. There are no `before` or `after` steps either,
since those are the operator's side of a deploy (pushing an image,
announcing it). A step whose command runs only on a target (`## Run:
target`) refuses before anything runs. Since step 4 gets the images, a
project's `deploy` only starts what is there, here as on a server.

## Starting over

`devopsy --destroy` without a target starts the local project over, as a
server's `--destroy` does. It asks for the project's name first (`--yes`
skips it), then runs the `destroy:` step under `defaults:` if there is
one, takes the containers, volumes and built images down, and empties
`.devopsy/mnt`. The checkout stays.

## Shells

`--shell` opens bash (or sh) in a container: of the service named, else
the one labeled `devopsy.shell=true`, else the only one running. It runs
as the user in `devopsy.shell.user` when that label is set (for images
whose entrypoint drops from root). Options go to `docker compose exec`,
and `--user root` wins over the label. After `--`, a command runs
instead of the shell. A project that needs more implements the
[shell capability](capabilities.md#shell).

## Forwards

`devopsy @<target> --forward [<local port>:]<service>:<port>` listens on
this machine's 127.0.0.1 and carries each connection to 127.0.0.1:<port>
inside the service's first container, the one `--shell` opens, over the
target's SSH session (`devopsy @prod --forward 9000:traefik:8080`). The
local port defaults to the service's; 0 takes any free one. It reaches
what the container reaches on 127.0.0.1, a port bound only there
included; a service listening on `::1` alone is not reached.

It needs no `ssh -L` and no tool in the service's image, so it works
with a restricted key and for a project user: on the server, devopsy
itself runs in a container that shares the service's network, as the
environment's user, read-only. It runs until Ctrl-C, and ends with a
message when the SSH session is lost or the service's container stops or
restarts; run it again then. Targets only, since a local project's
ports are on this machine already.

## Context hashes

`--context-hash [<service>]` prints a hash of what the service's image is
built from at `HEAD`, to reuse an image across commits that do not
change it (`tag=ctx-$(devopsy --context-hash app)`). It covers:

- the build context as git tracks it, minus what Docker's dockerignore
  leaves out;
- the Dockerfile and the `build:` section;
- each base image (a `FROM` that is not a stage or `scratch`, its global
  `ARG`s expanded), by the digest its registry gives now (`docker buildx
  imagetools inspect`, nothing pulled; a base pinned by digest needs no
  request).

A patched base makes a new hash; build it with `--pull`, or Docker's
cache keeps the old base. A registry that does not answer fails
the command, so the caller builds. Downloads during the build are not
covered. devopsy builds nothing itself.

## Output

What a command produces goes to stdout: compose's output, `--env`,
`--vars`, lists, `--export`'s data. Everything devopsy says goes to
stderr, each line starting with `devopsy:`, which sets it apart from what
compose, Docker and your commands print around it, without a target and
from a server:

```
devopsy: releasing to vm1:prod (vm1:shop/prod): 5 files, 6.4 kB, image
devopsy: warning: uncommitted changes outside .devopsy/ are not released in image mode
devopsy: error: the parent @vm1:prod has no current release
devopsy: | a sync copies from a released parent
devopsy: | to fix it:
devopsy: | $ devopsy @vm1:prod --release
devopsy: debug: ssh -T vm1
```

After the prefix comes the level: none for what devopsy does, `warning:`
when it goes on but something needs attention, `error:` when the command
fails, `debug:` (`-v`) and `trace:` (`-vv`) for what it runs. Details
follow on `| ` lines, then commands to copy after `$ `: the fixes under
`to fix it:`, numbered when there are several ways out, then hints,
worth knowing.

A word in braces in a command to copy is a placeholder for a value
devopsy cannot know (for example `{server}` when devopsy was not given
the server's address). The line above the command says what goes in its
place:

```
devopsy: | to restart Docker sooner, with the server's address in place of {server}:
devopsy: | $ devopsy @{server}: --server-setup
```

Replace the placeholder, braces included, before you run the command;
devopsy refuses an address that still holds one. In a usage line, a
word in angle brackets (`<name>`) stands for a word you type in its
place.

When devopsy goes on past an error another devopsy said
(a server's door refusing a question devopsy can do without), it shows
that error as a warning, its words kept.

Questions start with `devopsy:` too, and are asked only at a terminal.
Without one, a command that would ask fails and says to add `--yes`.

At a terminal, in a session devopsy drives (a release, a sync, a
rollback, `--log`, `--snapshots`, `--server-setup` and the other flags
that run on a server), every row that comes through a server's session
starts with its mark, `@vm1: ` (the alias you typed, else the server's
host), so a row with no mark is your own devopsy's. A mark says which
session a row came through, not that the server's devopsy wrote it: your
own `ssh`'s rows for that session are marked too
(`Connection timed out`, `server vm1 not responding`). A command to copy
from a marked row is as trusted as everything that prints on that
server.

A line the server's devopsy says shows under a second mark instead,
`devopsy@vm1: ` in place of its own `devopsy: `
(`devopsy@vm1: error: the run step failed`), and a row of it too wide
goes on under `devopsy@vm1+ `. The session proves it. Every session
makes a random token on the server, except one that runs a command on
your terminal, and devopsy hands it to its own processes there and to
the project's commands it runs (below). A line counts as devopsy's only
when it carries that token. A build, a step or a container that prints
devopsy's words shows under the first mark like the rest of the
server's output, without devopsy's colors. The proof does not cover a
server someone else controls, nor code that runs on the server as the
session's user outside a container: such code can read the token.

A project's command the server's devopsy runs in a session (a release
step) gets the token at an open file, never in its environment, and the
devopsy it calls reads it there: `devopsy up -d --wait` in a run step
shows its lines under the second mark. Every process the command starts
inherits that open file until it closes it. A wrapper in the command
that closes open files (`sudo`, some supervisors) leaves the lines of
the devopsy it runs under the first mark. When the server can make no
such file (a memory file on Linux, else a temp file), devopsy runs the
command without the token and says so in a warning, and the lines of
the devopsy it calls show under the first mark.

The server's colors show only with yours on, and end with each
of its rows; every other control character shows escaped (`\x1b`), and
so does every byte from 0x80 up when your locale is not UTF-8. Nothing a
server writes moves the cursor: a progress line redrawn on its row stays
on it, a row too wide is broken and marked again, and a row the server
finishes only after a pause, or after your own devopsy spoke, goes on as
a new marked row. In a sync, the child's rows read `@vm1: @vm2:dev: ` on
every row: the parent's server, then the child's address, its login
dropped. Across servers, a line the child's devopsy says reads
`devopsy@vm1: devopsy@vm2:dev: `: the child's session proves it to the
parent's devopsy, as your session proves the parent's lines to you.

The marks do not cover:

- a project or compose command typed at a target from a terminal (`ps`,
  `logs`, `config` and `exec` alike), which runs with `-t` on the
  terminal as its own;
- pipes and files, which get the bytes as they came, with no second
  mark and no token, colored only when color is forced;
- CI logs;
- rows a terminal wraps again after its window is narrowed;
- a row the terminal's echo of your Enter splits while the server is
  writing it.

A devopsy killed or stopped (Ctrl-Z) while it writes a server's rows can
leave the terminal without line wrapping; `printf '\033[?7h'` turns it
back on.

When nothing comes from a release's, a rollback's, a restore's, a
reload's, a snapshot's or a sync's sessions for a minute (a step waiting
on a health check, a long copy, a lock wait), your own devopsy says so on
a row of its own, unmarked, naming each session open as typed:
`devopsy: nothing came from @prod for 1m00s`, or in a sync
`nothing came from @dev or @vm1:prod for 1m00s`. It comes again at 2, 4
and 8 minutes of the same silence, then every 8 minutes, and the next
byte from the server starts the count over. It shows at a terminal and
in CI, never in `--log`. A connection that died ends on its own within
about a minute, so the line means the session is still connected and the
server has said nothing: it is no reason to interrupt.

## Exit codes

| Code | Means |
|------|-------|
| 0 | done |
| 1 | the command failed (`error:` says why) |
| 2 | a usage error: a word a flag does not take or lacks, a flag or a word devopsy does not know, an address that is no address, inside a project a server where an environment is needed, an address missing; nothing ran |
| 3 | a report found something that needs attention: `--status`, `--server-info`, and `--gc` with something left to remove |
| 75 | a wait for a lock or another process gave up; nothing changed, run it again |
| 130 | interrupted (Ctrl-C, a TERM or a closed terminal), here or on a server |
| 254 | a step exited 255 (a release's, a reload's, a sync's run step, a snapshot restore's), which is ssh's own code |

These are devopsy's own. A command devopsy runs exits with its own code,
whatever it is, and it can be any of these: compose or a project command
run in devopsy's place (`devopsy up` exits as `docker compose up` does,
Ctrl-C included), a command on a server, a release's step that failed.
So a 2 from `devopsy run app ...` may be the app's. The exception is a
step on a server that exits 75 or 78: devopsy exits 1, with the step's
code in the error, since a 75 from devopsy says nothing changed and 78
is a code devopsy uses within itself. 255 is ssh's: the
connection failed or was lost. 126 and 127 are the shells' codes for a
command that could not run or was not found, and a 2 can be a server
shell's own (a failed `cd` or redirection in a step), which passes
through as a step's code does.

## Secrets

Secrets are opt in. `secrets:` in `config.yaml` names the variables whose
values are secret (`[DB_PASSWORD, DATABASE_URL, "*_TOKEN"]`, `*` matching
any characters), wherever they are set: `.env`, `shared/.env` on a server,
the caller's environment. Name every secret the project uses, including
the ones it generates. Nothing else is masked, and nothing is guessed
from names.

- `--env`, `--vars` and `--debug env` print those values as `***`;
  `--show` prints them. On a server the release's `config.yaml` decides,
  and `--vars` also takes your checkout's, which may be newer.
- devopsy's own messages (what it runs, at `-v` and `-vv`) mask those
  values wherever they appear, when 8 characters or longer. Only the
  messages are masked, and what commands print is left as it is. Masking
  is a safety net: pass secrets through the environment, not as arguments
  (`devopsy exec -T db sh -c 'MYSQL_PWD="$MARIADB_ROOT_PASSWORD"
  mariadb'`).
- A variable named like a secret (`PASSWORD`, `TOKEN`, `KEY`, `SALT`,
  `AUTH`...) and not listed stops `--release` (for the compose files'
  variables and the target's `env:`) and `--vars set`: devopsy asks
  first, and fails without a terminal or with `--yes`. List it in
  `secrets:`, or in `public:` when it is not a secret (`public:
  [SORT_KEY]`). These names only trigger the question; masking comes
  from `secrets:` alone.

## Verbose output and debugging

`-v` (or `DEVOPSY_VERBOSE=1`) also prints the files loaded, what devopsy
runs (`running 'docker compose ...'`) and, for targets, each SSH session.
`-vv` (`DEVOPSY_VERBOSE=2`) also prints the script each session runs.
Both carry over to nested devopsy and to devopsy on the server. A script
in a command's arguments (`devopsy run --rm tool sh -c '<several
lines>'`) shows as `<script: 12 lines>` in what devopsy says it runs, and
whole at `-vv`.

```sh
devopsy --debug                       # versions, the project, environments, aliases, labels
devopsy --debug environments [<name or target>] [--yaml]   # computed, with each value's origin
devopsy --debug schema [--user]       # every config key, commented
devopsy --debug env [--show] [<VAR>...]  # each variable: what sets it, what that overrides
devopsy --debug labels | imports | capabilities
devopsy @vm1:prod --debug             # the same, as the server sees it
devopsy @vm1:prod --debug env         # the release's variables, traced there
```

`--debug env` traces the variables `--env` shows, or the ones named: the
definition in use first, then every one it overrides, with its value, in
order of precedence. It names each source: the caller's environment,
each `.env` file (on a server with what it links to, like `shared/.env`),
`devopsy-target.env` (for a variable from the config, with the key that
set it) and what the release imported into it, what devopsy sets itself,
and what the env capability computed. Secrets are masked as
above unless `--show`. For a target, the caller's environment is the
server's SSH session plus the target's `COMPOSE_PROJECT_NAME`, which
devopsy sends.

## Colors

Help, `--debug`, devopsy's messages and the lines a server sends are in
color on a terminal, unless `NO_COLOR=1`. `FORCE_COLOR=1` forces
devopsy's colors through a pipe or in CI (`0` and `false` do not), and
`NO_COLOR` wins over it. Compose colors its own output only at a
terminal: devopsy never forces it.

Releases and syncs run their SSH sessions without a terminal, their
steps, builds and run step too: a build's progress shows plain, line by
line, colored on your side by how each line starts, and image pulls are
quiet. With `NO_COLOR` set, the server's side gets it too. Logs are
saved without the colors.

Variables named `DEVOPSY_INTERNAL_*` pass these settings from one devopsy
to another. Never set or read them, since any release may change them.
