# 0030: API tokens declared by hash in the configuration

- Status: Accepted
- Date: 2026-12-22

## Context

API tokens are created with `doorstep token create`, which prints the token once to whoever ran it ([ADR 0007](0007-authentication-and-roles.md)). Some clients get their token from a secret generator in the cluster, where nobody should see it: the generator writes the token into the client's secret and could equally write its SHA-256 into doorstep's. A database token also cannot rotate under a fixed name, because a revoked name is never reused, so anything that names the token (an approver list, a gate's reporters) has to change with each rotation.

## Decision

The configuration file may declare tokens in `api_tokens`, each a name, a role and `sha256_file`: an absolute path to a file holding `sha256:` and the lowercase hex SHA-256 of the whole token. The token has the same form as a database token.

- The file is not read at startup or validation. It is read when a well-formed token is not found in the database and compared with the presented token's hash in constant time, so a new hash takes effect, and the old token stops working, without a restart. A missing file turns the token off; a malformed one turns it off and logs a warning without its content.
- Configured names are reserved. `token create` refuses them, a database token with such a name stops authenticating, and the merge recheck of [ADR 0029](0029-an-allowlisted-approver-can-merge-into-a-promoted-app-s-source-branch.md) takes the configured role while the file is valid and treats the token as revoked while it is not.
- A configured token writes nothing to the database. Its actions are audited under `token:<name>` like any other.
- A `delegated_merge` approver that is a configured token must have the role `viewer` in `api_tokens`; validation checks it.
- `token list` and the UI show a database token whose name is configured as shadowed.

## Options considered

### A hash file in the configuration (chosen)

doorstep never holds the token, rotation is a file change, and nothing in the database or the CLI changes. Cost: no last-used time, and the token is administered where the file is generated, not in doorstep.

### The token itself as a secret reference

Reading the token from `_env` or `_file` like other secrets is simpler for the generator but puts a working credential in doorstep's pod, which a hash does not.

### Reusable names for database tokens

Allowing a revoked name to be reused would allow rotation, but a person would still see each new token. Reuse in the database would also blur the audit log, which a configured token accepts deliberately (see Consequences).

## Consequences

- A configured token is as strong as the file system and whatever writes the file; anyone who can write it can mint a token with that role.
- A database outage still fails token authentication before the configured tokens are checked, as it does today.
- Unknown well-formed tokens cost one small file read per configured token.
- Every rotation of a configured token, and a database token that had its name before, are the same `token:<name>` in the audit log. The name stands for the client, not for one secret; rotations are recorded where the file is generated.
- Rotation is not revocation for work already authorized: the merge recheck asks whether the file holds a valid hash, not the hash the request used, so a merge requested with the old token in the seconds before a rotation still completes. Delete the file to revoke at once.
