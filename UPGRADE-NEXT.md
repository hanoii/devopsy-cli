## Before you upgrade

This release needs two manual steps, both on servers with project users. The full list of changes follows below.

### Servers with project users

The door's labels are keys or namespaces. An entry of `door: labels:`, and a vet's, is now a key, matched whole, or a namespace, with a trailing `*` matching every key that starts with what is before it ([Project users](https://github.com/hanoii/devopsy-cli/blob/main/docs/project-users.md#shared-networks-roles-and-vets)). A vet's `prefix:` is now `label:`. An entry ending in a dot is refused.

Before upgrading, rewrite the `door:` section of the deploy user's `~/.config/devopsy/config.yaml` on every server with project users. For example:

```yaml
door:
  vets:
    - prefix: traefik.
      command: /home/deploy/traefik/prod/current/.devopsy/lib/vet
  labels: [com.nvidia.]
```

becomes:

```yaml
door:
  vets:
    - label: traefik.*
      command: /home/deploy/traefik/prod/current/.devopsy/lib/vet
  labels: [com.nvidia.*]
```

Until it is rewritten, the door does not read its settings and refuses every project user's request with `W0014`.

More labels now pass with no listing, as image metadata: builders' records (`io.buildah.*`, `io.buildpacks.*`), OpenShift's and Red Hat's (`io.openshift.*`, `io.s2i.*`, `com.redhat.*`, `io.k8s.description`, `io.k8s.display-name`), and the keys Red Hat's images describe themselves by (`name`, `version`, `vendor` and others). An entry of `door: labels:` listing one of them can be removed.

After upgrading devopsy on the server, run `--project-users add` once more for any project user already there, from the operator's machine, so the door's sudo rule passes on the session's proof that a line is devopsy's own ([Output](https://github.com/hanoii/devopsy-cli/blob/main/docs/local.md#output)). For example:

```sh
devopsy @devopsy@vm1: --project-users add shop
```

Until then the door's own lines show under the server's plain mark, `@vm1: `, as a program's output rather than under `devopsy@vm1: `, and `--server-info` warns that the door's pieces on the host differ from this devopsy's. Requests keep working.
