# Security Policy

## Trust Boundaries

Relay follows strict layered isolation:

- **Layer 0 Core (`internal/{kernel,trace,profile,provider}`, `pkg/relay`, `relay rpc`)**: Zero third-party dependencies and zero `os/exec` imports. Layer 0 never executes tools or spawns OS processes.
- **Layer 1 & Outer-Kit Tools (`ext/`)**:
  - `relay-tool-web` blocks loopback, private (RFC 1918 / ULA), link-local / cloud metadata (`169.254.169.254`, `fe80::/10`), multicast, and unspecified IP addresses by default via a validated `DialContext` (opt-in override: `--allow-private` or `RELAY_WEB_ALLOW_PRIVATE=1`).
  - `relay-tool-fs` enforces workspace containment with `EvalSymlinks` escape checks by default (opt-in override: `--allow-outside`).
  - `relay chat` is a minimal reference CLI without interactive permission prompts; production deployments requiring approval UX or sandboxing should enforce policy at Layer 1 (`ApprovalFunc`) or Layer 2 (e.g. `relay-acp` or an external host).
- **Secrets & Trace Storage**: API keys are referenced by environment variable name (`api_key_env`) in `EffectiveProfile`, never stored in `manifest.json`. Hosts should avoid logging raw secrets to tool stdout, as session traces (`records/<branch>.jsonl` and `blobs/`) record tool outputs verbatim.

## Reporting a Vulnerability

Please do not open public issues for undisclosed security vulnerabilities. Report vulnerabilities privately via GitHub Security Advisories or by emailing the maintainer at `gaosheng24@mails.ucas.ac.cn` with:

- Affected component (`relay`, `pkg/relay`, or specific `ext/relay-*` binary) and version (`relay version`).
- Minimal reproduction steps or proof-of-concept.
- Impact assessment.

We aim to acknowledge reports within 72 hours and release a fix promptly once confirmed.
