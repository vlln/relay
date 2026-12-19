package main

import (
	"encoding/xml"
	"flag"
	"fmt"
	"io"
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

	if len(errs) > 0 {
		for _, e := range errs {
			fmt.Fprintf(os.Stderr, "INVARIANT FAIL: %s\n", e)
		}
		os.Exit(1)
	}
	fmt.Println("check-invariants OK (go-version, applets, fuzzers, release-gate, schema-v3, svg-xml)")
}

func mustRead(path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read %s: %w", path, err)
	}
	return string(b), nil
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

	evInfo, err := os.Stat("benchmarks/evidence/latest.json")
	if err == nil {
		for _, svg := range []string{"docs/assets/bench-scaling.svg", "docs/assets/bench-startup-footprint.svg"} {
			svgInfo, serr := os.Stat(svg)
			if serr != nil {
				return fmt.Errorf("missing generated chart %s", svg)
			}
			if svgInfo.ModTime().Before(evInfo.ModTime()) {
				return fmt.Errorf("stale chart %s (older than benchmarks/evidence/latest.json); rerun benchmarks/plot_svg.py", svg)
			}
		}
	}
	return nil
}
