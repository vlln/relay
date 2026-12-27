package main

import (
	"encoding/xml"
	"flag"
	"fmt"
	"go/parser"
	"go/token"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

func main() {
	tag := flag.String("tag", "", "optional release tag (e.g. v3.0.0) to require in CHANGELOG.md")
	flag.Parse()

	var errs []string
	check := func(err error) {
		if err != nil {
			errs = append(errs, err.Error())
		}
	}

	check(checkGoVersionParity())
	check(checkMulticallAppletParity())
	check(checkFuzzerCountParity())
	check(checkReleaseGateAndSchemaLock(*tag))
	check(checkSVGAssets())
	check(checkLayerDeps())
	check(checkCLIDocParity())
	check(checkCoreAndLayoutGuards())

	if len(errs) > 0 {
		for _, e := range errs {
			fmt.Fprintf(os.Stderr, "INVARIANT FAIL: %s\n", e)
		}
		os.Exit(1)
	}
	fmt.Println("check-invariants OK (go-version, applets, fuzzers, release-gate, schema-v3, svg-xml, layer-deps, cli-doc-parity, core-layout)")
}

func mustRead(path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read %s: %w", path, err)
	}
	// Windows checkouts may normalize text files to CRLF; normalize to LF so
	// line-anchored invariant patterns behave identically across platforms.
	return strings.ReplaceAll(string(b), "\r\n", "\n"), nil
}

func firstMatch(s, pattern, label string) (string, error) {
	re := regexp.MustCompile(pattern)
	m := re.FindStringSubmatch(s)
	if len(m) < 2 {
		return "", fmt.Errorf("pattern not found for %s", label)
	}
	return m[1], nil
}

func checkGoVersionParity() error {
	gomod, err := mustRead("go.mod")
	if err != nil {
		return err
	}
	ci, err := mustRead(".github/workflows/ci.yml")
	if err != nil {
		return err
	}
	rel, err := mustRead(".github/workflows/release.yml")
	if err != nil {
		return err
	}
	modMM, err := firstMatch(gomod, `(?m)^go\s+(\d+\.\d+)(?:\.\d+)?\b`, "go.mod version")
	if err != nil {
		return err
	}
	ciMM, err := firstMatch(ci, `go-version:\s*"(\d+\.\d+)\.x"`, "ci.yml go-version")
	if err != nil {
		return err
	}
	relMM, err := firstMatch(rel, `go-version:\s*"(\d+\.\d+)\.x"`, "release.yml go-version")
	if err != nil {
		return err
	}
	if modMM != ciMM || modMM != relMM {
		return fmt.Errorf("Go major.minor mismatch: go.mod=%s ci.yml=%s release.yml=%s", modMM, ciMM, relMM)
	}
	return nil
}

func extractWords(s, linePattern string) ([]string, error) {
	line, err := firstMatch(s, linePattern, linePattern)
	if err != nil {
		return nil, err
	}
	words := strings.Fields(line)
	slices.Sort(words)
	return words, nil
}

func checkMulticallAppletParity() error {
	mc, err := mustRead("cmd/relay/multicall.go")
	if err != nil {
		return err
	}
	block, err := firstMatch(mc, `(?s)var multicallApplets = map\[string\]func\(\)\{(.*?)\n\}`, "multicallApplets map")
	if err != nil {
		return err
	}
	keyRe := regexp.MustCompile(`"(relay-[a-z0-9-]+)"\s*:`)
	var mcKeys []string
	for _, m := range keyRe.FindAllStringSubmatch(block, -1) {
		mcKeys = append(mcKeys, m[1])
	}
	slices.Sort(mcKeys)

	mk, err := mustRead("Makefile")
	if err != nil {
		return err
	}
	mkKeys, err := extractWords(mk, `(?m)^build-ext:.*\n(?:\t[^\n]*\n)*?\t@for p in ([^;]+);`)
	if err != nil {
		return err
	}

	rel, err := mustRead(".github/workflows/release.yml")
	if err != nil {
		return err
	}
	relKeys, err := extractWords(rel, `(?m)for p in ([^;]+); do\s*\n\s*ln -sf \.\./relay "dist/bin/\$\{p\}"`)
	if err != nil {
		return err
	}

	if !slices.Equal(mcKeys, mkKeys) {
		return fmt.Errorf("applet mismatch: multicall.go=%v vs Makefile=%v", mcKeys, mkKeys)
	}
	if !slices.Equal(mcKeys, relKeys) {
		return fmt.Errorf("applet mismatch: multicall.go=%v vs release.yml=%v", mcKeys, relKeys)
	}
	ci, err := mustRead(".github/workflows/ci.yml")
	if err != nil {
		return err
	}
	ciKeys, err := extractWords(ci, `(?m)for p in ([^;]+); do\s*\n\s*go build -o "bin/\$\{p\}\$\{EXT\}"`)
	if err != nil {
		return err
	}
	if !slices.Equal(mcKeys, ciKeys) {
		return fmt.Errorf("applet mismatch: multicall.go=%v vs ci.yml=%v", mcKeys, ciKeys)
	}
	return nil
}

func checkFuzzerCountParity() error {
	mk, err := mustRead("Makefile")
	if err != nil {
		return err
	}
	fuzzBlock, err := firstMatch(mk, `(?s)(?m)^fuzz:\n((?:\t[^\n]*\n)+)`, "Makefile fuzz target")
	if err != nil {
		return err
	}
	actual := len(regexp.MustCompile(`-fuzz=`).FindAllString(fuzzBlock, -1))
	if actual == 0 {
		return fmt.Errorf("no -fuzz= entries found in Makefile fuzz target")
	}

	readme, err := mustRead("README.md")
	if err != nil {
		return err
	}
	rmStr, err := firstMatch(readme, `(\d+)\s+native Go fuzzers`, "README.md fuzzer count")
	if err != nil {
		return err
	}
	changelog, err := mustRead("CHANGELOG.md")
	if err != nil {
		return err
	}
	clStr, err := firstMatch(changelog, `(\d+)\s+Go native fuzzers`, "CHANGELOG.md fuzzer count")
	if err != nil {
		return err
	}
	rmN, _ := strconv.Atoi(rmStr)
	clN, _ := strconv.Atoi(clStr)
	if rmN != actual || clN != actual {
		return fmt.Errorf("fuzzer count mismatch: Makefile=%d README.md=%d CHANGELOG.md=%d", actual, rmN, clN)
	}
	return nil
}

func checkReleaseGateAndSchemaLock(tag string) error {
	agents, err := mustRead("AGENTS.md")
	if err != nil {
		return err
	}
	gateLine, err := firstMatch(agents, `(?m)Before tagging[^\n]*make ([^` + "`" + `]+)`, "AGENTS.md pre-tag gate")
	if err != nil {
		return err
	}
	gates := strings.Fields(gateLine)
	for _, req := range []string{"guard", "vet", "test", "fuzz", "tlc", "cross-check"} {
		if !slices.Contains(gates, req) {
			return fmt.Errorf("AGENTS.md pre-tag gate missing %q (got %v)", req, gates)
		}
	}

	// Verify decoupled on-disk schema version remains locked at 3.
	checks := []struct{ path, pattern string }{
		{"internal/profile/profile.go", `if m\.Version != 3\b`},
		{"internal/trace/store.go", `Version:\s+3,`},
		{"ext/store/log.go", `Version:\s+3,`},
		{"ext/store/branch.go", `Version:\s+3,`},
	}
	for _, c := range checks {
		src, err := mustRead(c.path)
		if err != nil {
			return err
		}
		if !regexp.MustCompile(c.pattern).MatchString(src) {
			return fmt.Errorf("schema v3 lock violated in %s (missing %s)", c.path, c.pattern)
		}
	}

	if tag != "" {
		changelog, err := mustRead("CHANGELOG.md")
		if err != nil {
			return err
		}
		if !strings.Contains(changelog, tag) {
			return fmt.Errorf("CHANGELOG.md does not contain release tag %q", tag)
		}
	}
	return nil
}

func checkSVGAssets() error {
	matches, err := filepath.Glob("docs/assets/*.svg")
	if err != nil {
		return err
	}
	if len(matches) == 0 {
		return fmt.Errorf("no SVG files found under docs/assets/")
	}
	for _, path := range matches {
		f, err := os.Open(path)
		if err != nil {
			return fmt.Errorf("open %s: %w", path, err)
		}
		dec := xml.NewDecoder(f)
		for {
			_, err := dec.Token()
			if err == io.EOF {
				break
			}
			if err != nil {
				f.Close()
				return fmt.Errorf("invalid XML in %s: %w", path, err)
			}
		}
		f.Close()
	}

	for _, evPath := range []string{"benchmarks/evidence/latest.json", "benchmarks/evidence/relay-head-latest.json", "benchmarks/evidence/jcode-and-pss-latest.json"} {
		evInfo, err := os.Stat(evPath)
		if err != nil {
			continue
		}
		for _, svg := range []string{"docs/assets/bench-summary.svg", "docs/assets/bench-scaling.svg"} {
			svgInfo, serr := os.Stat(svg)
			if serr != nil {
				return fmt.Errorf("missing generated chart %s", svg)
			}
			if svgInfo.ModTime().Before(evInfo.ModTime()) {
				return fmt.Errorf("stale chart %s (older than %s); rerun benchmarks/plot_svg.py", svg, evPath)
			}
		}
	}
	return nil
}

type pkgLayer string

const (
	layerKernel  pkgLayer = "kernel"
	layerBase    pkgLayer = "base"
	layerSession pkgLayer = "session"
	layerShell   pkgLayer = "shell"
	layerApplet  pkgLayer = "applet"
)

var (
	extBasePackages = map[string]bool{
		"compact":    true,
		"compiler":   true,
		"daemon":     true,
		"driver":     true,
		"hooks":      true,
		"procutil":   true,
		"provider":   true,
		"rpc":        true,
		"rpcclient":  true,
		"runtime":    true,
		"store":      true,
		"toolhost":   true,
		"toolschema": true,
	}
	extShellPackages = map[string]bool{
		"chat":      true,
		"relay-acp": true,
	}
	extAppletPackages = map[string]bool{
		"relay-compact":       true,
		"relay-mcp":           true,
		"relay-tool-fs":       true,
		"relay-tool-pi":       true,
		"relay-tool-pty":      true,
		"relay-tool-shell":    true,
		"relay-tool-subagent": true,
		"relay-tool-web":      true,
	}
)

func classifyRelayPkg(relPkg string) (pkgLayer, string, error) {
	parts := strings.Split(relPkg, "/")
	switch parts[0] {
	case "internal", "pkg":
		return layerKernel, parts[0], nil
	case "ext":
		if len(parts) < 2 {
			return "", "", fmt.Errorf("unexpected package under ext/: %s", relPkg)
		}
		mod := parts[1]
		if extBasePackages[mod] {
			return layerBase, mod, nil
		}
		if mod == "session" {
			return layerSession, mod, nil
		}
		if extShellPackages[mod] {
			return layerShell, mod, nil
		}
		if extAppletPackages[mod] || strings.HasPrefix(mod, "relay-tool-") {
			return layerApplet, mod, nil
		}
		return "", "", fmt.Errorf("unclassified ext/%s package; register its layer in tools/check-invariants/main.go", mod)
	default:
		return "", "", nil
	}
}

func checkLayerDeps() error {
	fset := token.NewFileSet()
	var violations []string
	seen := map[string]bool{}

	for _, root := range []string{"internal", "pkg", "ext"} {
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			pkgDir := filepath.ToSlash(filepath.Dir(path))
			srcLayer, srcMod, err := classifyRelayPkg(pkgDir)
			if err != nil {
				violations = append(violations, err.Error())
				return nil
			}
			f, err := parser.ParseFile(fset, path, nil, parser.ImportsOnly)
			if err != nil {
				return fmt.Errorf("parse %s: %w", path, err)
			}
			for _, imp := range f.Imports {
				importPath, err := strconv.Unquote(imp.Path.Value)
				if err != nil || !strings.HasPrefix(importPath, "relay/") {
					continue
				}
				dstRel := strings.TrimPrefix(importPath, "relay/")
				dstLayer, dstMod, err := classifyRelayPkg(dstRel)
				if err != nil {
					violations = append(violations, fmt.Sprintf("%s imports %s: %v", path, importPath, err))
					continue
				}
				if dstLayer == "" {
					continue
				}
				var reason string
				switch srcLayer {
				case layerKernel:
					if dstLayer != layerKernel {
						reason = "Layer 0 (internal/, pkg/) must not import ext/"
					}
				case layerBase:
					if dstLayer != layerKernel && dstLayer != layerBase {
						reason = "base ext library must not import session, shells, or applets"
					}
				case layerSession:
					if dstLayer == layerShell || dstLayer == layerApplet {
						reason = "ext/session control plane must not import shells or applets"
					}
				case layerShell:
					if dstLayer == layerApplet {
						reason = "frontend shell must not import tool applets"
					} else if dstLayer == layerShell && srcMod != dstMod {
						reason = "frontend shells must not import each other"
					}
				case layerApplet:
					if dstLayer == layerSession || dstLayer == layerShell {
						reason = "tool applet must not import session or frontend shells"
					} else if dstLayer == layerApplet && srcMod != dstMod {
						reason = "tool applets must not import each other"
					}
				}
				if reason != "" {
					key := pkgDir + " -> " + dstRel
					if !seen[key] {
						seen[key] = true
						violations = append(violations, fmt.Sprintf("layer violation %s -> %s (%s)", pkgDir, dstRel, reason))
					}
				}
			}
			return nil
		})
		if err != nil {
			return err
		}
	}

	if len(violations) > 0 {
		slices.Sort(violations)
		return fmt.Errorf("%s", strings.Join(violations, "; "))
	}
	return nil
}

func checkCLIDocParity() error {
	mainSrc, err := mustRead("cmd/relay/main.go")
	if err != nil {
		return err
	}
	// 1. Collect actual top-level subcommands from cmd/relay/main.go switch dispatch.
	subRe := regexp.MustCompile(`(?m)^\t\tcase "([a-z][a-z0-9-]*)":`)
	validSubs := map[string]bool{}
	for _, m := range subRe.FindAllStringSubmatch(mainSrc, -1) {
		validSubs[m[1]] = true
	}
	if len(validSubs) == 0 {
		return fmt.Errorf("failed to parse top-level subcommands from cmd/relay/main.go")
	}

	// Verify every `./relay <subcmd>` invocation in README.md bash examples exists.
	readme, err := mustRead("README.md")
	if err != nil {
		return err
	}
	cmdRe := regexp.MustCompile(`(?m)(?:^|\s)\./relay\s+([a-z][a-z0-9-]*)\b`)
	for _, m := range cmdRe.FindAllStringSubmatch(readme, -1) {
		sub := m[1]
		if !validSubs[sub] {
			return fmt.Errorf("README.md references unknown subcommand './relay %s' (not in cmd/relay/main.go)", sub)
		}
	}

	// 2. Verify every flag registered in cmdChatWithOptions is grouped in chatHelpSections.
	chatStart := strings.Index(mainSrc, "func cmdChatWithOptions(")
	chatEnd := strings.Index(mainSrc, "func cmdProject(")
	if chatStart < 0 || chatEnd <= chatStart {
		return fmt.Errorf("could not locate cmdChatWithOptions in cmd/relay/main.go")
	}
	chatFn := mainSrc[chatStart:chatEnd]
	flagRe1 := regexp.MustCompile(`fs\.(?:String|Bool|Int|Duration)\("([A-Za-z0-9-]+)"`)
	flagRe2 := regexp.MustCompile(`fs\.(?:StringVar|BoolVar|IntVar|DurationVar|Var)\([^,]+,\s*"([A-Za-z0-9-]+)"`)
	regFlags := map[string]bool{}
	for _, m := range flagRe1.FindAllStringSubmatch(chatFn, -1) {
		regFlags[m[1]] = true
	}
	for _, m := range flagRe2.FindAllStringSubmatch(chatFn, -1) {
		regFlags[m[1]] = true
	}

	chatCLI, err := mustRead("cmd/relay/chat_cli.go")
	if err != nil {
		return err
	}
	secStart := strings.Index(chatCLI, "var chatHelpSections =")
	secEnd := strings.Index(chatCLI, "func writeChatHelpRow(")
	if secStart < 0 || secEnd <= secStart {
		return fmt.Errorf("could not locate chatHelpSections in cmd/relay/chat_cli.go")
	}
	secBlock := chatCLI[secStart:secEnd]
	var missing []string
	for name := range regFlags {
		if !strings.Contains(secBlock, `"`+name+`"`) {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		slices.Sort(missing)
		return fmt.Errorf("relay chat flag(s) missing from chatHelpSections in cmd/relay/chat_cli.go: %v", missing)
	}

	// 3. Verify slash commands referenced in README.md Interactive session highlights exist in ext/chat/commands.go.
	chatCmdsSrc, err := mustRead("ext/chat/commands.go")
	if err != nil {
		return err
	}
	slashDefRe := regexp.MustCompile(`"(/[a-z]+)(?:[:\s,][^"]*)?"`)
	validSlash := map[string]bool{}
	for _, m := range slashDefRe.FindAllStringSubmatch(chatCmdsSrc, -1) {
		validSlash[m[1]] = true
	}
	if hiLine, err := firstMatch(readme, `(?m)^Interactive session highlights:(.*)$`, "README interactive session highlights"); err == nil {
		slashUseRe := regexp.MustCompile("`(/(?:[a-z]+))")
		for _, m := range slashUseRe.FindAllStringSubmatch(hiLine, -1) {
			if !validSlash[m[1]] {
				return fmt.Errorf("README.md highlights unknown slash command %q (not in ext/chat/commands.go)", m[1])
			}
		}
	}
	return nil
}

func checkCoreAndLayoutGuards() error {
	// 1. Zero third-party dependencies in go.mod.
	gomod, err := mustRead("go.mod")
	if err != nil {
		return err
	}
	for _, line := range strings.Split(gomod, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "require") {
			return fmt.Errorf("go.mod must have zero third-party dependencies")
		}
	}

	// 2. No *_test.go outside tests/.
	for _, root := range []string{"cmd", "ext", "internal", "pkg"} {
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if !d.IsDir() && strings.HasSuffix(path, "_test.go") {
				return fmt.Errorf("*_test.go must live under tests/: found %s", filepath.ToSlash(path))
			}
			return nil
		})
		if err != nil {
			return err
		}
	}

	// 3. AST-based forbidden stdlib imports in Layer 0 (internal/, pkg/) and ext/driver/.
	fset := token.NewFileSet()
	forbiddenL0AndDriver := map[string]bool{"os/exec": true, "net/http": true, "os": true, "syscall": true}
	forbiddenL0Only := map[string]bool{"time": true, "crypto/rand": true}
	for _, root := range []string{"internal", "pkg", "ext/driver"} {
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") {
				return err
			}
			f, perr := parser.ParseFile(fset, path, nil, parser.ImportsOnly)
			if perr != nil {
				return fmt.Errorf("parse %s: %w", path, perr)
			}
			for _, imp := range f.Imports {
				p, _ := strconv.Unquote(imp.Path.Value)
				if forbiddenL0AndDriver[p] {
					return fmt.Errorf("forbidden import %q in %s (must remain WASM-pure)", p, filepath.ToSlash(path))
				}
				if root != "ext/driver" && forbiddenL0Only[p] {
					return fmt.Errorf("forbidden import %q in %s (Layer 0 must remain deterministic)", p, filepath.ToSlash(path))
				}
			}
			return nil
		})
		if err != nil {
			return err
		}
	}

	// 4. tests/ layout, matching module dirs, and no hardcoded ../../ paths.
	validTestDirs := map[string]bool{"unit": true, "integration": true, "conformance": true, "verification": true, "bench": true, "testutil": true}
	ents, err := os.ReadDir("tests")
	if err != nil {
		return err
	}
	for _, e := range ents {
		if e.IsDir() && !validTestDirs[e.Name()] {
			return fmt.Errorf("invalid tests/ subdir: %s", e.Name())
		}
	}
	unitEnts, err := os.ReadDir("tests/unit")
	if err != nil {
		return err
	}
	for _, e := range unitEnts {
		if !e.IsDir() {
			continue
		}
		b := e.Name()
		m := strings.ReplaceAll(b, "_", "-")
		if b == "pkg_relay" {
			m = "pkg/relay"
		}
		ok := false
		for _, cand := range []string{filepath.Join("internal", m), filepath.Join("ext", m), m} {
			if st, serr := os.Stat(cand); serr == nil && st.IsDir() {
				ok = true
				break
			}
		}
		if !ok {
			return fmt.Errorf("tests/unit/%s has no matching module", b)
		}
	}
	processLeakRe := regexp.MustCompile(`(?i)(phi_?metrology|phi_?observer|pareto_?opt|round[0-9]+)`)
	testFuncRe := regexp.MustCompile(`(?m)^func\s+((?:Test|Benchmark|Fuzz)[A-Za-z0-9_]*)\s*\(`)
	if err := filepath.WalkDir("tests", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") {
			return err
		}
		slash := filepath.ToSlash(path)
		if strings.HasSuffix(path, "_test.go") && processLeakRe.MatchString(filepath.Base(path)) {
			return fmt.Errorf("test file %s leaks process/workflow name; name tests after the domain or contract", slash)
		}
		src, rerr := mustRead(path)
		if rerr != nil {
			return rerr
		}
		if strings.Contains(src, `"../../`) {
			return fmt.Errorf("hardcoded ../../ path forbidden in %s; use testutil.RepoRoot()", slash)
		}
		if strings.HasSuffix(path, "_test.go") {
			for _, m := range testFuncRe.FindAllStringSubmatch(src, -1) {
				if processLeakRe.MatchString(m[1]) {
					return fmt.Errorf("test function %s in %s leaks process/workflow name; name tests after the domain or contract", m[1], slash)
				}
			}
		}
		return nil
	}); err != nil {
		return err
	}

	// 5. Protocol framing, compaction projection delegation, and ext/ 1000-line file cap.
	for _, root := range []string{"ext", "cmd"} {
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") {
				return err
			}
			slash := filepath.ToSlash(path)
			base := filepath.Base(path)
			src, rerr := mustRead(path)
			if rerr != nil {
				return rerr
			}
			if base != "toolhost.go" && strings.Contains(src, "<runtime event=") {
				return fmt.Errorf("%s: construct <runtime event=...> only via ext/toolhost.FormatControlEventAttrs", slash)
			}
			if root == "ext" && base != "toolhost.go" && base != "process.go" && strings.Contains(src, `json:"is_error"`) {
				return fmt.Errorf("%s: resident-jsonl servers must use ext/toolhost.Serve instead of custom framing", slash)
			}
			if !strings.HasPrefix(slash, "ext/store/") && !strings.HasPrefix(slash, "ext/rpc/") && strings.Contains(src, "FirstKeptID") {
				return fmt.Errorf("%s: compaction projection must delegate to trace.Project instead of manual FirstKeptID scans", slash)
			}
			if root == "ext" {
				lines := strings.Count(src, "\n")
				if lines > 1000 {
					return fmt.Errorf("%s has %d lines (exceeds 1000-line ext/ file cap)", slash, lines)
				}
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	return nil
}
