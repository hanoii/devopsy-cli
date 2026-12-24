## Before you upgrade

### The deploy user's Docker config, with project users

On a server with project users, devopsy now reads the deploy user's `~/.docker/config.json` for a proxy (`proxies.default`) and gives it to them. Before upgrading devopsy there, check that file, if it exists:

- The deploy user can read it, and it is JSON: otherwise every project user is refused with `W0014`.
- The proxy's address, if it has one, holds no login (`http://<user>:<password>@...`): with one, every project user is refused with `W0014`.
- The proxy is not on loopback or a container's address: the firewall keeps project users' fetches off both, so they would fail. One of the server's other addresses works.

After upgrading a server with a proxy, a project user's containers get it once they are created again. For example:

```sh
devopsy @devopsy-shop@vm1:prod up -d --force-recreate
```
