## Before you upgrade

### The deploy user's Docker config, with project users

On a server with project users, devopsy now reads the deploy user's `~/.docker/config.json` for a proxy (`proxies.default`) and gives it to them. Before upgrading devopsy there, check that file, if it exists:

- The deploy user can read it, and it is JSON: otherwise every project user is refused with `W0014`.
- The proxy's address, if it has one, holds no login (`http://<user>:<password>@...`): with one, every project user is refused with `W0014`.
- The proxy is not on loopback or a container's address: the firewall keeps project users' fetches off both, so they would fail. One of the server's other addresses works.

After upgrading a server with a proxy, a project user's containers get it once they are created again, by a release or by hand. Before that, in each project whose containers make HTTP requests to one another, name the services they call in the calling service's `NO_PROXY` and `no_proxy` (for example `NO_PROXY: app` and `no_proxy: app` in its `environment:`): those requests would go to the proxy otherwise, and fail. To create them again by hand:

```sh
devopsy @devopsy-shop@vm1:prod up -d --force-recreate
```
