# 0023: One-release schema compatibility

- Status: Accepted
- Date: 2026-11-24

## Context

A doorstep binary used to refuse to start when the database schema was newer than its newest embedded migration (`store.ErrDatabaseNewer`). That is safe, but it breaks two things self-hosting depends on ([ADR 0022](0022-self-hosting-follows-main.md)):

- During a rolling update the new pod migrates the database before it is ready, while the old pod keeps running. If the old pod restarts in that window, it cannot start.
- The escape hatch, reverting the pin commit so Argo CD restores the previous image, fails for any release that added a migration.

Keeping migrations backward compatible for one release means nothing if the previous binary cannot start against the migrated schema. Removing the check entirely would let an arbitrarily old binary run against a schema it does not understand.

## Decision

1. Migration `00012_schema_compatibility.sql` creates a single-row table `schema_compatibility (min_binary_schema bigint)` seeded with `12`: the compatibility floor, the oldest newest-migration a binary may know and still run against this database.
2. On startup, when the database is ahead of the binary's newest embedded migration, `serve` and `migrate` start in compatibility mode if that migration is at least `min_binary_schema`: nothing is applied and a warning logs `database_version`, `binary_version` and `min_binary_schema`. `doorstep migrate status` prints a one-line note above the table. Otherwise, or when the table or row is missing, they fail with `ErrDatabaseNewer` and the message names the floor.
3. A release is a deployed version: for the project's own install, every commit merged into `main` ([ADR 0022](0022-self-hosting-follows-main.md)). Migrations are expand/contract: release N adds and dual-writes, release N+1 may remove what N no longer uses, so a contract step merges only after the expand it depends on has been deployed. A migration that removes or narrows something is a contract step, named `NNNNN_contract_<description>.sql`, and raises the floor with `UPDATE schema_compatibility SET min_binary_schema = <n>`, where `n` is the newest migration of the version deployed before it.
4. A Go test in `internal/store` (no database needed, runs in `just check`) enforces this for migrations newer than `00011`: a file that drops anything, renames, changes a column type, sets `NOT NULL`, truncates, adds a `UNIQUE`, `PRIMARY KEY`, `FOREIGN KEY` or `EXCLUDE` constraint to an existing table, or adds a `NOT NULL` column without `DEFAULT` must be a contract file; a contract file must update the floor; the floor must be at least 12, at least the floor set by earlier files, and below the file's own version. Not flagged: a `DROP CONSTRAINT` re-added under the same name as a `CHECK` in the same file (how enumeration values are added), `DROP NOT NULL` and `DROP EXPRESSION`. [database.md](../database.md#compatibility-across-one-release) lists exactly what the test covers.
5. What a regular expression cannot see is a review checklist in [database.md](../database.md#compatibility-across-one-release): whether a replaced enumeration `CHECK` narrows, values old readers cannot parse, new unique indexes, backfills, and the `Doorstep-Migration: true` trailer. CI fails a pull request that changes `internal/store/migrations` when none of its commits carries the trailer.
6. Migrations `00001` to `00011` predate the policy and are grandfathered.

## Options considered

- **Keep the hard failure.** Rejected: the rolling update and the escape hatch fail for every release with a migration.
- **Remove the check.** Rejected: any old binary would run against any newer schema.
- **A compatibility floor in the database (chosen).** One table, one query on the rare path, and it fails closed: a binary that predates the table, or a floor above the binary, still refuses to start.
- **Run the previous release's queries against the new schema in CI.** Rejected as too heavy; the lint and checklist catch the common cases.
- **Lint every `DROP CONSTRAINT` and `ADD CONSTRAINT`.** Rejected: enumeration values are added by replacing a `CHECK`, an expand step; flagging it would train people to ignore the lint. Whether a replaced `CHECK` narrows is left to review.

## Consequences

- The previous release runs against the migrated schema, so a rolling update survives an old pod restart and a git revert restores a working version.
- The guarantee is exactly one release back. The floor is a hand-set lower bound, not a release counter: any binary at or above it starts in compatibility mode however many expand-only releases behind it is, but running more than one release behind is unsupported and untested.
- Binaries older than `00012` have no compatibility mode and keep failing against a newer schema. Reverting the release that ships `00012`, or an old pod restarting during its rollout, fails, and that upgrade needs the backup-and-restore path.
- Contract steps are visible in file names and reviews, and each deliberately drops support for older binaries.
