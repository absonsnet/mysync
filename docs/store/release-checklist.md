# Release checklist — MySync 1.3.0

> Extension and server now release separately with automatic store
> publish / production deploy on tag — see
> [docs/RELEASING.md](../RELEASING.md). This checklist remains the
> one-time 1.3.0 sequence (screenshots, listing, first submissions).

Order matters: **server first, then tag, then stores.** The new server is
backward-compatible with the published 1.2.0 extension (sync, invite,
email pairing, and code redemption keep working), while the new extension
expects server behaviour that only the new server has (authenticated
pairing-code generation, token rotation, realtime propagation). Deploying
the extension first would strand users; deploying the server first
strands nobody.

## 1. Deploy the server (production instance)

Before restarting, check the live env — the new server must not
crash-loop on legacy settings, and two settings decide whether the
security fixes actually bite:

- `DEV_MODE` must be unset/false. If it is `true` on the public instance,
  anyone can pair as any email — turn it off before anything else.
- `ALLOWED_ORIGINS`: a legacy `*` is now ignored with a startup warning
  (extension origins still work). Remove it; leave empty or list exact
  origins.
- `TRUST_PROXY=true` behind nginx (which must append `X-Forwarded-For` —
  see `deploy/nginx-mysync.conf`), and the server port must not be
  directly reachable, or rate-limit IPs and the `/metrics` gate can be
  spoofed.
- SMTP really configured (not `.env.example` placeholders), or email
  pairing will correctly start failing closed with 503 — warn users or
  fix SMTP first.
- `JWT_SECRET` 32+ chars recommended; shorter only warns (rotating it
  unpairs everyone — schedule separately if needed).

Then:

```bash
./mysync-server backup --out pre-1.3.0-backup.db   # or volume snapshot
# deploy new binary / docker compose up -d --build
curl https://<your-host>/healthz                   # status ok, new version
```

Verify from the outside: pairing-code generation without a token returns
401; magic-link with SMTP returns no token in the response; realtime
connects (extension options status / server log); an installed 1.2.0
extension still syncs tabs/bookmarks/history. Known, accepted break:
1.2.0 cannot *generate* pairing codes against the new server (401) until
users update — announce this with the release.

## 2. Tag the release

Only after the server is live and verified:

```bash
git checkout main && git pull
# extension/package.json must already say 1.3.0; npm run version:check
git tag -a v1.3.0 -m "MySync v1.3.0"
git push origin v1.3.0
```

The tag triggers `.github/workflows/release.yml`: it refuses a tag that
does not match `package.json`, runs tests, builds the store zips, source
zip, server binaries, and `SHA256SUMS`, and publishes a GitHub Release.
Watch the run to green — the first Actions run of these workflows is part
of this release's verification. Never delete and re-push the tag; if
something is wrong, fix forward with v1.3.1.

## 3. Submit to the stores

Follow `submission-checklist.md` (packages, screenshots, listing copy
from `listing.md`, AMO source zip, reviewer pairing notes). Submit Chrome
and Firefox in the same sitting; approvals land independently.

## 4. Announce and monitor

- Release notes: use the 1.3.0 CHANGELOG entry; call out the pairing-code
  generation change for anyone still on 1.2.0 and the Firefox permission
  reduction (no more all-websites access at install).
- First days: watch server logs for auth 401/429 spikes, realtime
  disconnects, and quota/prune errors; confirm store auto-update reaches
  installed profiles.
- Revoke reviewer/test devices.

## Rollback

Server: restore the pre-release binary and, only if the schema or data
requires it, the pre-1.3.0 backup (stop server, replace DB file, delete
`-wal`/`-shm`, start). Additive migrations mean the old binary can usually
run on the new database. Extension: stores do not roll back — ship a
fixed higher version instead.
