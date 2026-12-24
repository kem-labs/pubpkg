# Security Policy

pubpkg stores private source code and controls who may publish packages that other people's builds depend on. Security reports are taken seriously.

## Supported versions

pubpkg has not had a stable release yet. Until 1.0, only the latest release receives security fixes.

## Reporting a vulnerability

**Do not open a public issue for a security problem.**

Report it privately through GitHub: on the repository page, open the **Security** tab and choose **Report a vulnerability**. This creates a private advisory visible only to you and the maintainers.

Please include:

- the version or commit you tested,
- how to reproduce the problem,
- what an attacker could do with it.

## What to expect

- An acknowledgement within 5 working days.
- An assessment and, if the report is confirmed, a planned fix and release date.
- Credit in the release notes, unless you prefer otherwise.

Please give the maintainers reasonable time to release a fix before disclosing the problem publicly.

## Scope

Examples of what is in scope:

- reading or downloading a package without permission,
- publishing, replacing or deleting a package version without permission,
- obtaining or forging access tokens,
- making the server read or write files outside its data directories,
- making the server send requests to hosts it was not configured to reach,
- crashing or exhausting the server with a crafted request or archive.

Vulnerabilities in a dependency are in scope when they can be reached through pubpkg.
