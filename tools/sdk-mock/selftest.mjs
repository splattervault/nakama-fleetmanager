#!/usr/bin/env node
// Honesty check for the mock: drives a full player flow against a fresh in-process mock (an ephemeral port, never
// a running :8787 instance) and validates EVERY response against studio-api.json: the status must be one the
// operation lists, the body must match that status's schema, and an error's code must be in its x-error-codes.
// Places where the mock deliberately follows the API over the spec are listed in KNOWN_DEVIATIONS and
// reported (not failed). Any other mismatch fails the run (exit 1).
//
//   node selftest.mjs [--verbose] [--spec <studio-api.json>]
import { existsSync, readFileSync } from "node:fs";
import crypto from "node:crypto";
import { fileURLToPath } from "node:url";
import { startMock } from "./server.mjs";
import { validate, findOperation } from "./schema.mjs";

// The API description: --spec <file>, else studio-api.json next to this file, else the copy the repository already
// keeps at openapi/studio-api.json (the Node SDK). Paths are relative to this folder, never to the working directory.
const specAt = process.argv.indexOf("--spec");
const specCandidates = specAt > 0 && process.argv[specAt + 1]
  ? [process.argv[specAt + 1]]
  : [fileURLToPath(new URL("./studio-api.json", import.meta.url)), fileURLToPath(new URL("../../openapi/studio-api.json", import.meta.url))];
const specFile = specCandidates.find((f) => existsSync(f));
if (!specFile) {
  console.error("selftest: no API description found (studio-api.json next to selftest.mjs, or --spec <file>)");
  process.exit(2);
}
const spec = JSON.parse(readFileSync(specFile, "utf8"));
const verbose = process.argv.includes("--verbose");

// Deviations the mock reproduces on purpose (the API does this; the spec does not say so).
const KNOWN_DEVIATIONS = {
  "GET /store/catalog 304": "the API's weak ETag + If-None-Match on every JSON GET; spec lists only 200",
  "GET /player-auth/me 304": "the API's weak ETag on every JSON GET; spec lists no 304",
  "GET /store/me 304": "the API's weak ETag on every JSON GET; spec lists no 304",
  "GET /game-sessions/{id} 400": "Ts.ED's cast error for a non-numeric id (the API sends it); spec lists no 400"
};

let checks = 0;
let failures = 0;
const deviations = [];
const issued = new Set(); // every token/secret the mock handed out (must never show up in the request log)

function ok(cond, what) {
  checks++;
  if (!cond) { failures++; console.log("  FAIL " + what); } else if (verbose) console.log("  ok   " + what);
  return cond;
}

let base;
async function call(method, path, { body, token, headers = {}, expect, label, rawBody } = {}) {
  const h = { ...headers };
  if (token) h.Authorization = "Bearer " + token;
  let payload;
  if (rawBody !== undefined) payload = rawBody;
  else if (body !== undefined) { payload = JSON.stringify(body); h["Content-Type"] = "application/json"; }
  const res = await fetch(base + "/rest" + path, { method, headers: h, body: payload });
  const text = await res.text();
  let json;
  try { json = text ? JSON.parse(text) : undefined; } catch { json = undefined; }
  const name = label ?? `${method} ${path.split("?")[0]}`;
  const status = res.status;
  if (expect !== undefined) ok(status === expect, `${name}: status ${status} (expected ${expect})${status >= 400 && json ? " " + JSON.stringify(json) : ""}`);

  // --- spec check ---
  const found = findOperation(spec, method, path.split("?")[0]);
  if (!ok(!!found, `${name}: an operation in the spec`)) return { status, json, headers: res.headers };
  const resp = found.op.responses[String(status)];
  const devKey = `${method} ${found.template} ${status}`;
  if (!resp) {
    if (KNOWN_DEVIATIONS[devKey]) deviations.push(`${devKey}: ${KNOWN_DEVIATIONS[devKey]}`);
    else ok(false, `${name}: status ${status} is not listed for ${found.op.operationId}`);
  } else {
    const media = resp.content?.["application/json"];
    if (media) {
      ok(json !== undefined, `${name}: a JSON body for ${status}`);
      const errs = validate(spec, media.schema, json);
      ok(errs.length === 0, `${name}: body matches the ${status} schema${errs.length ? "\n       " + errs.join("\n       ") : ""}`);
      const codes = resp["x-error-codes"];
      if (codes && json && typeof json.error === "string") ok(codes.includes(json.error), `${name}: error "${json.error}" is listed for ${status} (${codes.join(",")})`);
    } else {
      ok(text === "", `${name}: no body for ${status}`);
    }
    for (const hname of Object.keys(resp.headers ?? {})) {
      if (hname === "Retry-After" || hname === "Cache-Control" || hname === "ETag") ok(res.headers.get(hname) !== null, `${name}: ${hname} header present`);
    }
  }
  if (status !== 304) {
    const cc = res.headers.get("cache-control");
    const expected = (found.template === "/player-auth/keys" || found.template === "/regions/areas") && status === 200 ? "private, max-age=300"
      : found.template === "/player-data/games/{game}/public" && status === 200 ? "public, max-age=30" : "no-store";
    ok(cc === expected, `${name}: Cache-Control ${cc} (expected ${expected})`);
  }
  if (json) for (const k of ["token", "refreshToken", "deviceSecret", "deviceCode"]) if (typeof json[k] === "string") issued.add(json[k]);
  return { status, json, headers: res.headers };
}
const control = async (method, path, body) => {
  const res = await fetch(base + "/__mock" + path, { method, headers: body ? { "Content-Type": "application/json" } : {}, body: body ? JSON.stringify(body) : undefined });
  return res.json();
};
const G = { gameId: 4242 };
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

async function main() {
  const mock = await startMock({ port: 0, host: "127.0.0.1", quiet: true });
  base = `http://127.0.0.1:${mock.port}`;
  console.log("selftest: mock on " + base);
  try {
    await flow(mock);
    await ttlFlow();
    await shortActivationFlow();
    await sessionsFlow();
  } finally {
    mock.server.close();
  }
  console.log(`\nselftest: ${checks} checks, ${failures} failures, ${deviations.length} known deviations (API over spec):`);
  for (const d of [...new Set(deviations)]) console.log("  - " + d);
  if (failures) { console.log("SELFTEST FAILED"); process.exit(1); }
  console.log("SELFTEST PASSED");
}

async function flow(mock) {
  console.log("1. guest");
  const guest = (await call("POST", "/player-auth/device/new", { body: { gameKey: mock.test.gameKey, displayName: "Guest One" }, expect: 200 })).json;
  ok(guest.player.newPlayer === true && /^svpd1_[A-Za-z0-9_-]{43}$/.test(guest.deviceSecret), "guest: new player + device secret format");
  const g2 = (await call("POST", "/player-auth/device", { body: { ...G, deviceSecret: guest.deviceSecret }, expect: 200 })).json;
  ok(g2.player.id === guest.player.id && g2.player.newPlayer === false, "device sign-in: same player");
  await call("POST", "/player-auth/device", { body: { ...G, deviceSecret: "svpd1_" + "A".repeat(43) }, expect: 401 });
  await call("POST", "/player-auth/device", { body: { ...G, deviceSecret: "nope" }, expect: 400 });
  await call("POST", "/player-auth/device/new", { body: { gameId: 4242, gameKey: mock.test.gameKey }, expect: 400 });
  await call("POST", "/player-auth/device/new", { body: { gameId: 999 }, expect: 404 });
  const me = (await call("GET", "/player-auth/me", { token: g2.token, expect: 200 })).json;
  ok(me.player.id === guest.player.id && me.game.gameKey === mock.test.gameKey && me.identities[0].provider === "device", "me: profile");
  await call("GET", "/player-auth/me", { expect: 401 });
  await call("GET", "/player-auth/me", { token: "abc.def.ghi", expect: 401 });

  console.log("2. keys + offline verification");
  const keys = (await call("GET", "/player-auth/keys", { expect: 200 })).json;
  const [hb, cb, sb] = g2.token.split(".");
  const header = JSON.parse(Buffer.from(hb, "base64url"));
  const claims = JSON.parse(Buffer.from(cb, "base64url"));
  const jwk = keys.keys.find((k) => k.kid === header.kid);
  ok(!!jwk, "token kid is in the JWKS");
  const pub = crypto.createPublicKey({ key: { kty: jwk.kty, crv: jwk.crv, x: jwk.x }, format: "jwk" });
  ok(crypto.verify(null, Buffer.from(hb + "." + cb), pub, Buffer.from(sb, "base64url")), "token signature verifies with the JWKS");
  ok(claims.iss === "splattervault" && claims.aud === "sv-player:4242" && claims.sub === guest.player.id, "token claims iss/aud/sub");
  ok(new Date(g2.expiresAt).getTime() === claims.exp * 1000, "expiresAt = exp");

  console.log("3. email code sign-up, password, refresh rotation");
  const email = "player.one@example.com";
  await call("POST", "/player-auth/email/code", { body: { ...G, email }, expect: 202 });
  await call("POST", "/player-auth/email/code", { body: { ...G, email: "not-an-email" }, expect: 400 });
  await call("POST", "/player-auth/email/code/verify", { body: { ...G, email, code: "00000000" }, expect: 401 });
  await call("POST", "/player-auth/email/code/verify", { body: { ...G, email, code: "12345678", password: "short" }, expect: 400 });
  const es = (await call("POST", "/player-auth/email/code/verify", { body: { ...G, email, code: "12345678", password: "correct horse 1", displayName: "Email One" }, expect: 200 })).json;
  ok(es.player.newPlayer === true && /^svpr1_/.test(es.refreshToken), "code verify: new player + refresh token");
  await call("POST", "/player-auth/email/code/verify", { body: { ...G, email, code: "12345678" }, expect: 401, label: "code reuse" });
  const pw = (await call("POST", "/player-auth/email/password", { body: { ...G, email, password: "correct horse 1" }, expect: 200 })).json;
  ok(pw.player.id === es.player.id && pw.player.newPlayer === false, "password sign-in: same player");
  await call("POST", "/player-auth/email/password", { body: { ...G, email, password: "wrong password" }, expect: 401 });

  const r1 = (await call("POST", "/player-auth/refresh", { body: { refreshToken: es.refreshToken }, expect: 200 })).json;
  ok(r1.refreshToken !== es.refreshToken && r1.player.newPlayer === false, "refresh: rotated");
  const rGrace = (await call("POST", "/player-auth/refresh", { body: { refreshToken: es.refreshToken }, expect: 200, label: "refresh: old token within 30 s grace" })).json;
  await call("POST", "/player-auth/refresh", { body: { refreshToken: r1.refreshToken }, expect: 401, label: "refresh: replaced token is reuse -> family revoked" });
  await call("POST", "/player-auth/refresh", { body: { refreshToken: rGrace.refreshToken }, expect: 401, label: "refresh: family revoked" });
  await call("POST", "/player-auth/refresh", { body: { refreshToken: "svpr1_garbage" }, expect: 401 });
  await call("POST", "/player-auth/refresh", { body: {}, expect: 400 });

  console.log("4. change password, link/unlink");
  let sess = (await call("POST", "/player-auth/email/password", { body: { ...G, email, password: "correct horse 1" }, expect: 200 })).json;
  await call("PUT", "/player-auth/me/password", { token: sess.token, body: { currentPassword: "nope nope", newPassword: "battery staple 2" }, expect: 401 });
  await call("PUT", "/player-auth/me/password", { token: sess.token, body: { newPassword: "battery staple 2" }, expect: 403 });
  const grant = (await call("PUT", "/player-auth/me/password", { token: sess.token, body: { currentPassword: "correct horse 1", newPassword: "battery staple 2" }, expect: 200 })).json;
  await call("POST", "/player-auth/refresh", { body: { refreshToken: sess.refreshToken }, expect: 401, label: "refresh: old session ended by password change" });
  await call("POST", "/player-auth/refresh", { body: { refreshToken: grant.refreshToken }, expect: 200, label: "refresh: new grant works" });
  const linked = (await call("POST", "/player-auth/link/steam", { token: g2.token, body: { ticket: "deadbeef" }, expect: 200 })).json;
  ok(linked.identities.map((i) => i.provider).join() === "device,steam", "link steam: identities");
  await call("POST", "/player-auth/link/steam", { token: sess.token, body: { ticket: "deadbeef" }, expect: 409, label: "link steam held by another player" });
  await call("POST", "/player-auth/link/steam", { token: g2.token, body: { ticket: "deadbeef02" }, expect: 409, label: "second steam account" });
  await call("POST", "/player-auth/link/steam", { token: g2.token, body: { ticket: "cafe" }, expect: 401 });
  await call("POST", "/player-auth/link/device", { token: g2.token, body: {}, expect: 400 });
  await call("DELETE", "/player-auth/link/steam", { token: g2.token, expect: 200 });
  await call("DELETE", "/player-auth/link/device", { token: g2.token, expect: 409, label: "unlink last identity" });
  await call("POST", "/player-auth/link/email/code", { token: g2.token, body: { email: "guest.one@example.com" }, expect: 202 });
  const ge = (await call("POST", "/player-auth/link/email", { token: g2.token, body: { email: "guest.one@example.com", code: "12345678" }, expect: 200 })).json;
  ok(ge.identities.some((i) => i.provider === "email") && ge.refreshToken === undefined, "link email to guest: no refresh token");
  await call("POST", "/player-auth/link/email/code", { token: g2.token, body: { unlink: true }, expect: 202 });
  await call("POST", "/player-auth/link/email/remove", { token: g2.token, body: {}, expect: 403 });
  await call("POST", "/player-auth/link/email/remove", { token: g2.token, body: { oldCode: "12345678" }, expect: 200 });

  console.log("4b. email change (password account) answers a new refresh token");
  sess = (await call("POST", "/player-auth/email/password", { body: { ...G, email, password: "battery staple 2" }, expect: 200 })).json;
  await call("POST", "/player-auth/link/email/code", { token: sess.token, body: { email: "player.two@example.com" }, expect: 202 });
  await call("POST", "/player-auth/link/email", { token: sess.token, body: { email: "player.two@example.com", code: "12345678" }, expect: 403, label: "email change without currentPassword" });
  await call("POST", "/player-auth/link/email", { token: sess.token, body: { email: "player.two@example.com", code: "12345678", currentPassword: "wrong one" }, expect: 401, label: "email change, wrong password" });
  const changed = (await call("POST", "/player-auth/link/email", { token: sess.token, body: { email: "player.two@example.com", code: "12345678", currentPassword: "battery staple 2" }, expect: 200, label: "email change" })).json;
  ok(typeof changed.refreshToken === "string" && typeof changed.refreshExpiresAt === "string", "email change: new refresh grant");
  await call("POST", "/player-auth/refresh", { body: { refreshToken: sess.refreshToken }, expect: 401, label: "email change ended the other sessions" });
  const email2 = (await call("POST", "/player-auth/email/password", { body: { ...G, email: "player.two@example.com", password: "battery staple 2" }, expect: 200, label: "sign in with the new address" })).json;
  ok(email2.player.id === es.player.id, "email change: same player");
  await call("POST", "/player-auth/link/email/remove", { token: email2.token, body: { currentPassword: "battery staple 2" }, expect: 409, label: "remove the only identity" });
  await call("POST", "/player-auth/sign-out", { expect: 400, label: "sign-out without a body" });

  console.log("5. player data");
  const t = g2.token;
  let d = (await call("GET", "/player-data/me", { token: t, expect: 200 })).json;
  ok(d.data.player && d.data.readonly && d.data.readonly["profile.tier"]?.value === "bronze", "data: both stores + seeded readonly");
  let w = (await call("PATCH", "/player-data/me", { token: t, body: { ops: [{ op: "set", store: "player", key: "settings", value: { fov: 90 }, ifVersion: 0 },
    { op: "inc", store: "player", key: "stats", field: "wins", by: 2 }, { op: "inc", store: "player", key: "coins", by: 5, max: 10 }] }, expect: 200 })).json;
  const vSettings = w.results[0].version;
  ok(w.results[1].value.wins === 2 && w.results[2].value === 5, "data: inc results carry the value");
  d = (await call("GET", "/player-data/me?stores=player&keys=settings", { token: t, expect: 200 })).json;
  ok(d.data.player.settings.value.fov === 90 && d.data.player.settings.version === vSettings && !d.data.readonly, "data: read back by key");
  d = (await call("GET", "/player-data/me?keysOnly=true", { token: t, expect: 200 })).json;
  ok(d.data.player.settings.value === undefined && d.data.player.settings.version === vSettings, "data: keysOnly");
  const conflict = (await call("PATCH", "/player-data/me", { token: t, body: { ops: [{ op: "set", store: "player", key: "settings", value: { fov: 100 }, ifVersion: vSettings - 1 }] }, expect: 409 })).json;
  ok(conflict.error === "version_conflict" && conflict.details[0].version === vSettings, "data: version_conflict details");
  await call("PATCH", "/player-data/me", { token: t, body: { ops: [{ op: "inc", store: "player", key: "coins", by: 6, max: 10 }] }, expect: 409, label: "data: out_of_range" });
  await call("PATCH", "/player-data/me", { token: t, body: { ops: [{ op: "set", store: "readonly", key: "x", value: 1 }] }, expect: 403 });
  await call("PATCH", "/player-data/me", { token: t, body: { ops: [{ op: "set", store: "player", key: "sv.secret", value: 1 }] }, expect: 400 });
  await call("PATCH", "/player-data/me", { token: t, body: { ops: [{ op: "set", store: "player", key: "big", value: "x".repeat(33000) }] }, expect: 413 });
  w = (await call("PATCH", "/player-data/me", { token: t, body: { ops: [{ op: "delete", store: "player", key: "settings", ifVersion: vSettings }] }, expect: 200 })).json;
  ok(w.results[0].version === null, "data: delete answers version null");

  console.log("6. game data ETag / 304");
  const gd = await call("GET", "/player-data/game", { token: t, expect: 200 });
  ok(gd.json.data.motd && gd.headers.get("etag")?.startsWith('W/"pd-'), "game data + ETag");
  await call("GET", "/player-data/game", { token: t, headers: { "If-None-Match": gd.headers.get("etag"), "Cache-Control": "max-age=0" }, expect: 304 });
  const pub1 = await call("GET", "/player-data/games/" + mock.test.gameKey + "/public", { expect: 200 });
  await call("GET", "/player-data/games/4242/public", { headers: { "If-None-Match": pub1.headers.get("etag"), "Cache-Control": "max-age=0" }, expect: 304 });
  await call("GET", "/player-data/games/nope/public", { expect: 404 });
  // Node fetch adds Cache-Control: no-cache to a request with If-None-Match unless one is set; the real API
  // (and so the mock) then never answers 304.
  await call("GET", "/player-data/game", { token: t, headers: { "If-None-Match": gd.headers.get("etag") }, expect: 200, label: "If-None-Match + fetch default no-cache -> 200" });
  await control("POST", "/game-data", { key: "motd", value: "changed" });
  await call("GET", "/player-data/game", { token: t, headers: { "If-None-Match": gd.headers.get("etag") }, expect: 200, label: "game data changed -> 200" });

  console.log("7. store catalog / holdings");
  const cat = await call("GET", "/store/catalog", { token: t, expect: 200 });
  ok(cat.json.items.some((i) => i.sku === "starter_bundle" && i.kind === "bundle") && cat.headers.get("etag"), "catalog + ETag");
  await call("GET", "/store/catalog", { token: t, headers: { "If-None-Match": cat.headers.get("etag"), "Cache-Control": "max-age=0" }, expect: 304 });
  let hold = (await call("GET", "/store/me", { token: t, expect: 200 })).json;
  ok(hold.balances.find((b) => b.currency === "COINS")?.amount === 1000, "holdings: starting balance 1000 COINS");

  console.log("8. purchases: idempotency, mismatch, funds");
  const key1 = crypto.randomUUID();
  const buy = { sku: "potion_small", currency: "COINS", quantity: 3, expectedPrice: 20 };
  const p1 = (await call("POST", "/store/me/purchases", { token: t, headers: { "Idempotency-Key": key1 }, body: buy, expect: 201 })).json;
  ok(p1.replayed === false && p1.changes[0].delta === -60 && p1.items[0].quantity === 3, "purchase: debit + stack");
  const p1r = (await call("POST", "/store/me/purchases", { token: t, headers: { "Idempotency-Key": key1 }, body: buy, expect: 200, label: "purchase replay" })).json;
  ok(p1r.replayed === true && p1r.txn.id === p1.txn.id, "replay: same txn, replayed true");
  await call("POST", "/store/me/purchases", { token: t, headers: { "Idempotency-Key": key1 }, body: { ...buy, quantity: 4 }, expect: 409, label: "same key, other body" });
  await call("POST", "/store/me/purchases", { token: t, body: buy, expect: 400, label: "no Idempotency-Key" });
  const pc = (await call("POST", "/store/me/purchases", { token: t, headers: { "Idempotency-Key": crypto.randomUUID() }, body: { ...buy, expectedPrice: 19 }, expect: 409 })).json;
  ok(pc.error === "price_changed", "price_changed");
  const nf = (await call("POST", "/store/me/purchases", { token: t, headers: { "Idempotency-Key": crypto.randomUUID() }, body: { ...buy, quantity: 100 }, expect: 409 })).json;
  ok(nf.error === "insufficient_funds", "insufficient_funds");
  await call("POST", "/store/me/purchases", { token: t, headers: { "Idempotency-Key": crypto.randomUUID() }, body: { ...buy, sku: "vip_pass", expectedPrice: 0 }, expect: 403 });
  await call("POST", "/store/me/purchases", { token: t, headers: { "Idempotency-Key": crypto.randomUUID() }, body: { ...buy, sku: "no_such" }, expect: 404 });
  const bundle = (await call("POST", "/store/me/purchases", { token: t, headers: { "Idempotency-Key": crypto.randomUUID() }, body: { sku: "starter_bundle", currency: "COINS", expectedPrice: 500 }, expect: 201 })).json;
  ok(bundle.balances.find((b) => b.currency === "GEMS")?.amount === 50, "bundle: gems credited");
  const sword = (await call("POST", "/store/me/purchases", { token: t, headers: { "Idempotency-Key": crypto.randomUUID() }, body: { sku: "sword_basic", currency: "COINS", expectedPrice: 250 }, expect: 201 })).json;
  ok(sword.items.length === 1, "durable bought");
  await call("POST", "/store/me/purchases", { token: t, headers: { "Idempotency-Key": crypto.randomUUID() }, body: { sku: "sword_basic", currency: "COINS", expectedPrice: 250 }, expect: 409, label: "already_owned" });

  console.log("9. consume");
  hold = (await call("GET", "/store/me", { token: t, expect: 200 })).json;
  const ticket = hold.items.find((i) => i.sku === "raffle_ticket");
  const c1 = (await call("POST", "/store/me/consume", { token: t, headers: { "Idempotency-Key": crypto.randomUUID() }, body: { instanceId: ticket.instanceId }, expect: 201 })).json;
  ok(c1.changes[0].after === 0 && c1.items.length === 0, "consume unique by instanceId");
  const ck = crypto.randomUUID();
  const c2 = (await call("POST", "/store/me/consume", { token: t, headers: { "Idempotency-Key": ck }, body: { sku: "potion_small", quantity: 2 }, expect: 201 })).json;
  ok(c2.items[0].quantity === 6, "consume by sku (3 + 5 - 2 = 6)");
  ok((await call("POST", "/store/me/consume", { token: t, headers: { "Idempotency-Key": ck }, body: { sku: "potion_small", quantity: 2 }, expect: 200 })).json.replayed === true, "consume replay");
  await call("POST", "/store/me/consume", { token: t, headers: { "Idempotency-Key": crypto.randomUUID() }, body: { sku: "potion_small", quantity: 99 }, expect: 409 });
  await call("POST", "/store/me/consume", { token: t, headers: { "Idempotency-Key": crypto.randomUUID() }, body: { instanceId: crypto.randomUUID() }, expect: 404 });
  await call("POST", "/store/me/consume", { token: t, headers: { "Idempotency-Key": crypto.randomUUID() }, body: { sku: "sword_basic", quantity: 1 }, expect: 403 });

  console.log("10. history paging");
  await control("POST", "/grant", { playerId: guest.player.id, currency: "COINS", amount: 5000 });
  for (let i = 0; i < 50; i++) {
    await call("POST", "/store/me/purchases", { token: t, headers: { "Idempotency-Key": "page-" + i }, body: { sku: "potion_small", currency: "COINS", expectedPrice: 20 }, expect: 201, label: "purchase " + i });
  }
  const h1 = (await call("GET", "/store/me/history", { token: t, expect: 200 })).json;
  ok(h1.txns.length === 50 && typeof h1.next === "string", "history page 1: 50 + next");
  const h2 = (await call("GET", "/store/me/history?before=" + h1.next, { token: t, expect: 200 })).json;
  ok(h2.txns.length > 0 && h2.next === null && h2.txns[h2.txns.length - 1].kind === "grant", "history page 2 ends at the starting grant");
  await call("GET", "/store/me/history?before=nope", { token: t, expect: 400 });

  console.log("11. Meta sign-in + purchase sync");
  const meta = (await call("POST", "/player-auth/meta", { body: { ...G, userId: "1001", nonce: "test-nonce" }, expect: 200 })).json;
  await call("POST", "/player-auth/meta", { body: { ...G, userId: "1001", nonce: "bogus" }, expect: 401 });
  await call("POST", "/player-auth/meta", { body: { ...G, userId: "1001", nonce: "test-nonce-once" }, expect: 200 });
  await call("POST", "/player-auth/meta", { body: { ...G, userId: "1001", nonce: "test-nonce-once" }, expect: 401, label: "meta nonce replay" });
  const s1 = (await call("POST", "/store/me/platform-purchases/meta", { token: meta.token, body: {}, expect: 200 })).json;
  ok(s1.granted === 1 && s1.unmapped === 1 && s1.alreadyGranted === 0, "meta sync: first");
  const s2 = (await call("POST", "/store/me/platform-purchases/meta", { token: meta.token, expect: 200 })).json;
  ok(s2.granted === 0 && s2.alreadyGranted === 1, "meta sync: second");
  await call("POST", "/store/me/platform-purchases/meta", { token: t, body: {}, expect: 409, label: "meta sync without Meta" });
  for (const [prov, body] of [["xsolla", { token: "test-token" }], ["playfab", { sessionTicket: "test-token" }], ["supabase", { token: "test-token:abc" }], ["steam", { ticket: "deadbeef01" }]]) {
    await call("POST", "/player-auth/" + prov, { body: { ...G, ...body }, expect: 200 });
    await call("POST", "/player-auth/" + prov, { body: { ...G, ...(prov === "playfab" ? { sessionTicket: "wrong" } : prov === "steam" ? { ticket: "abcd" } : { token: "wrong" }) }, expect: 401 });
  }

  console.log("11b. switches");
  await control("POST", "/config", { store: false });
  ok((await call("GET", "/store/catalog", { token: t, expect: 404 })).json.error === "store_not_enabled", "store off: store_not_enabled");
  await control("POST", "/config", { store: true, playerData: false });
  ok((await call("GET", "/player-data/me", { token: t, expect: 404 })).json.error === "player_data_not_enabled", "player data off");
  await call("GET", "/player-data/games/4242/public", { expect: 404, label: "public data off: game_not_found" });
  await control("POST", "/config", { playerData: true, playerPurchases: false, playerConsume: false });
  ok((await call("POST", "/store/me/purchases", { token: t, headers: { "Idempotency-Key": crypto.randomUUID() }, body: buy, expect: 403 })).json.error === "purchases_disabled", "purchases_disabled");
  ok((await call("POST", "/store/me/consume", { token: t, headers: { "Idempotency-Key": crypto.randomUUID() }, body: { sku: "potion_small", quantity: 1 }, expect: 403 })).json.error === "consume_disabled", "consume_disabled");
  const catOff = (await call("GET", "/store/catalog", { token: t, expect: 200 })).json;
  ok(catOff.settings.playerPurchases === false && catOff.items.every((i) => i.purchasable === false), "catalog reflects the switches");
  await control("POST", "/config", { playerPurchases: true, playerConsume: true, playerSignIn: false });
  await call("GET", "/player-auth/keys", { expect: 503 });
  await call("GET", "/player-auth/me", { token: t, expect: 503 });
  await control("POST", "/config", { playerSignIn: true });
  await control("POST", "/catalog", { sku: "potion_small", prices: [{ currency: "COINS", amount: 25 }] });
  const cat2 = await call("GET", "/store/catalog", { token: t, headers: { "If-None-Match": cat.headers.get("etag"), "Cache-Control": "max-age=0" }, expect: 200, label: "catalog changed -> 200" });
  ok(cat2.json.items.find((i) => i.sku === "potion_small").prices[0].amount === 25, "catalog price change visible");
  ok((await call("POST", "/store/me/purchases", { token: t, headers: { "Idempotency-Key": crypto.randomUUID() }, body: buy, expect: 409 })).json.error === "price_changed", "old price -> price_changed");
  await control("POST", "/catalog", { sku: "potion_small", prices: [{ currency: "COINS", amount: 20 }] });
  const meE = await call("GET", "/player-auth/me", { token: t, expect: 200 });
  await call("GET", "/player-auth/me", { token: t, headers: { "If-None-Match": meE.headers.get("etag"), "Cache-Control": "max-age=0" }, expect: 304, label: "me 304 (weak ETag)" });
  await control("POST", "/fault", { match: "/player-data/me", status: 429 });
  const r429 = await call("GET", "/player-data/me", { token: t, expect: 429, label: "fault 429" });
  ok(r429.headers.get("retry-after") === "60", "429 carries Retry-After 60");
  await control("POST", "/fault", { match: "/store/me", method: "GET", status: 502, raw: "<html>bad gateway</html>" });
  const raw = await fetch(base + "/rest/store/me", { headers: { Authorization: "Bearer " + t } });
  ok(raw.status === 502 && (await raw.text()).startsWith("<html>") && raw.headers.get("content-type").startsWith("text/html"), "fault: raw non-JSON body");

  console.log("11b2. player areas (keyed)");
  await call("POST", "/regions/player-areas", { body: { playerIps: ["203.0.113.1"] }, expect: 401, label: "player-areas: no key" });
  const placed = (await call("POST", "/regions/player-areas", { headers: { "X-API-Key": "sv_org_mock_key" }, body: { playerIps: ["203.0.113.1", "192.0.2.9"], areas: ["us-east", "europe"] }, expect: 200 })).json;
  ok(placed.players[0].located === true && placed.players[0].area === "us-east" && placed.players[1].located === false && placed.players[1].area === "us-east" && placed.players[1].region === null, "player-areas: placed and unplaced rows, in order");
  await call("POST", "/regions/player-areas", { headers: { "X-API-Key": "sv_org_mock_key" }, body: { playerIps: [] }, expect: 400, label: "player-areas: empty list" });
  // Like the API: a placed address always gets one of the listed areas (located true), even when its own is not listed.
  // The mock computes no distance: it answers the first listed area, with that area's first region.
  const unlisted = (await call("POST", "/regions/player-areas", { headers: { "X-API-Key": "sv_org_mock_key" }, body: { playerIps: ["203.0.113.1", "10.0.0.1"], areas: ["europe", "us-west"] }, expect: 200 })).json;
  ok(JSON.stringify(unlisted.players[0]) === JSON.stringify({ ip: "203.0.113.1", located: true, area: "europe", region: "FRA1", countryCode: "US" }), "player-areas: a placed address whose area is not listed is located, in the first listed area");
  ok(JSON.stringify(unlisted.players[1]) === JSON.stringify({ ip: "10.0.0.1", located: false, area: "europe", region: null, countryCode: null }), "player-areas: an unplaced address gets the first listed area");
  // The API's spellings (parseAreaId): any letter case, spaces or underscores for the dashes; answered canonical.
  const spelled = (await call("POST", "/regions/player-areas", { headers: { "X-API-Key": "sv_org_mock_key" }, body: { playerIps: ["198.51.100.4", "10.0.0.2"], areas: ["US_EAST", "Europe"] }, expect: 200 })).json;
  ok(spelled.players[0].area === "europe" && spelled.players[0].located === true && spelled.players[1].area === "us-east", "player-areas: US_EAST and Europe are us-east and europe");
  ok((await call("POST", "/regions/player-areas", { headers: { "X-API-Key": "sv_org_mock_key" }, body: { playerIps: ["198.51.100.4"], areas: [" us east "] }, expect: 200 })).json.players[0].area === "us-east", "player-areas: \"us east\" is us-east");
  const latam = (await call("POST", "/regions/player-areas", { headers: { "X-API-Key": "sv_org_mock_key" }, body: { playerIps: ["203.0.113.1"], areas: ["latam"] }, expect: 200 })).json;
  ok(JSON.stringify(latam.players[0]) === JSON.stringify({ ip: "203.0.113.1", located: true, area: "latam", region: "VSAO", countryCode: "US" }), "player-areas: latam is accepted (region VSAO)");
  await call("POST", "/regions/player-areas", { headers: { "X-API-Key": "sv_org_mock_key" }, body: { playerIps: ["203.0.113.1"], areas: ["us-east", "us-central", "us-west", "europe", "southeast-asia", "south-asia", "oceania", "latam"] }, expect: 200, label: "player-areas: all eight areas" });
  // Duplicates after normalising, an unknown area, an empty list: 400.
  await call("POST", "/regions/player-areas", { headers: { "X-API-Key": "sv_org_mock_key" }, body: { playerIps: ["198.51.100.4"], areas: ["us-east", "US East"] }, expect: 400, label: "player-areas: the same area twice, spelled two ways" });
  await call("POST", "/regions/player-areas", { headers: { "X-API-Key": "sv_org_mock_key" }, body: { playerIps: ["198.51.100.4"], areas: ["mars"] }, expect: 400, label: "player-areas: unknown area" });
  await call("POST", "/regions/player-areas", { headers: { "X-API-Key": "sv_org_mock_key" }, body: { playerIps: ["198.51.100.4"], areas: [] }, expect: 400, label: "player-areas: empty areas" });

  console.log("11c. region areas (public; a game's own regions with an API key)");
  const plainRes = await call("GET", "/regions/areas", { expect: 200 });
  const plain = plainRes.json;
  const ids = plain.areas.map((a) => a.id);
  ok(ids.join() === "us-east,us-central,us-west,europe,southeast-asia,south-asia,oceania", "areas: the seven areas, in display order");
  ok(!plain.areas.some((a) => a.regions.includes("VMIA")), "areas: no game, no Vultr city");
  const anon = (await call("GET", "/regions/areas?gameKey=" + mock.test.gameKey, { expect: 200, label: "areas: gameKey without a key" })).json;
  ok(JSON.stringify(anon) === JSON.stringify(plain), "areas: a private game without a key answers as no game");
  const own = (await call("GET", "/regions/areas?gameKey=4242", { headers: { "X-API-Key": "sv_org_mock_key" }, expect: 200, label: "areas: gameKey with a key" })).json;
  ok(own.areas[0].regions.join() === "NYC3,NYC1,TOR1,ATL1,VMIA", "areas: the game's own Vultr city with a key");
  const pools = await call("GET", "/regions/areas?for=pools&gameKey=4242", { headers: { "X-API-Key": "sv_org_mock_key" }, expect: 200, label: "areas: for=pools" });
  ok(!pools.json.areas.some((a) => a.regions.includes("VMIA")), "areas: pools never list a Vultr city");
  await call("GET", "/regions/areas", { headers: { "If-None-Match": plainRes.headers.get("etag"), "Cache-Control": "max-age=0" }, expect: 304, label: "areas: 304" });
  const bad = (await call("GET", "/regions/areas?for=servers", { expect: 400, label: "areas: bad for" })).json;
  ok(bad.name === "BAD_REQUEST" && /sessions/.test(bad.message), "areas: 400 in the platform's shape");

  console.log("12. faults, expiry, sign-out, erase");
  await control("POST", "/fault", { match: "/store/me/purchases", times: 2, status: 503, retryAfter: 1 });
  const f1 = await call("POST", "/store/me/purchases", { token: t, headers: { "Idempotency-Key": "fault-1" }, body: buy, expect: 503, label: "fault 503 #1" });
  ok(f1.headers.get("retry-after") === "1", "fault: Retry-After");
  await call("POST", "/store/me/purchases", { token: t, headers: { "Idempotency-Key": "fault-1" }, body: buy, expect: 503, label: "fault 503 #2" });
  await call("POST", "/store/me/purchases", { token: t, headers: { "Idempotency-Key": "fault-1" }, body: buy, expect: 201, label: "after faults" });
  await control("POST", "/fault", { match: "/store/me/purchases", drop: true, after: true });
  let dropped = false;
  try { await fetch(base + "/rest/store/me/purchases", { method: "POST", headers: { Authorization: "Bearer " + t, "Idempotency-Key": "lost-answer", "Content-Type": "application/json" }, body: JSON.stringify(buy) }); }
  catch { dropped = true; }
  ok(dropped, "fault: dropped socket is a network error");
  const lost = (await call("POST", "/store/me/purchases", { token: t, headers: { "Idempotency-Key": "lost-answer" }, body: buy, expect: 200, label: "retry after a lost answer replays" })).json;
  ok(lost.replayed === true, "lost answer: replayed");
  await control("POST", "/fault", { tokenExpired: true });
  const fe = (await call("GET", "/store/me", { token: t, expect: 401, label: "fault: expired token" })).json;
  ok(fe.error === "token_expired" && fe.message === "Token expired", "fault: token_expired body");
  await control("POST", "/expire-tokens", {});
  await call("GET", "/player-auth/me", { token: t, expect: 401, label: "expire-tokens" });
  const fresh = (await call("POST", "/player-auth/device", { body: { ...G, deviceSecret: guest.deviceSecret }, expect: 200 })).json;
  await call("GET", "/player-auth/me", { token: fresh.token, expect: 200, label: "new token after expire-tokens" });
  const sOut = (await call("POST", "/player-auth/email/password", { body: { ...G, email: "player.two@example.com", password: "battery staple 2" }, expect: 200 })).json;
  await call("POST", "/player-auth/sign-out", { body: { refreshToken: sOut.refreshToken }, expect: 204 });
  await call("POST", "/player-auth/refresh", { body: { refreshToken: sOut.refreshToken }, expect: 401, label: "refresh after sign-out" });
  await call("POST", "/player-auth/sign-out", { body: { refreshToken: "whatever" }, expect: 204, label: "sign-out unknown token" });
  await call("DELETE", "/player-auth/me", { token: sOut.token, expect: 204 });
  const gone = (await call("GET", "/player-auth/me", { token: sOut.token, expect: 401 })).json;
  ok(gone.error === "player_deleted", "erased: player_deleted");
  await call("POST", "/player-auth/email/password", { body: { ...G, email: "player.two@example.com", password: "battery staple 2" }, expect: 401, label: "erased email gone" });
  const nr = await fetch(base + "/rest/player-auth/nope");
  const nrb = await nr.json();
  ok(nr.status === 404 && nrb.error === "not_found", "unknown route: 404 not_found (not a spec operation)");

  await svFlow(mock);

  console.log("13. request log never holds secrets");
  const log = JSON.stringify(await control("GET", "/requests"));
  ok([...issued].every((s) => !log.includes(s)), `request log: none of ${issued.size} issued tokens/secrets appear`);
  ok(!log.includes("correct horse") && !log.includes("battery staple"), "request log: no passwords");
  const reqs = JSON.parse(log).requests;
  ok(reqs.some((r) => r.headers.idempotencyKey === key1) && reqs.some((r) => r.headers.authorization === true), "request log: Idempotency-Key + Authorization presence");
}

async function svFlow(mock) {
  console.log("12b. Sign in with SplatterVault: the device flow (checks in the API's order), refresh by the family's method");
  const START = "/player-auth/splattervault/activation";
  const POLL = "/player-auth/splattervault/activation/poll";
  const TOKEN = "/player-auth/splattervault/token";
  const amrOf = (t) => JSON.parse(Buffer.from(t.split(".")[1], "base64url")).amr;
  const poll = (deviceCode, expect, label) => call("POST", POLL, { body: { ...G, deviceCode }, expect, label });
  const start = async (label, body = G) => (await call("POST", START, { body, expect: 200, label })).json;
  const errorOf = async (deviceCode, label) => (await poll(deviceCode, 400, label)).json;

  const s1 = await start("activation (interval 5)");
  ok(/^svdc1_[A-Za-z0-9_-]{43}$/.test(s1.deviceCode) && /^[BCDFGHJKLMNPQRSTVWXZ]{4}-[BCDFGHJKLMNPQRSTVWXZ]{4}$/.test(s1.userCode) &&
    s1.interval === 5 && s1.expiresIn === 600 && s1.verificationUri === "https://splattervault.com/activate" &&
    s1.verificationUriComplete === s1.verificationUri + "?code=" + s1.userCode, "activation: codes, interval 5, 600 s, verification URIs");
  ok((await call("POST", START, { body: { gameId: 999 }, expect: 404, label: "activation: unknown game" })).json.error === "game_not_found", "activation: game_not_found");
  ok((await errorOf(s1.deviceCode, "poll: pending")).error === "authorization_pending", "poll: authorization_pending");
  const sd = await errorOf(s1.deviceCode, "poll again at once");
  ok(sd.error === "slow_down" && sd.interval === 10 && sd.details === undefined, "poll again at once: slow_down { error, message, interval: 10 }");
  const sd2 = await errorOf(s1.deviceCode, "poll at once a third time");
  ok(sd2.error === "slow_down" && sd2.interval === 15, "a slowed-down poll does not move the clock: slow_down again, interval 15");
  const listed = await control("GET", "/activation");
  ok(listed.activations.some((a) => a.userCode === s1.userCode && a.status === "pending" && a.interval === 15) && !JSON.stringify(listed).includes(s1.deviceCode),
    "GET /__mock/activation: the code pending at interval 15, never a device code");
  const ap1 = await control("POST", "/activation/approve", { userCode: s1.userCode.toLowerCase().replace("-", " "), accountId: "sv-a", displayName: "Nova" });
  ok(ap1.ok === true && ap1.newPlayer === true && ap1.accountId === "sv-a", "approve (code typed in lower case with a space): a new player");
  ok((await errorOf(s1.deviceCode, "poll: approved but too soon")).interval === 20, "approved but polled too soon: still slow_down (interval 20)");
  ok((await control("POST", "/splattervault/disconnect", { accountId: "sv-a" })).ok === true, "disconnect control (account sv-a)");
  ok((await errorOf(s1.deviceCode, "poll: approved, then disconnected")).error === "access_denied", "an uncollected approval ends declined on disconnect: access_denied");

  await control("POST", "/config", { activationInterval: 0 }); // the short-interval test option
  const s2 = await start("activation (interval 0)");
  ok(s2.interval === 0, "config activationInterval 0");
  await poll(s2.deviceCode, 400, "poll: pending (interval 0)");
  await poll(s2.deviceCode, 400, "poll: pending again at once (interval 0: never slow_down)");
  const ap2 = await control("POST", "/activation/approve", { userCode: s2.userCode, accountId: "sv-a" });
  ok(ap2.newPlayer === false && ap2.playerId === ap1.playerId, "connected again after a disconnect: the same player");
  const sv = (await poll(s2.deviceCode, 200, "poll: approved")).json;
  ok(sv.player.id === ap1.playerId && sv.player.newPlayer === false && sv.player.displayName === "Nova" &&
    sv.identities.map((i) => i.provider).join() === "splattervault" && /^svpr1_/.test(sv.refreshToken) && amrOf(sv.token)[0] === "splattervault",
    "approved: that player (display name shared), a refresh token, amr splattervault");
  ok((await errorOf(s2.deviceCode, "poll after the answer")).error === "expired_token", "answered once: then expired_token");
  ok((await errorOf("svdc1_" + "A".repeat(43), "poll: unknown code")).error === "expired_token", "unknown code: expired_token");
  ok((await errorOf("nope", "poll: malformed code")).error === "expired_token", "malformed code: expired_token (as the API)");
  ok((await call("POST", POLL, { body: { ...G, deviceCode: 42 }, expect: 400, label: "poll: deviceCode not a string" })).json.error === "bad_request", "deviceCode not a string: bad_request");
  await call("POST", POLL, { body: G, expect: 400, label: "poll: no deviceCode" });
  await call("POST", POLL, { body: { deviceCode: s2.deviceCode }, expect: 400, label: "poll: no game" });

  const r1 = (await call("POST", "/player-auth/refresh", { body: { refreshToken: sv.refreshToken }, expect: 200, label: "refresh a SplatterVault sign-in" })).json;
  ok(amrOf(r1.token)[0] === "splattervault" && r1.player.id === sv.player.id && r1.refreshToken !== sv.refreshToken, "refresh: rotated, amr stays splattervault");
  const grace = (await call("POST", "/player-auth/refresh", { body: { refreshToken: sv.refreshToken }, expect: 200, label: "refresh: grace replay" })).json;
  ok(amrOf(grace.token)[0] === "splattervault", "the grace replay keeps amr splattervault too");
  await call("POST", "/player-auth/email/code", { body: { ...G, email: "sv.email@example.com" }, expect: 202 });
  const em = (await call("POST", "/player-auth/email/code/verify", { body: { ...G, email: "sv.email@example.com", code: "12345678" }, expect: 200 })).json;
  await control("POST", "/config", { providers: { email: false } });
  const r2 = (await call("POST", "/player-auth/refresh", { body: { refreshToken: grace.refreshToken }, expect: 200, label: "refresh: splattervault with email sign-in off" })).json;
  const emOff = (await call("POST", "/player-auth/refresh", { body: { refreshToken: em.refreshToken }, expect: 401, label: "refresh: email with email sign-in off" })).json;
  ok(emOff.error === "refresh_invalid" && emOff.message === "Email sign-in is off for this game.", "an email sign-in: refused as before");
  await control("POST", "/config", { providers: { email: true } });
  const emr = (await call("POST", "/player-auth/refresh", { body: { refreshToken: em.refreshToken }, expect: 200, label: "refresh an email sign-in" })).json;
  ok(amrOf(emr.token)[0] === "email", "email refresh: amr email");

  const s3 = await start("activation by gameKey", { gameKey: mock.test.gameKey });
  await control("POST", "/activation/approve", { userCode: s3.userCode, accountId: "sv-a" });
  const again = (await poll(s3.deviceCode, 200, "poll: approved again")).json;
  ok(again.player.id === sv.player.id && again.player.newPlayer === false, "the same account: the same player");
  const s4 = await start("activation to decline");
  ok((await control("POST", "/activation/deny", { userCode: s4.userCode })).status === "denied", "deny control");
  ok((await errorOf(s4.deviceCode, "poll: declined")).error === "access_denied", "declined: access_denied");
  const s5 = await start("activation to expire");
  ok((await control("POST", "/activation/expire", { userCode: s5.userCode })).expired === 1, "expire control");
  ok((await errorOf(s5.deviceCode, "poll: expired")).error === "expired_token", "expired: expired_token");
  ok((await control("POST", "/activation/expire", { userCode: "BBBB-BBBB" })).error === "not_found", "expire control: an unknown code is 404");
  ok((await control("POST", "/activation/approve", { userCode: s5.userCode })).error === "not_found", "approve control: an expired code is 404");

  console.log("12c. code exchange (browser redirect + PKCE)");
  const verifier = crypto.randomBytes(32).toString("base64url");
  const challenge = crypto.createHash("sha256").update(verifier).digest("base64url");
  issued.add(verifier);
  const REDIRECT = "https://game.example.com/signed-in";
  const ISS = "iss=https%3A%2F%2Fsplattervault.com";
  const authorize = async (extra) => {
    const a = await control("POST", "/authorize", { redirectUri: REDIRECT, codeChallenge: challenge, ...extra });
    if (a.code) issued.add(a.code);
    return a;
  };
  const exchange = (code, expect, label, over = {}) => call("POST", TOKEN, { body: { ...G, code, codeVerifier: verifier, redirectUri: REDIRECT, ...over }, expect, label });
  const a1 = await authorize({ state: "st-1" });
  ok(/^svac1_[A-Za-z0-9_-]{43}$/.test(a1.code) && a1.redirectTo === REDIRECT + "?code=" + a1.code + "&state=st-1&" + ISS, "authorize: redirect with code, state and iss");
  ok((await exchange(a1.code, 400, "token: PKCE mismatch", { codeVerifier: crypto.randomBytes(32).toString("base64url") })).json.error === "invalid_grant", "PKCE mismatch: invalid_grant");
  await exchange(a1.code, 400, "token: the code was spent by the refused try");
  const a2 = await authorize({});
  await exchange(a2.code, 400, "token: another redirect URI", { redirectUri: REDIRECT + "/" });
  const a3 = await authorize({});
  const t3 = (await exchange(a3.code, 200, "token: exchanged")).json;
  ok(t3.player.id === a3.playerId && a1.newPlayer === true && t3.player.newPlayer === false && amrOf(t3.token)[0] === "splattervault" &&
    /^svpr1_/.test(t3.refreshToken), "token: the account's player (made by the first approval), amr splattervault, a refresh token");
  ok((await exchange(a3.code, 400, "token: code reuse")).json.error === "invalid_grant", "reuse: invalid_grant");
  await call("POST", "/player-auth/refresh", { body: { refreshToken: t3.refreshToken }, expect: 401, label: "refresh: a reused code ended its sign-in" });
  const a4 = await authorize({ redirectUri: "http://127.0.0.1:61234/cb?x=1" });
  ok(a4.redirectTo === "http://127.0.0.1:61234/cb?x=1&code=" + a4.code + "&" + ISS, "authorize: parameters after the URI's own query");
  await exchange(a4.code, 400, "token: a loopback URI with another port (the API wants the one presented)", { redirectUri: "http://127.0.0.1:5000/cb?x=1" });
  const a5 = await authorize({ redirectUri: "http://127.0.0.1:61234/cb?x=1" });
  const t5 = (await exchange(a5.code, 200, "token: the loopback URI as presented", { redirectUri: "http://127.0.0.1:61234/cb?x=1" })).json;
  ok(t5.player.id === t3.player.id && t5.player.newPlayer === false, "token: the same account, the same player");
  await exchange("x", 400, "token: malformed verifier", { codeVerifier: "short" });
  ok((await exchange("x", 400, "token: malformed code")).json.error === "invalid_grant", "malformed code: invalid_grant");
  ok((await call("POST", TOKEN, { body: { ...G, code: "x", codeVerifier: verifier }, expect: 400, label: "token: no redirectUri" })).json.error === "bad_request", "no redirectUri: bad_request");
  const declined = await authorize({ approve: false, state: "s t" });
  ok(declined.redirectTo === REDIRECT + "?error=access_denied&state=s+t&" + ISS, "authorize: declined (error=access_denied, state, iss)");
  ok((await authorize({ state: "s".repeat(513) })).error === "bad_request", "authorize: state over 512 characters is refused");

  console.log("12d. disconnect, unlink, erase, provider off");
  const a6 = await authorize({}); // minted, then the account disconnects: the code is spent
  const dc = await control("POST", "/splattervault/disconnect", {});
  ok(dc.ok === true && dc.families >= 1 && dc.playerId === t3.player.id, "disconnect (default account): its refresh families end");
  await call("POST", "/player-auth/refresh", { body: { refreshToken: t5.refreshToken }, expect: 401, label: "refresh after the account disconnected the game" });
  await exchange(a6.code, 400, "token: a code minted before the disconnect");
  ok((await control("POST", "/splattervault/disconnect", {})).error === "not_found", "disconnect twice: 404");
  const s6 = await start("activation after the disconnect");
  await control("POST", "/activation/approve", { userCode: s6.userCode });
  const back = (await poll(s6.deviceCode, 200, "poll: connected again")).json;
  ok(back.player.id === t3.player.id && back.player.newPlayer === false, "connected again: the same player");
  ok((await call("DELETE", "/player-auth/link/splattervault", { token: back.token, expect: 409, label: "unlink the only identity" })).json.error === "last_identity", "unlink the only identity: last_identity");
  await call("POST", "/player-auth/link/steam", { token: back.token, body: { ticket: "deadbeef5a5a" }, expect: 200, label: "link steam to the SplatterVault player" });
  const s7 = await start("activation approved, then the identity is unlinked");
  await control("POST", "/activation/approve", { userCode: s7.userCode });
  const un = (await call("DELETE", "/player-auth/link/splattervault", { token: back.token, expect: 200, label: "unlink splattervault" })).json;
  ok(un.identities.map((i) => i.provider).join() === "steam", "unlink splattervault: allowed, the player keeps steam");
  ok((await errorOf(s7.deviceCode, "poll: approved, then unlinked")).error === "access_denied", "unlinked: the uncollected approval ends declined");
  await call("POST", "/player-auth/refresh", { body: { refreshToken: back.refreshToken }, expect: 401, label: "refresh after the unlink" });
  const s8 = await start("activation after the unlink");
  const ap8 = await control("POST", "/activation/approve", { userCode: s8.userCode });
  const fresh = (await poll(s8.deviceCode, 200, "poll: the account's next sign-in")).json;
  ok(ap8.newPlayer === true && fresh.player.id !== back.player.id && fresh.player.newPlayer === true, "after an unlink the account gets a new player");
  const s9 = await start("activation approved, then the player is erased");
  await control("POST", "/activation/approve", { userCode: s9.userCode });
  await call("DELETE", "/player-auth/me", { token: fresh.token, expect: 204, label: "erase the SplatterVault player" });
  ok((await errorOf(s9.deviceCode, "poll: approved, then erased")).error === "access_denied", "erased: the uncollected approval ends declined");
  await call("POST", "/player-auth/refresh", { body: { refreshToken: fresh.refreshToken }, expect: 401, label: "refresh after the erase" });
  const s10 = await start("activation after the erase");
  const ap10 = await control("POST", "/activation/approve", { userCode: s10.userCode });
  ok(ap10.newPlayer === true && ap10.playerId !== fresh.player.id, "after an erase the account gets a new player");
  const live = (await poll(s10.deviceCode, 200, "poll: after the erase")).json;

  await control("POST", "/config", { providers: { splattervault: false } });
  ok((await call("POST", START, { body: G, expect: 404, label: "activation: provider off" })).json.error === "provider_not_enabled", "provider off: provider_not_enabled");
  await call("POST", POLL, { body: { ...G, deviceCode: s10.deviceCode }, expect: 404, label: "poll: provider off" });
  await call("POST", TOKEN, { body: { ...G, code: a6.code, codeVerifier: verifier, redirectUri: REDIRECT }, expect: 404, label: "token: provider off" });
  const off = (await call("POST", "/player-auth/refresh", { body: { refreshToken: live.refreshToken }, expect: 403, label: "refresh: provider off (paused)" })).json;
  ok(off.error === "sign_in_paused" && off.message === "Sign in with SplatterVault is paused for this game. Try again later.", "refresh with the provider off: sign_in_paused (the API's message), not refresh_invalid");
  await call("POST", "/player-auth/refresh", { body: { refreshToken: live.refreshToken }, expect: 403, label: "refresh: still paused (the token is not spent)" });
  await control("POST", "/config", { providers: { splattervault: true } });
  const resumed = (await call("POST", "/player-auth/refresh", { body: { refreshToken: live.refreshToken }, expect: 200, label: "refresh: the same token works again once switched on" })).json;
  ok(amrOf(resumed.token)[0] === "splattervault", "resumed: still a SplatterVault sign-in");
  await call("POST", "/player-auth/refresh", { body: { refreshToken: r2.refreshToken }, expect: 200, label: "refresh: another account's sign-in is untouched" });
  ok((await control("POST", "/config", { activationInterval: 1.5 })).error === "bad_request", "config: activationInterval must be whole seconds");
  await control("POST", "/config", { activationInterval: 5 });
  ok(!JSON.stringify(await control("GET", "/requests")).includes(verifier), "request log: no PKCE verifier");
}

async function shortActivationFlow() {
  console.log("15. Sign in with SplatterVault options (separate mock, --activation-interval 1 --activation-ttl 2 --rate-limits)");
  const m = await startMock({ port: 0, host: "127.0.0.1", activationInterval: 1, activationTtl: 2, rateLimits: true, quiet: true });
  const saved = base;
  base = `http://127.0.0.1:${m.port}`;
  const POLL = "/player-auth/splattervault/activation/poll";
  try {
    const a = (await call("POST", "/player-auth/splattervault/activation", { body: G, expect: 200 })).json;
    const d = (await call("POST", "/player-auth/splattervault/activation", { body: G, expect: 200 })).json;
    ok(a.interval === 1 && a.expiresIn === 2, "options: interval 1, lifetime 2");
    await control("POST", "/activation/deny", { userCode: d.userCode });
    await call("POST", POLL, { body: { ...G, deviceCode: a.deviceCode }, expect: 400, label: "short: pending" });
    await sleep(1100);
    ok((await call("POST", POLL, { body: { ...G, deviceCode: a.deviceCode }, expect: 400, label: "short: pending after the interval" })).json.error === "authorization_pending", "polled after the interval: no slow_down");
    await sleep(1100);
    ok((await call("POST", POLL, { body: { ...G, deviceCode: a.deviceCode }, expect: 400, label: "short: expired" })).json.error === "expired_token", "lifetime 2 s: expired_token");
    ok((await call("POST", POLL, { body: { ...G, deviceCode: d.deviceCode }, expect: 400, label: "short: declined, then expired" })).json.error === "access_denied", "declined and expired: access_denied (the API checks declined first)");
    for (let i = 0; i < 20; i++) await call("POST", "/player-auth/splattervault/activation", { body: G, label: "a pending code" });
    const limited = await call("POST", "/player-auth/splattervault/activation", { body: G, expect: 429, label: "the 21st pending code of one address" });
    ok(limited.json.error === "rate_limited" && limited.headers.get("retry-after") !== null, "20 pending codes per address: rate_limited with Retry-After");
    const log = JSON.stringify(await control("GET", "/requests"));
    ok(!log.includes(a.deviceCode), "request log: no device code");
  } finally {
    m.server.close();
    base = saved;
  }
}

async function sessionsFlow() {
  console.log("16. game-server sessions (separate mock): create, list, poll to ready, stop, delete, refusals, faults");
  const m = await startMock({ port: 0, host: "127.0.0.1", quiet: true });
  const saved = base;
  base = `http://127.0.0.1:${m.port}`;
  const K = { "X-API-Key": "sv_org_mock_key" };
  const create = (extra, label, expect = 201) => call("POST", "/credits/sessions", { headers: K, expect, label,
    body: { gameTypeConfigKey: m.test.gameKey, region: "us-east", friendlyName: "mm-selftest", playerIps: ["203.0.113.5"],
      environmentVariables: { "-matchId": "selftest" }, idleTimeoutMinutes: 15, autoDestroyOnProcessExit: true, ...extra } });
  // A create with exactly this body (nothing added), for the refusals' order.
  const createRaw = (body, label, expect = 400) => call("POST", "/credits/sessions", { headers: K, expect, label, body });
  const get = (id, label) => call("GET", `/game-sessions/${id}?slim=true`, { headers: K, expect: 200, label });
  // A plain request (no spec check): for answers the description does not list, or lists with a header this one leaves out.
  const plain = async (method, path, body, headers = K) => {
    const res = await fetch(base + "/rest" + path, { method, headers: { ...headers, ...(body ? { "Content-Type": "application/json" } : {}) },
      body: body ? JSON.stringify(body) : undefined });
    const text = await res.text();
    return { status: res.status, headers: res.headers, json: text ? JSON.parse(text) : undefined };
  };
  const isPlatform = (j, status, message) => j && j.status === status && typeof j.name === "string" && Array.isArray(j.errors) &&
    (message === undefined || j.message === message);
  try {
    const c = (await create({}, "sessions: create")).json;
    ok(c.status === "Pending" && c.region === "NYC3" && c.requestedArea === "us-east" && !("connection" in c) && c.ready === false &&
      c.readyDeadlineAt === null && c.gameTypeConfigId === m.test.gameId && c.friendlyName === "mm-selftest" && c.slaveIp === null,
    "create: Pending in us-east's first region, no address yet, no connection key (as the API's create answer)");
    const both = (await call("GET", "/credits/sessions?status=Pending%2CActive", { headers: K, expect: 200, label: "sessions: list Pending,Active" })).json;
    ok(both.length === 1 && both[0].id === c.id && both[0].connection === null, "list: the new session by status Pending,Active, connection null");
    ok(JSON.stringify(both[0].configuredArgs) === "{}" && both[0].serverSize === null && both[0].createdBy === null,
      "list: the list's own fields (configuredArgs, serverSize, createdBy)");
    ok((await call("GET", "/credits/sessions?status=Active", { headers: K, expect: 200, label: "sessions: list Active" })).json.length === 0, "list: none Active yet");
    const bad = await call("GET", "/credits/sessions?status=Running", { headers: K, expect: 500, label: "sessions: list by a status that is not one" });
    ok(isPlatform(bad.json, 500) && bad.json.name === "InternalServerError" && /^Something went wrong on our side\. Please try again\. \(ref: [0-9a-f]{32}\)$/.test(bad.json.message),
      "list: an unknown status is the API's 500 (Postgres enum), generic sentence");
    await call("GET", "/credits/sessions?status=Active%2C", { headers: K, expect: 500, label: "sessions: list with an empty status in the list" });
    ok((await call("GET", "/credits/sessions?status=", { headers: K, expect: 200, label: "sessions: list with status=" })).json.length === 1, "list: status= is no filter");

    const g1 = (await get(c.id, "sessions: first poll")).json;
    ok(g1.status === "Active" && g1.ready === false && g1.slaveIp.startsWith("203.0.113.") && g1.slavePort === 8100 &&
      g1.connection.host === g1.slaveIp && g1.connection.primaryPort === 8100 && g1.connection.ports[0].id === "game" &&
      g1.connection.url === undefined, "first poll: Active with an address (documentation range), not ready");
    ok(g1.readyDeadlineAt === null, "first poll: Active but not registered: readyDeadlineAt null (as a booting real server)");
    ok(g1.connection.password === g1.code && g1.connection.code === g1.code && g1.connection.showPassword === true &&
      g1.connection.serverName === "mm-selftest" && g1.connection.instructions === null, "connection: password = code (as the API), serverName = friendlyName");
    const g2 = (await get(c.id, "sessions: second poll")).json;
    ok(g2.ready === true && typeof g2.readyAt === "string", "second poll: ready");
    ok(Date.parse(g2.readyDeadlineAt) - Date.parse(g2.readyAt) === 300000, "second poll: registered, readyDeadlineAt = registration + 300 s");
    ok((await call("GET", "/credits/sessions?status=Active", { headers: K, expect: 200, label: "sessions: list Active" })).json[0]?.id === c.id, "list: now Active");

    const st = (await call("POST", `/credits/sessions/${c.id}/stop`, { headers: K, body: {}, expect: 200, label: "sessions: stop" })).json;
    ok(st.session.status === "Not Active" && st.session.stopReason === "USER_REQUESTED" && st.session.stopReasonDetails?.message === "Session stopped by user" &&
      st.totalCost === 0 && typeof st.totalHours === "number" && !("connection" in st.session), "stop: Not Active, USER_REQUESTED, no connection key");
    ok(isPlatform((await call("POST", `/credits/sessions/${c.id}/stop`, { headers: K, body: {}, expect: 400, label: "sessions: stop again" })).json, 400, "Can only stop active sessions"), "stop again: 400 Can only stop active sessions");
    ok((await get(c.id, "sessions: poll an ended session")).json.status === "Not Active", "an ended session stays ended");

    const d = (await create({ friendlyName: "mm-selftest-delete" }, "sessions: create to delete")).json;
    const del = (await call("DELETE", `/subscriptions/sessions/${d.id}`, { headers: K, expect: 200, label: "sessions: delete while Pending" })).json;
    ok(del.message === "Session deleted and droplet destroyed" && del.session.status === "Not Active" && !("connection" in del.session),
      "delete while Pending: the API's message, Not Active, no connection key");
    ok(isPlatform((await call("DELETE", `/subscriptions/sessions/${d.id}`, { headers: K, expect: 400, label: "sessions: delete again" })).json, 400, "Can only delete pending or scheduled sessions"), "delete again: 400");
    const e = (await create({ friendlyName: "mm-selftest-pending" }, "sessions: create to stop while pending")).json;
    ok(isPlatform((await call("POST", `/credits/sessions/${e.id}/stop`, { headers: K, body: {}, expect: 400, label: "sessions: stop while Pending" })).json, 400, "Can only stop active sessions"), "stop while Pending: 400");
    await get(e.id, "sessions: poll to Active");
    ok(isPlatform((await call("DELETE", `/subscriptions/sessions/${e.id}`, { headers: K, expect: 400, label: "sessions: delete once Active" })).json, 400), "delete once Active: 400");

    // Refusals
    const noKey = (await call("POST", "/credits/sessions", { body: { gameTypeConfigKey: m.test.gameKey }, expect: 401, label: "sessions: create without a key" })).json;
    ok(isPlatform(noKey, 401, "Authentication required") && noKey.name === "UNAUTHORIZED" && noKey.errors.length === 0, "no key: 401 Authentication required, errors []");
    await call("GET", "/credits/sessions", { expect: 401, label: "sessions: list without a key" });
    await call("GET", `/game-sessions/${c.id}`, { expect: 401, label: "sessions: get without a key" });
    await call("POST", `/credits/sessions/${e.id}/stop`, { body: {}, expect: 401, label: "sessions: stop without a key" });
    await call("DELETE", `/subscriptions/sessions/${e.id}`, { expect: 401, label: "sessions: delete without a key" });
    ok(isPlatform((await call("GET", "/game-sessions/999999", { headers: K, expect: 404, label: "sessions: get unknown" })).json, 404, "Game session not found"), "unknown id: 404 Game session not found");
    await call("POST", "/credits/sessions/999999/stop", { headers: K, body: {}, expect: 404, label: "sessions: stop unknown" });
    await call("DELETE", "/subscriptions/sessions/999999", { headers: K, expect: 404, label: "sessions: delete unknown" });
    await call("GET", "/game-sessions/abc", { headers: K, expect: 400, label: "sessions: get a non-numeric id" });
    const mine = await plain("GET", "/game-sessions/my-sessions");
    ok(mine.status === 404 && isPlatform(mine.json, 404, 'Resource "/rest/game-sessions/my-sessions" not found') && mine.json.name === "NOT_FOUND",
      "a platform route the mock does not serve: Ts.ED's NOT_FOUND");
    const nearest = await plain("POST", "/regions/nearest", { playerIps: ["203.0.113.1"] });
    ok(nearest.status === 404 && nearest.json.name === "NOT_FOUND" && !("error" in nearest.json), "an unserved region route: NOT_FOUND, platform shape");
    ok((await create({ gameTypeConfigKey: "org_Nope_1_x" }, "sessions: unknown game key", 400)).json.message === "Game type configuration not found for key: org_Nope_1_x", "unknown game key: the API's message");
    ok((await create({ gameTypeConfigKey: " " + m.test.gameKey }, "sessions: game key with a space", 400)).json.message === `Game type configuration not found for key:  ${m.test.gameKey}`, "game key: matched exactly as sent (not trimmed)");
    ok((await create({ gameTypeConfigKey: 7 }, "sessions: a number as game key", 400)).json.message === "Unknown game. Send the game's gameTypeConfigKey, or the exact gameType of an active game.", "a non-string key: the API's unknown-game message");
    ok((await createRaw({ region: "us-east" }, "sessions: no game")).json.message === "Game type is required. Provide gameTypeConfigKey or gameType.", "no game: the API's message");
    const legacy = (await createRaw({ gameType: "SvMockGame", friendlyName: "mm-selftest-legacy" }, "sessions: legacy gameType", 201)).json;
    ok(legacy.status === "Pending" && legacy.gameType === "SvMockGame" && legacy.region === "NYC3", "legacy gameType (the exact name): accepted, region NYC3 by default");
    ok((await createRaw({ gameType: "svmockgame" }, "sessions: gameType in another case")).json.message.startsWith("Unknown game."), "gameType: exact name only");
    const longRegion = "x".repeat(40);
    ok((await create({ region: longRegion }, "sessions: unknown region", 400)).json.message ===
      `Unknown region "${"x".repeat(32)}": use a region code such as NYC3, AUTO, or an area: us-east, us-central, us-west, europe, southeast-asia, south-asia, oceania, latam`,
    "unknown region: the API's text, 32 characters echoed");
    ok((await create({ region: "   " }, "sessions: whitespace-only region", 400)).json.message.startsWith('Unknown region "   "'), "whitespace-only region: 400 (only \"\" is the default)");
    ok((await create({ region: 5 }, "sessions: a number as region", 400)).json.message.startsWith('Unknown region "5"'), "a non-string region: 400");
    ok((await create({ region: "", friendlyName: "mm-selftest-empty-region" }, "sessions: empty region")).json.region === "NYC3", "region \"\": NYC3");
    ok((await create({ playerIps: Array.from({ length: 33 }, (_, i) => "203.0.113." + i) }, "sessions: 33 player IPs", 400)).json.message === "playerIps accepts at most 32 addresses", "33 player IPs: the API's message");
    ok((await create({ playerIps: ["203.0.113.1", "not-an-ip"] }, "sessions: a player IP that is not one", 400)).json.message === "playerIps[1] is not an IPv4 or IPv6 address", "a bad player IP: the API's message with its index");
    ok((await create({ playerIps: "203.0.113.1" }, "sessions: playerIps not a list", 400)).json.message === "playerIps must be an array of IP address strings", "playerIps not a list: the API's message");
    ok((await create({ playerIps: [" 2001:db8::1 "], friendlyName: "mm-selftest-v6" }, "sessions: an IPv6 player (spaces trimmed)")).json.status === "Pending", "an IPv6 player IP: accepted");
    // The API's order: region, then playerIps, then the game.
    ok((await createRaw({ region: "mars", playerIps: ["nope"], gameTypeConfigKey: "org_Nope" }, "sessions: order 1")).json.message.startsWith("Unknown region"), "order: the region is checked first");
    ok((await createRaw({ playerIps: ["nope"], gameTypeConfigKey: "org_Nope" }, "sessions: order 2")).json.message === "playerIps[0] is not an IPv4 or IPv6 address", "order: then playerIps");
    ok((await createRaw({ gameTypeConfigKey: "org_Nope", idleTimeoutMinutes: 1 }, "sessions: order 3")).json.message.startsWith("Game type configuration not found"), "order: then the game, before the idle timeout");
    ok((await create({ idleTimeoutMinutes: 4 }, "sessions: idle timeout under 5", 400)).json.message === "idleTimeoutMinutes must be a whole number of minutes between 5 and 1440, or omitted", "idle timeout: the API's message");
    const r1 = (await create({ region: "nyc1", friendlyName: "mm-selftest-region" }, "sessions: region code in lower case")).json;
    ok(r1.region === "NYC1" && r1.requestedArea === null, "region code: upper-cased, no requestedArea");
    const r2 = (await create({ region: "AUTO", playerIps: ["198.51.100.7"], friendlyName: "mm-selftest-auto" }, "sessions: AUTO")).json;
    ok(r2.region === "FRA1", "AUTO with a 198.51.100.x player: FRA1");

    // Settings: host name, url, no ready field, an end, registration
    await control("POST", "/sessions/config", { host: "hostname", browserUrl: true });
    const h = (await create({ friendlyName: "mm-selftest-host" }, "sessions: create (hostname, browser url)")).json;
    const h1 = (await get(h.id, "sessions: hostname first poll")).json;
    ok(h1.connection.host === `s${h.id}.sessions.sv-mock.test` && h1.connection.url === undefined, "hostname mode: a mock host name, no url before ready");
    const h2 = (await get(h.id, "sessions: hostname ready")).json;
    ok(h2.connection.url === `wss://${h2.slaveIp}:8100` && h2.connection.ports[0].url === h2.connection.url && typeof h2.connection.tlsExpiresAt === "string", "browserUrl: wss:// on the IP once ready");
    await control("POST", "/sessions/config", { reset: true, readyField: false });
    const n = (await create({ friendlyName: "mm-selftest-noready" }, "sessions: create (no ready field)")).json;
    const n2 = (await get(n.id, "sessions: no ready field, poll")).json;
    ok(!("ready" in n) && !("readyAt" in n) && !("readyDeadlineAt" in n) && !("ready" in n2) && !("readyDeadlineAt" in n2),
      "readyField false: no ready, readyAt or readyDeadlineAt");
    await control("POST", "/sessions/config", { reset: true, registerAfterPolls: 1, readyAfterPolls: null });
    const p = (await create({ friendlyName: "mm-selftest-claimed" }, "sessions: create (registered with Active: a pool claim)")).json;
    const p1 = (await get(p.id, "sessions: registered first poll")).json;
    ok(p1.status === "Active" && p1.ready === false && Date.parse(p1.readyDeadlineAt) - Date.parse(p1.serverStart) === 300000,
      "registerAfterPolls 1: Active and registered on the first poll, readyDeadlineAt = now + 300 s");
    const back = await control("POST", "/sessions/set", { id: p.id, deadlinePassed: true });
    ok(back.session.ready === false && Date.parse(back.session.readyDeadlineAt) < Date.now(), "set deadlinePassed: the deadline is in the past, still not ready");
    ok(Date.parse((await get(p.id, "sessions: poll after the deadline")).json.readyDeadlineAt) < Date.now(), "a later poll keeps the back-dated deadline");
    const at = "2026-01-02T03:04:05.000Z";
    ok((await control("POST", "/sessions/set", { id: p.id, readyDeadlineAt: at })).session.readyDeadlineAt === at, "set readyDeadlineAt: as given");
    ok((await control("POST", "/sessions/set", { id: p.id, readyDeadlineAt: "soon" })).error === "bad_request", "set readyDeadlineAt: not a date is 400");
    await control("POST", "/sessions/config", { reset: true, readyAfterPolls: null });
    const u = (await create({ friendlyName: "mm-selftest-unregistered" }, "sessions: create (Active, never ready)")).json;
    const u1 = (await get(u.id, "sessions: Active, not registered")).json;
    const u2 = (await get(u.id, "sessions: registered on poll 2")).json;
    ok(u1.readyDeadlineAt === null && typeof u2.readyDeadlineAt === "string" && u2.ready === false,
      "defaults: Active (deadline null) on poll 1, registered (deadline set) on poll 2, never ready");
    await control("POST", "/sessions/config", { reset: true, endAfterPolls: 2, stopReason: "GAME_CRASH" });
    const x = (await create({ friendlyName: "mm-selftest-crash" }, "sessions: create (ends on poll 2)")).json;
    await get(x.id, "sessions: crash first poll");
    const x2 = (await get(x.id, "sessions: crash second poll")).json;
    ok(x2.status === "Not Active" && x2.stopReason === "GAME_CRASH", "endAfterPolls: Not Active with the stop reason");
    await control("POST", "/sessions/config", { reset: true, activeAfterPolls: null });
    const never = (await create({ friendlyName: "mm-selftest-never" }, "sessions: create (never Active)")).json;
    await get(never.id, "sessions: never Active poll");
    ok((await get(never.id, "sessions: never Active poll 2")).json.status === "Pending", "activeAfterPolls null: stays Pending");
    const set = await control("POST", "/sessions/set", { id: never.id, ready: true });
    ok(set.session.status === "Active" && set.session.ready === true && set.session.registered === true && typeof set.session.readyDeadlineAt === "string",
      "set ready: Active, registered and ready now");
    ok((await control("POST", "/sessions/set", { id: 1 })).error === "not_found", "set: unknown id is 404");
    ok((await control("POST", "/sessions/config", { host: "dns" })).error === "bad_request", "config: bad host is 400");
    ok((await control("POST", "/sessions/config", { registerAfterPolls: -1 })).error === "bad_request", "config: a negative registerAfterPolls is 400");
    await control("POST", "/sessions/config", { reset: true });

    // Faults: 429 with Retry-After and code (listed for the create), 503 (not listed: plain request), lost answer
    await control("POST", "/fault", { match: "/credits/sessions", method: "POST", status: 429, retryAfter: 2, code: "api_key_rate_limit", message: "This key started too many servers this minute." });
    const limited = await create({ friendlyName: "mm-selftest-429" }, "sessions: 429 fault", 429);
    ok(limited.headers.get("retry-after") === "2" && isPlatform(limited.json, 429) && limited.json.code === "api_key_rate_limit" && limited.json.name === "TOO_MANY_REQUESTS",
      "429 fault: Retry-After 2 and code, platform shape");
    ok(limited.json.errors.length === 1 && limited.json.errors[0].code === "api_key_rate_limit" && limited.json.errors[0].message === limited.json.message,
      "429 fault: errors [{ code, message }] as the API's key-limit body");
    await control("POST", "/fault", { match: "/credits/sessions", method: "POST", status: 429, code: "api_key_concurrency_limit" });
    const busyKey = await create({ friendlyName: "mm-selftest-429c" }, "sessions: concurrency 429 fault (the API's default Retry-After)", 429);
    ok(busyKey.headers.get("retry-after") === "30" && busyKey.json.code === "api_key_concurrency_limit", "concurrency 429: Retry-After 30 by default, as the API");
    await control("POST", "/fault", { match: "/credits/sessions", method: "POST", status: 429, code: "api_key_concurrency_limit", retryAfter: null });
    const bare = await plain("POST", "/credits/sessions", { gameTypeConfigKey: m.test.gameKey });
    ok(bare.status === 429 && bare.headers.get("retry-after") === null && bare.json.code === "api_key_concurrency_limit", "retryAfter null: no Retry-After");
    await control("POST", "/fault", { match: "/credits/sessions", method: "POST", status: 429, error: "rate_limited" });
    const noCode = await plain("POST", "/credits/sessions", { gameTypeConfigKey: m.test.gameKey });
    ok(noCode.status === 429 && isPlatform(noCode.json, 429) && !("code" in noCode.json) && noCode.json.errors.length === 0 && noCode.headers.get("retry-after") === null,
      "platform 429 without code: no code (error is not mapped), errors [], no Retry-After");
    await control("POST", "/fault", { match: "/credits/sessions", method: "POST", status: 503 });
    const busy = await plain("POST", "/credits/sessions", { gameTypeConfigKey: m.test.gameKey });
    ok(busy.status === 503 && isPlatform(busy.json, 503) && !("code" in busy.json) && !("error" in busy.json) && busy.json.errors.length === 0, "503 fault: platform shape, no code, errors []");
    const before = (await control("GET", "/sessions")).sessions.length;
    await control("POST", "/fault", { match: "/credits/sessions", method: "POST", drop: true, after: true });
    let lost = false;
    try {
      await fetch(base + "/rest/credits/sessions", { method: "POST", headers: { ...K, "Content-Type": "application/json" },
        body: JSON.stringify({ gameTypeConfigKey: m.test.gameKey, region: "us-east", friendlyName: "mm-selftest-lost" }) });
    } catch { lost = true; }
    ok(lost, "drop+after: the create's answer is lost (network error)");
    const found = (await call("GET", "/credits/sessions?status=Pending%2CActive", { headers: K, expect: 200, label: "sessions: list after a lost answer" })).json;
    ok(found.some((s) => s.friendlyName === "mm-selftest-lost"), "drop+after: the session was created, and the list finds it");
    const all = await control("GET", "/sessions");
    ok(all.sessions.length === before + 1 && all.sessions.at(-1).request.friendlyName === "mm-selftest-lost" && typeof all.sessions.at(-1).polls === "number",
      "/__mock/sessions: every session with its create body and poll count");
    const log = await control("GET", "/requests?path=/credits/sessions");
    ok(log.requests.some((r) => r.status === "dropped-after") && log.requests.every((r) => r.headers.xApiKey || r.status === 401), "request log: the lost create, the key sent");
  } finally {
    m.server.close();
    base = saved;
  }
}

async function ttlFlow() {
  console.log("14. short token TTL (separate mock, --token-ttl 1 --token-leeway 0)");
  const m = await startMock({ port: 0, host: "127.0.0.1", tokenTtl: 1, tokenLeeway: 0, quiet: true });
  const saved = base;
  base = `http://127.0.0.1:${m.port}`;
  try {
    const g = (await call("POST", "/player-auth/device/new", { body: G, expect: 200 })).json;
    await call("GET", "/player-auth/me", { token: g.token, expect: 200 });
    await sleep(2100);
    const e = (await call("GET", "/player-auth/me", { token: g.token, expect: 401 })).json;
    ok(e.error === "token_expired", "short TTL: token_expired after 2 s");
  } finally {
    m.server.close();
    base = saved;
  }
}

main().catch((e) => { console.error("selftest crashed:", e); process.exit(2); });
