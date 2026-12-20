---
name: code-review
description: Perform a focused, evidence-based review of a diff or set of files for correctness, edge cases, and regressions.
---

# Code Review

1. Inspect the changed files or `git diff` in full before commenting.
2. Focus on real defects: correctness bugs, unhandled error paths, race conditions, security flaws, and broken invariants.
3. For each finding, cite `path:line`, state the concrete failure mode, and suggest a minimal fix.
4. Omit stylistic nitpicks unless they violate an explicit project rule.
