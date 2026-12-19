#!/usr/bin/env python3
"""Render Redstone-Repeater-styled SVG benchmark charts from latest.json.

Pure Python stdlib (zero matplotlib/pip dependencies). Re-run after
`benchmarks/run.py` to keep README charts strictly synced with raw evidence.
"""
from __future__ import annotations

import json
import math
from html import escape
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent
EVIDENCE = ROOT / "benchmarks" / "evidence" / "latest.json"
OUT_DIR = ROOT / "docs" / "assets"

MONO = "ui-monospace, 'SFMono-Regular', Menlo, Consolas, 'Liberation Mono', monospace"
SANS = "-apple-system, BlinkMacSystemFont, 'Segoe UI', Helvetica, Arial, sans-serif"

# Shared Minecraft Redstone Repeater / mineral palette
C_BG = "#FAFAFB"
C_BORDER = "#DFE2E7"
C_GRID = "#ECEEF1"
C_TEXT = "#1F2328"
C_MUTED = "#57606A"
C_RED = "#DC2626"      # relay (Redstone)
C_EMERALD = "#15803D"  # fx (Emerald)
C_AMBER = "#B45309"    # dsh (Gold / Amber)
C_LAPIS = "#2563EB"    # pi (Lapis)


def svg_header(w: int, h: int, title: str, subtitle: str) -> list[str]:
    return [
        f'<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 {w} {h}" width="{w}" height="{h}" role="img" aria-label="{escape(title)}">',
        "  <defs>",
        '    <pattern id="pxg" width="16" height="16" patternUnits="userSpaceOnUse">',
        f'      <path d="M 16 0 L 0 0 0 16" fill="none" stroke="{C_GRID}" stroke-width="1"/>',
        "    </pattern>",
        f'    <clipPath id="cardClip"><rect x="2" y="2" width="{w-4}" height="{h-4}" rx="11"/></clipPath>',
        "  </defs>",
        f'  <rect x="1" y="1" width="{w-2}" height="{h-2}" rx="12" fill="{C_BG}" stroke="{C_BORDER}" stroke-width="2"/>',
        '  <g clip-path="url(#cardClip)">',
        f'    <rect x="2" y="2" width="{w-4}" height="{h-4}" fill="url(#pxg)" opacity="0.55"/>',
        f'    <rect x="0" y="{h-7}" width="{w}" height="7" fill="{C_GRID}"/>',
        f'    <rect x="0" y="{h-7}" width="160" height="7" fill="{C_RED}"/>',
        "  </g>",
        # Tiny repeater emblem mark
        '  <g transform="translate(26, 22)">',
        '    <rect x="0" y="0" width="22" height="22" rx="3" fill="#D1D5DB" stroke="#4B5056" stroke-width="1.5"/>',
        '    <rect x="3" y="9" width="16" height="4" fill="#32363C"/>',
        f'    <rect x="4" y="10" width="14" height="2" fill="{C_RED}"/>',
        f'    <rect x="5" y="7" width="4" height="8" fill="{C_RED}"/>',
        f'    <rect x="13" y="7" width="4" height="8" fill="{C_RED}"/>',
        "  </g>",
        f'  <text x="58" y="34" font-family="{SANS}" font-size="16" font-weight="700" fill="{C_TEXT}">{escape(title)}</text>',
        f'  <text x="58" y="51" font-family="{MONO}" font-size="11" fill="{C_MUTED}">{escape(subtitle)}</text>',
    ]


def fmt_ms(v: float) -> str:
    if v >= 1000:
        return f"{v:,.0f} ms"
    if v >= 10:
        return f"{v:.1f} ms"
    return f"{v:.3f} ms"


def fmt_mib(b: int) -> str:
    return f"{b / (1024 * 1024):.2f} MiB"


def render_scaling(data: dict) -> str:
    w, h = 880, 404
    ml, mr, mt, mb = 78, 212, 88, 56
    pw, ph = w - ml - mr, h - mt - mb

    host = data["host"]
    subtitle = f"Source: benchmarks/evidence/latest.json · {host['cpu_model']} · {host['workdir_filesystem']} · fadvise-evicted p50"
    lines = svg_header(w, h, "Session Open Scaling (N = 10² → 10⁶)", subtitle)

    scales = [100, 10000, 100000, 1000000]
    x_min, x_max = math.log10(100), math.log10(1000000)
    y_min, y_max = math.log10(0.1), math.log10(10000.0)

    def px(n: float) -> float:
        return ml + (math.log10(n) - x_min) / (x_max - x_min) * pw

    def py(ms: float) -> float:
        return mt + (1.0 - (math.log10(ms) - y_min) / (y_max - y_min)) * ph

    # Plot frame
    lines.append(f'  <rect x="{ml}" y="{mt}" width="{pw}" height="{ph}" fill="#FFFFFF" stroke="{C_BORDER}" stroke-width="1"/>')

    # Y gridlines (log10 decades)
    for yv, label in [(0.1, "0.1 ms"), (1, "1 ms"), (10, "10 ms"), (100, "100 ms"), (1000, "1 s"), (10000, "10 s")]:
        yy = py(yv)
        lines.append(f'  <line x1="{ml}" y1="{yy:.1f}" x2="{ml+pw}" y2="{yy:.1f}" stroke="{C_GRID}" stroke-width="1"/>')
        lines.append(f'  <text x="{ml-10}" y="{yy+4:.1f}" text-anchor="end" font-family="{MONO}" font-size="11" fill="{C_MUTED}">{label}</text>')

    # X ticks
    for n, label in [(100, "10²"), (10000, "10⁴"), (100000, "10⁵"), (1000000, "10⁶")]:
        xx = px(n)
        lines.append(f'  <line x1="{xx:.1f}" y1="{mt}" x2="{xx:.1f}" y2="{mt+ph}" stroke="{C_GRID}" stroke-width="1"/>')
        lines.append(f'  <text x="{xx:.1f}" y="{mt+ph+20}" text-anchor="middle" font-family="{MONO}" font-size="11" fill="{C_MUTED}">{label}</text>')
    lines.append(f'  <text x="{ml + pw/2:.1f}" y="{h-18}" text-anchor="middle" font-family="{SANS}" font-size="12" fill="{C_MUTED}">Session history length (events, log scale)</text>')

    def extract(target: str, bucket: str, metric: str) -> list[tuple[int, float]]:
        pts = []
        src = data["targets"][target]["session_scaling"].get(bucket, {})
        for n in scales:
            row = src.get(str(n))
            if row and row.get("status") == "ok" and isinstance(row.get(metric), dict):
                val = row[metric]["latency"]["p50"] if "latency" in row[metric] else row[metric]["p50"]
                pts.append((n, float(val)))
        return pts

    series = [
        ("relay (checkpoint, tail=50)", extract("relay", "scales", "cold_open_fadvise_evicted"), C_RED, False, 3.0),
        ("relay (full replay)", extract("relay", "uncompacted_scales", "cold_open_fadvise_evicted"), C_RED, True, 1.8),
        ("fx sessions (schema-v3)", extract("fx", "scales", "cli_sessions_list"), C_EMERALD, False, 2.2),
        ("dsh (zstd full read)", extract("dsh", "scales", "cold_open_fadvise_evicted"), C_AMBER, False, 2.2),
        ("pi (checkpoint, tail=50)", extract("pi", "scales", "cold_open_fadvise_evicted"), C_LAPIS, False, 2.2),
    ]

    for label, pts, color, dashed, sw in series:
        if not pts:
            continue
        d = " ".join(f"{'M' if i==0 else 'L'} {px(n):.1f} {py(ms):.1f}" for i, (n, ms) in enumerate(pts))
        dash_attr = ' stroke-dasharray="6 4"' if dashed else ""
        lines.append(f'  <path d="{d}" fill="none" stroke="{color}" stroke-width="{sw}"{dash_attr} stroke-linejoin="round"/>')
        for n, ms in pts:
            r = 4.2 if not dashed else 3.2
            lines.append(f'  <rect x="{px(n)-r:.1f}" y="{py(ms)-r:.1f}" width="{r*2:.1f}" height="{r*2:.1f}" fill="{color}" stroke="#FFFFFF" stroke-width="1"/>')

    # Direct timeout marker for pi at N=1e6
    pi_1m = data["targets"]["pi"]["session_scaling"]["scales"].get("1000000", {})
    if pi_1m.get("status") != "ok":
        xx, yy = px(1000000), py(8000)
        lines.append(f'  <line x1="{px(100000):.1f}" y1="{py(float(data["targets"]["pi"]["session_scaling"]["scales"]["100000"]["cold_open_fadvise_evicted"]["p50"])):.1f}" x2="{xx:.1f}" y2="{yy:.1f}" stroke="{C_LAPIS}" stroke-width="1.5" stroke-dasharray="3 4" opacity="0.7"/>')
        lines.append(f'  <text x="{xx-6:.1f}" y="{yy-8:.1f}" text-anchor="end" font-family="{MONO}" font-size="10" font-weight="700" fill="{C_LAPIS}">pi timeout (&gt;60s)</text>')

    # Clean right-hand legend with exact N=1e6 (or max) values
    lx = ml + pw + 18
    ly = mt + 14
    lines.append(f'  <text x="{lx}" y="{ly}" font-family="{SANS}" font-size="11" font-weight="700" fill="{C_TEXT}">Engine (rightmost value)</text>')
    ly += 22
    for label, pts, color, dashed, sw in series:
        if not pts:
            continue
        last_n, last_ms = pts[-1]
        dash_attr = ' stroke-dasharray="5 3"' if dashed else ""
        lines.append(f'  <line x1="{lx}" y1="{ly-4}" x2="{lx+18}" y2="{ly-4}" stroke="{color}" stroke-width="{max(sw,2.0)}"{dash_attr}/>')
        lines.append(f'  <text x="{lx+24}" y="{ly}" font-family="{SANS}" font-size="11" font-weight="600" fill="{C_TEXT}">{escape(label)}</text>')
        tag = f"N=10⁶" if last_n == 1000000 else f"N=10⁵"
        lines.append(f'  <text x="{lx+24}" y="{ly+14}" font-family="{MONO}" font-size="10.5" fill="{C_MUTED}">{fmt_ms(last_ms)} ({tag})</text>')
        ly += 38

    lines.append(f'  <text x="{lx}" y="{mt+ph-12}" font-family="{SANS}" font-size="10" fill="{C_MUTED}">Lower is better · Log-log axes</text>')
    lines.append(f'  <text x="{lx}" y="{mt+ph+2}" font-family="{SANS}" font-size="10" fill="{C_MUTED}">fx measures CLI: fx sessions</text>')
    lines.append("</svg>")
    return "\n".join(lines) + "\n"


def render_startup_footprint(data: dict) -> str:
    w, h = 880, 316
    lines = svg_header(
        w,
        h,
        "CLI Cold Startup & Installed Footprint",
        "Source: benchmarks/evidence/latest.json · --version p50 (n=15) & total closure incl. runtime · Log scale",
    )

    targets = [
        ("fx", "fx 0.0.21 (Zig static)", C_EMERALD),
        ("relay", "relay 3.0.0-dev (Go static)", C_RED),
        ("dsh", "dsh 0.3.0-rc.4 (Node)", C_AMBER),
        ("pi", "pi 0.73.1 (Node)", C_LAPIS),
    ]

    panels = [
        (
            "CLI --version p50 (ms)",
            40,
            390,
            lambda t: float(data["targets"][t]["cli_startup"]["version"]["latency"]["p50"]),
            fmt_ms,
            math.log10(0.1),
            math.log10(2000.0),
            [(0.1, "0.1"), (1, "1"), (10, "10"), (100, "100"), (1000, "1k")],
        ),
        (
            "Total Installed Size incl. Runtime (MiB)",
            468,
            382,
            lambda t: float(data["targets"][t]["footprint"]["total_with_runtime_bytes"]) / (1024 * 1024),
            lambda m: f"{m:.2f} MiB",
            math.log10(1.0),
            math.log10(2000.0),
            [(1, "1"), (10, "10"), (100, "100"), (1000, "1k")],
        ),
    ]

    for title, x0, pw, getter, formatter, lo, hi, ticks in panels:
        y0, ph = 86, 178
        lines.append(f'  <text x="{x0}" y="{y0-10}" font-family="{SANS}" font-size="12" font-weight="700" fill="{C_TEXT}">{escape(title)}</text>')
        lines.append(f'  <rect x="{x0}" y="{y0}" width="{pw}" height="{ph}" fill="#FFFFFF" stroke="{C_BORDER}" stroke-width="1"/>')

        for tv, tlabel in ticks:
            xx = x0 + (math.log10(tv) - lo) / (hi - lo) * pw
            lines.append(f'  <line x1="{xx:.1f}" y1="{y0}" x2="{xx:.1f}" y2="{y0+ph}" stroke="{C_GRID}" stroke-width="1"/>')
            lines.append(f'  <text x="{xx:.1f}" y="{y0+ph+16}" text-anchor="middle" font-family="{MONO}" font-size="10.5" fill="{C_MUTED}">{tlabel}</text>')

        order = sorted(targets, key=lambda item: getter(item[0]))
        row_h = ph / len(order)
        for i, (tid, tlabel, color) in enumerate(order):
            val = getter(tid)
            bw = max(6.0, (math.log10(val) - lo) / (hi - lo) * pw)
            by = y0 + i * row_h + 18
            bh = 17
            lines.append(f'  <rect x="{x0+1}" y="{by:.1f}" width="{bw:.1f}" height="{bh}" rx="2" fill="{color}" opacity="0.92"/>')
            # Tiny pixel highlight on top edge of bar
            lines.append(f'  <rect x="{x0+1}" y="{by:.1f}" width="{bw:.1f}" height="3" fill="#FFFFFF" opacity="0.22"/>')
            text_x = x0 + bw + 8 if bw < pw - 105 else x0 + bw - 8
            anchor = "start" if bw < pw - 105 else "end"
            fill = C_TEXT if bw < pw - 105 else "#FFFFFF"
            lines.append(f'  <text x="{text_x:.1f}" y="{by+12.5:.1f}" text-anchor="{anchor}" font-family="{MONO}" font-size="10.5" font-weight="700" fill="{fill}">{escape(formatter(val))}</text>')
            # Small target label above or left
            lines.append(f'  <text x="{x0+6}" y="{by-4:.1f}" font-family="{SANS}" font-size="10" fill="{C_MUTED}">{escape(tlabel)}</text>')

    lines.append(f'  <text x="40" y="{h-20}" font-family="{SANS}" font-size="10.5" fill="{C_MUTED}">Shorter bar is better · 0-dep single static binaries (fx, relay) vs. npm + Node runtime trees (pi, dsh).</text>')
    lines.append("</svg>")
    return "\n".join(lines) + "\n"


def main() -> None:
    data = json.loads(EVIDENCE.read_text(encoding="utf-8"))
    OUT_DIR.mkdir(parents=True, exist_ok=True)
    (OUT_DIR / "bench-scaling.svg").write_text(render_scaling(data), encoding="utf-8")
    (OUT_DIR / "bench-startup-footprint.svg").write_text(render_startup_footprint(data), encoding="utf-8")
    print(f"[plot_svg] wrote {OUT_DIR / 'bench-scaling.svg'}")
    print(f"[plot_svg] wrote {OUT_DIR / 'bench-startup-footprint.svg'}")


if __name__ == "__main__":
    main()
