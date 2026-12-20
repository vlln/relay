#!/usr/bin/env python3
"""Render minimal Redstone-toned SVG benchmark charts from latest.json.

Pure Python stdlib (zero matplotlib/pip dependencies). Captions and host
metadata live in README.md / REPORT.md rather than duplicated inside SVGs.
"""
from __future__ import annotations

import json
import math
from html import escape
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent
EVIDENCE = ROOT / "benchmarks" / "evidence" / "latest.json"
OUT_DIR = ROOT / "docs" / "assets"

MONO = "ui-monospace, 'SFMono-Regular', Menlo, Consolas, monospace"
SANS = "-apple-system, BlinkMacSystemFont, 'Segoe UI', Helvetica, Arial, sans-serif"

C_BG = "#FAFAFB"
C_BORDER = "#E5E7EB"
C_GRID = "#ECEEF1"
C_TEXT = "#1F2328"
C_MUTED = "#6B7280"
C_RED = "#DC2626"      # relay
C_EMERALD = "#15803D"  # fx
C_AMBER = "#B45309"    # dsh
C_LAPIS = "#2563EB"    # pi


def fmt_ms(v: float) -> str:
    if v >= 1000:
        return f"{v/1000:.2f} s"
    if v >= 10:
        return f"{v:.1f} ms"
    return f"{v:.3f} ms"


def render_scaling(data: dict) -> str:
    w, h = 760, 296
    ml, mr, mt, mb = 64, 178, 28, 42
    pw, ph = w - ml - mr, h - mt - mb

    lines = [
        f'<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 {w} {h}" width="{w}" height="{h}" role="img" aria-label="Session Open Scaling">',
        f'  <rect x="1" y="1" width="{w-2}" height="{h-2}" rx="12" fill="{C_BG}" stroke="{C_BORDER}" stroke-width="1.5"/>',
        f'  <rect x="{ml}" y="{mt}" width="{pw}" height="{ph}" fill="#FFFFFF" stroke="{C_BORDER}" stroke-width="1"/>',
    ]

    scales = [100, 10000, 100000, 1000000]
    x_min, x_max = math.log10(100), math.log10(1000000)
    y_min, y_max = math.log10(0.1), math.log10(10000.0)

    def px(n: float) -> float:
        return ml + (math.log10(n) - x_min) / (x_max - x_min) * pw

    def py(ms: float) -> float:
        return mt + (1.0 - (math.log10(ms) - y_min) / (y_max - y_min)) * ph

    for yv, label in [(0.1, "0.1 ms"), (1, "1 ms"), (10, "10 ms"), (100, "100 ms"), (1000, "1 s"), (10000, "10 s")]:
        yy = py(yv)
        lines.append(f'  <line x1="{ml}" y1="{yy:.1f}" x2="{ml+pw}" y2="{yy:.1f}" stroke="{C_GRID}" stroke-width="1"/>')
        lines.append(f'  <text x="{ml-8}" y="{yy+3.5:.1f}" text-anchor="end" font-family="{MONO}" font-size="10.5" fill="{C_MUTED}">{label}</text>')

    for n, label in [(100, "10²"), (10000, "10⁴"), (100000, "10⁵"), (1000000, "10⁶")]:
        xx = px(n)
        lines.append(f'  <line x1="{xx:.1f}" y1="{mt}" x2="{xx:.1f}" y2="{mt+ph}" stroke="{C_GRID}" stroke-width="1"/>')
        lines.append(f'  <text x="{xx:.1f}" y="{mt+ph+18}" text-anchor="middle" font-family="{MONO}" font-size="10.5" fill="{C_MUTED}">{label}</text>')
    lines.append(f'  <text x="{ml + pw/2:.1f}" y="{h-10}" text-anchor="middle" font-family="{SANS}" font-size="11" fill="{C_MUTED}">Events (log)</text>')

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
        ("relay (tail=50)", extract("relay", "scales", "cold_open_fadvise_evicted"), C_RED, False, 2.8),
        ("relay (full)", extract("relay", "uncompacted_scales", "cold_open_fadvise_evicted"), C_RED, True, 1.8),
        ("fx sessions", extract("fx", "scales", "cli_sessions_list"), C_EMERALD, False, 2.0),
        ("dsh (zstd)", extract("dsh", "scales", "cold_open_fadvise_evicted"), C_AMBER, False, 2.0),
        ("pi (tail=50)", extract("pi", "scales", "cold_open_fadvise_evicted"), C_LAPIS, False, 2.0),
    ]

    for _, pts, color, dashed, sw in series:
        if not pts:
            continue
        d = " ".join(f"{'M' if i==0 else 'L'} {px(n):.1f} {py(ms):.1f}" for i, (n, ms) in enumerate(pts))
        dash_attr = ' stroke-dasharray="5 4"' if dashed else ""
        lines.append(f'  <path d="{d}" fill="none" stroke="{color}" stroke-width="{sw}"{dash_attr} stroke-linejoin="round"/>')
        for n, ms in pts:
            r = 3.8 if not dashed else 2.8
            lines.append(f'  <rect x="{px(n)-r:.1f}" y="{py(ms)-r:.1f}" width="{r*2:.1f}" height="{r*2:.1f}" fill="{color}" stroke="#FFFFFF" stroke-width="1"/>')

    pi_1m = data["targets"]["pi"]["session_scaling"]["scales"].get("1000000", {})
    if pi_1m.get("status") != "ok":
        p5 = float(data["targets"]["pi"]["session_scaling"]["scales"]["100000"]["cold_open_fadvise_evicted"]["p50"])
        lines.append(f'  <line x1="{px(100000):.1f}" y1="{py(p5):.1f}" x2="{px(1000000):.1f}" y2="{py(8500):.1f}" stroke="{C_LAPIS}" stroke-width="1.4" stroke-dasharray="3 4" opacity="0.7"/>')
        lines.append(f'  <text x="{px(1000000)-6:.1f}" y="{py(8500)-6:.1f}" text-anchor="end" font-family="{MONO}" font-size="9.5" font-weight="700" fill="{C_LAPIS}">timeout &gt;60s</text>')

    # Compact legend
    lx, ly = ml + pw + 18, mt + 24
    for label, pts, color, dashed, sw in series:
        if not pts:
            continue
        _, last_ms = pts[-1]
        dash_attr = ' stroke-dasharray="4 3"' if dashed else ""
        lines.append(f'  <line x1="{lx}" y1="{ly-4}" x2="{lx+16}" y2="{ly-4}" stroke="{color}" stroke-width="{max(sw,1.9)}"{dash_attr}/>')
        lines.append(f'  <text x="{lx+22}" y="{ly}" font-family="{SANS}" font-size="11" font-weight="600" fill="{C_TEXT}">{escape(label)}</text>')
        lines.append(f'  <text x="{lx+22}" y="{ly+13}" font-family="{MONO}" font-size="10" fill="{C_MUTED}">{fmt_ms(last_ms)}</text>')
        ly += 38

    lines.append("</svg>")
    return "\n".join(lines) + "\n"


def render_startup_footprint(data: dict) -> str:
    w, h = 760, 212
    lines = [
        f'<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 {w} {h}" width="{w}" height="{h}" role="img" aria-label="CLI Startup and Footprint">',
        f'  <rect x="1" y="1" width="{w-2}" height="{h-2}" rx="12" fill="{C_BG}" stroke="{C_BORDER}" stroke-width="1.5"/>',
    ]

    targets = [
        ("fx", "fx", C_EMERALD),
        ("relay", "relay", C_RED),
        ("dsh", "dsh", C_AMBER),
        ("pi", "pi", C_LAPIS),
    ]
    panels = [
        (
            "CLI --version (ms, log)",
            64, 292,
            lambda t: float(data["targets"][t]["cli_startup"]["version"]["latency"]["p50"]),
            fmt_ms,
            math.log10(0.1), math.log10(2000.0),
            [(0.1, "0.1"), (1, "1"), (10, "10"), (100, "100"), (1000, "1k")],
        ),
        (
            "Total size incl. runtime (MiB, log)",
            436, 296,
            lambda t: float(data["targets"][t]["footprint"]["total_with_runtime_bytes"]) / (1024 * 1024),
            lambda m: f"{m:.1f} MiB" if m >= 100 else f"{m:.2f} MiB",
            math.log10(1.0), math.log10(2000.0),
            [(1, "1"), (10, "10"), (100, "100"), (1000, "1k")],
        ),
    ]

    for title, x0, pw, getter, formatter, lo, hi, ticks in panels:
        y0, ph = 34, 140
        lines.append(f'  <text x="{x0}" y="{y0-10}" font-family="{SANS}" font-size="11.5" font-weight="700" fill="{C_TEXT}">{escape(title)}</text>')
        lines.append(f'  <rect x="{x0}" y="{y0}" width="{pw}" height="{ph}" fill="#FFFFFF" stroke="{C_BORDER}" stroke-width="1"/>')

        for tv, tlabel in ticks:
            xx = x0 + (math.log10(tv) - lo) / (hi - lo) * pw
            lines.append(f'  <line x1="{xx:.1f}" y1="{y0}" x2="{xx:.1f}" y2="{y0+ph}" stroke="{C_GRID}" stroke-width="1"/>')
            lines.append(f'  <text x="{xx:.1f}" y="{y0+ph+16}" text-anchor="middle" font-family="{MONO}" font-size="10" fill="{C_MUTED}">{tlabel}</text>')

        order = sorted(targets, key=lambda item: getter(item[0]))
        row_h = ph / len(order)
        for i, (tid, tlabel, color) in enumerate(order):
            val = getter(tid)
            bw = max(5.0, (math.log10(val) - lo) / (hi - lo) * pw)
            by = y0 + i * row_h + 9
            bh = 17
            lines.append(f'  <text x="{x0-8}" y="{by+12.5:.1f}" text-anchor="end" font-family="{MONO}" font-size="11" font-weight="700" fill="{C_TEXT}">{escape(tlabel)}</text>')
            lines.append(f'  <rect x="{x0+1}" y="{by:.1f}" width="{bw:.1f}" height="{bh}" rx="2" fill="{color}" opacity="0.92"/>')
            inside = bw >= pw - 86
            tx = x0 + bw - 7 if inside else x0 + bw + 7
            anchor = "end" if inside else "start"
            tfill = "#FFFFFF" if inside else C_TEXT
            lines.append(f'  <text x="{tx:.1f}" y="{by+12.5:.1f}" text-anchor="{anchor}" font-family="{MONO}" font-size="10" font-weight="700" fill="{tfill}">{escape(formatter(val))}</text>')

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
