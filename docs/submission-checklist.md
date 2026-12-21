# Store submission checklist — MySync 1.3.0

Do the server deploy first (see release-checklist.md). Then, per store:

## Build the packages (from a clean checkout of the release tag)

```bash
make test                  # Go tests + extension jest — must be green
make lint                  # vet + gofmt + version check + addons-linter
make extension-package     # dist/mysync-chrome-1.3.0.zip
                           # dist/mysync-firefox-1.3.0.zip
make extension-source      # dist/mysync-source-1.3.0.zip (AMO source)
```

The packaging target verifies each zip's manifest (Chrome zip contains
the service-worker manifest, Firefox zip the gecko manifest, both at the
`package.json` version). Sanity-check by hand anyway:

```bash
unzip -p dist/mysync-chrome-1.3.0.zip manifest.json | head -20
unzip -p dist/mysync-firefox-1.3.0.zip manifest.json | head -20
cd extension && npx addons-linter ../dist/mysync-firefox-1.3.0.zip
```

Version must be identical in `extension/package.json`, all three
manifests, and the git tag (`v1.3.0`); `npm run version:check` enforces
the first part, the release workflow enforces the tag.

## Screenshots to capture (not in repo — capture from the real 1.3.0 build)

Capture at the store-recommended sizes (Chrome Web Store: 1280×800 or
640×400; AMO accepts the same). Use a demo account with innocuous tabs —
no personal URLs/titles, no real server hostname if it is private.

1. Popup open showing two devices' tabs grouped by window, search box
   visible.
2. Options → Setup, connected state (server, device name, pairing
   methods).
3. Options → Bookmarks with the local tree and sync status.
4. Options → History timeline with search results.
5. Options → Sync/status + quota panel.
6. (Optional) Pairing-code generation on one browser and entry on
   another, side by side.

Also needed: 128×128 icon (already in `extension/icons/icon-128.png`);
Chrome small promo tile 440×280 only if you want featuring eligibility —
optional, skip unless designed.

## Chrome Web Store

1. Developer dashboard → MySync → Package → upload
   `dist/mysync-chrome-1.3.0.zip`.
2. Store listing: name/short/long description from `listing.md`,
   screenshots above, category, homepage, support email.
3. Privacy tab: single-purpose statement, per-permission justifications,
   and data-use disclosures from `listing.md`; privacy policy URL →
   docs/PRIVACY.md (repo link or hosted copy).
4. Distribution: visibility/regions as before; submit for review.
5. After approval, install the store build on a clean profile and pair it
   against the production server before announcing.

## Firefox AMO

1. Developer hub → MySync → Upload new version →
   `dist/mysync-firefox-1.3.0.zip`.
2. Upload source code when prompted: `dist/mysync-source-1.3.0.zip`
   (minified submission). Build instructions are in its `docs/BUILDING.md`.
3. Listing text/screenshots from `listing.md`; privacy policy link;
   data-collection declaration is already in the manifest
   (`bookmarksInfo`, `browsingActivity`).
4. Notes for reviewers: how to pair (throwaway invite on the public
   instance, or local `DEV_MODE=true` server — see `listing.md`).
5. After approval, install from AMO on a clean profile and pair against
   production before announcing.

## After both stores approve

- Confirm auto-update reaches an installed 1.2.0 profile (or note the
  manual-update path in the announcement).
- Revoke any reviewer/test devices created for submission.
- Watch server logs for 401s from old versions and realtime connection
  errors for the first days.
