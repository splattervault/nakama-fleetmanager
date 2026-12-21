// Two players sign in to Nakama, join the matchmaker together, and wait for the plugin's 7301 "server ready"
// notification; both must get the same host:port. Then, as a game server would, it calls the server-to-server RPCs
// with the Nakama http_key (POST ?unwrap, as the README shows): splattervault_update_instance by session id,
// splattervault_delete_instance by match id (the mock must then show the session stopped), and a second delete, which
// must answer "instance not found".
// Exits 0 when all of it passes.
import { execFileSync } from "node:child_process";
import { Client } from "@heroiclabs/nakama-js";

const HTTP_KEY = process.env.NAKAMA_HTTP_KEY || "defaulthttpkey";
// The mock listens on 127.0.0.1 inside its container (Nakama shares that network namespace), so its control API is
// read from inside the container.
const MOCK_CONTAINER = process.env.MOCK_CONTAINER || "nk-e2e-mock";

const client = new Client("defaultkey", "127.0.0.1", "7350", false);
const run = Date.now().toString(36);

async function player(i) {
  const session = await client.authenticateDevice(`sv-e2e-${run}-${i}-device-id`, true, `e2e${run}${i}`);
  const socket = client.createSocket(false, false);
  const got = new Promise((resolve, reject) => {
    const t = setTimeout(() => reject(new Error(`player ${i}: no notification in 90 s`)), 90_000);
    socket.onnotification = (n) => {
      console.log(`player ${i} notification code=${n.code} subject=${n.subject} content=${JSON.stringify(n.content)}`);
      if (n.code === 7301 || n.code === 7302 || n.code === 7303) { clearTimeout(t); resolve(n); }
    };
  });
  await socket.connect(session, true);
  socket.onmatchmakermatched = (m) => console.log(`player ${i} matched: ${m.matchmaker_ticket ?? m.ticket} users=${m.users.length}`);
  await socket.addMatchmaker("*", 2, 2, { region: "us-east" });
  console.log(`player ${i} (${session.user_id}) in matchmaker`);
  return { n: await got, socket };
}

const [a, b] = await Promise.all([player(1), player(2)]);
for (const p of [a, b]) p.socket.disconnect(false);
const ca = a.n.content, cb = b.n.content;
const ok = a.n.code === 7301 && b.n.code === 7301 && ca.host && ca.port && ca.host === cb.host && ca.port === cb.port &&
  ca.session_id === cb.session_id;
if (!ok) { console.log("FAIL the players did not both get the same server"); process.exit(1); }
console.log(`PASS both players got ${ca.host}:${ca.port} (session ${ca.session_id}, match ${ca.match_id})`);

const failures = [];
const check = (cond, msg) => { console.log(`${cond ? "PASS" : "FAIL"} ${msg}`); if (!cond) failures.push(msg); };

// A server-to-server RPC called the way the README shows: POST with the http_key and ?unwrap, the raw JSON as the
// body. (nakama-js rpcHttpKey sends a GET with the payload in the query string, which Nakama 3.43.1 does not pass to
// Go RPCs: they get an empty payload.)
async function rpc(id, payload) {
  const url = `http://127.0.0.1:7350/v2/rpc/${id}?http_key=${encodeURIComponent(HTTP_KEY)}&unwrap`;
  const r = await fetch(url, { method: "POST", headers: { "content-type": "application/json" }, body: JSON.stringify(payload) });
  const text = await r.text();
  let body = null;
  try { body = JSON.parse(text); } catch { body = { message: text }; }
  return r.ok ? { ok: true, res: body } : { ok: false, err: { status: r.status, body } };
}
function mockSession(id) {
  const out = execFileSync("docker", ["exec", MOCK_CONTAINER, "wget", "-qO-", "http://127.0.0.1:8787/__mock/sessions"], { encoding: "utf8" });
  return JSON.parse(out).sessions.find((s) => String(s.id) === String(id));
}

const sessionId = String(ca.session_id);
const before = mockSession(sessionId);
check(before?.status === "Active", `mock session ${sessionId} is Active before the delete (${before?.status})`);

const up = await rpc("splattervault_update_instance", { id: sessionId, player_count: 2 });
check(up.ok, `update_instance by id succeeds${up.ok ? "" : `: ${JSON.stringify(up.err)}`}`);

check(Boolean(ca.match_id), "the notification carries a match_id");
const del = await rpc("splattervault_delete_instance", { match_id: ca.match_id });
check(del.ok, `delete_instance by match_id succeeds${del.ok ? "" : `: ${JSON.stringify(del.err)}`}`);

const after = mockSession(sessionId);
check(after?.status === "Not Active" && after?.stopReason === "USER_REQUESTED",
  `mock session ${sessionId} stopped (status=${after?.status} stopReason=${after?.stopReason})`);

const again = await rpc("splattervault_delete_instance", { match_id: ca.match_id });
const msg = again.ok ? "" : String(again.err.body?.message ?? again.err.body?.error ?? "");
check(!again.ok && msg.includes("instance not found"),
  `second delete answers "instance not found" (${again.ok ? "it succeeded" : `${again.err.status} ${JSON.stringify(again.err.body)}`})`);

if (failures.length) { console.log(`FAIL ${failures.length} check(s) failed`); process.exit(1); }
console.log("PASS update and delete RPCs");
process.exit(0);
