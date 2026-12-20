// Two players sign in to Nakama, join the matchmaker together, and wait for the plugin's 7301 "server ready"
// notification. Exits 0 when both got the same host:port.
import { Client } from "@heroiclabs/nakama-js";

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
console.log(ok ? `PASS both players got ${ca.host}:${ca.port} (session ${ca.session_id})` : "FAIL");
process.exit(ok ? 0 : 1);
