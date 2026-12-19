#!/usr/bin/env node
/**
 * Native DeepSeek Harness (dsh) JSONL session persistence benchmark on the
 * canonical corpus using @deepseek-ai/dsh-session-persistence-jsonl.
 */

import fs from "node:fs";
import path from "node:path";
import { performance } from "node:perf_hooks";

function parseArgs(argv) {
  const args = {};
  for (let i = 2; i < argv.length; i++) {
    const k = argv[i];
    if (k.startsWith("--")) {
      args[k.slice(2)] = argv[i + 1];
      i++;
    }
  }
  return args;
}

const MASK64 = (1n << 64n) - 1n;
function splitmix64(x) {
  let z = (BigInt(x) + 0x9e3779b97f4a7c15n) & MASK64;
  z = ((z ^ (z >> 30n)) * 0xbf58476d1ce4e5b9n) & MASK64;
  z = ((z ^ (z >> 27n)) * 0x94d049bb133111ebn) & MASK64;
  return (z ^ (z >> 31n)) & MASK64;
}

function summarize(values, unit) {
  const xs = [...values].sort((a, b) => a - b);
  const pct = (p) => {
    if (xs.length === 1) return xs[0];
    const k = (xs.length - 1) * (p / 100);
    const f = Math.floor(k);
    const c = Math.ceil(k);
    return f === c ? xs[f] : xs[f] + (xs[c] - xs[f]) * (k - f);
  };
  const mean = xs.reduce((a, b) => a + b, 0) / xs.length;
  return {
    n: xs.length,
    unit,
    min: Number(xs[0].toFixed(4)),
    p50: Number(pct(50).toFixed(4)),
    p95: Number(pct(95).toFixed(4)),
    p99: Number(pct(99).toFixed(4)),
    max: Number(xs[xs.length - 1].toFixed(4)),
    mean: Number(mean.toFixed(4)),
  };
}

function dirBytes(root) {
  let total = 0;
  for (const entry of fs.readdirSync(root, { withFileTypes: true })) {
    const full = path.join(root, entry.name);
    if (entry.isDirectory()) total += dirBytes(full);
    else if (entry.isFile()) total += fs.statSync(full).size;
  }
  return total;
}

function makeEvent(i, seed) {
  const h = splitmix64(BigInt(seed) + BigInt(i));
  const tok = h.toString(16).padStart(16, "0");
  const phase = i % 4;
  const time = 1797638400000 + i * 1000;
  const seq = i;
  let text;
  if (phase === 0) {
    text = `Turn ${Math.floor(i / 4)}: inspect module_${tok.slice(0, 6)}.go and verify invariant check_${tok.slice(6, 12)} against spec hash ${tok}.`;
  } else if (phase === 1) {
    text = `Reading module_${tok.slice(0, 6)}.go around offset ${Number(h % 4096n)} to confirm guard_${tok.slice(6, 12)} (trace=${tok}).`;
  } else if (phase === 2) {
    text = `ok: module_${tok.slice(0, 6)}.go lines ${Number(h % 500n) + 1}..${Number(h % 500n) + 25} digest=${tok} status=verified bytes=${1024 + Number(h % 4096n)}.`;
  } else {
    text = `Verified invariant check_${tok.slice(6, 12)} in module_${tok.slice(0, 6)}.go; no drift detected (digest=${tok}).`;
  }
  return {
    seq,
    time,
    type: "user/message",
    data: {
      id: `msg_${seq}`,
      role: "user",
      source: { kind: "user" },
      content: [{ type: "text", text }],
    },
    surfaceOp: "append",
  };
}

async function main() {
  const args = parseArgs(process.argv);
  const n = Number(args.n || 10000);
  const seed = Number(args.seed || 20261219);
  const dir = args.dir;
  const dshRoot = args["dsh-root"];
  const compression = args.compression || "zstd";
  const openRuns = Number(args["open-runs"] || (n >= 100000 ? 5 : 10));
  const appendRuns = Number(args["append-runs"] || 20);

  if (!dir || !dshRoot) {
    console.error("--dir and --dsh-root are required");
    process.exit(2);
  }

  const cordisMod = await import(path.join(dshRoot, "node_modules/@deepseek-ai/cordis/lib/index.js"));
  const sessionMod = await import(path.join(dshRoot, "node_modules/@deepseek-ai/dsh-session/lib/index.js"));
  const jsonlMod = await import(path.join(dshRoot, "node_modules/@deepseek-ai/dsh-session-persistence-jsonl/lib/index.js"));
  const Context = cordisMod.Context;
  const JsonlSessionPersistence = jsonlMod.JsonlSessionPersistence;

  const storeDir = path.join(dir, `store-${compression}`);
  fs.mkdirSync(storeDir, { recursive: true });

  const createCtx = new Context();
  const persistence = new JsonlSessionPersistence(createCtx, { root: storeDir, compression });

  const sessionId = "bench-dsh-session";
  const header = sessionMod.buildSessionHeader(sessionId, {
    cwd: dir,
    createdAt: 1797638400000,
  });
  const writeHandle = await persistence.create(header);
  const BATCH = 2000;
  for (let start = 0; start < n; start += BATCH) {
    const end = Math.min(n, start + BATCH);
    const batch = [];
    for (let i = start; i < end; i++) {
      batch.push(makeEvent(i, seed));
    }
    await writeHandle.append(batch);
  }

  const fixtureBytes = dirBytes(storeDir);

  // Measure durable append on the active write handle (cursor = n)
  const appendMs = [];
  for (let i = 0; i < appendRuns; i++) {
    const seq = n + i;
    const t0 = performance.now();
    await writeHandle.append([
      {
        seq,
        time: Date.now(),
        type: "user/message",
        data: {
          id: `msg_${seq}`,
          role: "user",
          source: { kind: "user" },
          content: [{ type: "text", text: `bench append ${i}` }],
        },
        surfaceOp: "append",
      },
    ]);
    appendMs.push(performance.now() - t0);
  }
  if (typeof writeHandle.close === "function") {
    await writeHandle.close();
  }

  // Measure true cold open + read by instantiating a fresh backend each iteration
  // (bypasses coldLogMemo so every iteration is a real cold disk parse).
  const openMs = [];
  let loadedCount = 0;
  for (let i = 0; i < openRuns; i++) {
    const t0 = performance.now();
    const ctx = new Context();
    const svc = new JsonlSessionPersistence(ctx, { root: storeDir, compression });
    const h = await svc.open(sessionId, "read");
    const res = await h.read();
    const dt = performance.now() - t0;
    loadedCount = res.events ? res.events.length : 0;
    if (typeof h.close === "function") await h.close();
    openMs.push(dt);
  }

  if (loadedCount < n) {
    throw new Error(`dsh loaded_events (${loadedCount}) < expected (${n})`);
  }

  const mem = process.memoryUsage();
  console.log(
    JSON.stringify(
      {
        status: "ok",
        compression,
        event_count: n,
        loaded_events: loadedCount,
        fixture_bytes: fixtureBytes,
        cold_open_read: summarize(openMs, "ms"),
        append_durable: summarize(appendMs, "ms"),
        node_rss_kib: Math.round(mem.rss / 1024),
        node_heap_used_kib: Math.round(mem.heapUsed / 1024),
      },
      null,
      2
    )
  );
}

main().catch((err) => {
  console.error(err);
  process.exit(1);
});
