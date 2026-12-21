# Building MySync from source

This file is included in the AMO source submission. The shipped
extension JavaScript is minified with webpack; everything needed to
reproduce the exact store packages is in this source tree.

## Requirements

- Node.js 20+ and npm (extension packaging only)
- Go 1.25+ (server only)

## Extension (Chrome + Firefox)

```sh
cd extension
npm ci
npm run version:check     # manifests must match package.json version
npm run build:chrome      # -> extension/dist-chrome
npm run build:firefox     # -> extension/dist-firefox
npx addons-linter dist-firefox
```

Zip the *contents* of `dist-chrome/` / `dist-firefox/` (manifest.json
at the zip root) for store submission, or from the repo root:

```sh
make extension-package    # dist/mysync-{chrome,firefox}-<version>.zip
make extension-source     # dist/mysync-source-<version>.zip (this source)
```

Version source of truth is `extension/package.json`;
`npm run version:sync` writes it into all manifests and the lockfile.

## Server

```sh
cd server
CGO_ENABLED=0 go build -o mysync-server ./cmd
go test ./...
```

Or `make server` / `make server-all` (cross-compiled release binaries)
from the repo root. Configuration is documented in the repository README
and `.env.example` (https://github.com/absonsnet/mysync) — neither is
needed to reproduce the extension packages above.
