// Package codewalk walks a repository at a commit and turns its source files
// into code entities. Entities recorded here start unobserved; traces and
// errors flip that flag as the code actually runs. The difference between the
// two sets is the code that exists but has never executed.
package codewalk

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"github.com/adham90/opentrace/pkg/store"
)

// sourceExtensions are the file types worth tracking. Anything else (configs,
// fixtures, docs, images) is noise in a "never ran" report.
var sourceExtensions = map[string]bool{
	".rb": true, ".go": true, ".js": true, ".mjs": true, ".ts": true,
	".jsx": true, ".tsx": true, ".py": true, ".java": true, ".kt": true,
	".rs": true, ".ex": true, ".exs": true, ".php": true, ".cs": true,
	".scala": true, ".swift": true,
}

// serviceMarkers name a deployable unit: the directory holding one is a
// service boundary. Order matters only for readability — the deepest marker
// directory above a file wins.
var serviceMarkers = map[string]bool{
	"go.mod": true, "package.json": true, "Gemfile": true,
	"pyproject.toml": true, "requirements.txt": true, "Cargo.toml": true,
	"mix.exs": true, "composer.json": true, "pom.xml": true,
	"build.gradle": true, "Dockerfile": true,
}

// vendorDirs are dependency trees: third-party code is not this repo's code.
var vendorDirs = []string{
	"vendor/", "node_modules/", ".git/", "third_party/", "testdata/",
	"dist/", "build/", "coverage/",
}

// testSuffixes mark test files. A test that never ran in production is not a
// finding, so they are excluded rather than reported as dead code.
var testSuffixes = []string{
	"_test.go", "_spec.rb", "_test.rb", ".test.ts", ".test.js", ".test.tsx",
	".spec.ts", ".spec.js", ".spec.tsx", "_test.py", "test_.py", "Test.java",
}

// Result is one walk: what was found, and at which commit.
type Result struct {
	Repo     string
	Commit   string
	Entities []store.UpsertCodeEntityParams
	Services []string
	// Scanned is how many paths the commit contained, before filtering.
	Scanned int
}

// Walk lists the files in repoDir at rev and classifies them. defaultService
// names files that sit outside any service boundary; empty means the repo
// directory's own name.
func Walk(ctx context.Context, repoDir, rev, defaultService string) (Result, error) {
	if rev == "" {
		rev = "HEAD"
	}
	commit, err := git(ctx, repoDir, "rev-parse", "--verify", rev+"^{commit}")
	if err != nil {
		return Result{}, fmt.Errorf("resolving %q in %s: %w", rev, repoDir, err)
	}

	out, err := git(ctx, repoDir, "ls-tree", "-r", "--name-only", commit)
	if err != nil {
		return Result{}, fmt.Errorf("listing files at %s: %w", commit[:min(7, len(commit))], err)
	}

	var paths []string
	if out != "" {
		paths = strings.Split(out, "\n")
	}

	if defaultService == "" {
		abs, err := filepath.Abs(repoDir)
		if err != nil {
			return Result{}, fmt.Errorf("resolving repo path: %w", err)
		}
		defaultService = filepath.Base(abs)
	}

	entities, services := Classify(paths, defaultService)
	return Result{
		Repo:     repoDir,
		Commit:   commit,
		Entities: entities,
		Services: services,
		Scanned:  len(paths),
	}, nil
}

// Classify maps repo-relative paths to code entities, assigning each source
// file to the service whose boundary directory encloses it. It is pure: no
// git, no filesystem.
func Classify(paths []string, defaultService string) ([]store.UpsertCodeEntityParams, []string) {
	roots := serviceRoots(paths, defaultService)

	seen := make(map[string]bool, len(paths))
	entities := make([]store.UpsertCodeEntityParams, 0, len(paths))
	used := make(map[string]bool, len(roots))

	for _, p := range paths {
		p = strings.TrimSpace(p)
		if p == "" || !isSource(p) || seen[p] {
			continue
		}
		seen[p] = true
		svc := serviceFor(p, roots, defaultService)
		used[svc] = true
		entities = append(entities, store.UpsertCodeEntityParams{
			EntityType: store.CodeEntityFile,
			EntityName: p,
			Service:    svc,
		})
	}

	services := make([]string, 0, len(used))
	for s := range used {
		services = append(services, s)
	}
	sort.Strings(services)
	return entities, services
}

// serviceRoots maps a directory prefix ("services/payments/") to a service
// name, one per marker file found outside vendored trees.
func serviceRoots(paths []string, defaultService string) map[string]string {
	roots := map[string]string{"": defaultService}
	for _, p := range paths {
		p = strings.TrimSpace(p)
		if p == "" || isVendored(p) || !serviceMarkers[path.Base(p)] {
			continue
		}
		dir := path.Dir(p)
		if dir == "." {
			continue // repo root: already the default service
		}
		roots[dir+"/"] = path.Base(dir)
	}
	return roots
}

// serviceFor returns the name of the deepest service root enclosing p.
func serviceFor(p string, roots map[string]string, defaultService string) string {
	best, bestLen := defaultService, -1
	for prefix, name := range roots {
		if prefix == "" {
			continue
		}
		if strings.HasPrefix(p, prefix) && len(prefix) > bestLen {
			best, bestLen = name, len(prefix)
		}
	}
	return best
}

func isSource(p string) bool {
	if isVendored(p) || isTest(p) {
		return false
	}
	return sourceExtensions[strings.ToLower(path.Ext(p))]
}

func isVendored(p string) bool {
	withSlash := "/" + p
	for _, d := range vendorDirs {
		if strings.Contains(withSlash, "/"+d) {
			return true
		}
	}
	return false
}

func isTest(p string) bool {
	base := path.Base(p)
	for _, suffix := range testSuffixes {
		if strings.HasSuffix(base, suffix) {
			return true
		}
	}
	// Whole directories of tests: spec/, test/, tests/, __tests__/.
	for _, seg := range strings.Split(path.Dir(p), "/") {
		switch seg {
		case "spec", "test", "tests", "__tests__":
			return true
		}
	}
	return false
}

// git runs one read-only git command in repoDir and returns trimmed stdout.
func git(ctx context.Context, repoDir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", repoDir}, args...)...)
	out, err := cmd.Output()
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) && len(ee.Stderr) > 0 {
			return "", fmt.Errorf("git %s: %s", args[0], strings.TrimSpace(string(ee.Stderr)))
		}
		return "", fmt.Errorf("git %s: %w", args[0], err)
	}
	return strings.TrimSpace(string(out)), nil
}
