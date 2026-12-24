# Upgrading

## The procedure

1. **Read the release notes** of every version between yours and the new one, for changed defaults and removed settings.
2. **Back up** ([operations.md](operations.md#backup-and-restore)). An upgrade changes the database, and there is no downgrade.
3. **Replace the binary or image and restart.** The server upgrades its database when it starts and logs each step. Until it has finished, `/readyz` does not answer.
4. **Check** `/readyz`, the log for warnings, and that `dart pub get` works for one project.

With PostgreSQL, S3 and several processes, restart them one at a time. The first new process upgrades the database while the old ones keep serving. The intent is that old processes keep working against the upgraded database for the time a rolling restart takes, from one minor version to the next; the release notes say when a release needs everything stopped first. Do not skip minor versions in a rolling upgrade.

## Going back

An older version refuses to start on a database that a newer one has upgraded, and says so, instead of running against tables it does not understand. To go back, restore the backup you made in step 2. Whatever was published in between has to be published again.

## What may change, and when

See [stability.md](stability.md). In short: breaking changes come only with a new major version, and the release notes of every version say what changed.

## Moving to another machine

Stop the server, make a backup, restore it on the new machine with the same configuration, and point the address at it. Keep `server.public_url` the same: it is written into `pubspec.lock` files and into the token stores of every developer and CI system.

## Changing storage

- **A directory to S3:** copy the directory's contents into the bucket under the same names (keeping the prefix you configure), then switch `storage.driver`. `aws s3 sync` or `mc mirror` does it.
- **SQLite to PostgreSQL:** there is no converter. Start a new server and publish the packages again.
