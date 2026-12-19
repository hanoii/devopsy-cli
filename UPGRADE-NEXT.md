## Before you upgrade

### Project users' activity

After upgrading devopsy on a server with project users, run `--project-users setup` there. It rewrites the door's sudo rule to keep the id of each command a project user runs, which the door writes on its activity lines so they are found with the release or sync they belong to. Until then those lines are written without their `op`. For example:

```sh
devopsy @devopsy@vm1: --project-users setup
```
