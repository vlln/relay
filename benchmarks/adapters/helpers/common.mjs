/**
 * Shared deterministic corpus & measurement helpers for Node-based benchmark drivers.
 */

import fs from "node:fs";
import path from "node:path";
import { execFileSync } from "node:child_process";

export function parseArgs(argv) {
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

const MASK64 = (1n << 64n) - 1n;
export function splitmix64(x) {
  let z = (BigInt(x) + 0x9e3779b97f4a7c15n) & MASK64;
  z = ((z ^ (z >> 30n)) * 0xbf58476d1ce4e5b9n) & MASK64;
  z = ((z ^ (z >> 27n)) * 0x94d049bb133111ebn) & MASK64;
  return (z ^ (z >> 31n)) & MASK64;
}

export function canonicalTurnFields(i, seed) {
  const h = splitmix64(BigInt(seed) + BigInt(i));
  const tok = h.toString(16).padStart(16, "0");
  const phase = i % 4;
  const timeMs = 1797638400000 + i * 1000;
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
  return { h, tok, phase, timeMs, text };
}

export function summarize(values, unit) {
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

export function dirBytes(root) {
  let total = 0;
  for (const entry of fs.readdirSync(root, { withFileTypes: true })) {
    const full = path.join(root, entry.name);
    if (entry.isDirectory()) total += dirBytes(full);
    else if (entry.isFile()) total += fs.statSync(full).size;
  }
  return total;
}

export function evictFilesPageCache(paths) {
  const list = Array.isArray(paths) ? paths : [paths];
  if (list.length === 0) return;
  try {
    execFileSync(
      "python3",
      [
        "-c",
        "import os,sys\nfor p in sys.argv[1:]:\n  fd=os.open(p,os.O_RDONLY)\n  os.posix_fadvise(fd,0,0,os.POSIX_FADV_DONTNEED)\n  os.close(fd)\n",
        ...list,
      ],
      { stdio: "ignore" }
    );
  } catch {
    // ignore on platforms without posix_fadvise
  }
}

export function evictTreePageCache(root) {
  const files = [];
  const walk = (dir) => {
    for (const entry of fs.readdirSync(dir, { withFileTypes: true })) {
      const full = path.join(dir, entry.name);
      if (entry.isDirectory()) walk(full);
      else if (entry.isFile()) files.push(full);
    }
  };
  walk(root);
  evictFilesPageCache(files);
}
