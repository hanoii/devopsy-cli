## Before you upgrade

### A builders' config with a network mode, with project users

On a server with project users, if `<space>/buildx/buildkitd.default.toml` sets `networkMode` to `bridge` or `cni` and has no `[dns]` section, add one before upgrading devopsy there, or the `RUN` steps of project users' builds find no name. `<space>` is the project users' space, and the address is a DNS server the builds can reach. For example:

```toml
[dns]
nameservers = ["192.0.2.53"]
```
