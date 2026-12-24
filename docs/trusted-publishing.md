# Publishing from CI without a stored token

A CI job can publish with the identity token its platform issues for that one job, instead of a pubpkg token kept in the CI system's secrets. There is nothing to leak, rotate or forget: the token names the repository and ref it was issued for, is signed by the platform, and expires in minutes.

It works with any platform that issues OpenID Connect tokens to jobs: GitHub Actions, GitLab CI, Buildkite, CircleCI and others, including self-hosted GitHub Enterprise and GitLab.

## How it works

1. You write a rule: *jobs of this repository, on these refs, may publish this package as this user.*
2. The job asks its platform for an identity token whose audience is your pubpkg server.
3. The job gives that token to `dart pub` as it would a pubpkg token.
4. pubpkg checks the signature against the platform's published keys, checks the audience and expiry, and compares the token's claims with your rules.

The job then has what a `publish` token of the rule's user, limited to the rule's packages, would have. That user still needs publish access to the package in the usual way.

## Setting it up

Create a user for CI and give it access:

```sh
pubpkg user create --email ci@example.com --name "Release jobs"
pubpkg grant add --packages acme_ui --user ci@example.com --level publish
```

Add a rule to the configuration file and restart:

```yaml
server:
  public_url: https://pub.example.com

publish:
  trusted:
    - issuer: https://token.actions.githubusercontent.com
      claims:
        repository: acme/acme_ui
        ref: refs/tags/v*
      user: ci@example.com
      packages: acme_ui
```

| Field | Meaning |
| --- | --- |
| `issuer` | The platform's token issuer. pubpkg fetches its signing keys from there, so the server must be able to reach it. |
| `audience` | What the token must be issued for. Defaults to `server.public_url`. A token issued for another service is refused. |
| `claims` | Every one must match the token. `*` stands for any run of characters. At least one is required. |
| `user` | The pubpkg user the job publishes as. Disabling this user stops the rule at once. |
| `packages` | The package, or a pattern such as `acme_*`, the job may publish. |

**Be specific in `claims`.** The issuer of GitHub.com signs tokens for every repository on GitHub. A rule with only `repository_owner: acme` trusts every repository of that organisation, including any a member can create; a rule that matched everything would let anyone publish, and is refused at startup. Name the repository, and restrict the ref to release tags or a protected branch. On GitHub, also consider the `environment` claim with a protected environment, and `job_workflow_ref` to name the workflow file.

## GitHub Actions

```yaml
jobs:
  publish:
    runs-on: ubuntu-latest
    permissions:
      id-token: write   # lets the job ask for an identity token
      contents: read
    steps:
      - uses: actions/checkout@v4
      - uses: dart-lang/setup-dart@v1
      - name: Get an identity token for pubpkg
        run: |
          token=$(curl -sS -H "Authorization: bearer $ACTIONS_ID_TOKEN_REQUEST_TOKEN" \
            "$ACTIONS_ID_TOKEN_REQUEST_URL&audience=https://pub.example.com" | jq -r .value)
          echo "::add-mask::$token"
          echo "PUBPKG_TOKEN=$token" >> "$GITHUB_ENV"
      - run: dart pub token add https://pub.example.com --env-var PUBPKG_TOKEN
      - run: dart pub publish --force
```

Claims worth matching: `repository`, `ref`, `ref_type`, `environment`, `job_workflow_ref`, `repository_owner_id`.

## GitLab CI

```yaml
publish:
  image: dart:stable
  rules:
    - if: $CI_COMMIT_TAG
  id_tokens:
    PUBPKG_TOKEN:
      aud: https://pub.example.com
  script:
    - dart pub token add https://pub.example.com --env-var PUBPKG_TOKEN
    - dart pub publish --force
```

```yaml
publish:
  trusted:
    - issuer: https://gitlab.com          # or your own GitLab's address
      claims:
        project_path: acme/acme_ui
        ref_type: tag
        ref_protected: "true"
      user: ci@example.com
      packages: acme_ui
```

Claims worth matching: `project_path`, `ref`, `ref_type`, `ref_protected`, `environment`.

## When a job is refused

The client is told only that the token is not valid. The reason is in pubpkg's log, as a warning beginning `identity token refused`, with the token's issuer, subject and audience:

- **the token did not verify**: expired, wrong issuer, or not signed by that issuer. A job that waits a long time between getting the token and publishing can run past its expiry.
- **the token matches no trusted publishing rule**: compare the claims with the rule. The audience must match exactly.
- **the matching rule's user does not exist or is disabled.**

If the issuer cannot be reached, the job gets a server error instead and may try again.

## What is recorded

A publish from a job is recorded in the audit log under the rule's user, with a `workload` detail holding the issuer and the claims that matched, such as `repository=acme/acme_ui ref=refs/tags/v1.4.0`.

## Limits

- Rules live in the configuration file; changing them needs a restart.
- A token can be used any number of times until it expires, which platforms set to a few minutes.
- The same token also works for `pubpkg docs upload`, but not for the management API or the web interface.
