package dockerinfra

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// TestDockerfileBaseMatchesGoModDirective enumerates every Dockerfile in
// this repository whose builder stage starts `FROM golang:MAJOR.MINOR[...]`
// and asserts the base's major.minor is NOT older than the `go`
// directive of the go.mod that governs the module it builds.
//
// Motivation. Go's default GOTOOLCHAIN=auto SILENTLY DOWNLOADS a newer
// toolchain mid-build when go.mod's directive is newer than the toolchain
// installed in the base image. So `FROM golang:1.22` with `go 1.26.0`
// in go.mod does NOT determine the compiler — it fetches it from the
// network at image-build time, unpinned by the Dockerfile. Any hardening
// that sets GOTOOLCHAIN=local turns the same shape from "works slowly"
// into "fails with rc=1 at the first `go build` in the Dockerfile":
//
//	go: go.mod requires go >= 1.26.0 (running go 1.22.X; GOTOOLCHAIN=local)
//
// Reproduced on this machine 2026-12-09 against a tmp module with
// `go 1.99.0`: GOTOOLCHAIN=local rc=1 with the version-named refusal
// above; GOTOOLCHAIN=auto attempted `go: downloading go1.99.0`.
//
// Enumeration is DERIVED: walk the repo for files named `Dockerfile` or
// `Dockerfile.*`, pull major.minor from any `golang:` base (ignoring
// -variant and @sha256 suffixes since those do not change which
// compiler ships), locate the nearest go.mod (walking up from the
// Dockerfile's own directory), and compare. Adding a new Dockerfile
// elsewhere in the repo with a mismatched base fails this test in CI.
//
// Self-reference: this file is `.go`, the walker matches Dockerfile
// filenames — the test's own source is outside the population it
// inspects. See [[feedback_guard_reads_the_repo]] section 1.
//
// Measurement-against-tracked-state: the walker reads the working tree
// via filepath.Walk / os.ReadFile, not `git grep`, so the pre-git-add
// and post-git-add views are identical. See
// [[feedback_guard_reads_the_repo]] section 2.
//
// Instrument self-check: a run that finds zero Dockerfiles, or finds
// Dockerfiles but checks zero golang: bases, fails as `blind` rather
// than passing as "nothing to report". See
// [[feedback_verification_rigor]] empty-sweep terminals.
func TestDockerfileBaseMatchesGoModDirective(t *testing.T) {
	repoRoot := findRepoRoot(t)
	dockerfiles := walkDockerfiles(t, repoRoot)
	if len(dockerfiles) == 0 {
		t.Fatalf("instrument self-check failed: found zero Dockerfiles walking %s — selector or layout changed", repoRoot)
	}

	checked := 0
	var problems []string
	for _, dfPath := range dockerfiles {
		baseMajor, baseMinor, baseLine, ok := readGolangBase(t, dfPath)
		if !ok {
			continue
		}
		modPath := findNearestGoMod(filepath.Dir(dfPath), repoRoot)
		if modPath == "" {
			problems = append(problems, fmt.Sprintf(
				"%s declares a golang:%d.%d base but no go.mod was found walking up from %s to %s",
				rel(repoRoot, dfPath), baseMajor, baseMinor, rel(repoRoot, filepath.Dir(dfPath)), rel(repoRoot, repoRoot),
			))
			continue
		}
		modMajor, modMinor, directiveLine, ok := readGoDirective(t, modPath)
		if !ok {
			problems = append(problems, fmt.Sprintf("%s has no `go MAJOR.MINOR` directive line (govern %s)", rel(repoRoot, modPath), rel(repoRoot, dfPath)))
			continue
		}
		checked++
		if baseMajor < modMajor || (baseMajor == modMajor && baseMinor < modMinor) {
			problems = append(problems, fmt.Sprintf(
				"%s base is OLDER than %s `go` directive:\n    Dockerfile line: %s\n    go.mod line:     %s\n    Effect: GOTOOLCHAIN=auto (the default) downloads go %d.%d mid-build from the network; GOTOOLCHAIN=local refuses with rc=1. Bump the base to golang:%d.%d or newer, or lower the `go` directive in %s to match what the base ships.",
				rel(repoRoot, dfPath), rel(repoRoot, modPath),
				strings.TrimRight(baseLine, "\r\n"),
				strings.TrimRight(directiveLine, "\r\n"),
				modMajor, modMinor,
				modMajor, modMinor,
				rel(repoRoot, modPath),
			))
		}
	}

	if checked == 0 {
		t.Fatalf("instrument self-check failed: enumerated %d Dockerfile(s) but checked zero golang: bases — the base-line pattern matched none of them, selector is wrong", len(dockerfiles))
	}

	if len(problems) > 0 {
		t.Fatalf("%d Dockerfile/go.mod mismatch(es) in %s:\n\n%s", len(problems), repoRoot, strings.Join(problems, "\n\n"))
	}
}

// findRepoRoot walks up from the test's working directory looking for
// the go.mod that defines the module this test runs under. Depth bound
// 12 well above any realistic nesting.
func findRepoRoot(t *testing.T) string {
	t.Helper()
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatalf("Getwd: %v", err)
	}
	dir := cwd
	for i := 0; i < 12; i++ {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	t.Fatalf("repo root (go.mod) not found walking up from %s", cwd)
	return ""
}

// walkDockerfiles returns absolute paths to every regular file under
// root whose basename is `Dockerfile` or `Dockerfile.<suffix>`. Skips
// .git and vendor subtrees for speed and to avoid vendored samples.
func walkDockerfiles(t *testing.T, root string) []string {
	t.Helper()
	var paths []string
	err := filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() {
			name := info.Name()
			if name == ".git" || name == "vendor" || name == "node_modules" {
				return filepath.SkipDir
			}
			return nil
		}
		name := info.Name()
		if name == "Dockerfile" || strings.HasPrefix(name, "Dockerfile.") {
			paths = append(paths, p)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", root, err)
	}
	return paths
}

// golangBasePattern matches the first `FROM golang:MAJOR.MINOR[.PATCH][-variant][@sha256:...]`
// line (case-insensitive FROM, optional AS alias). Only MAJOR and MINOR
// are captured — the variant and digest do not change which compiler
// ships in the image.
var golangBasePattern = regexp.MustCompile(`(?i)^\s*FROM\s+golang:(\d+)\.(\d+)(?:\.\d+)?(?:-[^\s@]+)?(?:@sha256:[0-9a-f]+)?(?:\s+AS\s+\w+)?\s*$`)

// readGolangBase scans dfPath line-by-line for the first FROM golang:...
// line and returns its major, minor, and the raw line. A Dockerfile
// without a golang: base returns ok=false (e.g. a Python or distroless
// Dockerfile is legitimately out of scope for this check).
func readGolangBase(t *testing.T, dfPath string) (int, int, string, bool) {
	t.Helper()
	f, err := os.Open(dfPath)
	if err != nil {
		t.Fatalf("open %s: %v", dfPath, err)
	}
	defer f.Close()
	s := bufio.NewScanner(f)
	for s.Scan() {
		line := s.Text()
		m := golangBasePattern.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		major, err1 := strconv.Atoi(m[1])
		minor, err2 := strconv.Atoi(m[2])
		if err1 != nil || err2 != nil {
			continue
		}
		return major, minor, line, true
	}
	if err := s.Err(); err != nil {
		t.Fatalf("scan %s: %v", dfPath, err)
	}
	return 0, 0, "", false
}

// findNearestGoMod walks up from startDir (not above repoRoot) and
// returns the path to the first go.mod found. Empty string if none.
func findNearestGoMod(startDir, repoRoot string) string {
	dir := startDir
	for i := 0; i < 12; i++ {
		candidate := filepath.Join(dir, "go.mod")
		if _, err := os.Stat(candidate); err == nil {
			return candidate
		}
		if dir == repoRoot {
			return ""
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return ""
		}
		dir = parent
	}
	return ""
}

// goDirectivePattern matches a `go MAJOR.MINOR[.PATCH]` line. The
// `toolchain` directive is deliberately NOT matched: it is an upper
// bound hint for GOTOOLCHAIN, whereas `go` is the minimum the module
// requires, and the minimum is what makes GOTOOLCHAIN=local refuse.
var goDirectivePattern = regexp.MustCompile(`^\s*go\s+(\d+)\.(\d+)(?:\.\d+)?\s*$`)

func readGoDirective(t *testing.T, modPath string) (int, int, string, bool) {
	t.Helper()
	f, err := os.Open(modPath)
	if err != nil {
		t.Fatalf("open %s: %v", modPath, err)
	}
	defer f.Close()
	s := bufio.NewScanner(f)
	for s.Scan() {
		line := s.Text()
		m := goDirectivePattern.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		major, err1 := strconv.Atoi(m[1])
		minor, err2 := strconv.Atoi(m[2])
		if err1 != nil || err2 != nil {
			continue
		}
		return major, minor, line, true
	}
	if err := s.Err(); err != nil {
		t.Fatalf("scan %s: %v", modPath, err)
	}
	return 0, 0, "", false
}

func rel(base, target string) string {
	r, err := filepath.Rel(base, target)
	if err != nil {
		return target
	}
	return r
}
