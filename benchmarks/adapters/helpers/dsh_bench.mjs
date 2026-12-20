#!/usr/bin/env node
/**
 * Native DeepSeek Harness (dsh) JSONL session persistence benchmark on the
 * canonical corpus using @deepseek-ai/dsh-session-persistence-jsonl.
 */

import fs from "node:fs";
import path from "node:path";
import { performance } from "node:perf_hooks";
import {
  canonicalTurnFields,
  dirBytes,
  evictTreePageCache,
  parseArgs,
  summarize,
} from "./common.mjs";

function findSessionLog(root) {
  for (const entry of fs.readdirSync(root, { withFileTypes: true })) {
    const full = path.join(root, entry.name);
    if (entry.isDirectory()) {
      const found = findSessionLog(full);
      if (found) return found;
    } else if (entry.isFile() && entry.name.startsWith("session.v4.jsonl")) {
      return full;
    }
  }
  return null;
}

function makeEvent(i, seed) {
  const { timeMs, text } = canonicalTurnFields(i, seed);
  return {
    seq: i,
    time: timeMs,
    type: "user/message",
    data: {
      id: `msg_${i}`,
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
  const appendRuns = Number(args["append-runs"] || 15);
  const extra = Boolean(args.extra);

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
  const header = sessionMod.buildSessionHeader(sessionId, { cwd: dir, createdAt: 1797638400000 });
  const writeHandle = await persistence.create(header);
  const BATCH = 2000;
  for (let start = 0; start < n; start += BATCH) {
    const end = Math.min(n, start + BATCH);
    const batch = [];
    for (let i = start; i < end; i++) batch.push(makeEvent(i, seed));
    await writeHandle.append(batch);
  }
  if (typeof writeHandle.close === "function") await writeHandle.close();

  const fixtureBytes = dirBytes(storeDir);

  const openEvictedMs = [];
  let loadedCount = 0;
  for (let i = 0; i < openRuns; i++) {
    evictTreePageCache(storeDir);
    const t0 = performance.now();
    const svc = new JsonlSessionPersistence(new Context(), { root: storeDir, compression });
    const h = await svc.open(sessionId, "read");
    const res = await h.read();
    openEvictedMs.push(performance.now() - t0);
    loadedCount = res.events ? res.events.length : 0;
    if (typeof h.close === "function") await h.close();
  }

  const openWarmMs = [];
  for (let i = 0; i < openRuns; i++) {
    const t0 = performance.now();
    const svc = new JsonlSessionPersistence(new Context(), { root: storeDir, compression });
    const h = await svc.open(sessionId, "read");
    const res = await h.read();
    openWarmMs.push(performance.now() - t0);
    loadedCount = res.events ? res.events.length : 0;
    if (typeof h.close === "function") await h.close();
  }

  if (loadedCount !== n) {
    throw new Error(`dsh loaded_events (${loadedCount}) !== expected (${n})`);
  }

  const appSvc = new JsonlSessionPersistence(new Context(), { root: storeDir, compression });
  const rwHandle = await appSvc.open(sessionId, "write");
  const appendMs = [];
  for (let i = 0; i < appendRuns; i++) {
    const seq = n + i;
    const t0 = performance.now();
    await rwHandle.append([
      {
        seq,
        time: Date.now(),
        type: "user/message",
        data: { id: `msg_${seq}`, role: "user", source: { kind: "user" }, content: [{ type: "text", text: `bench append ${i}` }] },
        surfaceOp: "append",
      },
    ]);
    appendMs.push(performance.now() - t0);
  }

  let largeAppend = null;
  let tornTail = null;
  if (extra) {
    const bigText = "0123456789abcdef".repeat(8 * 1024); // 131,072 bytes
    const beforeTotal = dirBytes(storeDir);
    const seq = n + appendRuns;
    const tBig = performance.now();
    await rwHandle.append([
      {
        seq,
        time: Date.now(),
        type: "user/message",
        data: { id: `msg_${seq}`, role: "user", source: { kind: "user" }, content: [{ type: "text", text: bigText }] },
        surfaceOp: "append",
      },
    ]);
    const bigMs = performance.now() - tBig;
    const afterTotal = dirBytes(storeDir);
    largeAppend = {
      status: "ok",
      payload_bytes: bigText.length,
      elapsed_ms: Number(bigMs.toFixed(4)),
      delta_total_bytes: afterTotal - beforeTotal,
    };
  }
  if (typeof rwHandle.close === "function") await rwHandle.close();

  if (extra && compression === "none") {
    const logFile = findSessionLog(storeDir);
    if (logFile) {
      fs.appendFileSync(logFile, '{"seq":999999,"time":1797638999999,"type":"user/message","data":{"id":"torn');
      const tRec = performance.now();
      try {
        const recSvc = new JsonlSessionPersistence(new Context(), { root: storeDir, compression: "none" });
        const h = await recSvc.open(sessionId, "write");
        const res = await h.read();
        const nextSeq = res.events.length;
        await h.append([
          {
            seq: nextSeq,
            time: Date.now(),
            type: "user/message",
            data: { id: `msg_${nextSeq}`, role: "user", source: { kind: "user" }, content: [{ type: "text", text: "post-recovery valid event" }] },
            surfaceOp: "append",
          },
        ]);
        if (typeof h.close === "function") await h.close();
        const recMs = performance.now() - tRec;
        const verifySvc = new JsonlSessionPersistence(new Context(), { root: storeDir, compression: "none" });
        const vh = await verifySvc.open(sessionId, "read");
        const vres = await vh.read();
        if (typeof vh.close === "function") await vh.close();
        tornTail = {
          status: vres.events.length === nextSeq + 1 ? "auto_repaired_and_appended" : "mismatch",
          recovery_ms: Number(recMs.toFixed(4)),
          entries_after: vres.events.length,
          expected_count: nextSeq + 1,
        };
      } catch (err) {
        tornTail = { status: "rejected_error", error: String(err) };
      }
    }
  }

  const mem = process.memoryUsage();
  const out = {
    status: "ok",
    compression,
    event_count: n,
    loaded_events: loadedCount,
    fixture_bytes: fixtureBytes,
    cold_open_warm_cache: summarize(openWarmMs, "ms"),
    cold_open_fadvise_evicted: summarize(openEvictedMs, "ms"),
    append_durable: summarize(appendMs, "ms"),
    node_rss_kib: Math.round(mem.rss / 1024),
    node_heap_used_kib: Math.round(mem.heapUsed / 1024),
  };
  if (largeAppend) out.large_append_128k = largeAppend;
  if (tornTail) out.torn_tail_recovery = tornTail;
  console.log(JSON.stringify(out, null, 2));
}

main().catch((err) => {
  console.error(err);
  process.exit(1);
});
