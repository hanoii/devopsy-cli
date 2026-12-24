## Before you upgrade

### A proxy with project users

On a server with project users whose deploy user has a proxy in `~/.docker/config.json` (`proxies.default`), make sure the proxy's address holds no login (`http://<user>:<password>@...`) before upgrading devopsy there: project users now get that proxy, and with a login in it every one of them is refused with `W0014`.

After upgrading, a project user's containers get the proxy once they are created again. For example:

```sh
devopsy @devopsy-shop@vm1:prod up -d --force-recreate
```
