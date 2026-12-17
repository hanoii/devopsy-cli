## Before you upgrade

### Keys added unrestricted, or listed as another key

`--ssh-keys` read some lines of authorized keys differently from sshd: a `\"` in a quoted option, a NUL, the name inside a key's blob. A public key file crafted for that could be added as another key's line, or with `--restricted` as a line sshd let in unrestricted, and the listing could show another key than the one sshd lets in.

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

3. A key added with `--restricted` is not restricted if its options hold `\"`, or no `restrict`. Remove it by its fingerprint, then add it again from a public key file you trust, never the file it was added from:

   ```sh
   devopsy @devopsy@vm1: --ssh-keys remove SHA256:7Hq2xP
   devopsy @devopsy@vm1: --ssh-keys add ci.pub --restricted
   ```
