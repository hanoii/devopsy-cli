# Roles, exports and imports

Code: `internal/cli/roles.go`; `--prepare-release` (`runPrepareRelease`) in `cmd/devopsy/probe.go`, `--debug imports` in `cmd/devopsy/debug.go`.

- The labels are `devopsy.role` (one compose project per host), `devopsy.export.<KEY>` and `devopsy.import.<VAR>=<role or project>/<KEY>[?]`; devopsy knows no role or key names (`proxy` and `BASE_DOMAIN` are the Traefik template's convention), and its core defines no proxy contract.
- Imports resolve on the host at each release, never at runtime in a container: compose interpolates labels (a Traefik rule) before any container exists.
- `--prepare-release` (`cli.PrepareRelease`) checks the role, and a shutdown priority that is no number (`shutdown.ParsePriority`, the one parser of the release, the door and the step), and writes the imports into the release's `devopsy-target.env` after `cli.ImportedMarker` before the release goes live; exports are read from running containers (`Running`: one snapshot per lookup), waiting up to `WaitForExporters` (30 seconds) for a required source.
- An import never overrides what the environment sets, even empty.
- An empty export is a value: otherwise every project importing without `?` fails under a proxy without a wildcard.
- Rollbacks never check roles or imports: the check would fail a rollback exactly when one is needed, the proxy down.
- A full restore runs `--prepare-release` as a release does, refusing before anything stops when a required source is down: its release is new, and the snapshot's imports are another moment's or server's, the current release's another code's.
- An import's refusal offers only the fixes its operation can take (`importFixes`): a restore cannot change its code, and one with `--with-env` reads the snapshot's `shared/.env` in place of the target's.
- Roles are advisory, checked only at releases and full restores, never on a local `up` (a test proxy beside a main one is normal in the local environment), and two releases claiming one role on different targets at once are not locked against each other; anyone in the docker group is root-equivalent anyway.
- `--debug imports` compares every running project's imports with its release's `devopsy-target.env`, found through compose's `working_dir` label.
