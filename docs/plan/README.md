---
doc_type: index
title: "Plan Archive"
---

# Plan Archive

This directory is a historical archive. The plans here are retained to explain
why earlier implementation decisions were made, not to define current work.

Do not read these files during normal development. Prefer the active design
documents under `docs/design/` and the current source tree. Read a plan file
only when investigating historical context, old migration decisions, or why a
past implementation looked the way it did.

## Status

| File | Status | Purpose | Read When |
|---|---|---|---|
| `design-alignment-plan.md` | Completed | Historical working log for aligning implementation with `docs/design/*`, including many old validation commands and migration notes. | Only when auditing how the design-alignment branch evolved. |
| `pi-loop-like-refactor-plan.md` | Completed | Historical refactor plan for separating the kernel loop into clearer projection/provider/tool/policy/recorder responsibilities. | Only when investigating the origin of the current turn-loop structure. |


