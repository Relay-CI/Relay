# Release And Versioning Plan

## Versioning

Relay should use semantic versioning:

- `MAJOR`: breaking API, config, or deploy behavior changes
- `MINOR`: new buildpacks, new APIs, backward-compatible features
- `PATCH`: fixes, docs corrections, security hardening without breaking contracts

## Release Units

The repo contains two operator-facing deliverables:

- `relayd`
- `relay` CLI
- `station` runtime for the experimental backend

Releases should publish these together unless there is a strong reason to split them.

## Beta And Stable

`auto-release.yml` publishes both channels.

1. **Beta.** Every push to `main` that changes more than `.md`, `.gitignore` or `.gitattributes` publishes the next beta, such as `v0.1.149-beta.1`. It is a GitHub prerelease and has the npm tag `beta`, so nobody receives it by default.
2. **Test it.** `npm install -g @relay-org/relay@beta` and `relay agent install --beta`.
3. **Stable.** On GitHub open **Actions -> Auto Release -> Run workflow**. Leave the field empty for the newest beta, or name one. The workflow rebuilds the same source as `v0.1.149` and publishes it as the latest release.

Betas count towards the next patch release. For a minor or major release, push a first tag such as `v0.2.0-beta.0` before the change; the next push to `main` continues with `v0.2.0-beta.1`.

`scripts/next-version.mjs` chooses the versions. The commit with the version number is reachable from its tag. Only stable versions are also recorded on `main`.

## Tag Format

```text
v0.1.149-beta.1
v0.1.149
v0.2.0
```

## Release Checklist

1. Ensure docs match the current agent and CLI behavior.
2. Run `go build` in `relayd/`.
3. Run `go build` in `station/`.
4. Build a release folder with `relayd` and a platform-matched `station` side by side, for example via `./scripts/build-relayd-with-station.ps1`.
5. Verify the CLI command paths touched by the release.
6. Run framework smoke checks for affected buildpacks.
7. Confirm no secrets, logs, databases, or local binaries are staged.
8. Verify npm trusted publishing settings for both `@relay-org/relay` and `@relay-org/relay-mcp`.
9. Create a changelog summary.
10. Test the beta, then run the workflow to promote it.

## npm Trusted Publishing

Relay publishes two npm packages from GitHub Actions:

- `@relay-org/relay`
- `@relay-org/relay-mcp`

Trusted publisher settings are package-specific on npmjs.com and must be configured for each package.

Required values for `@relay-org/relay-mcp`:

- Organization/user: `Relay-CI`
- Repository: `Relay`
- Workflow filename: `auto-release.yml`
- Environment: `npm-publish` (when workflow uses an environment)

If publish fails with:

`E404 Not Found - PUT https://registry.npmjs.org/@relay-org%2frelay-mcp`

it usually means the package trusted publisher mapping does not match the workflow that is trying to publish.

Note: npm allows one trusted publisher connection per package. If multiple workflows publish the same package, use one trusted workflow or use granular token auth for the alternate workflow.

## Changelog Structure

Each release should summarize:

- Added
- Changed
- Fixed
- Security

## Production Gates

Do not cut a production-marked release unless:

- CORS is configured explicitly
- secrets handling is documented
- plugin mutation policy is documented
- rollback behavior is tested
- image retention behavior is verified
- station limitations are documented if the release exposes the experimental engine
