## Before you upgrade

### Keys added with options that quote `\"`

`--ssh-keys add` read a quoted option's `\"` as the end of its value, where sshd reads it as part of it. A public key file whose options quote `\"` was added as another key's line: with `--restricted`, `restrict` landed inside the quoted value, and sshd let the key in unrestricted. After upgrading devopsy on the operator's machine, list each server's keys, the deploy user's and each project user's:

```sh
devopsy @devopsy@vm1: --ssh-keys
devopsy @devopsy@vm1: --ssh-keys --for shop
```

A key whose options in the listing hold `\"`, or one you added with `--restricted` that the listing does not show as `[restrict]`, is not restricted: remove it by its fingerprint and add it again, for example:

```sh
devopsy @devopsy@vm1: --ssh-keys remove SHA256:7Hq2xP
devopsy @devopsy@vm1: --ssh-keys add ci.pub --restricted
```

A line the listing warns it reads as no key may be such a key's line too: open that file on the server and remove the line by hand.
