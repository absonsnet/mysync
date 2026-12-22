// Sync Firefox AMO listing previews from store-assets/screenshots.
// Uses AMO API v5 with JWT (HS256) auth from AMO_JWT_ISSUER/AMO_JWT_SECRET.
// Replaces all existing previews with captions.json order. Fails loudly.
import crypto from 'node:crypto';
import fs from 'node:fs';
import path from 'node:path';

const GUID = process.env.AMO_ADDON_GUID || 'tabsync@mysync.com';
const issuer = process.env.AMO_JWT_ISSUER;
const secret = process.env.AMO_JWT_SECRET;
if (!issuer || !secret) { console.error('Missing AMO_JWT_ISSUER/AMO_JWT_SECRET'); process.exit(1); }

function jwt() {
  const b64 = (o) => Buffer.from(JSON.stringify(o)).toString('base64url');
  const now = Math.floor(Date.now() / 1000);
  const head = b64({ alg: 'HS256', typ: 'JWT' });
  const body = b64({ iss: issuer, jti: crypto.randomUUID(), iat: now, exp: now + 240 });
  const sig = crypto.createHmac('sha256', secret).update(`${head}.${body}`).digest('base64url');
  return `${head}.${body}.${sig}`;
}
async function api(method, urlPath, body, isForm = false) {
  const res = await fetch(`https://addons.mozilla.org/api/v5${urlPath}`, {
    method,
    headers: { Authorization: `JWT ${jwt()}`, ...(isForm ? {} : { 'Content-Type': 'application/json' }) },
    body: isForm ? body : body ? JSON.stringify(body) : undefined,
  });
  const text = await res.text();
  if (!res.ok) throw new Error(`${method} ${urlPath} -> ${res.status}: ${text.slice(0, 400)}`);
  return text ? JSON.parse(text) : null;
}
const enc = encodeURIComponent(GUID);
process.on('unhandledRejection', (e) => {
  console.error(`::error::AMO preview sync failed: ${e && e.message ? e.message : e}`);
  process.exit(1);
});
async function main() {
  const captions = JSON.parse(fs.readFileSync('store-assets/captions.json', 'utf8'));
  const existing = await api('GET', `/addons/addon/${enc}/previews/`);
  const old = existing.results || [];
  console.log(`Existing previews: ${old.length}`);
  for (const p of old) {
    await api('DELETE', `/addons/addon/${enc}/previews/${p.id}/`);
    console.log(`Deleted preview ${p.id}`);
  }
  let position = 0;
  for (const item of captions) {
    const file = path.join('store-assets/screenshots', item.file);
    const form = new FormData();
    form.append('image', new Blob([fs.readFileSync(file)], { type: 'image/png' }), item.file);
    form.append('position', String(position));
    const created = await api('POST', `/addons/addon/${enc}/previews/`, form, true);
    console.log(`Uploaded ${item.file} as preview ${created.id} at position ${position}`);
    if (item.caption) {
      await api('PATCH', `/addons/addon/${enc}/previews/${created.id}/`,
        { caption: { 'en-US': item.caption } });
      console.log(`Caption set: ${item.caption}`);
    }
    position++;
  }
  const after = await api('GET', `/addons/addon/${enc}/previews/`);
  console.log(`Done. Previews now: ${(after.results || []).length}`);
  if ((after.results || []).length !== captions.length) {
    console.error('Preview count mismatch after sync'); process.exit(1);
  }
}
main().catch((e)=>{ console.error(`::error::AMO preview sync failed: ${e&&e.message?e.message:e}`); process.exit(1); });
