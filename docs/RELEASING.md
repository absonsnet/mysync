# Releasing MySync

Extension and server can be released **separately**, on independent version
numbers. Publishing one never publishes or deploys the other, so untested
work on `main` cannot ride along with a critical release of either side.
The independence is about control, not presentation: when both sides ship
together **with the same version number**, they share one combined
"MySync vX.Y.Z" GitHub Release page (both asset sets, unified notes) —
whichever workflow finishes second appends to the release the first
created. A single-side release keeps its distinct "Extension vX" /
"Server vX" title. So for a joint release, bump both sides to the same
number and push both tags.

## Versioning

Both sides use plain semver `x.y.z`, managed independently:

- **z (patch)** — bug fixes, no behaviour change for users.
- **y (minor)** — features, or behaviour changes that stay compatible.
- **x (major)** — only when the project owner says so.

The displayed version never contains the words "ext" or "server". Git tags
carry a routing prefix so automation knows which train a release belongs
to; the prefix is not part of the version:

| Train     | Tag           | Version shown | Source of truth            |
|-----------|---------------|---------------|----------------------------|
| Extension | `ext-v1.3.0`  | `1.3.0`       | `extension/package.json`   |
| Server    | `server-v1.3.0` | `v1.3.0`    | the tag itself             |

Compatibility rule that makes separate trains safe: the server must keep
working with the previous extension version, and the extension with the
previous server version.

## Extension release (automatic store publish)

1. Bump `extension/package.json`, run `npm run version:sync` in
   `extension/`, update `docs/CHANGELOG.md`, commit, merge to `main`.
2. Tag and push:

   ```bash
   git tag -a ext-v1.3.0 -m "Extension v1.3.0"
   git push origin ext-v1.3.0
   ```

3. `.github/workflows/extension-release.yml` runs automatically: tests,
   Chrome/Firefox/source zips with in-zip manifest verification, GitHub
   Release, then publish to the Chrome Web Store (API v2, 100% on
   approval) and Firefox AMO (listed channel, source archive attached).
   Store review still applies; "published" means submitted.

The tag must equal `ext-v` + the `package.json` version or the workflow
fails before anything is submitted. Never delete and re-push a release
tag; bump to a fresh patch version instead.

## Server release (automatic production deploy)

1. Merge the tested server change to `main`, update `docs/CHANGELOG.md`.
2. Tag and push:

   ```bash
   git tag -a server-v1.3.0 -m "Server v1.3.0"
   git push origin server-v1.3.0
   ```

3. `.github/workflows/server-release.yml` runs automatically: tests,
   cross-compiled binaries, GitHub Release, then an HMAC-signed call to
   the production deploy webhook. The webhook receiver only accepts
   `server-vX.Y.Z` refs and passes the tag to the deploy script
   (`~/scripts/mysync_deploy.sh` on the VPS), which checks out that exact
   tag, builds to a temporary binary, backs up the live binary, swaps,
   restarts, verifies `/healthz` reports the new version and commit, and
   rolls back on failure. The workflow then verifies the public healthz.

`main` is integration only: nothing deploys or publishes from it.

## Hotfix while the other side has untested work

Example: untested server work sits on `main`, the extension needs an
urgent fix.

```bash
git checkout -b hotfix/ext-1.3.1 ext-v1.3.0   # last extension release
# apply/cherry-pick only the extension fix, bump patch, version:sync
git tag -a ext-v1.3.1 -m "Extension v1.3.1"
git push origin ext-v1.3.1                    # stores publish; server untouched
# afterwards merge the hotfix back into main
```

The reverse (server hotfix from the last `server-v*` tag) works the same
way and cannot publish an extension.

## One-time setup

### GitHub Actions secrets

Repository → Settings → Secrets and variables → Actions:

| Secret | Used by | Where it comes from |
|--------|---------|---------------------|
| `CHROME_PUBLISHER_ID` | extension | Chrome Web Store Developer Dashboard → Account → Publisher settings (UUID) |
| `CHROME_EXTENSION_ID` | extension | the item ID, `madkfoojcgjaiblgnleeepodmoaofldh` |
| `CHROME_CLIENT_ID` | extension | Google Cloud OAuth client (Chrome Web Store API enabled) |
| `CHROME_CLIENT_SECRET` | extension | same OAuth client |
| `CHROME_REFRESH_TOKEN` | extension | OAuth consent flow for scope `https://www.googleapis.com/auth/chromewebstore`; consent screen must be in **Production** or the token expires in 7 days |
| `AMO_JWT_ISSUER` | extension | addons.mozilla.org → Developer Hub → API keys |
| `AMO_JWT_SECRET` | extension | same API key pair |
| `DEPLOY_WEBHOOK_SECRET` | server | random secret; must match the webhook receiver config on the VPS |

### VPS

No new server environment variables are needed. On the VPS:

1. Update `~/scripts/mysync_deploy.sh` and the webhook receiver config on
   the VPS (both live outside this repo, per the VPS layout): the receiver
   regex accepts only `^refs/tags/server-v[0-9]+\.[0-9]+\.[0-9]+$`, passes
   the payload `ref` as the script's first argument, and its HMAC secret
   equals the GitHub `DEPLOY_WEBHOOK_SECRET`. The script validates the
   tag, checks it out instead of `main`, and rolls back on healthz
   failure. Restart the webhook receiver.
2. Remove the repository's direct GitHub webhook (Settings → Webhooks)
   that points at `/deploy`. Deploys now arrive only from the tested
   `server-release` workflow; a direct webhook would fire in parallel,
   before tests pass. (Extension tags can no longer trigger it either
   way: the receiver regex only accepts `server-vX.Y.Z`.)
