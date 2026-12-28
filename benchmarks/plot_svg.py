#!/usr/bin/env python3
"""Render minimal Redstone-toned SVG benchmark charts (light & dark) from verified evidence JSONs.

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
RELAY_HEAD_EVIDENCE = ROOT / "benchmarks" / "evidence" / "relay-head-latest.json"
JCODE_PSS_EVIDENCE = ROOT / "benchmarks" / "evidence" / "jcode-and-pss-latest.json"
DSH_MICRO_EVIDENCE = ROOT / "benchmarks" / "evidence" / "dsh-micro-latest.json"
OUT_DIR = ROOT / "docs" / "assets"

MONO = "ui-monospace, 'SFMono-Regular', Menlo, Consolas, monospace"
SANS = "-apple-system, BlinkMacSystemFont, 'Segoe UI', Helvetica, Arial, sans-serif"

LIGHT_PALETTE = {
    "bg": "#FAFAFB",
    "frame_bg": "#F6F8FA",
    "frame_stroke": "#D0D7DE",
    "card_bg": "#FFFFFF",
    "card_stroke": "#E5E7EB",
    "track": "#F3F4F6",
    "border": "#E5E7EB",
    "grid": "#ECEEF1",
    "text": "#1F2328",
    "subtext": "#374151",
    "muted": "#6B7280",
    "dot_stroke": "#FFFFFF",
    "red": "#DC2626",      # relay
    "purple": "#7C3AED",   # jcode
    "emerald": "#15803D",  # fx
    "amber": "#B45309",    # dsh
    "lapis": "#2563EB",    # pi
}

DARK_PALETTE = {
    "bg": "#0D1117",
    "frame_bg": "#161B22",
    "frame_stroke": "#30363D",
    "card_bg": "#0D1117",
    "card_stroke": "#21262D",
    "track": "#21262D",
    "border": "#30363D",
    "grid": "#21262D",
    "text": "#E6EDF3",
    "subtext": "#C9D1D9",
    "muted": "#8B949E",
    "dot_stroke": "#0D1117",
    "red": "#EF4444",      # relay
    "purple": "#A78BFA",   # jcode
    "emerald": "#34D399",  # fx
    "amber": "#F59E0B",    # dsh
    "lapis": "#3B82F6",    # pi
}

SUP_MAP = str.maketrans("0123456789-", "⁰¹²³⁴⁵⁶⁷⁸⁹⁻")


def sup(exp: int) -> str:
    return str(exp).translate(SUP_MAP)


def fmt_duration_ms(v: float, prefix: str = "") -> str:
    if v >= 1000.0:
        s = v / 1000.0
        return f"{prefix}{s:.0f} s" if s >= 100.0 else f"{prefix}{s:.1f} s"
    if v >= 100.0:
        return f"{prefix}{v:.0f} ms"
    if v >= 1.0:
        return f"{prefix}{v:.1f} ms"
    return f"{prefix}{v:.2f} ms"


def fmt_bytes(v: float, prefix: str = "") -> str:
    if v >= 1024 * 1024:
        mib = v / (1024 * 1024)
        return f"{prefix}{mib:.0f} MiB" if mib >= 10.0 else f"{prefix}{mib:.1f} MiB"
    if v >= 1024:
        kib = v / 1024.0
        return f"{prefix}{kib:.0f} KiB" if kib >= 10.0 else f"{prefix}{kib:.1f} KiB"
    return f"{prefix}{v:.0f} B"


def fmt_mib(v: float, prefix: str = "") -> str:
    if v >= 100:
        return f"{prefix}{v:.0f} MiB"
    if v >= 1:
        return f"{prefix}{v:.1f} MiB"
    return f"{prefix}{v:.2f} MiB"


def fmt_ms_plain(v: float, prefix: str = "") -> str:
    if v >= 100:
        return f"{prefix}{v:.0f} ms"
    if v >= 1:
        return f"{prefix}{v:.1f} ms"
    return f"{prefix}{v:.2f} ms"


def render_summary_matrix(data: dict, rhead: dict, jpss: dict, dsh_micro: dict, dark: bool = False) -> str:
    """Render 3x2 orthogonal performance matrix across 5 harnesses."""
    p = DARK_PALETTE if dark else LIGHT_PALETTE
    w, h = 880, 368
    card_w, card_h = 268, 148
    gap_x, gap_y = 18, 16
    x0_start, y0_start = 20, 40

    t_data = data["targets"]
    r_data = rhead["targets"]["relay"]

    install_mib = {
        "relay": float(r_data["footprint"]["total_with_runtime_bytes"]) / (1024 * 1024),
        "jcode": float(jpss["jcode"]["binary_bytes"]) / (1024 * 1024),
        "fx": float(t_data["fx"]["footprint"]["total_with_runtime_bytes"]) / (1024 * 1024),
        "dsh": float(t_data["dsh"]["footprint"]["total_with_runtime_bytes"]) / (1024 * 1024),
        "pi": float(t_data["pi"]["footprint"]["total_with_runtime_bytes"]) / (1024 * 1024),
    }
    cli_ms = {
        "relay": float(r_data["cli_startup"]["version"]["latency"]["p50"]),
        "jcode": float(jpss["jcode"]["cli_version"]["p50"]),
        "fx": float(t_data["fx"]["cli_startup"]["version"]["latency"]["p50"]),
        "dsh": float(t_data["dsh"]["cli_startup"]["version"]["latency"]["p50"]),
        "pi": float(t_data["pi"]["cli_startup"]["version"]["latency"]["p50"]),
    }
    ram_1_mib = {
        "relay": float(jpss["relay"]["daemon_acp_pss"]["pss_1_session_mib"]),
        "jcode": float(jpss["jcode"]["daemon_acp_pss"]["pss_1_session_mib"]),
        "fx": float(t_data["fx"]["cli_startup"]["version"]["peak_rss_kib"]["p50"]) / 1024.0,
        "dsh": float(t_data["dsh"]["cli_startup"]["version"]["peak_rss_kib"]["p50"]) / 1024.0,
        "pi": float(t_data["pi"]["cli_startup"]["version"]["peak_rss_kib"]["p50"]) / 1024.0,
    }
    ram_extra_mib = {
        "relay": float(jpss["relay"]["daemon_acp_pss"]["pss_per_extra_session_mib"]),
        "jcode": float(jpss["jcode"]["daemon_acp_pss"]["pss_per_extra_session_mib"]),
        "fx": ram_1_mib["fx"],
        "dsh": ram_1_mib["dsh"],
        "pi": ram_1_mib["pi"],
    }
    open_1m_ms = {
        "relay": float(r_data["session_scaling"]["scales"]["1000000"]["cold_open_fadvise_evicted"]["p50"]),
        "fx": float(t_data["fx"]["session_scaling"]["scales"]["1000000"]["cli_sessions_list"]["latency"]["p50"]),
        "dsh": float(t_data["dsh"]["session_scaling"]["scales"]["1000000"]["cold_open_fadvise_evicted"]["p50"]),
        "jcode": float(jpss["jcode"]["scaling_and_fork"]["1000000"]["cold_open_ms"]),
        "pi": 60000.0,  # timeout (>60 s)
    }

    dsh_fork_100k = next(
        float(row["delta_bytes"])
        for row in dsh_micro["fork_scaling"]
        if row["compression"] == "none" and row["n"] == 100000
    )
    fork_100k_b = {
        "relay": float(r_data["session_scaling"]["scales"]["100000"]["branch_zero_copy"]["delta_bytes"]),
        "fx": 18893989.0,  # REPORT.md Section 7 native `fx session fork` at N=10^5
        "jcode": float(jpss["jcode"]["scaling_and_fork"]["100000"]["fork_delta_bytes"]),
        "dsh": dsh_fork_100k,
        "pi": float(t_data["pi"]["session_scaling"]["scales"]["100000"]["fork_standalone_file"]["delta_bytes"]),
    }

    harnesses = [
        ("relay", "relay", p["red"]),
        ("jcode", "jcode", p["purple"]),
        ("fx", "fx", p["emerald"]),
        ("dsh", "dsh", p["amber"]),
        ("pi", "pi", p["lapis"]),
    ]

    panels = [
        ("Install size (log)", install_mib, fmt_mib, math.log10(1.0), math.log10(2000.0), set()),
        ("CLI --version (log)", cli_ms, fmt_duration_ms, math.log10(0.1), math.log10(2000.0), set()),
        ("1-session RAM (log)", ram_1_mib, fmt_mib, math.log10(1.0), math.log10(500.0), set()),
        ("RAM / extra session (log)", ram_extra_mib, fmt_mib, math.log10(0.1), math.log10(500.0), set()),
        ("10⁶ cold disk open (log)", open_1m_ms, fmt_duration_ms, math.log10(0.1), math.log10(100000.0), {"pi"}),
        ("Fork disk delta @ 10⁵ (log)", fork_100k_b, fmt_bytes, math.log10(100.0), math.log10(100000000.0), set()),
    ]

    lines = [
        f'<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 {w} {h}" width="{w}" height="{h}" role="img" aria-label="relay vs jcode, fx, dsh, and pi: 3x2 orthogonal performance matrix">',
        f'  <g font-family="{SANS}">',
        f'  <rect x="1" y="1" width="{w-2}" height="{h-2}" fill="{p["frame_bg"]}" stroke="{p["frame_stroke"]}" stroke-width="1.5" shape-rendering="crispEdges"/>',
        f'  <rect x="20" y="17" width="6" height="6" fill="{p["red"]}" shape-rendering="crispEdges"/>',
        f'  <text x="33" y="24.5" font-family="{MONO}" font-size="12.5" font-weight="700" fill="{p["text"]}">relay vs. jcode · fx · dsh · pi</text>',
    ]

    for idx, (title, vals, formatter, lo, hi, timeout_ids) in enumerate(panels):
        row = idx // 3
        col = idx % 3
        cx = x0_start + col * (card_w + gap_x)
        cy = y0_start + row * (card_h + gap_y)

        lines.append(f'  <rect x="{cx}" y="{cy}" width="{card_w}" height="{card_h}" fill="{p["card_bg"]}" stroke="{p["card_stroke"]}" stroke-width="1" shape-rendering="crispEdges"/>')
        lines.append(f'  <text x="{cx+12}" y="{cy+20}" font-size="11.5" font-weight="700" fill="{p["text"]}">{escape(title)}</text>')

        order = sorted(harnesses, key=lambda item: vals[item[0]])
        track_x = cx + 50
        track_w = 114.0
        val_x = track_x + track_w + 7.0

        for r_idx, (tid, tlabel, color) in enumerate(order):
            val = vals[tid]
            is_to = tid in timeout_ids
            by = cy + 32 + r_idx * 22
            bh = 12
            frac = (math.log10(max(val, 10.0 ** lo)) - lo) / (hi - lo)
            bw = max(6.0, min(track_w, frac * track_w))

            is_relay = tid == "relay"
            lbl_fill = p["red"] if is_relay else p["subtext"]
            lbl_weight = "700" if is_relay else "600"
            val_str = ">60 s (TO)" if is_to else formatter(val, "")

            lines.append(f'  <text x="{cx+44}" y="{by+9.5:.1f}" text-anchor="end" font-family="{MONO}" font-size="10.5" font-weight="{lbl_weight}" fill="{lbl_fill}">{escape(tlabel)}</text>')
            lines.append(f'  <rect x="{track_x}" y="{by}" width="{track_w:.1f}" height="{bh}" fill="{p["track"]}" shape-rendering="crispEdges"/>')
            # Keep consistent harness color across all 6 panels (timeout noted via label).
            lines.append(f'  <rect x="{track_x}" y="{by}" width="{bw:.1f}" height="{bh}" fill="{color}" shape-rendering="crispEdges"/>')
            lines.append(f'  <text x="{val_x:.1f}" y="{by+9.5:.1f}" font-family="{MONO}" font-size="9.8" font-weight="{lbl_weight}" fill="{lbl_fill}">{escape(val_str)}</text>')

    lines.append("  </g>")
    lines.append("</svg>")
    return "\n".join(lines) + "\n"


def render_scaling(data: dict, rhead: dict, jpss: dict, dark: bool = False) -> str:
    p = DARK_PALETTE if dark else LIGHT_PALETTE
    w, h = 760, 326
    ml, mr, mt, mb = 72, 186, 28, 42
    pw, ph = w - ml - mr, h - mt - mb

    lines = [
        f'<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 {w} {h}" width="{w}" height="{h}" role="img" aria-label="Session Open Scaling across relay, fx, dsh, jcode, and pi">',
        f'  <rect x="1" y="1" width="{w-2}" height="{h-2}" fill="{p["frame_bg"]}" stroke="{p["frame_stroke"]}" stroke-width="1.5" shape-rendering="crispEdges"/>',
        f'  <rect x="{ml}" y="{mt}" width="{pw}" height="{ph}" fill="{p["card_bg"]}" stroke="{p["card_stroke"]}" stroke-width="1" shape-rendering="crispEdges"/>',
    ]

    scales = [100, 10000, 100000, 1000000]
    x_min, x_max = math.log10(100), math.log10(1000000)
    y_min, y_max = math.log10(0.1), math.log10(50000.0)

    def px(n: float) -> float:
        return ml + (math.log10(n) - x_min) / (x_max - x_min) * pw

    def py(ms: float) -> float:
        return mt + (1.0 - (math.log10(ms) - y_min) / (y_max - y_min)) * ph

    for yv, label in [(0.1, "0.1 ms"), (1, "1 ms"), (10, "10 ms"), (100, "100 ms"), (1000, "1 s"), (10000, "10 s")]:
        yy = py(yv)
        lines.append(f'  <line x1="{ml}" y1="{yy:.1f}" x2="{ml+pw}" y2="{yy:.1f}" stroke="{p["grid"]}" stroke-width="1"/>')
        lines.append(f'  <text x="{ml-8}" y="{yy+3.5:.1f}" text-anchor="end" font-family="{MONO}" font-size="10.5" fill="{p["muted"]}">{label}</text>')

    for n, label in [(100, "10²"), (10000, "10⁴"), (100000, "10⁵"), (1000000, "10⁶")]:
        xx = px(n)
        lines.append(f'  <line x1="{xx:.1f}" y1="{mt}" x2="{xx:.1f}" y2="{mt+ph}" stroke="{p["grid"]}" stroke-width="1"/>')
        lines.append(f'  <text x="{xx:.1f}" y="{mt+ph+18}" text-anchor="middle" font-family="{MONO}" font-size="10.5" fill="{p["muted"]}">{label}</text>')
    lines.append(f'  <text x="{ml + pw/2:.1f}" y="{h-10}" text-anchor="middle" font-family="{SANS}" font-size="11" fill="{p["muted"]}">Events (log)</text>')

    def extract(src_root: dict, target: str, bucket: str, metric: str) -> list[tuple[int, float]]:
        pts = []
        src = src_root["targets"][target]["session_scaling"].get(bucket, {})
        for n in scales:
            row = src.get(str(n))
            if row and row.get("status") == "ok" and isinstance(row.get(metric), dict):
                val = row[metric]["latency"]["p50"] if "latency" in row[metric] else row[metric]["p50"]
                pts.append((n, float(val)))
        return pts

    jcode_pts = [
        (n, float(jpss["jcode"]["scaling_and_fork"][str(n)]["cold_open_ms"]))
        for n in scales
        if str(n) in jpss["jcode"]["scaling_and_fork"]
    ]

    series = [
        ("relay (tail=50)", extract(rhead, "relay", "scales", "cold_open_fadvise_evicted"), p["red"], False, 2.8),
        ("relay (full)", extract(rhead, "relay", "uncompacted_scales", "cold_open_fadvise_evicted"), p["red"], True, 1.8),
        ("fx sessions", extract(data, "fx", "scales", "cli_sessions_list"), p["emerald"], False, 2.0),
        ("dsh (zstd)", extract(data, "dsh", "scales", "cold_open_fadvise_evicted"), p["amber"], False, 2.0),
        ("jcode (full)", jcode_pts, p["purple"], False, 2.0),
        ("pi (tail=50)", extract(data, "pi", "scales", "cold_open_fadvise_evicted"), p["lapis"], False, 2.0),
    ]

    for _, pts, color, dashed, sw in series:
        if not pts:
            continue
        d = " ".join(f"{'M' if i==0 else 'L'} {px(n):.1f} {py(ms):.1f}" for i, (n, ms) in enumerate(pts))
        dash_attr = ' stroke-dasharray="5 4"' if dashed else ""
        lines.append(f'  <path d="{d}" fill="none" stroke="{color}" stroke-width="{sw}"{dash_attr} stroke-linejoin="round"/>')
        for n, ms in pts:
            r = 3.8 if not dashed else 2.8
            lines.append(f'  <rect x="{px(n)-r:.1f}" y="{py(ms)-r:.1f}" width="{r*2:.1f}" height="{r*2:.1f}" fill="{color}" stroke="{p["dot_stroke"]}" stroke-width="1" shape-rendering="crispEdges"/>')

    pi_1m = data["targets"]["pi"]["session_scaling"]["scales"].get("1000000", {})
    if pi_1m.get("status") != "ok":
        p5 = float(data["targets"]["pi"]["session_scaling"]["scales"]["100000"]["cold_open_fadvise_evicted"]["p50"])
        lines.append(f'  <line x1="{px(100000):.1f}" y1="{py(p5):.1f}" x2="{px(1000000):.1f}" y2="{py(40000):.1f}" stroke="{p["lapis"]}" stroke-width="1.4" stroke-dasharray="3 4" opacity="0.8"/>')
        lines.append(f'  <text x="{px(1000000)-8:.1f}" y="{py(40000)+10:.1f}" text-anchor="end" font-family="{MONO}" font-size="9.5" font-weight="700" fill="{p["lapis"]}">&gt;60 s (TO)</text>')

    lx, ly = ml + pw + 18, mt + 20
    for label, pts, color, dashed, sw in series:
        if not pts:
            continue
        _, last_ms = pts[-1]
        dash_attr = ' stroke-dasharray="4 3"' if dashed else ""
        val_lbl = fmt_duration_ms(last_ms) if label != "pi (tail=50)" else f"{fmt_duration_ms(last_ms)} @10⁵"
        lines.append(f'  <line x1="{lx}" y1="{ly-4}" x2="{lx+16}" y2="{ly-4}" stroke="{color}" stroke-width="{max(sw,1.9)}"{dash_attr}/>')
        lines.append(f'  <text x="{lx+22}" y="{ly}" font-family="{SANS}" font-size="11" font-weight="600" fill="{p["text"]}">{escape(label)}</text>')
        lines.append(f'  <text x="{lx+22}" y="{ly+13}" font-family="{MONO}" font-size="9.8" fill="{p["muted"]}">{escape(val_lbl)}</text>')
        ly += 41

    lines.append("</svg>")
    return "\n".join(lines) + "\n"


def main() -> None:
    data = json.loads(EVIDENCE.read_text(encoding="utf-8"))
    rhead = json.loads(RELAY_HEAD_EVIDENCE.read_text(encoding="utf-8"))
    jpss = json.loads(JCODE_PSS_EVIDENCE.read_text(encoding="utf-8"))
    dsh_micro = json.loads(DSH_MICRO_EVIDENCE.read_text(encoding="utf-8"))
    OUT_DIR.mkdir(parents=True, exist_ok=True)
    (OUT_DIR / "bench-summary.svg").write_text(render_summary_matrix(data, rhead, jpss, dsh_micro, dark=False), encoding="utf-8")
    (OUT_DIR / "bench-summary-dark.svg").write_text(render_summary_matrix(data, rhead, jpss, dsh_micro, dark=True), encoding="utf-8")
    (OUT_DIR / "bench-scaling.svg").write_text(render_scaling(data, rhead, jpss, dark=False), encoding="utf-8")
    (OUT_DIR / "bench-scaling-dark.svg").write_text(render_scaling(data, rhead, jpss, dark=True), encoding="utf-8")
    print(f"[plot_svg] wrote light & dark bench-summary/bench-scaling SVGs to {OUT_DIR}")


if __name__ == "__main__":
    main()
