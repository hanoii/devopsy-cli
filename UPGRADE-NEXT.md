## Before you upgrade

### Keys added unrestricted, or listed as another key

`--ssh-keys` read some lines of authorized keys differently from sshd: a `\"` in a quoted option, a NUL, the name inside a key's blob, a key type it did not know (`rsa-sha2-256`, `rsa-sha2-512`, `webauthn-sk-ecdsa-sha2-nistp256@openssh.com`). A public key file written to use that could be added as a line for another key, or with `--restricted` as a line sshd let in unrestricted, and the listing could show another key than the one sshd let in.

After upgrading devopsy on the operator's machine, list the keys on each server, the deploy user's and each project user's:

```sh
devopsy @devopsy@vm1: --ssh-keys
devopsy @devopsy@vm1: --ssh-keys --for shop
```

Then, in each listing:

1. Compare every fingerprint with the keys you expect there, and remove any other key by its fingerprint.
2. Remove each line the listing warns about, by the id the warning gives, and follow the fixes of the other warnings:

   ```sh
   devopsy @devopsy@vm1: --ssh-keys remove 3f9a2c1b0d4e
   ```

3. Remove every key you added with `--restricted`, by its fingerprint: the options on the key's line can look restricted while sshd reads them otherwise. Then add each key again from a public key file you trust, never the file it was added from.

   ```sh
   devopsy @devopsy@vm1: --ssh-keys remove SHA256:7Hq2xP
   devopsy @devopsy@vm1: --ssh-keys add ci.pub --restricted
   ```

### The ordered shutdown

After upgrading devopsy on a server, run `--server-setup` there. It installs two systemd units that stop the server's projects in order at a shutdown, by their `devopsy.shutdown.priority` label, and start them again after Docker starts. `--upgrade` does not install them. For example:

```sh
devopsy @devopsy@vm1: --server-setup
```

On a server with project users, run `--project-users setup` there too. It adds the sudo rule through which the start after a shutdown takes a project user's release lock. Until then, that start starts project users' projects container by container. For example:

```sh
devopsy @devopsy@vm1: --project-users setup
```
