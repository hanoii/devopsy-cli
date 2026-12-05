## Before you upgrade

This release has a breaking change and needs one manual step, on servers with project users. The full list of changes follows below.

### Servers with project users

`--project-users setup` now puts the door's pieces on the host (its groups, sudo rules, sshd's part and the links to devopsy), and reloads sshd when it has not read its part; `--project-users add` no longer writes them, and refuses while they differ from what the server's devopsy writes ([Project users](https://github.com/hanoii/devopsy-cli/blob/main/docs/project-users.md#--project-users-setup)). After upgrading devopsy on the server, run the setup once from the operator's machine:

```sh
devopsy @devopsy@vm1: --project-users setup
```

Until then `add` refuses, naming the pieces that differ, and `--server-info` warns of them. Logins and requests of the project users already there keep working.
