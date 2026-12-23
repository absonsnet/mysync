#!/usr/bin/env bash
# Publish this side's GitHub Release assets.
#
# Presentation rule (owner decision, Dec 22 2026): the two trains stay
# independent for control — either side can release alone — but when both
# sides release the SAME version number, they share one combined
# "MySync vX.Y.Z" release page. Whichever workflow runs second appends its
# assets and notes section to the release the first one created.
# A single-side release keeps its distinct "Extension vX" / "Server vX"
# title on its own tag.
#
# Usage: release.sh <extension|server> <version>   (assets in dist/)
set -euo pipefail
side="$1"; version="$2"
repo="${GITHUB_REPOSITORY:?}"
export GH_TOKEN="${GH_TOKEN:?}"

# Avoid SHA256SUMS asset-name collision inside a combined release.
if [ -f dist/SHA256SUMS ]; then mv dist/SHA256SUMS "dist/SHA256SUMS-${side}.txt"; fi

tag_exists() { gh api "repos/${repo}/git/ref/tags/$1" >/dev/null 2>&1; }
release_exists() { gh release view "$1" --repo "$repo" >/dev/null 2>&1; }

# Combine only for a genuine joint release: both tags exist AND neither
# side already published its own separate release page for this version
# (e.g. server-v1.4.1 shipped alone yesterday; ext-v1.4.1 today must not
# spawn a half-empty combined page beside it).
if tag_exists "ext-v${version}" && tag_exists "server-v${version}" \
   && ! release_exists "ext-v${version}" && ! release_exists "server-v${version}"; then
  rel_tag="v${version}"; title="MySync v${version}"
else
  if [ "$side" = extension ]; then rel_tag="ext-v${version}"; title="Extension v${version}";
  else rel_tag="server-v${version}"; title="Server v${version}"; fi
fi

marker="<!-- mysync-release:${side}:${version} -->"
if [ "$side" = extension ]; then
  section="${marker}
## Extension ${version}
Chrome and Firefox packages below; also published to the Chrome Web Store and Firefox Add-ons (store review applies)."
else
  section="${marker}
## Server ${version}
Server binaries below; production deploys from the \`server-v${version}\` tag."
fi

if gh release view "$rel_tag" --repo "$repo" >/dev/null 2>&1; then
  body="$(gh release view "$rel_tag" --repo "$repo" --json body -q .body)"
  if ! printf '%s' "$body" | grep -qF "$marker"; then
    printf '%s\n\n%s\n' "$body" "$section" > /tmp/release-notes.md
    gh release edit "$rel_tag" --repo "$repo" --title "$title" --notes-file /tmp/release-notes.md
  fi
else
  printf '%s\n\nSee [CHANGELOG](https://github.com/%s/blob/main/docs/CHANGELOG.md) for details.\n' "$section" "$repo" > /tmp/release-notes.md
  gh release create "$rel_tag" --repo "$repo" --title "$title" \
    --target "${GITHUB_SHA:?}" --notes-file /tmp/release-notes.md
fi
gh release upload "$rel_tag" --repo "$repo" --clobber dist/*
echo "Published ${title} (${rel_tag}) with ${side} assets."
