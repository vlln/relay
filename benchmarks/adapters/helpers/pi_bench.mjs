#!/usr/bin/env node
/**
 * Native Pi SessionManager scaling benchmark on the canonical corpus.
 * Exercises @mariozechner/pi-coding-agent's real SessionManager.open(),
 * buildSessionContext(), and appendMessage().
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

async function writeCanonicalPiSession(filePath, n, seed, tail) {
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
    if (n >= 100 && i === n - 1) {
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
  return fs.statSync(filePath).size;
}

async function main() {
  const args = parseArgs(process.argv);
  const n = Number(args.n || 10000);
  const seed = Number(args.seed || 20261219);
  const tail = Number(args.tail || 50);
  const dir = args.dir;
  const modPath = args.module;
  const openRuns = Number(args["open-runs"] || (n >= 100000 ? 5 : 10));
  const projRuns = Number(args["proj-runs"] || 20);
  const appendRuns = Number(args["append-runs"] || 20);

  if (!dir || !modPath) {
    console.error("--dir and --module are required");
    process.exit(2);
  }

  const { SessionManager } = await import(modPath);
  fs.mkdirSync(dir, { recursive: true });
  const sessionFile = path.join(dir, "session.jsonl");
  const fixtureBytes = await writeCanonicalPiSession(sessionFile, n, seed, tail);

  // Warmup
  SessionManager.open(sessionFile, dir);

  const openMs = [];
  let sm = null;
  for (let i = 0; i < openRuns; i++) {
    const t0 = performance.now();
    sm = SessionManager.open(sessionFile, dir);
    openMs.push(performance.now() - t0);
  }

  const projMs = [];
  let projectedMessages = 0;
  for (let i = 0; i < projRuns; i++) {
    const t0 = performance.now();
    const ctx = sm.buildSessionContext();
    projMs.push(performance.now() - t0);
    projectedMessages = ctx.messages.length;
  }

  const appendMs = [];
  for (let i = 0; i < appendRuns; i++) {
    const t0 = performance.now();
    sm.appendMessage({
      role: "user",
      content: `bench append ${i}`,
      timestamp: Date.now(),
    });
    appendMs.push(performance.now() - t0);
  }

  const mem = process.memoryUsage();
  console.log(
    JSON.stringify(
      {
        status: "ok",
        event_count: n,
        fixture_bytes: fixtureBytes,
        projected_messages: projectedMessages,
        cold_open: summarize(openMs, "ms"),
        project: summarize(projMs, "ms"),
        append: summarize(appendMs, "ms"),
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
