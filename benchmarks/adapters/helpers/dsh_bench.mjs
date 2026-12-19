#!/usr/bin/env node
/**
 * Native DeepSeek Harness (dsh) JSONL session persistence benchmark on the
 * canonical corpus using @deepseek-ai/dsh-session-persistence-jsonl.
 * Measures exact N cold open (warm cache + posix_fadvise evicted) BEFORE append,
 * supports both zstd and none compression ablation, 128 KiB large payload append,
 * and torn-tail crash recovery.
 */

import fs from "node:fs";
import path from "node:path";
import { execFileSync } from "node:child_process";
import { performance } from "node:perf_hooks";

function parseArgs(argv) {
  const args = {};
  for (let i = 2; i < argv.length; i++) {
    const k = argv[i];
    if (k.startsWith("--")) {
      if (i + 1 < argv.length && !argv[i + 1].startsWith("--")) {
        args[k.slice(2)] = argv[i + 1];
        i++;
      } else {
        args[k.slice(2)] = true;
      }
    }
  }
  return args;
}

function evictTreePageCache(root) {
  const files = [];
  const walk = (dir) => {
    for (const entry of fs.readdirSync(dir, { withFileTypes: true })) {
      const full = path.join(dir, entry.name);
      if (entry.isDirectory()) walk(full);
      else if (entry.isFile()) files.push(full);
    }
  };
  walk(root);
  if (files.length === 0) return;
  try {
    execFileSync(
      "python3",
      [
        "-c",
        "import os,sys\nfor p in sys.argv[1:]:\n  fd=os.open(p,os.O_RDONLY)\n  os.posix_fadvise(fd,0,0,os.POSIX_FADV_DONTNEED)\n  os.close(fd)\n",
        ...files,
      ],
      { stdio: "ignore" }
    );
  } catch {
    // ignore
  }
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
    iqr: Number((pct(75) - pct(25)).toFixed(4)),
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
  if (typeof writeHandle.close === "function") {
    await writeHandle.close();
  }

  const fixtureBytes = dirBytes(storeDir);

  // 1. Measure true cold open+read with posix_fadvise eviction BEFORE any benchmark appends (exact N events!)
  const openEvictedMs = [];
  let loadedCount = 0;
  for (let i = 0; i < openRuns; i++) {
    evictTreePageCache(storeDir);
    const t0 = performance.now();
    const ctx = new Context();
    const svc = new JsonlSessionPersistence(ctx, { root: storeDir, compression });
    const h = await svc.open(sessionId, "read");
    const res = await h.read();
    const dt = performance.now() - t0;
    loadedCount = res.events ? res.events.length : 0;
    if (typeof h.close === "function") await h.close();
    openEvictedMs.push(dt);
  }

  // 2. Measure cold open+read on warm OS page cache (exact N events)
  const openWarmMs = [];
  for (let i = 0; i < openRuns; i++) {
    const t0 = performance.now();
    const ctx = new Context();
    const svc = new JsonlSessionPersistence(ctx, { root: storeDir, compression });
    const h = await svc.open(sessionId, "read");
    const res = await h.read();
    const dt = performance.now() - t0;
    loadedCount = res.events ? res.events.length : 0;
    if (typeof h.close === "function") await h.close();
    openWarmMs.push(dt);
  }

  if (loadedCount !== n) {
    throw new Error(`dsh loaded_events (${loadedCount}) !== expected (${n})`);
  }

  // 3. Measure durable append on an opened write handle
  const appCtx = new Context();
  const appSvc = new JsonlSessionPersistence(appCtx, { root: storeDir, compression });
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
        data: {
          id: `msg_${seq}`,
          role: "user",
          source: { kind: "user" },
          content: [{ type: "text", text: bigText }],
        },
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
    // Torn-tail recovery test on uncompressed JSONL
    const logFile = findSessionLog(storeDir);
    if (logFile) {
      fs.appendFileSync(logFile, '{"seq":999999,"time":1797638999999,"type":"user/message","data":{"id":"torn');
      const tRec = performance.now();
      try {
        const recCtx = new Context();
        const recSvc = new JsonlSessionPersistence(recCtx, { root: storeDir, compression: "none" });
        const h = await recSvc.open(sessionId, "write");
        const res = await h.read();
        const nextSeq = res.events.length;
        await h.append([
          {
            seq: nextSeq,
            time: Date.now(),
            type: "user/message",
            data: {
              id: `msg_${nextSeq}`,
              role: "user",
              source: { kind: "user" },
              content: [{ type: "text", text: "post-recovery valid event" }],
            },
            surfaceOp: "append",
          },
        ]);
        if (typeof h.close === "function") await h.close();
        const recMs = performance.now() - tRec;
        // Re-open cleanly to verify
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
