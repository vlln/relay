#!/usr/bin/env node
/**
 * Native Pi SessionManager scaling benchmark on the canonical corpus.
 * Measures compacted & uncompacted cold open (warm cache + posix_fadvise evicted),
 * projection, append, in-file branch, standalone branched session export,
 * 128 KiB large payload append, and torn-tail recovery.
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

function evictPageCache(filePath) {
  try {
    execFileSync(
      "python3",
      [
        "-c",
        "import os,sys; fd=os.open(sys.argv[1],os.O_RDONLY); os.posix_fadvise(fd,0,0,os.POSIX_FADV_DONTNEED); os.close(fd)",
        filePath,
      ],
      { stdio: "ignore" }
    );
  } catch {
    // ignore if unsupported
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

async function writeCanonicalPiSession(filePath, n, seed, tail, compacted) {
  const ws = fs.createWriteStream(filePath, { highWaterMark: 512 * 1024 });
  const writeLine = async (line) => {
    if (!ws.write(line + "\n")) {
      await new Promise((resolve) => ws.once("drain", resolve));
    }
  };
  const baseTs = 1797638400000;
  await writeLine(
    JSON.stringify({
      type: "session",
      version: 3,
      id: "bench-pi-session",
      timestamp: "2026-12-19T00:00:00.000Z",
      cwd: path.dirname(filePath),
    })
  );

  const keptAt = Math.max(0, n - tail);
  const keptId = `e${String(keptAt).padStart(7, "0")}`;
  let prevId = null;

  for (let i = 0; i < n; i++) {
    const id = `e${String(i).padStart(7, "0")}`;
    const ts = new Date(baseTs + i * 1000).toISOString();
    if (compacted && n >= 100 && i === n - 1) {
      await writeLine(
        JSON.stringify({
          type: "compaction",
          id,
          parentId: prevId,
          timestamp: ts,
          summary: `Compacted ${keptAt} prior events`,
          firstKeptEntryId: keptId,
          tokensBefore: keptAt * 32,
        })
      );
      prevId = id;
      continue;
    }

    const h = splitmix64(BigInt(seed) + BigInt(i));
    const tok = h.toString(16).padStart(16, "0");
    const phase = i % 4;
    let message;
    if (phase === 0) {
      message = {
        role: "user",
        content: `Turn ${Math.floor(i / 4)}: inspect module_${tok.slice(0, 6)}.go and verify invariant check_${tok.slice(6, 12)} against spec hash ${tok}.`,
        timestamp: baseTs + i * 1000,
      };
    } else if (phase === 1) {
      message = {
        role: "assistant",
        content: [
          {
            type: "text",
            text: `Reading module_${tok.slice(0, 6)}.go around offset ${Number(h % 4096n)} to confirm guard_${tok.slice(6, 12)} (trace=${tok}).`,
          },
          {
            type: "toolCall",
            id: `call_${String(i).padStart(8, "0")}`,
            name: "read_file",
            arguments: { path: "module.go" },
          },
        ],
        api: "anthropic-messages",
        provider: "anthropic",
        model: "bench-model",
        usage: { input: 10, output: 10, cacheRead: 0, cacheWrite: 0, totalTokens: 20, cost: { input: 0, output: 0, cacheRead: 0, cacheWrite: 0, total: 0 } },
        stopReason: "toolUse",
        timestamp: baseTs + i * 1000,
      };
    } else if (phase === 2) {
      message = {
        role: "toolResult",
        toolCallId: `call_${String(i - 1).padStart(8, "0")}`,
        toolName: "read_file",
        content: [
          {
            type: "text",
            text: `ok: module_${tok.slice(0, 6)}.go lines ${Number(h % 500n) + 1}..${Number(h % 500n) + 25} digest=${tok} status=verified bytes=${1024 + Number(h % 4096n)}.`,
          },
        ],
        isError: false,
        timestamp: baseTs + i * 1000,
      };
    } else {
      message = {
        role: "assistant",
        content: [
          {
            type: "text",
            text: `Verified invariant check_${tok.slice(6, 12)} in module_${tok.slice(0, 6)}.go; no drift detected (digest=${tok}).`,
          },
        ],
        api: "anthropic-messages",
        provider: "anthropic",
        model: "bench-model",
        usage: { input: 10, output: 10, cacheRead: 0, cacheWrite: 0, totalTokens: 20, cost: { input: 0, output: 0, cacheRead: 0, cacheWrite: 0, total: 0 } },
        stopReason: "stop",
        timestamp: baseTs + i * 1000,
      };
    }

    await writeLine(
      JSON.stringify({
        type: "message",
        id,
        parentId: prevId,
        timestamp: ts,
        message,
      })
    );
    prevId = id;
  }

  await new Promise((resolve, reject) => {
    ws.on("error", reject);
    ws.end(resolve);
  });
  return { size: fs.statSync(filePath).size, keptId, leafId: prevId };
}

async function main() {
  const args = parseArgs(process.argv);
  const n = Number(args.n || 10000);
  const seed = Number(args.seed || 20261219);
  const tail = Number(args.tail || 50);
  const mode = args.mode || "compacted";
  const compacted = mode === "compacted";
  const dir = args.dir;
  const modPath = args.module;
  const openRuns = Number(args["open-runs"] || (n >= 100000 ? 5 : 10));
  const projRuns = Number(args["proj-runs"] || 20);
  const appendRuns = Number(args["append-runs"] || 20);
  const extra = Boolean(args.extra);

  if (!dir || !modPath) {
    console.error("--dir and --module are required");
    process.exit(2);
  }

  const { SessionManager } = await import(modPath);
  fs.mkdirSync(dir, { recursive: true });
  const sessionFile = path.join(dir, "session.jsonl");
  const { size: fixtureBytes, keptId, leafId } = await writeCanonicalPiSession(sessionFile, n, seed, tail, compacted);

  // 1. Cold open with posix_fadvise page-cache eviction
  const openEvictedMs = [];
  for (let i = 0; i < openRuns; i++) {
    evictPageCache(sessionFile);
    const t0 = performance.now();
    SessionManager.open(sessionFile, dir);
    openEvictedMs.push(performance.now() - t0);
  }

  // 2. Cold open on warm OS page cache
  const openWarmMs = [];
  let sm = null;
  for (let i = 0; i < openRuns; i++) {
    const t0 = performance.now();
    sm = SessionManager.open(sessionFile, dir);
    openWarmMs.push(performance.now() - t0);
  }

  // 3. Projection
  const projMs = [];
  let projectedMessages = 0;
  for (let i = 0; i < projRuns; i++) {
    const t0 = performance.now();
    const ctx = sm.buildSessionContext();
    projMs.push(performance.now() - t0);
    projectedMessages = ctx.messages.length;
  }

  // 4. In-file branch (tree pointer) + 1 message
  const beforeBranchBytes = dirBytes(dir);
  const tBranch = performance.now();
  sm.branch(keptId);
  sm.appendMessage({ role: "user", content: "branched turn", timestamp: Date.now() });
  const branchInFileMs = performance.now() - tBranch;
  const branchInFileDeltaBytes = dirBytes(dir) - beforeBranchBytes;

  // 5. Standalone branched session export (copies branch path into a new JSONL file)
  const beforeExportBytes = dirBytes(dir);
  const tExport = performance.now();
  const exportedPath = sm.createBranchedSession(leafId);
  const forkExportMs = performance.now() - tExport;
  const forkExportDeltaBytes = dirBytes(dir) - beforeExportBytes;

  // 6. Append (buffered, no fsync)
  const appendMs = [];
  for (let i = 0; i < appendRuns; i++) {
    const t0 = performance.now();
    sm.appendMessage({ role: "user", content: `bench append ${i}`, timestamp: Date.now() });
    appendMs.push(performance.now() - t0);
  }

  let largeAppend = null;
  let tornTail = null;
  if (extra) {
    const bigText = "0123456789abcdef".repeat(8 * 1024); // 131,072 bytes
    const beforeLog = fs.statSync(sessionFile).size;
    const tBig = performance.now();
    sm.appendMessage({
      role: "toolResult",
      toolCallId: "call_big_128k",
      toolName: "read_file",
      content: [{ type: "text", text: bigText }],
      isError: false,
      timestamp: Date.now(),
    });
    const bigMs = performance.now() - tBig;
    const afterLog = fs.statSync(sessionFile).size;
    largeAppend = {
      status: "ok",
      payload_bytes: bigText.length,
      elapsed_ms: Number(bigMs.toFixed(4)),
      delta_log_bytes: afterLog - beforeLog,
      delta_total_bytes: afterLog - beforeLog,
    };

    // Torn-tail crash recovery test
    const tornDir = path.join(dir, "torn_test");
    fs.mkdirSync(tornDir, { recursive: true });
    const tornFile = path.join(tornDir, "torn.jsonl");
    await writeCanonicalPiSession(tornFile, n, seed, tail, false);
    const bytesBeforeTorn = fs.statSync(tornFile).size;
    fs.appendFileSync(tornFile, '{"type":"message","id":"torn_crash","message":{"role":"user","content":"truncated');
    const tRec = performance.now();
    try {
      const smTorn = SessionManager.open(tornFile, tornDir);
      const countOnOpen = smTorn.getEntries().length;
      smTorn.appendMessage({ role: "user", content: "post-recovery valid event", timestamp: Date.now() });
      const recMs = performance.now() - tRec;
      // Re-open to verify whether the subsequent append was fused onto the torn line or survived cleanly
      const smReopen = SessionManager.open(tornFile, tornDir);
      const countAfterReopen = smReopen.getEntries().length;
      const tailRaw = fs.readFileSync(tornFile, "utf8").slice(bytesBeforeTorn);
      tornTail = {
        status: countAfterReopen === n + 1 ? "auto_repaired_and_appended" : "torn_line_not_truncated_fused_append_lost",
        recovery_ms: Number(recMs.toFixed(4)),
        entries_on_open: countOnOpen,
        entries_after_reopen: countAfterReopen,
        expected_count: n + 1,
        tail_contains_torn_prefix: tailRaw.includes("torn_crash"),
      };
    } catch (err) {
      tornTail = { status: "rejected_error", error: String(err) };
    }
  }

  const mem = process.memoryUsage();
  const out = {
    status: "ok",
    mode,
    event_count: n,
    fixture_bytes: fixtureBytes,
    projected_messages: projectedMessages,
    cold_open_warm_cache: summarize(openWarmMs, "ms"),
    cold_open_fadvise_evicted: summarize(openEvictedMs, "ms"),
    project: summarize(projMs, "ms"),
    append: summarize(appendMs, "ms"),
    branch_in_file: {
      elapsed_ms: Number(branchInFileMs.toFixed(4)),
      delta_bytes: branchInFileDeltaBytes,
    },
    fork_standalone_file: {
      created: Boolean(exportedPath),
      elapsed_ms: Number(forkExportMs.toFixed(4)),
      delta_bytes: forkExportDeltaBytes,
    },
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
