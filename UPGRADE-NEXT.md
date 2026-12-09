## Before you upgrade

This release has two breaking changes, each with a manual step on every server. The full list of changes follows below.

### Compose 2.39.3 or later

devopsy's floor for Docker's compose plugin rises from 2.33.0 to 2.39.3: a release, `--server-setup` and `--project-users` refuse a server with an older compose, and a project user's door refuses to hand it any value. Before upgrading devopsy on a server, check its compose there and upgrade Docker's compose plugin if it is older:

```sh
docker compose version
```

### Services an operation left stopped

The record of what an operation stopped, `.devopsy-sync.services` in an environment's directory, now names the operation that stopped each service, and devopsy no longer reads a record an older version wrote. A service an earlier operation left stopped, or that a mark keeps down, would stay down after the upgrade with nothing to start it, and `--status` would no longer show it.

Before upgrading devopsy on a server, run `--status` on each of its environments, for example:

```sh
devopsy @vm1:prod --status
```

- Where it warns that an earlier operation recorded services as stopped, the next release, sync, import or snapshot there starts them: run one before upgrading, or note those services.
- Where it says the data is from a sync, an import or a restore that did not complete, complete it the way its fixes say (a sync, an import, `--import <service> --resolved`, a restore) before upgrading, or note the services it keeps down.

After upgrading, once nothing marks the environment's data, start any noted service that is still down with the project's own `up`, for example:

```sh
devopsy @vm1:prod up -d db
```
