package codewalk

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestClassifyAssignsServicesAndFiltersNoise(t *testing.T) {
	paths := []string{
		"go.mod",
		"cmd/app/main.go",
		"services/payments/go.mod",
		"services/payments/charge.go",
		"services/payments/charge_test.go",
		"services/payments/vendor/dep/dep.go",
		"services/billing/package.json",
		"services/billing/src/invoice.ts",
		"services/billing/node_modules/left-pad/index.js",
		"services/billing/src/__tests__/invoice.test.ts",
		"README.md",
		"deploy/k8s.yaml",
		"spec/models/user_spec.rb",
	}

	entities, services := Classify(paths, "monorepo")

	got := map[string]string{}
	for _, e := range entities {
		if e.EntityType != "file" {
			t.Fatalf("entity type = %q, want file", e.EntityType)
		}
		got[e.EntityName] = e.Service
	}

	want := map[string]string{
		"cmd/app/main.go":                 "monorepo",
		"services/payments/charge.go":     "payments",
		"services/billing/src/invoice.ts": "billing",
	}
	if len(got) != len(want) {
		t.Fatalf("classified %d files (%v), want %d", len(got), got, len(want))
	}
	for name, svc := range want {
		if got[name] != svc {
			t.Errorf("%s -> service %q, want %q", name, got[name], svc)
		}
	}

	if len(services) != 3 {
		t.Errorf("services = %v, want 3 (billing, monorepo, payments)", services)
	}
}

func TestWalkAtCommit(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	dir := t.TempDir()
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@e", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@e")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	write := func(rel, body string) {
		t.Helper()
		p := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	run("init", "-q")
	write("go.mod", "module demo\n")
	write("api/handler.go", "package api\n")
	write("api/handler_test.go", "package api\n")
	run("add", "-A")
	run("commit", "-qm", "first")

	res, err := Walk(context.Background(), dir, "HEAD", "demo")
	if err != nil {
		t.Fatalf("Walk: %v", err)
	}
	if len(res.Commit) != 40 {
		t.Errorf("Commit = %q, want a full sha", res.Commit)
	}
	if len(res.Entities) != 1 || res.Entities[0].EntityName != "api/handler.go" {
		t.Fatalf("entities = %+v, want only api/handler.go", res.Entities)
	}
	if res.Entities[0].Service != "demo" {
		t.Errorf("service = %q, want demo", res.Entities[0].Service)
	}

	// A second commit that deletes the file must not still report it.
	if err := os.Remove(filepath.Join(dir, "api/handler.go")); err != nil {
		t.Fatal(err)
	}
	run("add", "-A")
	run("commit", "-qm", "second")

	res2, err := Walk(context.Background(), dir, "HEAD", "demo")
	if err != nil {
		t.Fatalf("Walk after delete: %v", err)
	}
	if len(res2.Entities) != 0 {
		t.Errorf("entities after delete = %+v, want none", res2.Entities)
	}
}
