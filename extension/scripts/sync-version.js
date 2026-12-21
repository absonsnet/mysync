#!/usr/bin/env node
// Single source of truth for the MySync version: extension/package.json.
//
//   node scripts/sync-version.js          write that version into all
//                                         three manifests + package-lock
//   node scripts/sync-version.js --check  fail (exit 1) if any of those
//                                         files disagrees (CI gate)
//
// Server and extension share one version; git tags are vX.Y.Z unified.
// To release: bump package.json, run this script, commit, tag vX.Y.Z.
const fs = require('fs');
const path = require('path');

const root = path.resolve(__dirname, '..');
const pkgPath = path.join(root, 'package.json');
const pkg = JSON.parse(fs.readFileSync(pkgPath, 'utf8'));
const version = pkg.version;
if (!/^\d+\.\d+\.\d+$/.test(version)) {
  console.error(`package.json version "${version}" is not X.Y.Z`);
  process.exit(1);
}

const targets = [
  'manifest.json',
  'manifest.chrome.json',
  'manifest.firefox.json',
  'package-lock.json'
];

const check = process.argv.includes('--check');
let drift = false;

for (const name of targets) {
  const file = path.join(root, name);
  if (!fs.existsSync(file)) {
    console.error(`${name}: missing`);
    drift = true;
    continue;
  }
  const data = JSON.parse(fs.readFileSync(file, 'utf8'));
  const spots = [['version', data.version]];
  if (name === 'package-lock.json' && data.packages && data.packages['']) {
    spots.push(['packages[""].version', data.packages[''].version]);
  }
  for (const [where, found] of spots) {
    if (found !== version) {
      if (check) console.error(`${name} ${where}: ${found} != package.json ${version}`);
      drift = true;
    }
  }
  if (!check) {
    let changed = false;
    if (data.version !== version) { data.version = version; changed = true; }
    if (name === 'package-lock.json' && data.packages && data.packages['']) {
      if (data.packages[''].version !== version) {
        data.packages[''].version = version;
        changed = true;
      }
      if (data.packages[''].license !== pkg.license) {
        data.packages[''].license = pkg.license;
        changed = true;
      }
    }
    if (changed) {
      fs.writeFileSync(file, JSON.stringify(data, null, 2) + '\n');
      console.log(`${name}: updated to ${version}`);
    }
  }
}

if (check && drift) {
  console.error('Version drift detected. Run: npm run version:sync');
  process.exit(1);
}
console.log(`Version ${version} ${check ? 'consistent everywhere' : 'synced'}.`);
