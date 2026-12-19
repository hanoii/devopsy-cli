package main

import "github.com/hanoii/devopsy-cli/internal/testfile"

// syncFakeDocker logs every call, with its compose project, to
// $DOCKER_LOG, answers compose config and ps for a project whose app
// has data copied as volumes (devopsy.data=true) and db too, stopped own
// (devopsy.data.stop=own), app depending on db (FAKE_APP and FAKE_DB
// change them: mnt for volumes, stream for custom, keep for a copy of
// none, none for false, each with +<stop word>, - for no devopsy.data
// label, or none for no label at all;
// $DOCKER_LOG.<compose project> sets them for one side, past the clean
// environment), each container running until a stop (remembered, until
// a start or an up), exited with FAKE_DB_DOWN, restarting with
// FAKE_DB_RESTARTING, and copies what the rsync containers would: within one host,
// or from the daemon's mount (remembered) across hosts. The tar
// containers of --export and --import run tar here. FAKE_ORPHANS names
// services the project no longer has, whose containers are left exited:
// ps lists them, and start refuses them, as Compose does. FAKE_ONEOFF
// names services with a one-off container running (a hook's run --rm),
// which ps lists under the service, labeled, as Compose does.
// FAKE_APP_MOUNT2 is a second entry app mounts (/cache). FAKE_APP_OWNER
// is app's devopsy.mnt.owner, FAKE_DB_OWNER db's. devopsy-util is there
// and fresh unless FAKE_UTIL_* say otherwise (below).
var syncFakeDocker = `#!/bin/sh
` + dockerKept + killParent + testfile.Waits + `# The fake runs thousands of times a run, its calls several times a
# session, and every process costs (macOS's most): what it does on every
# call, or several times a call, is done by the shell's builtins alone,
# never by a grep or a sed.
# unfiled <all|pinned> <arg>...: the compose project and the arguments, as
# "${COMPOSE_PROJECT_NAME:-} $*" joins them, without each -f and its file
# (all) or only devopsy's own (images.ComposeFile, pinned).
unfiled() {
  uf_which=$1; shift
  uf_out=${COMPOSE_PROJECT_NAME:-} uf_f=
  for uf_a; do
    if [ -n "$uf_f" ]; then
      uf_f=
      case $uf_which:$uf_a in all:*|pinned:*/devopsy-compose.yaml) continue ;; esac
      uf_out="$uf_out -f"
    elif [ "$uf_a" = -f ]; then
      uf_f=1; continue
    fi
    uf_out="$uf_out $uf_a"
  done
  [ -z "$uf_f" ] || uf_out="$uf_out -f"
}
# listed <name> <file>: whether file has a line that is name, as grep -qx
# finds it.
listed() {
  [ -f "$2" ] || return 1
  while IFS= read -r ls_l || [ -n "$ls_l" ]; do [ "$ls_l" != "$1" ] || return 0; done <"$2"
  return 1
}
# devopsy's own compose file (images.ComposeFile) is left out of the log:
# the tests here match the project's compose commands. printf, not echo:
# dash's echo would turn a script's \036 into the byte, which the sweep
# finds (sweepProofs).
case "$*" in
  *devopsy-compose.yaml*) unfiled pinned "$@"; printf '%s\n' "$uf_out" ;;
  *) printf '%s\n' "${COMPOSE_PROJECT_NAME:-} $*" ;;
esac >> "$DOCKER_LOG"
# FAKE_CUT_COUNT: docker's calls counted in this file; the one FAKE_CUT_AT
# names fails (FAKE_CUT_HOW=fail) or kills outright the script of the session
# it runs under (kill, on Linux: /proc, as FAKE_KILL_RUN finds it).
if [ -n "${FAKE_CUT_COUNT:-}" ]; then
  echo "${COMPOSE_PROJECT_NAME:-} $*" >>"$FAKE_CUT_COUNT"
  if [ "$(wc -l <"$FAKE_CUT_COUNT" | tr -d ' ')" = "${FAKE_CUT_AT:-}" ]; then
    case ${FAKE_CUT_HOW:-} in
      fail) exit 1 ;;
      kill)
        p=$PPID; k=
        while [ "$p" -gt 1 ]; do
          [ "$(tr '\0' '\n' </proc/$p/cmdline | sed -n 3p | cut -c1-14)" != devopsy_needs= ] || k=$p
          p=$(cut -d' ' -f4 /proc/$p/stat)
        done
        [ -z "$k" ] || kill -KILL "$k"
        exit 137 ;;
    esac
  fi
fi
[ ! -f "$DOCKER_LOG.${COMPOSE_PROJECT_NAME:-}" ] || . "$DOCKER_LOG.${COMPOSE_PROJECT_NAME:-}"
# The project directory, the first -f's; --env-file, compose's .env in
# its place.
if [ "$1" = compose ]; then
  fa=
  for a; do
    case $fa in
      -f) [ -n "${dir:-}" ] || case $a in
            /*[!/]/*[!/]) case $a in *//*) dir=$(dirname "$a") ;; *) dir=${a%/*} ;; esac ;;
            *) dir=$(dirname "$a") ;;
          esac ;;
      --env-file) envf=$a ;;
    esac
    fa=$a
  done
fi
# FAKE_DOTENV: compose reads the .env beside the first compose file (its
# project directory), or --env-file's, for what the environment leaves
# unset, as compose does: plain KEY=value lines.
dotenv=${envf:-${dir:-}/.env}
if [ -n "${FAKE_DOTENV:-}" ] && [ -f "$dotenv" ]; then
  while IFS='=' read -r fk fv; do
    case $fk in ''|*[!A-Za-z0-9_]*) continue ;; esac
    eval "[ -n \"\${$fk+x}\" ] || export $fk=\"\$fv\""
  done <"$dotenv"
fi
# The compose calls made holding the release lock (fd 9, which the
# scripts open): what a devopsy killed outright leaves running holds it,
# so the next lock-taker waits for it.
if [ "$1" = compose ] && [ -e /dev/fd/9 ]; then
  unfiled all "$@"
  echo "$uf_out" >> "$DOCKER_LOG.locked"
fi
# $DOCKER_LOG.current.<compose project> sets them for the current
# release's code alone: a restore reads the restored release's too.
case ${dir:-} in */current/.devopsy) [ ! -f "$DOCKER_LOG.current.${COMPOSE_PROJECT_NAME:-}" ] || . "$DOCKER_LOG.current.${COMPOSE_PROJECT_NAME:-}" ;; esac
for a; do last2=${last:-}; last=$a; done
# FAKE_ABSENT names services without a container (a first release),
# until an up creates them and a down removes them again.
absent() {
  ! listed "$1" "$DOCKER_LOG.up.${COMPOSE_PROJECT_NAME:-}" || return 1
  ! listed "$1" "$DOCKER_LOG.down.${COMPOSE_PROJECT_NAME:-}" || return 0
  case " ${FAKE_ABSENT:-} " in *" $1 "*) return 0 ;; esac; return 1
}
# lab: <data>[+<stop>] as labels, - for no devopsy.data, none for no
# label at all. dl: a data word's: mnt (devopsy.data=true, its copy
# volumes), stream (true, custom), keep (true, none: no copy carries
# it), none (false); any other is devopsy.data's value as it is.
dl() {
  case $1 in
    mnt) echo '"devopsy.data":"true","devopsy.data.version":"any"' ;;
    stream) echo '"devopsy.data":"true","devopsy.data.version":"any","devopsy.data.copy":"custom"' ;;
    keep) echo '"devopsy.data":"true","devopsy.data.version":"any","devopsy.data.copy":"none"' ;;
    none) echo '"devopsy.data":"false"' ;;
    *) echo "\"devopsy.data\":\"$1\"" ;;
  esac
}
lab() {
  case $1 in
    none) echo '{}' ;;
    -+*) echo "{\"devopsy.data.stop\":\"${1#-+}\"}" ;;
    *+*) echo "{$(dl "${1%%+*}"),\"devopsy.data.stop\":\"${1#*+}\"}" ;;
    *) echo "{$(dl "$1")}" ;;
  esac
}
stopped="$DOCKER_LOG.stopped.${COMPOSE_PROJECT_NAME:-}"
# FAKE_WORKER: a third service, worker, depending on db, labeled so
# (none for no label); FAKE_WORKER_PROFILE puts it in that profile.
svcs="app db${FAKE_WORKER:+ worker}"
worker=
wprofile=
[ -z "${FAKE_WORKER_PROFILE:-}" ] || wprofile=$(printf ',"profiles":["%s"]' "$FAKE_WORKER_PROFILE")
[ -z "${FAKE_WORKER:-}" ] || worker=$(printf ',"worker":{"labels":%s%s,"depends_on":{"db":{"condition":"service_started"}}}' "$(lab "$FAKE_WORKER")" "$wprofile")
# st: a service's container state, none without one.
st() {
  if absent "$1"; then echo none
  elif listed "$1" "$stopped"; then echo exited
  elif [ "$1" = db ] && [ -n "${FAKE_DB_RESTARTING:-}" ]; then echo restarting
  elif [ "$1" = db ] && [ -n "${FAKE_DB_DOWN:-}" ]; then echo exited
  else echo running
  fi
}
# image_id prints the id of the image name $1 points to, failing for none: FAKE_NAMES, else
# the last a pull, a build, a tag or a removal remembered; an id an image has (FAKE_IMAGES, a
# name's) is its own. FAKE_GONE: space separated names no image is under, whatever happened.
image_id() {
  case " ${FAKE_GONE:-} " in *" $1 "*) return 1 ;; esac
  for n in ${FAKE_NAMES:-}; do [ "${n%%=*}" != "$1" ] || { echo "${n#*=}"; return 0; }; done
  case $1 in sha256:*)
    for i in ${FAKE_IMAGES:-} ${FAKE_NAMES:-}; do case $i in "$1="*|*"=$1") echo "$1"; return 0 ;; esac; done
    ! grep -q "=$1\$" "$DOCKER_LOG.built" 2>/dev/null || { echo "$1"; return 0; } ;;
  esac
  ii=
  [ ! -f "$DOCKER_LOG.built" ] || while IFS='=' read -r bn bi; do [ "$bn" != "$1" ] || ii=$bi; done <"$DOCKER_LOG.built"
  [ -n "$ii" ] && [ "$ii" != - ] && echo "$ii"
}
# services after a compose command (stop, start, up -d --wait).
after() { at=$1; shift; w=0; for a; do [ "$w" = 1 ] && echo "$a"; [ "$a" = "$at" ] && w=1; done; }
# FAKE_APP_OWNER: app's devopsy.mnt.owner.
applab=$(lab "${FAKE_APP:-mnt}")
dblab=$(lab "${FAKE_DB:-mnt+own}")
# FAKE_APP_VERSION: app's devopsy.data.version, in place of any.
[ -z "${FAKE_APP_VERSION:-}" ] || applab=$(printf '%s' "$applab" | sed "s/\"devopsy.data.version\":\"any\"/\"devopsy.data.version\":\"$FAKE_APP_VERSION\"/")
# FAKE_DB_VERSION: db's devopsy.data.version, in place of any.
[ -z "${FAKE_DB_VERSION:-}" ] || dblab=$(printf '%s' "$dblab" | sed "s/\"devopsy.data.version\":\"any\"/\"devopsy.data.version\":\"$FAKE_DB_VERSION\"/")
# FAKE_DB_OWNER: db's.
[ -z "${FAKE_DB_OWNER:-}" ] || dblab="${dblab%\}},\"devopsy.mnt.owner\":\"$FAKE_DB_OWNER\"}"
if [ -n "${FAKE_APP_OWNER:-}" ]; then
  case $applab in '{}') applab="{\"devopsy.mnt.owner\":\"$FAKE_APP_OWNER\"}" ;; *) applab="${applab%\}},\"devopsy.mnt.owner\":\"$FAKE_APP_OWNER\"}" ;; esac
fi
# FAKE_APP_EXCLUDE: app's devopsy.data.exclude.
if [ -n "${FAKE_APP_EXCLUDE:-}" ]; then
  case $applab in '{}') applab="{\"devopsy.data.exclude\":\"$FAKE_APP_EXCLUDE\"}" ;; *) applab="${applab%\}},\"devopsy.data.exclude\":\"$FAKE_APP_EXCLUDE\"}" ;; esac
fi
# FAKE_APP_REFLINK: app's devopsy.data.copy.reflink.
if [ -n "${FAKE_APP_REFLINK:-}" ]; then
  case $applab in '{}') applab="{\"devopsy.data.copy.reflink\":\"$FAKE_APP_REFLINK\"}" ;; *) applab="${applab%\}},\"devopsy.data.copy.reflink\":\"$FAKE_APP_REFLINK\"}" ;; esac
fi
app2=
[ -z "${FAKE_APP_MOUNT2:-}" ] || app2=$(printf ',{"type":"bind","source":"%s/mnt%s"}' "${dir:-}" "$FAKE_APP_MOUNT2")
# FAKE_DB_VOLUME: a named volume db mounts, by key, the environment's own
# (<project>_<key>); FAKE_APP_VOLUME one app mounts. Volumes are
# directories of $DOCKER_LOG.vol, by name.
dbvol= appvol= topvols=
# FAKE_DB_VOLUME_OPTS: that volume's driver_opts, as JSON (a share's password, say).
# FAKE_VOLUME_NOCOPY: every mount of a named volume with nocopy.
nocopy=
[ -z "${FAKE_VOLUME_NOCOPY:-}" ] || nocopy=',"volume":{"nocopy":true}'
[ -z "${FAKE_DB_VOLUME:-}" ] || { dbvol=$(printf ',{"type":"volume","source":"%s","target":"/data"%s}' "$FAKE_DB_VOLUME" "$nocopy"); topvols=$(printf '"%s":{"name":"%s_%s"%s}' "$FAKE_DB_VOLUME" "${COMPOSE_PROJECT_NAME:-}" "$FAKE_DB_VOLUME" "${FAKE_DB_VOLUME_OPTS:+,\"driver_opts\":$FAKE_DB_VOLUME_OPTS}"); }
# FAKE_APP_BUILD: app has a build: section, its context the release's
# code, its argument APP_UID FAKE_APP_UID (10001 by default).
appbuild=
[ -z "${FAKE_APP_BUILD:-}" ] || appbuild=$(printf '"build":{"context":"%s/..","dockerfile":".devopsy/Dockerfile","args":{"APP_UID":"%s"}},' "${dir:-}" "${FAKE_APP_UID:-10001}")
# FAKE_APP_IMAGE: app's image: (none by default: compose names a build).
[ -z "${FAKE_APP_IMAGE:-}" ] || appbuild="$appbuild$(printf '"image":"%s",' "$FAKE_APP_IMAGE")"
# FAKE_DB_IMAGE: db's image: (none by default: compose names a build).
dbimg=
[ -z "${FAKE_DB_IMAGE:-}" ] || dbimg=$(printf '"image":"%s",' "$FAKE_DB_IMAGE")
# FAKE_DB_NO_BIND: db mounts no entry of mnt (its data inside its
# container: an anonymous volume its image declares, say).
dbmounts=$(printf '{"type":"bind","source":"%s/mnt/db"}%s' "${dir:-}" "$dbvol")
[ -z "${FAKE_DB_NO_BIND:-}" ] || dbmounts=${dbvol#,}
[ -z "${FAKE_APP_VOLUME:-}" ] || { appvol=$(printf ',{"type":"volume","source":"%s","target":"/data"%s}' "$FAKE_APP_VOLUME" "$nocopy"); [ "$FAKE_APP_VOLUME" = "${FAKE_DB_VOLUME:-}" ] || topvols="${topvols:+$topvols,}$(printf '"%s":{"name":"%s_%s"}' "$FAKE_APP_VOLUME" "${COMPOSE_PROJECT_NAME:-}" "$FAKE_APP_VOLUME")"; }
vols="$DOCKER_LOG.vol"
# compose's required variables, as fakeBin's docker answers them.
` + fakeRequired + `# FAKE_RUN_WAIT: a docker run whose arguments hold $FAKE_RUN_WAIT_ON (a
# long check, copy or tar) takes until $FAKE_RUN_WAIT.go exists, or its
# client is killed.
if [ -n "${FAKE_RUN_WAIT:-}" ]; then case "$*" in "run "*"$FAKE_RUN_WAIT_ON"*) : >"$FAKE_RUN_WAIT"; waitFor "$FAKE_RUN_WAIT.go" 20 ;; esac; fi
case "$*" in
  # A root run on the host (hostRun): its chrooted script run here, on the test's host root
  # (remote.HostRootEnv) as the script's first argument already says, with the host's own
  # tools there first (its usr/sbin, an sshd a test gives it), as the chroot finds them.
  "run --rm --network "*" -v /:/host"*" chroot /host /bin/sh -c "*)
    PATH=${DEVOPSY_INTERNAL_HOST_ROOT:-/nonexistent}/usr/sbin:$PATH
    [ ! -e "${DEVOPSY_INTERNAL_HOST_ROOT:-/nonexistent}/docker-down" ] || { echo "Cannot connect to the Docker daemon" >&2; exit 1; }
    # FAKE_ROOT_RUN_FAILS: the run fails, Docker answering; with FAKE_ROOT_RUN_FAILS_ON, only
    # a run whose arguments hold it.
    if [ -n "${FAKE_ROOT_RUN_FAILS:-}" ]; then
      case "$*" in *"${FAKE_ROOT_RUN_FAILS_ON:-}"*) echo "the run failed" >&2; exit 125 ;; esac
    fi
    while [ "$1" != -c ]; do shift; done
    script=$2; shift 2
    # FAKE_CUT_AFTER_ROOT: the devopsy that ran it killed outright once it is done.
    [ -n "${FAKE_CUT_AFTER_ROOT:-}" ] || exec sh -c "$script" "$@"
    sh -c "$script" "$@"; killParent; exit 137 ;;
  # docker info: the host root's docker-info.json, when a test writes one, else no more than
  # its image store. The store is the containerd one, at the floor (dockerFloors), unless the
  # file names one or FAKE_CLASSIC_STORE: the classic one, as overlay2 says it.
  "info --format {{json .}}")
    [ ! -e "${DEVOPSY_INTERNAL_HOST_ROOT:-/nonexistent}/docker-down" ] || { echo "Cannot connect to the Docker daemon" >&2; exit 1; }
    store='"DriverStatus":[["driver-type","io.containerd.snapshotter.v1"]]'
    [ -z "${FAKE_CLASSIC_STORE:-}" ] || store='"DriverStatus":[["Backing Filesystem","extfs"]]'
    info=${DEVOPSY_INTERNAL_HOST_ROOT:-/nonexistent}/docker-info.json
    if [ ! -f "$info" ]; then echo "{$store}"
    elif grep -q DriverStatus "$info"; then cat "$info"
    else sed "s/^{/{$store,/" "$info"; fi ;;
  # Compose's and buildx's versions, at the floor unless FAKE_COMPOSE_VERSION or
  # FAKE_BUILDX_VERSION says another (FAKE_NO_COMPOSE, FAKE_NO_BUILDX: none).
  "compose version --short") [ -n "${FAKE_NO_COMPOSE:-}" ] || echo "${FAKE_COMPOSE_VERSION:-5.5.0}" ;;
  "buildx version")
    [ -z "${FAKE_NO_BUILDX:-}" ] || { echo "docker: 'buildx' is not a docker command." >&2; exit 1; }
    echo "github.com/docker/buildx v${FAKE_BUILDX_VERSION:-0.38.2} e25e2b7a4b6a" ;;
  # FAKE_RUNNING: the ids of the containers running.
  "ps -q") for c in ${FAKE_RUNNING:-}; do echo "$c"; done ;;
  # compose's commands, as its completion lists them (cli.ComposeCommands).
  "__complete compose ") for c in attach build commit config cp create down events exec export images kill logs ls pause port ps publish pull push restart rm run scale start stats stop top unpause up version volumes wait watch; do printf '%s\tx\n' "$c"; done; echo :4 ;;
  *" config --format json")
    # FAIL_CONFIG: this project's compose config fails.
    [ "${FAIL_CONFIG:-}" != "${COMPOSE_PROJECT_NAME:-}" ] || { echo "no such file: compose.yaml" >&2; exit 1; }
    printf '{"name":"%s","volumes":{%s},"services":{"app":{%s"labels":%s,"depends_on":{"db":{"condition":"service_started"}},"volumes":[{"type":"bind","source":"%s"}%s%s]},"db":{%s"labels":%s,"restart":"%s","volumes":[%s]}%s},"networks":{"default":{"name":"%s_default"},"traefik":{"name":"traefik","external":true}}}\n' "${COMPOSE_PROJECT_NAME:-}" "$topvols" "$appbuild" "$applab" "${FAKE_APP_SOURCE:-$dir/mnt${FAKE_APP_MOUNT-/storage}}" "$app2" "$appvol" "$dbimg" "$dblab" "${FAKE_DB_RESTART:-unless-stopped}" "$dbmounts" "$worker" "${COMPOSE_PROJECT_NAME:-}" ;;
  # The services of the active profiles, as compose config --services.
  *" config --services")
    [ "${FAIL_CONFIG:-}" != "${COMPOSE_PROJECT_NAME:-}" ] || { echo "no such file: compose.yaml" >&2; exit 1; }
    for s in $svcs; do echo "$s"; done ;;
  "volume inspect --format {{.Name}} "*)
    [ -d "$vols/$5" ] || { echo "Error: No such volume: $5" >&2; exit 1; }
    echo "$5" ;;
  "volume create "*) mkdir -p "$vols/$last" ;;
  # compose's create makes the volumes of db, the one service that mounts one.
  *" create --no-build --no-recreate "*)
    case " $* " in *" db "*) [ -z "${FAKE_DB_VOLUME:-}" ] || mkdir -p "$vols/${COMPOSE_PROJECT_NAME:-}_$FAKE_DB_VOLUME" ;; esac ;;
  # FAKE_NETWORK_OWNER: every network exists and is that project's.
  "network inspect "*) [ -n "${FAKE_NETWORK_OWNER:-}" ] || exit 1; echo "$FAKE_NETWORK_OWNER" ;;
  # down removes every container, until an up creates them again.
  *" down "*)
    # FAIL_DOWN: down fails, nothing removed.
    [ -z "${FAIL_DOWN:-}" ] || exit "$FAIL_DOWN"
    rm -f "$DOCKER_LOG.up.${COMPOSE_PROJECT_NAME:-}"; for s in $svcs; do echo "$s"; done > "$DOCKER_LOG.down.${COMPOSE_PROJECT_NAME:-}"
    case "$* " in *" --volumes "*) rm -rf "$vols/${COMPOSE_PROJECT_NAME:-}"_* ;; esac ;;
  *" stop "*)
    # FAKE_STOP_WAIT: a stop that writes its caller's pid there and takes
    # until $FAKE_STOP_WAIT.go exists. Each wait file appears whole, by a
    # rename: a test that sees it reads the pid, never an empty file.
    # FAKE_STOPPED_WAIT: the same once the services are stopped (a
    # devopsy killed then: its orphaned stop never races the settle).
    if [ -n "${FAKE_STOPPED_WAIT:-}" ]; then after stop "$@" >> "$stopped"; echo $PPID >"$FAKE_STOPPED_WAIT.pid" && mv "$FAKE_STOPPED_WAIT.pid" "$FAKE_STOPPED_WAIT"; waitFor "$FAKE_STOPPED_WAIT.go" 20; exit 0; fi
    if [ -n "${FAKE_STOP_WAIT:-}" ]; then echo $PPID >"$FAKE_STOP_WAIT.pid" && mv "$FAKE_STOP_WAIT.pid" "$FAKE_STOP_WAIT"; waitFor "$FAKE_STOP_WAIT.go" 20; fi
    after stop "$@" >> "$stopped"
    # FAIL_STOP: a stop that fails partway, its services stopped.
    [ "${FAIL_STOP:-}" != "${COMPOSE_PROJECT_NAME:-}" ] || exit 1
    # FAIL_STOP_IF: the same once this file exists (a stop that fails only
    # after the data is written: FAKE_EXTRACT_BREAK makes it).
    [ -z "${FAIL_STOP_IF:-}" ] || [ ! -e "$FAIL_STOP_IF" ] || exit 1 ;;
  *" start "*)
    # FAKE_START_WAIT: a start that takes until $FAKE_START_WAIT.go exists.
    if [ -n "${FAKE_START_WAIT:-}" ]; then : >"$FAKE_START_WAIT"; waitFor "$FAKE_START_WAIT.go" 20; fi
    # FAKE_KILL_START: the devopsy starting them killed outright (SIGKILL,
    # the OOM killer) as they start.
    [ -z "${FAKE_KILL_START:-}" ] || { killParent; exit 137; }
    # FAIL_START: a start that fails, its services left stopped.
    [ "${FAIL_START:-}" != "${COMPOSE_PROJECT_NAME:-}" ] || exit 1
    for s in $(after start "$@"); do case " $svcs " in *" $s "*) ;; *) echo "no such service: $s" >&2; exit 1 ;; esac; done
    for s in $(after start "$@"); do grep -vx "$s" "$stopped" > "$stopped.new" 2>/dev/null; mv "$stopped.new" "$stopped"; done ;;
  *" ps --services --status running") for s in $svcs; do [ "$(st $s)" != running ] || echo $s; done ;;
  *" ps --all --format json "*)
    # What the fake stopped is exited, the rest running and healthy, but one with no
    # container, which ps does not list.
    for s in $(after json "$@"); do
      if absent "$s"; then
        continue
      elif listed "$s" "$stopped"; then
        printf '{"Service":"%s","State":"exited"}\n' "$s"
      else
        printf '{"Service":"%s","State":"running","Health":"healthy"}\n' "$s"
      fi
      case " ${FAKE_ONEOFF:-} " in *" $s "*) printf '{"Name":"%s-%s-run-1","Service":"%s","State":"running","Labels":"com.docker.compose.oneoff=True"}\n' "${COMPOSE_PROJECT_NAME:-}" "$s" "$s" ;; esac
    done ;;
  # FAKE_LEFT: containers of devopsy's a devopsy killed outright left,
  # <name>:<devopsy.env>:<devopsy.task> each, listed by their labels
  # (every --filter label= matching, as Docker's).
  "ps -aq --filter label="*)
    [ ! -e "$DOCKER_LOG.rm-done" ] || exit 0
    fe= ft=
    for a; do case $a in label=devopsy.env=*) fe=${a#label=devopsy.env=} ;; label=devopsy.task=*) ft=${a#label=devopsy.task=} ;; label=*) echo "unknown filter $a" >&2; exit 1 ;; esac; done
    for c in ${FAKE_LEFT:-}; do
      r=${c#*:}
      [ "${r%%:*}" = "$fe" ] || continue
      [ -z "$ft" ] || [ "${r#*:}" = "$ft" ] || continue
      echo "${c%%:*}"
    done ;;
  # FAKE_SAME_NAME: a filter naming one container exactly finds it, as
  # one a killed devopsy whose pid this one reuses left.
  "ps -aq --filter name=^/?devopsy-"*)
    [ -z "${FAKE_SAME_NAME:-}" ] || { f=${4#name=^/?}; echo "${f%\$}"; } ;;
  # FAKE_RM_IN_PROGRESS: a sync's containers removed meanwhile by
  # another (the push's own removal), which Docker refuses as in
  # progress; they are gone right after.
  "rm -f devopsy-sync-"*)
    [ -n "${FAKE_RM_IN_PROGRESS:-}" ] || exit 0
    : >"$DOCKER_LOG.rm-done"
    echo "Error response from daemon: removal of container $3 is already in progress" >&2
    exit 1 ;;
  *" ps --all --format json")
    for s in $svcs; do [ "$(st $s)" = none ] || printf '{"Service":"%s","State":"%s"}\n' "$s" "$(st $s)"; done
    for s in ${FAKE_ORPHANS:-}; do printf '{"Service":"%s","State":"exited"}\n' "$s"; done
    for s in ${FAKE_ONEOFF:-}; do printf '{"Name":"%s-%s-run-1","Service":"%s","State":"running","Labels":"com.docker.compose.project=%s,com.docker.compose.oneoff=True"}\n' "${COMPOSE_PROJECT_NAME:-}" "$s" "$s" "${COMPOSE_PROJECT_NAME:-}"; done ;;
  # A run step's plain up: everything runs.
  *" up -d")
    [ "${FAIL_UP:-}" != "${COMPOSE_PROJECT_NAME:-}" ] || exit 1
    : >"$stopped"; rm -f "$DOCKER_LOG.down.${COMPOSE_PROJECT_NAME:-}" ;;
  # up -d --wait [--no-deps] <svc>... (upFor, a first release's create)
  # and up -d --no-deps --wait <svc>... (a recreate on the image the data
  # now needs).
  *" up -d --wait "*|*" up -d --no-deps --wait "*)
    [ "${FAIL_UP:-}" != "${COMPOSE_PROJECT_NAME:-}" ] || exit 1
    # FAKE_UP_WAIT: an up that writes its caller's pid there and takes
    # until $FAKE_UP_WAIT.go exists.
    # Its caller killed meanwhile, it changes nothing: the script's settle
    # then starts what was stopped, never raced by this one's state write.
    if [ -n "${FAKE_UP_WAIT:-}" ]; then echo $PPID >"$FAKE_UP_WAIT.pid" && mv "$FAKE_UP_WAIT.pid" "$FAKE_UP_WAIT"; waitFor "$FAKE_UP_WAIT.go" 20; kill -0 "$PPID" 2>/dev/null || exit 1; fi
    # FAKE_UP_MKDIR: an up that makes that directory (where a file
    # devopsy writes next goes, so the write fails).
    [ -z "${FAKE_UP_MKDIR:-}" ] || mkdir -p "$FAKE_UP_MKDIR"
    # FAKE_UP_DEPS: as Compose does, an up of app starts db, which it
    # depends on, too, unless --no-deps.
    ups=$(after --wait "$@" | grep -v '^--')
    case "$* " in
      *" --no-deps "*) ;;
      *) [ -z "${FAKE_UP_DEPS:-}" ] || case " $ups " in *" app "*) ups="db $ups" ;; esac ;;
    esac
    # A container of $DOCKER_LOG.containers.<project> is made again on
    # what the release's devopsy-compose.yaml gives its service: its
    # devopsy.digest label, and that digest as its image.
    cf=$(cd -P "$dir/.." 2>/dev/null && cd .. && pwd)/devopsy-compose.yaml
    cfile="$DOCKER_LOG.containers.${COMPOSE_PROJECT_NAME:-}"
    for s in $ups; do
      echo "$s" >> "$DOCKER_LOG.up.${COMPOSE_PROJECT_NAME:-}"
      grep -vx "$s" "$stopped" > "$stopped.new" 2>/dev/null; mv "$stopped.new" "$stopped"
      if [ -f "$cfile" ] && [ -f "$cf" ] && grep -q "^$s " "$cfile"; then
        l=$(awk -v svc="  \"$s\":" '$0 == svc { in_s = 1; next } /^  [^ ]/ { in_s = 0 } in_s && /"devopsy.digest":/ { sub(/.*"devopsy.digest": "/, ""); sub(/"$/, ""); print; exit }' "$cf")
        [ -z "$l" ] || { grep -v "^$s " "$cfile" > "$cfile.new"; echo "$s $l ${l#*@}" >> "$cfile.new"; mv "$cfile.new" "$cfile"; }
      fi
    done ;;
  "run --rm -d "*)
    : >"$DOCKER_LOG.daemonvols"
    for a; do case $a in *:/mnt:ro) echo "${a%:/mnt:ro}" > "$DOCKER_LOG.daemon" ;; *:/vol/*:ro) v=${a%:ro}; echo "${v##*/} ${a%%:*}" >> "$DOCKER_LOG.daemonvols" ;; RSYNCD_CONF=*) printf '%s\n' "${a#RSYNCD_CONF=}" > "$DOCKER_LOG.rsyncd" ;; esac; done
    echo cid123 ;;
  # Images as devopsy's images rules inspect them (images.CLI): FAKE_IMAGES,
  # space separated <id>=<registry digest>, found by id or by digest, or
  # by a name FAKE_NAMES points to the id.
  "image inspect --format {{json .}} "*)
    q=$5
    for n in ${FAKE_NAMES:-}; do [ "${n%%=*}" != "$q" ] || q=${n#*=}; done
    for i in ${FAKE_IMAGES:-}; do
      case $q in "${i%%=*}"|*"@${i#*@}") printf '{"Id":"%s","RepoDigests":["%s"]}\n' "${i%%=*}" "${i#*=}"; exit 0 ;; esac
    done
    echo "Error: No such image: $5" >&2; exit 1 ;;
  # FAIL_PULL: every pull fails, as with the registry out of reach.
  # A pull is remembered as a build is ($DOCKER_LOG.built): the name an image from then on,
  # its id sha256:pulled-<name>.
  "pull "*) [ -z "${FAIL_PULL:-}" ] || { echo "Error response from daemon: registry unreachable" >&2; exit 1; }
    echo "$last=sha256:pulled-$(printf '%s' "$last" | tr '/:@' '___')" >>"$DOCKER_LOG.built" ;;
  # FAKE_NAMES: space separated <name>=<id>, the image a name points to
  # (images.CLI's ID); else what a pull, a build or a tag made it ($DOCKER_LOG.built, its
  # last line for the name, - once removed); any other name is no image, as Docker answers it.
  # FAKE_INSPECT_WAIT: one that writes the file and takes until $FAKE_INSPECT_WAIT.go exists.
  "image inspect --format {{.Id}} "*)
    if [ -n "${FAKE_INSPECT_WAIT:-}" ]; then : >"$FAKE_INSPECT_WAIT"; waitFor "$FAKE_INSPECT_WAIT.go" 20; fi
    if id=$(image_id "$5"); then echo "$id"; exit 0; fi
    echo "Error: No such image: $5" >&2; exit 1 ;;
  # A tag points its name at its source's image (an id, or a name's), remembered; a source
  # that is no image fails, as Docker's does.
  "tag "*)
    id=$(image_id "$2") || { echo "Error response from daemon: No such image: $2" >&2; exit 1; }
    echo "$3=$id" >>"$DOCKER_LOG.built" ;;
  # A removal of a name: no image under it from then on.
  "image rm "*) for a in $(after rm "$@"); do echo "$a=-" >>"$DOCKER_LOG.built"; done ;;
  # FAKE_USERS: the compose projects whose containers use any image
  # (images.CLI's Users: a container's id, then its project), none by
  # default.
  "ps -a --filter ancestor="*) for u in ${FAKE_USERS:-}; do echo "c1 $u"; done ;;
  # Containers as devopsy's images rules read them (images.CLI): one per
  # line "<service> <devopsy.digest label> [<image id>]" of
  # $DOCKER_LOG.containers.<project>, exited, its id ctr:<project>:<service>,
  # its image sha256:<service> unless the line names one. FAKE_PS_FAILS: the listing fails, as
  # Docker's does when its daemon does not answer.
  # A forward: its service's container number 1, FAKE_FORWARD_IDS (none when unset); its
  # relay, this devopsy where the container would be, dialing the test's port. FAKE_FORWARD_GONE
  # is the container gone before the run (docker's 125), FAKE_FORWARD_QUIET a relay ending on
  # its quiet time (its ready frame, then 0), FAKE_FORWARD_FORGE a relay whose
  # target writes into its output, and FAKE_FORWARD_KILL a file whose making kills the relay as
  # its target's end does (137). Its target's process on the host is FAKE_FORWARD_TARGET (1
  # unset), its pid mode FAKE_FORWARD_PID (none unset).
  "ps -q --no-trunc --filter label=com.docker.compose.project="*" --filter label=com.docker.compose.container-number=1 --filter label=com.docker.compose.oneoff=False")
    for c in ${FAKE_FORWARD_IDS:-}; do echo "$c"; done ;;
  "run --rm -i --pull never --network container:"*" /devopsy --forward-relay "*)
    # The relay's own words, from its flag on.
    while [ "$1" != --forward-relay ]; do shift; done
    [ -z "${FAKE_FORWARD_GONE:-}" ] || { echo "docker: Error response from daemon: cannot join network namespace of a non running container" >&2; exit 125; }
    [ -z "${FAKE_FORWARD_QUIET:-}" ] || { printf '\007\000\000\000\000\000\000\000\000'; exit 0; }
    [ -z "${FAKE_FORWARD_FORGE:-}" ] || { echo "not a frame"; exec cat >/dev/null; }
    [ -n "${FAKE_FORWARD_KILL:-}" ] || exec devopsy "$@"
    devopsy "$@" <&0 &
    fr=$!
    while [ ! -e "$FAKE_FORWARD_KILL" ] && kill -0 "$fr" 2>/dev/null; do sleep 0.1; done
    kill -KILL "$fr" 2>/dev/null
    exit 137 ;;
  "inspect --format {{.State.Pid}} {{.HostConfig.PidMode}} "*)
    echo "${FAKE_FORWARD_TARGET:-1} ${FAKE_FORWARD_PID:-}" ;;
  "ps -a -q --no-trunc --filter label=com.docker.compose.project="*)
    [ -z "${FAKE_PS_FAILS:-}" ] || { echo "Cannot connect to the Docker daemon at unix:///var/run/docker.sock. Is the docker daemon running?" >&2; exit 1; }
    p=${6#label=com.docker.compose.project=}
    [ ! -f "$DOCKER_LOG.containers.$p" ] || while read -r cs cl; do echo "ctr:$p:$cs"; done <"$DOCKER_LOG.containers.$p" ;;
  "inspect --format {{json .}} ctr:"*)
    shift 3
    for c; do
      p=${c#ctr:}; cs=${p#*:}; p=${p%%:*}
      cl=$(grep "^$cs " "$DOCKER_LOG.containers.$p" | cut -d' ' -f2)
      ci=$(grep "^$cs " "$DOCKER_LOG.containers.$p" | cut -d' ' -f3)
      printf '{"Name":"/%s-%s-1","Image":"%s","State":{"Status":"exited"},"Config":{"Image":"y","Labels":{"com.docker.compose.project":"%s","com.docker.compose.service":"%s","devopsy.digest":"%s"}}}\n' "$p" "$cs" "${ci:-sha256:$cs}" "$p" "$cs" "$cl"
    done ;;
  # A sync's daemon serving one connection: here its listing, which says its
  # settings are there.
  "exec -i "*" rsync --server --daemon --config=/tmp/rsyncd.conf .") printf '@RSYNCD: 31.0\n@RSYNCD: EXIT\n' ;;
  "inspect "*) echo 172.17.0.9 ;;
  # devopsy-util: sha256:old built at FAKE_UTIL_CREATED (now by default),
  # none with FAKE_UTIL_MISSING; a build fails with FAIL_UTIL_BUILD, else
  # keeps its Dockerfile and makes sha256:new, built now.
  "image inspect -f "*)
    [ -z "${FAKE_UTIL_MISSING:-}" ] || exit 1
    id=sha256:old; c=${FAKE_UTIL_CREATED:-$(date -u +%Y-%m-%dT%H:%M:%SZ)}
    [ ! -e "$DOCKER_LOG.util" ] || { id=sha256:new; c=$(date -u +%Y-%m-%dT%H:%M:%SZ); }
    case $4 in *Created*) echo "$id $c" ;; *) echo "$id" ;; esac ;;
  "build "*)
    cat >"$DOCKER_LOG.dockerfile"
    [ -z "${FAIL_UTIL_BUILD:-}" ] || { echo "pull failed" >&2; exit 1; }
    : >"$DOCKER_LOG.util" ;;
  # The read of the owned volumes' roots (stopForNewOwners):
  # FAKE_VOLUME_ROOTS, "<key> <uid>:<gid>" lines, else each root its
  # owner's already (nothing printed is no change).
  "run --rm --name devopsy-owners-"*"-roots "*)
    [ -z "${FAKE_VOLUME_ROOTS:-}" ] || printf '%s\n' "$FAKE_VOLUME_ROOTS" ;;
  # The owners' containers, one per entry (devopsy made it), each with a
  # path to give (give, ownEntry's) unless FAKE_OWNED says all is owned.
  # FAKE_OWNERS_WAIT: each takes until $FAKE_OWNERS_WAIT.go exists.
  "run --rm --name devopsy-owners-"*|"run --rm --name devopsy-sync-"*"-owners-"*|"run --rm --name devopsy-import-"*"-owners-"*)
    if [ -n "${FAKE_OWNERS_WAIT:-}" ]; then : >"$FAKE_OWNERS_WAIT"; waitFor "$FAKE_OWNERS_WAIT.go" 20; fi
    [ -n "${FAKE_OWNED:-}" ] || echo give
    [ -z "${FAIL_OWNERS:-}" ] || exit "$FAIL_OWNERS" ;;
  "run --rm --name devopsy-sync-"*"-wipe "*)
    for a; do case $a in *:/mnt) dst=${a%:/mnt} ;; esac; done
    find "$dst" -mindepth 1 -delete ;;
  "run --rm -i --name devopsy-sync-"*"-receive "*" devopsy::"*"/vol/"*)
    # A volume, from the daemon's mount of it.
    [ -z "${FAIL_RSYNC:-}" ] || exit "$FAIL_RSYNC"
    m=${last2#devopsy::}; m=${m%/}
    grep -qx "\[$m\]" "$DOCKER_LOG.rsyncd" || { echo "@ERROR: Unknown module '$m'" >&2; exit 5; }
    from=$(grep "^$m " "$DOCKER_LOG.daemonvols" | cut -d' ' -f2)
    for a; do case $a in *:/vol/*) to=${a%%:*} ;; esac; done
    case $from in /*) ;; *) from="$vols/$from" ;; esac
    mkdir -p "$vols/$to" && cp -R "$from/." "$vols/$to" ;;
  "run --rm -i --name devopsy-sync-"*"-receive "*)
    # One entry, mounted alone (the directory, or the file itself).
    [ -z "${FAIL_RSYNC:-}" ] || exit "$FAIL_RSYNC"
    for a; do case $a in *:/mnt/*) dst=${a%:/mnt/*} ;; esac; done
    src=$(cat "$DOCKER_LOG.daemon")
    # Only a module the daemon was given (its name, or mnt for all of it).
    m=${last2#devopsy::}; m=${m%/}; f=${m#*/}; m=${m%%/*}
    grep -qx "\[$m\]" "$DOCKER_LOG.rsyncd" || { echo "@ERROR: Unknown module '$m'" >&2; exit 5; }
    if [ "$f" != "$m" ]; then cp "$src/$f" "$dst"; else mkdir -p "$dst" && cp -R "$src/$m/." "$dst"; fi ;;
  # A snapshot's: its mirror's old entries removed, its tars (plain, not
  # compressed) from the mirror to stdout, the data measured (du -sk:
  # FAKE_DU kilobytes each, 4 by default).
  # A snapshot's tar, decompressed (a fake take's is a plain tar, an
  # import's copy zstd: unzstd) into the FIFO of -v <dir>:/o: an import's
  # check, and a restore's look before its question.
  "run --rm --name devopsy-snapshot-"*"-check "*|"run --rm --name devopsy-snapshot-"*"-look "*)
    # FAKE_STALE_CHECK: a check's container a devopsy killed outright
    # left, blocked on opening its FIFO: Docker refuses the name until
    # that container is removed (rm -f), as for any name in use.
    [ -z "${FAKE_STALE_CHECK:-}" ] || grep -q " rm -f .*-check$" "$DOCKER_LOG" || { echo "docker: Error response from daemon: Conflict. The container name \"/$4\" is already in use by container \"stale\"." >&2; exit 125; }
    for a; do case $a in *:/s:ro) sd=${a%:/s:ro} ;; *:/o) o=${a%:/o} ;; esac; done
    exec unzstd "$sd/$last" >"$o/tar" ;;
  # A restore's space: per path its filesystem (fakefs), the free
  # kilobytes there (FAKE_FREE_KB, plenty by default) and its own use
  # (FAKE_DU, 4 by default).
  "run --rm --name devopsy-snapshot-"*"-space "*)
    # The paths: what follows sh -c <script> sh.
    w=0; for a; do case $w in 3) printf '%s\tfakefs\t%s\t%s\n' "$a" "${FAKE_FREE_KB:-1000000000}" "${FAKE_DU:-4}" ;; 0) [ "$a" != -c ] || w=1 ;; *) w=$((w + 1)) ;; esac; done ;;
  "run --rm --name devopsy-snapshot-"*"-stale "*)
    for a; do case $a in *:/m) m=${a%:/m} ;; esac; done
    for a; do case $a in /m/*) rm -rf "$m/${a#/m/}" ;; esac; done ;;
  # FAKE_REFLINK: the data clones by reflinks (it does not by default),
  # for a snapshot's take and a sync's or an export's copy.
  "run --rm --name devopsy-snapshot-"*"-reflink "*|"run --rm --name devopsy-sync-"*"-reflink "*)
    [ -n "${FAKE_REFLINK:-}" ] || exit 1 ;;
  # A reflink clone: -v <mnt>:/m/mnt:ro, -v <volume>:/m/volumes/<key>:ro,
  # -v <clone>:/c; copied as cp -a would.
  "run --rm --name devopsy-snapshot-"*"-clone "*|"run --rm --name devopsy-sync-"*"-clone "*)
    # FAIL_CLONE: part of the data does not clone (another filesystem
    # mounted inside an entry, a btrfs nodatacow file), whatever the check
    # found of the one file it tried.
    [ -z "${FAIL_CLONE:-}" ] || { echo "cp: failed to clone '/c/mnt/db/ibdata': Operation not supported" >&2; exit 1; }
    m= c=
    for a; do case $a in *:/m/mnt:ro) m=${a%:/m/mnt:ro} ;; *:/c) c=${a%:/c} ;; esac; done
    mkdir -p "$c/mnt" "$c/volumes"
    for e in $(printf '%s\n' "$last" | sed -n "s|^cp -a --reflink=always '/m/mnt/\\([^']*\\)' '/c/mnt/' .*|\\1|p"); do cp -Rp "$m/$e" "$c/mnt/"; done
    for a; do case $a in *:/m/volumes/*:ro) vn=${a%%:*}; k=${a#*:/m/volumes/}; k=${k%:ro}; mkdir -p "$c/volumes/$k"; cp -Rp "$vols/$vn/." "$c/volumes/$k/" ;; esac; done ;;
  "run --rm --name devopsy-snapshot-"*"-unclone "*|"run --rm --name devopsy-sync-"*"-unclone "*|"run --rm --name devopsy-destroy-"*"-clone "*)
    for a; do case $a in *:/s) sd=${a%:/s} ;; esac; done
    rm -rf "$sd/${last#/s/}" ;;
  "run --rm --name devopsy-snapshot-"*"-unmirror "*)
    for a; do case $a in *:/s) sd=${a%:/s} ;; esac; done
    rm -rf "$sd/.mirror" ;;
  "run --rm --name devopsy-snapshot-"*"-tar "*)
    # FAKE_KILL_SNAPSHOT_TAR: the devopsy writing the tars killed
    # outright (SIGKILL, the OOM killer).
    [ -z "${FAKE_KILL_SNAPSHOT_TAR:-}" ] || { killParent; exit 137; }
    # FAKE_SLOW_TAR: a tar that takes until $FAKE_SLOW_TAR.go exists.
    if [ -n "${FAKE_SLOW_TAR:-}" ]; then : >"$FAKE_SLOW_TAR"; waitFor "$FAKE_SLOW_TAR.go" 20; fi
    # From the mirror (-v <mirror>:/m:ro), or a take without one from the
    # data itself: -v <mnt>:/m/mnt:ro, -v <volume>:/m/volumes/<key>:ro.
    # ... sh <dir> <entry> <file> <uid:gid>, the file in -v <dir>:/o.
    m= vn= o=
    for a; do case $a in *:/m:ro) m=${a%:/m:ro} ;; *:/m/mnt:ro) m=${a%:/m/mnt:ro}/.. ;; *:/m/volumes/*:ro) vn=${a%%:*} ;; *:/o) o=${a%:/o} ;; esac; done
    n=$#; eval "tdir=\${$((n - 3))} tentry=\${$((n - 2))}"; out="$o/$last2"
    # Only files, directories and links, as the script's find.
    ftar() { (cd "$1" && find "$2" \( -type f -o -type d -o -type l \) | COPYFILE_DISABLE=1 tar -cf "$out" --no-recursion $hd -T -); }
    # GNU tar's --hard-dereference; bsdtar (macOS) has none, and its own
    # hard links the test fakes never hold.
    hd=; tar --version 2>/dev/null | grep -q GNU && hd=--hard-dereference
    if [ -n "$vn" ]; then st=$(mktemp -d); cp -R "$vols/$vn" "$st/$tentry"; ftar "$st" "$tentry"; r=$?; rm -rf "$st"; exit $r; fi
    case $m in */..) ftar "${m%/..}" "$tentry"; exit $? ;; esac
    ftar "$m/$tdir" "$tentry" ;;
  "run --rm --label "*" du -sk "*)
    w=0; for a; do [ "$w" = 1 ] && printf '%s\t%s\n' "${FAKE_DU:-4}" "$a"; [ "$a" = -sk ] && w=1; done ;;
  # A clone into the child's entry or volume (--mount
  # type=bind|volume,source=<path or volume>,target=/s|/d), emptied first:
  # only with FAKE_REFLINK, as reflinks between them; without, the
  # script's exit 4, nothing changed.
  "run --rm --name devopsy-sync-"*"-share-"*)
    [ -n "${FAKE_REFLINK:-}" ] || exit 4
    for a; do case $a in
      type=bind,source=*,target=/s*) sh_src=${a#type=bind,source=}; sh_src=${sh_src%%,target=*} ;;
      type=volume,source=*,target=/s*) sh_src=${a#type=volume,source=}; sh_src="$vols/${sh_src%%,target=*}" ;;
      type=bind,source=*,target=/d) sh_dst=${a#type=bind,source=}; sh_dst=${sh_dst%%,target=*} ;;
      type=volume,source=*,target=/d) sh_dst=${a#type=volume,source=}; sh_dst="$vols/${sh_dst%%,target=*}" ;;
    esac; done
    mkdir -p "$sh_dst" && find "$sh_dst" -mindepth 1 -maxdepth 1 -exec rm -rf {} + && cp -Rp "$sh_src/." "$sh_dst/" ;;
  "run --rm --name devopsy-sync-"*|"run --rm --name devopsy-snapshot-"*)
    [ -z "${FAIL_RSYNC:-}" ] || exit "$FAIL_RSYNC"
    # FAKE_SLOW_RSYNC: the copy says nothing until $FAKE_SLOW_RSYNC.go exists, 20 s at most.
    if [ -n "${FAKE_SLOW_RSYNC:-}" ]; then touch "$FAKE_SLOW_RSYNC"; waitFor "$FAKE_SLOW_RSYNC.go" 20; fi
    # FAKE_SLOW_STOPPED: a snapshot's stopped pass that takes 20 s.
    case "$*" in *-stopped-*) [ -z "${FAKE_SLOW_STOPPED:-}" ] || { touch "$FAKE_SLOW_STOPPED"; exec sleep 20; } ;; esac
    # $DOCKER_LOG.mirrorhook: what happens on the server while a take's
    # first pass copies (a release switching current), run once.
    case "$*" in *-mirror-0\ *) [ ! -f "$DOCKER_LOG.mirrorhook" ] || { sh "$DOCKER_LOG.mirrorhook"; rm -f "$DOCKER_LOG.mirrorhook"; } ;; esac
    # A volume: -v <name>:/src/<key>:ro and -v <name>:/dst/<key>; from a
    # clone, its directory (a path) as the source.
    vsrc= vdst=
    for a; do case $a in *:/src:ro) src=${a%:/src:ro} ;; *:/dst) dst=${a%:/dst} ;; /*:/src/*:ro) vsrc=${a%%:*} ;; *:/src/*:ro) vsrc="$vols/${a%%:*}" ;; /*:/dst/*) vdst=${a%%:*} ;; *:/dst/*) vdst="$vols/${a%%:*}" ;; esac; done
    if [ -n "$vsrc" ]; then mkdir -p "$vdst" && cp -R "$vsrc/." "$vdst"; exit $?; fi
    d=${last2#/src/}
    if [ -f "$src/$d" ]; then cp "$src/$d" "$dst/"; else mkdir -p "$dst/$d" && cp -R "$src/$d." "$dst/$d"; fi ;;
  "run --rm --name devopsy-destroy-"*"-mirror "*)
    for a; do case $a in *:/s) sd=${a%:/s} ;; esac; done
    rm -rf "$sd/.mirror" ;;
  "run --rm --name devopsy-destroy-"*)
    # FAIL_DESTROY: emptying mnt fails (or its devopsy is killed).
    [ -z "${FAIL_DESTROY:-}" ] || exit "$FAIL_DESTROY"
    # FAKE_KILL_DESTROY: its devopsy (--destroy-data, which runs this)
    # killed outright meanwhile, as SIGKILL or the OOM killer would.
    [ -z "${FAKE_KILL_DESTROY:-}" ] || killParent
    for a; do case $a in *:/mnt) dst=${a%:/mnt} ;; esac; done
    find "$dst" -mindepth 1 -delete ;;
  "run --rm --name devopsy-export-"*)
    [ -z "${FAIL_TAR:-}" ] || exit "$FAIL_TAR"
    # FAKE_KILL_EXPORT: the devopsy exporting killed outright (SIGKILL,
    # the OOM killer) as its tar runs.
    [ -z "${FAKE_KILL_EXPORT:-}" ] || { killParent; exit 137; }
    # Each entry (--mount type=bind,source=<path>,target=/x/<entry>) and
    # volume (-v <name>:/x/<key>:ro) copied into a directory of its own,
    # where the script that follows the image runs, /x being it.
    # Hard links kept, as the container's bind mount shows them (GNU
    # cp -a; macOS's cp keeps none).
    x="$DOCKER_LOG.x"; rm -rf "$x"; mkdir -p "$x"
    cpx="cp -Rp"; cp --version 2>/dev/null | grep -q GNU && cpx="cp -a"
    while [ $# -gt 0 ]; do case $1 in
      --mount) m=${2%,readonly}; src=${m#type=bind,source=}; src=${src%%,target=*}; $cpx "$src" "$x/${m##*,target=/x/}"; shift ;;
      *:/x/*:ro) v=${1%:ro}; cp -Rp "$vols/${1%%:*}" "$x/${v##*/}" ;;
      -c) script=$2; shift 2; break ;;
    esac; shift; done
    # bsdtar (macOS) has neither --hard-dereference nor --sparse.
    gnu=; tar --version 2>/dev/null | grep -q GNU || gnu="s| --hard-dereference --sparse||;"
    COPYFILE_DISABLE=1 exec sh -c "$(printf '%s' "$script" | sed "$gnu s|set -o pipefail; ||; s|cd /x|cd '$x'|")" "$@" ;;
  "run --rm --name devopsy-import-"*)
    # Which of the release's lock descriptors the client got.
    for fd in 8 9; do [ ! -e /dev/fd/$fd ] || echo "$fd" >> "$DOCKER_LOG.fds"; done
    [ -z "${FAIL_TAR:-}" ] || exit "$FAIL_TAR"
    # FAKE_EXTRACT_BREAK: a file ruined as the data is written (what
    # devopsy reads next fails).
    [ -z "${FAKE_EXTRACT_BREAK:-}" ] || echo '{' >"$FAKE_EXTRACT_BREAK"
    # FAKE_KILL_IMPORT: the devopsy that started the extraction killed
    # outright (SIGKILL, the OOM killer) as it writes.
    [ -z "${FAKE_KILL_IMPORT:-}" ] || { killParent; exit 137; }
    # One entry per container (--mount, its source the entry): emptied,
    # then the members named after it extracted from the tar mounted at
    # /in (a snapshot's .tar.zst decompressed first), as the util image
    # does; the uids its owners are mapped to after the entry, numbers
    # (- for none), which a fake cannot chown to.
    vol= in=
    while [ $# -gt 0 ]; do case $1 in --mount) case $2 in *,target=/in/*) in=${2#type=bind,source=}; in=${in%%,target=*} ;; type=volume,*) vol=1; src=${2#type=volume,source=}; src="$vols/${src%%,target=*}" ;; *) src=${2#type=bind,source=}; src=${src%%,target=*} ;; esac ;; -c) shift 3; break ;; esac; shift; done
    e=$2
    case "$3 $4" in "- -") ;; *[!0-9\ ]*|" "*|*" ") echo "no uids to map to: $3 $4" >&2; exit 1 ;; esac
    shift 4
    [ -n "$in" ] || { echo "the tar is no file mounted at /in" >&2; exit 1; }
    # A snapshot's tar, plain (unzstd), as the image's zstd -dc gives it to tar.
    case $in in *.zst) unzstd "$in" >"$DOCKER_LOG.unz.$$" && in="$DOCKER_LOG.unz.$$" ;; esac
    if [ -d "$src" ] && [ ! -L "$src" ]; then find "$src" -mindepth 1 -maxdepth 1 -exec rm -rf {} +; fi
    if [ -n "$vol" ]; then
      # A volume (its mount, by name): what the members under its key hold.
      t="$DOCKER_LOG.vtmp"; rm -rf "$t"; mkdir -p "$t" "$src"
      tar -C "$t" -xf "$in" "$@" && cp -R "$t/$e/." "$src/"; exit $?
    fi
    exec tar -C "${src%/"$e"}" -xf "$in" "$@" ;;
  # What devopsy asks that answers nothing here: no such container, image, volume or network
  # listed, a removal, a tag or a prune done.
  # FAKE_VERSION_WAIT: an exclusive image lock's check of Docker, the lock taken, that writes
  # the file and takes until $FAKE_VERSION_WAIT.go exists.
  version)
    if [ -n "${FAKE_VERSION_WAIT:-}" ]; then : >"$FAKE_VERSION_WAIT"; waitFor "$FAKE_VERSION_WAIT.go" 20; fi ;;
  "version --format "*|"ps -q --no-trunc"|"ps -aq --no-trunc"|"ps -a --no-trunc --format "*|"ps -a --filter label=com.docker.compose.project="*" --format "*) ;;
  "rm -f "*|"image prune -f"|"image ls "*|"volume ls "*|"volume inspect "*|"network ls "*) ;;
  # compose's own commands, a project's through devopsy (pull, ps, run...) and a release's
  # pulls: logged, nothing more.
  # compose's pulls: each image: of its files and of the config's services (FAKE_APP_IMAGE,
  # FAKE_DB_IMAGE, else compose's name for one with none, <project>-<service>) remembered as a
  # docker pull's.
  "compose "*" pull --quiet"|"compose "*" pull --quiet --ignore-buildable"|"compose "*" pull")
    fa=
    for a; do
      [ "$fa" != -f ] || [ ! -f "$a" ] || sed -n 's/^[[:space:]]*image:[[:space:]]*"\{0,1\}\([^"[:space:]]*\)"\{0,1\}[[:space:]]*$/\1/p' "$a"
      fa=$a
    done | { cat
      # app builds with FAKE_APP_BUILD: --ignore-buildable pulls nothing of it.
      case "$*:${FAKE_APP_BUILD:-}" in *--ignore-buildable*:?*) ;; *) echo "${FAKE_APP_IMAGE:-${COMPOSE_PROJECT_NAME:-}-app}" ;; esac
      echo "${FAKE_DB_IMAGE:-${COMPOSE_PROJECT_NAME:-}-db}"; [ -z "${FAKE_WORKER:-}" ] || echo "${COMPOSE_PROJECT_NAME:-}-worker"; } | while read -r n; do
      case $n in ''|*'$'*) continue ;; esac
      echo "$n=sha256:pulled-$(printf '%s' "$n" | tr '/:@' '___')"
    done >>"$DOCKER_LOG.built" ;;
  "compose "*" ps -a --format "*) ;;
  "compose "*" ps"|"compose "*" start"|"compose "*" run "*|"compose "*" scale "*|"compose "*" watch") ;;
  # A build: a build-mode fetch's, devopsy's fetch file among its files (images.FetchFile),
  # builds each image: it names, its id sha256:built-<service> from then on.
  "compose "*" build "*)
    for a; do case $a in */devopsy-fetch.yaml) awk '/^  "/ { s = $1; gsub(/[":]/, "", s) } /^    image: / { t = $2; gsub(/"/, "", t); print t "=sha256:built-" s }' "$a" >>"$DOCKER_LOG.built" ;; esac; done ;;
  # Anything else is a call nobody faked, or a mistyped one: it fails the test.
  *) echo "fake docker: unhandled: $*" >&2; echo "$*" >>` + unhandledCalls + `; exit 64 ;;
esac
exit 0
`

// syncFakeSSH runs a session's script here (its last argument) through sshd, as a server's
// sshd would, logging the options of each, and answers ssh -G from the destination and its
// -p. Like a server, it forwards the agent only when asked.
var syncFakeSSH = `#!/bin/sh
` + testfile.Waits + `if [ "$1" = -G ]; then
  port=22
  [ "$2" != -p ] || { port=$3; shift 2; }
  case $2 in *@*) echo "user ${2%@*}" ;; esac
  echo "hostname ${2#*@}"; echo "port $port"; echo "proxyjump ${FAKE_PROXYJUMP:-none}"
  exit 0
fi
opts=
for a; do [ -n "${s+x}" ] && opts="$opts $s"; s=$a; done
echo "$opts" >> "$SSH_LOG"
# Which server the session is on, for the fake id (FAKE_PROJECT_HOST).
case "$opts" in *" devopsy@two") export FAKE_HOST=two ;; *" devopsy@one"|*" devopsy@uno") export FAKE_HOST=one ;; esac
# Each server's own memory (remote.SameMachineDirEnv): uno is one under another name.
if [ -n "${FAKE_HOST:-}" ]; then export DEVOPSY_INTERNAL_SAME_MACHINE="$SSH_LOG.shm.$FAKE_HOST"; mkdir -p "$DEVOPSY_INTERNAL_SAME_MACHINE"; fi
# Which sessions carried the operator's --yes for the images' checks.
case "$s" in *DEVOPSY_INTERNAL_IMAGES_ACCEPT=*) case "$s" in *"ready for sync in"*) echo holder ;; *) echo other ;; esac >> "$SSH_LOG.yes" ;; esac

# FAKE_SSH_SCRIPTS: each session's script there too, after a line ----.
[ -z "${FAKE_SSH_SCRIPTS:-}" ] || printf -- '----\n%s\n' "$s" >> "$FAKE_SSH_SCRIPTS"
# A sync key's session, as sshd runs it: the forced command of the line
# the holder authorized for that sync (its alias names it), the request
# in SSH_ORIGINAL_COMMAND; none, refused.
case "$opts" in *HostKeyAlias=devopsy-sync-*)
  alias=${opts#*HostKeyAlias=}; alias=${alias%% *}
  forced=$(grep " $alias\$" "$HOME/.ssh/authorized_keys" 2>/dev/null | sed 's/.*command="\([^"]*\)".*/\1/')
  [ -n "$forced" ] || { echo "Permission denied (publickey)." >&2; exit 255; }
  export SSH_ORIGINAL_COMMAND="$s"
  s=$forced
  # sshd's clean environment: none of the parent's sync variables, nor what its session
  # carries for its hints.
  for v in $(env | grep -E '^(DEVOPSY_(INTERNAL_)?(SYNC|HEARTBEAT)_[A-Z_]*|DEVOPSY_INTERNAL_(COMMAND|ADDRESS|HINT_ADDRESS)|COMPOSE_PROJECT_NAME)=' | cut -d= -f1); do unset "$v"; done
  ;;
esac
case "$opts" in *ForwardAgent=yes*) ;; *) unset SSH_AUTH_SOCK ;; esac
# FAKE_SSH_DETACH: the push outlives its ssh, as on a server, where only
# its stdin closing tells it the session is gone. A background job's
# stdin is /dev/null before its own redirections apply (dash), hence fd 3.
exec 3<&0
# FAKE_BEFORE_PUSH: run before the push's session, as a release of the parent between the
# sync's preflight and its push would.
case "$s" in *--sync-push*) [ -z "${FAKE_BEFORE_PUSH:-}" ] || sh -c "$FAKE_BEFORE_PUSH" ;; esac
# Its exit is recorded by its own subshell (FAKE_SESSION_EXITS): the ssh may be gone by then.
case "$s" in *--sync-push*) if [ -n "${FAKE_SSH_DETACH:-}" ]; then { sshd sh -c "$s" <&3; st=$?; [ -z "${FAKE_SESSION_EXITS:-}" ] || echo "push $st" >>"$FAKE_SESSION_EXITS"; exit "$st"; } & wait $!; exit $?; fi ;; esac
# FAKE_SSH_LOST_PUSH: the push's connection lost once it ran (ssh's 255),
# its copy complete.
case "$s" in *--sync-push*) if [ -n "${FAKE_SSH_LOST_PUSH:-}" ]; then sshd sh -c "$s" <&3; exit 255; fi ;; esac
# FAKE_SSH_LOST_IMPORT: an --import's session lost on the way (a network
# gone during the upload), as ssh says it.
case "$s" in *"--import "*) [ -z "${FAKE_SSH_LOST_IMPORT:-}" ] || { echo "Read from remote host one: Operation timed out" >&2; exit 255; } ;; esac
# FAKE_SSH_LOST_RUNNING: an --import's session lost once this file exists,
# its script going on with nobody reading it.
case "$s" in *"--import "*) if [ -n "${FAKE_SSH_LOST_RUNNING:-}" ]; then
  fifo=$FAKE_SSH_LOST_RUNNING.out; mkfifo "$fifo"
  sshd sh -c "$s" <&3 >"$fifo" 2>&1 &
  cat "$fifo" >&2 &
  reader=$!
  waitFor "$FAKE_SSH_LOST_RUNNING"
  kill $reader 2>/dev/null
  echo "Read from remote host one: Operation timed out" >&2
  exit 255
fi ;; esac
# FAKE_SSH_CUT_AT: a watched session's connection lost once a line holding this text came: the
# operator hears nothing more and sends nothing more from before that line (its stdin held open,
# its relay killed outright, as devopsy runs its ssh with TERM ignored), and its
# ssh's 255 comes once the script printed its next marker, as its server notices the drop only
# then (its stdin's end): what the script did in between reaches nobody.
case "$s" in *DEVOPSY_INTERNAL_WATCH=1*) if [ -n "${FAKE_SSH_CUT_AT:-}" ]; then
  fifo=$SSH_LOG.cut.$$; mkfifo "$fifo" "$fifo.in"
  sshd sh -c "$s" <"$fifo.in" >"$fifo" 2>&1 &
  exec 4>"$fifo.in"
  cat <&3 >&4 &
  relay=$!
  cut=
  while IFS= read -r l; do
    if [ -z "$cut" ]; then case $l in *"$FAKE_SSH_CUT_AT"*) cut=1; kill -9 $relay 2>/dev/null ;; esac; printf '%s\n' "$l" >&2
    else case $l in *devopsy-internal-*) break ;; esac; fi
  done <"$fifo"
  kill -9 $relay 2>/dev/null
  rm -f "$fifo" "$fifo.in"
  echo "Read from remote host one: Operation timed out" >&2
  exit 255
fi ;; esac
# FAKE_SSH_LOST: any session whose script holds this text lost on the
# way, as ssh says it (its 255).
if [ -n "${FAKE_SSH_LOST:-}" ]; then case "$s" in *"$FAKE_SSH_LOST"*) echo "Read from remote host one: Operation timed out" >&2; exit 255 ;; esac; fi
# FAKE_SSH_LOST_AFTER: any session whose script holds this text lost once it ran, past its
# gate (ssh's 255).
if [ -n "${FAKE_SSH_LOST_AFTER:-}" ]; then case "$s" in *"$FAKE_SSH_LOST_AFTER"*) sshd sh -c "$s" <&3; exit 255 ;; esac; fi
# FAKE_IMPORT_DETACH: the same for a stream's import session.
case "$s" in *sync-services*import*) if [ -n "${FAKE_IMPORT_DETACH:-}" ]; then sshd sh -c "$s" <&3 & wait $!; exit $?; fi ;; esac
# FAKE_HOLDER_DIE: the holder's session dies once the copy started (the
# file named exists), as a dropped connection would end it.
case "$s" in *"ready for sync in"*) if [ -n "${FAKE_HOLDER_DIE:-}" ]; then
  sshd sh -c "$s" <&3 & pid=$!
  waitFor "$FAKE_HOLDER_DIE"
  # dash runs the inner sh as a child instead of exec'ing it: kill both, the sshd by SIGKILL,
  # since a dropped connection ends it whatever signals its ssh came with ignored.
  pkill -P $pid 2>/dev/null; kill -9 $pid 2>/dev/null; wait $pid 2>/dev/null; exit 255
fi ;; esac
# FAKE_SILENT: an activation's session stays open and sends nothing, as
# one whose connection died without a FIN: a fifo opened both ways.
case "$s" in *DEVOPSY_INTERNAL_WATCH=1*) if [ -n "${FAKE_SILENT:-}" ]; then
  mkfifo "$SSH_LOG.silent.$$" && exec 7<>"$SSH_LOG.silent.$$" && rm -f "$SSH_LOG.silent.$$"
  exec sshd sh -c "$s" <&7
fi ;; esac
# FAKE_SSH_MUX: this ssh a ControlMaster's mux client (sshd mux), which takes SIGHUP, SIGINT
# and SIGTERM whatever it inherited and exits 255 on them, the session's command apart; but a
# session of ControlPath=none, which connects on its own.
# ssh keeps an option's first value: a ControlPath given before the session's own (an operator's
# --ssh-option or DEVOPSY_SSH_COMMAND) is the one it uses.
cp=
case "$opts" in *ControlPath=*) cp=${opts#*ControlPath=}; cp=${cp%% *} ;; esac
[ "$cp" = none ] || [ -z "${FAKE_SSH_MUX:-}" ] || exec sshd mux sh -c "$s"
# FAKE_SESSION_EXITS: each session's exit there too, a line each, when it ends (its operator
# gone by then, say), a detached push's after "push".
[ -n "${FAKE_SESSION_EXITS:-}" ] || exec sshd sh -c "$s"
sshd sh -c "$s"; st=$?; echo "$st" >>"$FAKE_SESSION_EXITS"; exit "$st"
`
