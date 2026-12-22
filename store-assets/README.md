# Store assets

Screenshots (1280x800 PNG) rendered from the real extension/server UI with
generic sample data. `captions.json` lists them in display order.

Firefox AMO previews sync automatically: pushing changes under
`store-assets/**` to main, or an extension release, runs
`.github/scripts/amo-previews.mjs`, which replaces the AMO listing
previews with these files. Chrome Web Store images are dashboard-only
(no API) — upload these same files there manually.
