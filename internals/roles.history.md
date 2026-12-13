History, not rules: `internals/roles.md` wins where they differ.

- A `domains` contract in devopsy's core was rejected: it was shaped by one pairing, the Traefik template and the projects behind it, and devopsy owns mechanics, not a proxy's policy; the role and key names stayed the template's convention.
- Roles were left advisory and unlocked between targets as an accepted cost: anyone in the docker group is root-equivalent, so a check at releases is all the guarantee a host can give.
- A full restore was left on the rollback's side of "rollbacks never check roles or imports" until 2026-12-13, carrying the current release's imports into the snapshot's code (internals/snapshots.history.md). It reads its own since, as a release does: a restore is deliberate and rare, and its refusal comes before anything stops, while a rollback keeps what its release imported and still works with the source down.
