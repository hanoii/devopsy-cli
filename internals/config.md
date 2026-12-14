# Config and targets

Code: `internal/remote/config.go` (the files, targets, aliases, patterns), `internal/remote/schema.go`, `internal/cli/cli.go` (project discovery, commands), `project.go` (a project loaded), `env.go` (`.env` and the variables' levels), `internal/cli/envtrace.go`, `cmd/devopsy/init.go`, `cmd/devopsy/environments.go`.

## Files

- A project's config is `.devopsy/config.yaml` (`project:`, `instances:`, `secrets:`, `public:`, `releases: {keep}`, `defaults:`, `environments:`), with `config.local.yaml` over it, and the user's is `~/.config/devopsy/config.yaml` (`aliases:`, `borders:`; on a server `releases:`, `snapshots: {root, max_keep, mirror}`, `firewall: {metadata}` and `gc: {containers, build_cache}`); an unknown key is an error.
- Never `~/.devopsy`: project discovery would take the home directory for a project.
- Project discovery refuses a `.devopsy/` that is neither the running user's nor root's, and root's run in one of another user but `SUDO_UID`'s, a link judged by its own owner then its target's, unless `cli.SafeProjectsEnv` names its directory or one above it, read from the process environment only (`projectOwned`, before any `.env` loads), its fix never to run as the owner, who may be whoever planted it, and never passes over one for another further up: a `.devopsy/` planted in a parent directory would run its `.env` and env capability as whoever runs devopsy below it.
- `defaults:` gives environments `mode`, steps, `releases`, `snapshots`, `inherit` and `env`, merged: `env` key by key, `snapshots` by kind and key (`mergeSnapshots`); a `~` value removes the key (`KEY: ~`, `snapshots.manual.keep: ~`, `inherit: ~`), and `""` stays empty.
- `config.local.yaml` replaces the project's top-level keys, but its `defaults:`, an environment of the same key (a pattern only over the same pattern) and an instance's entry of the same name merge over the project's as `defaults:` do, `parent: ~` removing the parent (`mergeEnvironment`): a local file changing one key of an environment must not have to repeat the rest.
- `instances: true` in `config.local.yaml` keeps the project's entries, being a map with none, and `instances: false` there turns instances off on that machine.
- The config is parsed as YAML nodes (`nullKeys`): a plain decode cannot tell `~` from absent.
- `.env` is read with compose's parser (`LoadDotenv`), and the caller's environment wins over it.
- A project command in `.devopsy/commands/` gets `DEVOPSY_PROJECT_DIR` and `DEVOPSY_COMMAND_NAME`, and `devopsy <its own name>` inside it reaches the compose command it wraps, never itself.
- `--debug schema [--user]` prints `ProjectSchema` and `UserSchema`, checked by `TestSchemas`: a new key goes there too.
- `--init` writes a new config and never touches an existing one.

## Targets

- A target is an address, `@[<server>:][<instance>/]<environment>` (`parseAddress`): the server ends at the last `:`, the instance before the last `/`, an empty part meaning none.
- A server is `[user@]host[:port]` or an IPv6 address, in brackets with a port (`remote.ParseServer`), from an address or a variable alike, and anything else is refused (`ServerError`), a user or host starting with `-` or holding a shell's special characters included: every address devopsy writes back (`<host>:<path>`, hints, a server alone as `<host>:`) splits again at its last `:`, and ssh never takes a server for an option.
- A server's port reaches ssh as `-p` after `DEVOPSY_SSH_COMMAND`'s options (`SSHArgs`), `ssh -G` included, and a server whose port ssh -G resolves to another is refused as its target loads strictly (`PortError` in `resolveTarget`, a parent's into `ParentErr`, a server alone in `runRemote`), never for help: ssh keeps the first value, so a `-p` there would win without a word.
- A missing server comes from the first of `ServerVars` set (`DEVOPSY_SERVER_<INSTANCE>__<ENVIRONMENT>`, the instance's pattern's, `DEVOPSY_SERVER_<INSTANCE>__`, `DEVOPSY_SERVER_<ENVIRONMENT>`, the pattern's by `patternName`, `DEVOPSY_SERVER`) and a missing instance from `DEVOPSY_INSTANCE`, read from the caller's environment, then the project's `.env`, never for an alias; no server is an error.
- Project, instance and environment names are lowercase letters and digits with single `-` between them (`uids.NameRe`), a pattern's too with each `*` taken as a name: a variable writes `-` as `_` and parts an instance from its environment with `__`, so `_`, `.` or a doubled, leading or trailing `-` would make two targets read one variable.
- An alias's name keeps `.` and `_` (`aliasRe`), naming no variable, and an address's environment is checked once the alias is resolved.
- An address typed (the first argument, `--debug environments <name>`) that is none by its grammar exits 2 (`remote.AddressError`, `typedTarget`), an empty one included, and so does a bare name inside a project that reads as a server where an environment is needed, said both ways; a valid address that names nothing configured (an environment the project lacks, an alias not set, a project with no `project:`) exits 1.
- Outside a project a bare name is only an alias's, and no fix offers it as a server with an environment.
- An explicit none (`@vm1:/prod`) only parses: it is the default.
- `instances:` as `true` or as a map makes every target name an instance (an alias's from its `to:`), and with `false`, `~` or no key none may: a project's environments never mix `<project>/<env>` and `<project>/<instance>/<env>` on a server, so `--environments` lists one layout.
- A map under `instances:` is instances on, `true` being a map with no entries, and never lists or restricts them, any name resolving with an entry or without: the target names the instance, and an entry only says what its instance takes.
- An entry's key is an instance's name, never a pattern, and it takes `env:` alone, read by the one decoder of a target's node told the keys it takes (`decodeInstances`, `decodeTarget` with `instanceKeys`).
- A YAML text whose nodes a check reads before or beside a decode (a config's, a project user's file, a compose file's labels) is read written out (`ReadYAML`, `DecodeYAML`, `configNodes`), no node of it an alias and no mapping holding a merge, never by a `yaml.Unmarshal` into nodes: on the nodes as written an alias has its anchor's name for a value and no kind or keys of its own, and a merged key is none of its mapping's, so a check passes what the decode reads otherwise.
- A merge written out keeps the decoder's order, a mapping's own keys first wherever its `<<` is written, then its merges as written, the first of a list first (`TestReadYAMLDecodesAsTheLibrary`), and an own key wins whatever it is (`TestReadYAMLOwnKeyWinsWhateverItIs`).
- `ReadYAML` shares nodes, never copies them, and refuses an anchor that holds itself and a text past `maxYAMLNodes` written out: with no alias left the decoder's own bounds count nothing, and devopsy reads texts it did not write (for example a release's config on a server, a project user's upload).
- A null key under `environments:`, `instances:` or an `env:` is refused however it is written (`nullKeyError`): a decode into names drops it and what it holds without a word.
- A target's values are layered once its instance is known, `defaults:` under its instance's entry under the environment's own (`Config.layered`, `mergeDefaults` twice), outermost first as the address's scopes are, never by reading `From`'s words, so an environment that sets a key itself wins over every instance's entry for it.
- With no instance known (a lenient resolve, `Config.Environments`, a release's own environment on a server) no entry is layered and none is refused.
- A name in `env` that is no variable's or that devopsy reserves is refused as the target resolves, for the layered `env`, the message naming where the key is set (`remote.OriginWords` of `Target.EnvOrigin`), so an entry's bad key refuses its own instance's targets alone.
- A release whose `config.yaml` writes `instances:` as a map, an empty one included, needs the server's `instance-env` feature (`remote.InstancesMap`, by the file the release carries), given with a project's other needs by `cli.ProjectNeeds` to its first session and its upload's: an older server's devopsy fails on that config in every command of the release, after the upload.
- An environment key with `*` (one or more name characters) is a pattern; the exact name wins, then the most literal characters, and a tie is an error.
- An alias (`{to, source}` or `{to, project}`) matches only a bare `@name`, and a project's exact environment wins over it.
- An alias with `source:` takes its project, environments and steps from that checkout, and releases run only from there (`ReleasesHere`, symlinks resolved): anywhere else a release would upload whatever project devopsy runs in.
- `remote.ServerTarget` takes `@<server>:` alone, a bare name that is no environment or alias, or any target leniently, and a server named alone has no `Name`; a flag that needs an environment, given `@<server>:`, says so.
- `parent:` is set per environment (a pattern environment's included), never under `defaults:`, where it is an unknown key: a child gets its parent's data, secrets and personal data included, so it is named where the child is defined.
- `parent:` names a concrete environment, never a pattern; a cycle, one naming itself included, is an error, since neither could be released first; `parent: ~` is no parent, as any key's null.
- A parent resolves one level only, at the child's instance, its server from the usual variables, never from the child's (`ParentTarget`): a guessed server would copy the wrong data.
- A parent that cannot be resolved goes into `ParentErr` instead of failing the load, so every other command works on the child; `DescribeTarget` resolves it leniently (internals/syncs.md for what fails with it).
- An address a session carries (internals/sessions.md) is taken only within its cap and when it parses as an environment's (a server's command's also as a server named alone), its server as `remote.ParseServer` takes one, which takes no control character (`remote.IsAddress`, `SessionFrom`), and dropped otherwise, never an error: it only names a command in a hint, and a hint then offers the address's placeholder.
- A target's `From` holds each value's origin, and `Env` every definition of a variable as it loads (`EnvDef`, `TraceEnv`), what `--debug env` prints.
- An `env` key's origin is the config key it is under and its file (`Target.EnvOrigin`), `defaults`, `instances: <name>` or `environments: <key>` with the key as written, and its words are `remote.OriginWords`' wherever it is said (`--debug environments`, a release's `devopsy-target.env`, the refusal of a name in `env`).
- A session's values for a hint are read from the caller's environment alone, by the one reading (`remote.SessionIn`, a loaded project's `session`, `sessionHint`), never from the environment a project's or a server's files loaded into: a file setting a session's variable would put its address in a command offered.

## Release settings

- A server's `releases:` (`root`, default the deploy user's home; `keep`, `max_keep`, default 5), `snapshots:` (`root`, `max_keep`, `mirror`) and `gc:` (`containers`, `build_cache`, each a Go duration or `<n>d` through `ParseAge`, default 1 day and 30 days) are read by the hidden `--release-settings`, which every script asks first (`basePrelude`, `ReleaseSettings`): a laptop and CI then resolve the same paths.
- A project's `keep` is capped by the server's `max_keep`; `root` and `max_keep` in a project are errors.

## Secrets on a server

- On a server the release's own config decides what is a secret; `--vars` masks on the operator's machine from the configs `VarsReadScript` sends plus the checkout's.
- `confirmUnnamedSecrets` runs on the operator's machine, without a session: a secret-like name only in the server's files is left to `--vars set`.
