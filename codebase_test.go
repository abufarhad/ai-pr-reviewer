package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

var testRepo = map[string]string{
	"go.mod":    "module example.com/shop\n\ngo 1.23\n",
	"README.md": "# Shop\nOrder service.\n",
	"internal/repo/order.go": `package repo

import "context"

// Order is a customer order.
type Order struct {
	ID     int64
	Status string
}

func SaveOrder(ctx context.Context, o Order) error {
	return nil
}
`,
	"internal/service/order.go": `package service

import (
	"context"

	"example.com/shop/internal/repo"
)

func PlaceOrder(ctx context.Context, id int64) error {
	o := repo.Order{ID: id}
	return repo.SaveOrder(ctx, o)
}
`,
	"internal/handler/order.go": `package handler

func Create() {
	_ = service.PlaceOrder(nil, 1)
}
`,
	"vendor/x/x.go": "package x\n",
}

func writeRepo(t *testing.T) string {
	dir := t.TempDir()
	for p, c := range testRepo {
		full := filepath.Join(dir, p)
		os.MkdirAll(filepath.Dir(full), 0o755)
		os.WriteFile(full, []byte(c), 0o644)
	}
	return dir
}

func TestCodebaseIndexAndMap(t *testing.T) {
	cb, err := LoadCodebaseDir(writeRepo(t))
	if err != nil {
		t.Fatal(err)
	}
	if cb.Module != "example.com/shop" {
		t.Errorf("module = %q", cb.Module)
	}
	if _, ok := cb.Text["vendor/x/x.go"]; ok {
		t.Error("vendor should be skipped")
	}
	m := cb.RepoMap(10_000)
	for _, want := range []string{"internal/repo/", "func SaveOrder(ctx context.Context, o Order) error", "type Order struct", "func PlaceOrder("} {
		if !strings.Contains(m, want) {
			t.Errorf("repo map missing %q:\n%s", want, m)
		}
	}
	if small := cb.RepoMap(150); len(small) > 150 {
		t.Errorf("repo map not truncated: %d", len(small))
	}
	if !strings.Contains(cb.Docs(10_000), "Order service.") {
		t.Error("README missing from docs")
	}
}

func TestRelatedDefinitionsAndCallers(t *testing.T) {
	cb, _ := LoadCodebaseDir(writeRepo(t))

	// Lines 10-11 of service/order.go changed: they use repo.Order and repo.SaveOrder,
	// and PlaceOrder (lines 9-12) is modified, so its caller in handler should appear.
	rel := cb.Related("internal/service/order.go", map[int]bool{10: true, 11: true})
	for _, want := range []string{
		"internal/repo/order.go (func SaveOrder)",
		"internal/repo/order.go (type Order)",
		"Status string",
		"// Order is a customer order.",
		"internal/handler/order.go uses PlaceOrder",
	} {
		if !strings.Contains(rel, want) {
			t.Errorf("related missing %q:\n%s", want, rel)
		}
	}

	// Changing SaveOrder should surface its caller in service.
	rel = cb.Related("internal/repo/order.go", map[int]bool{12: true})
	if !strings.Contains(rel, "internal/service/order.go uses SaveOrder") {
		t.Errorf("caller of SaveOrder missing:\n%s", rel)
	}
}

func TestSearchAndRead(t *testing.T) {
	cb, _ := LoadCodebaseDir(writeRepo(t))
	out, _ := cb.Search(`SaveOrder\(`, "", 10)
	if !strings.Contains(out, "internal/service/order.go:11:") {
		t.Errorf("search: %s", out)
	}
	out, _ = cb.Search("SaveOrder", "internal/repo/**", 10)
	if strings.Contains(out, "service") {
		t.Errorf("glob not applied: %s", out)
	}
	out, err := cb.ReadFile("../internal/repo/order.go", 5, 6)
	if err != nil || !strings.Contains(out, "    6  type Order struct {") {
		t.Errorf("read: %v %s", err, out)
	}
}

func TestExtractTarballSafety(t *testing.T) {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	add := func(name, body string) {
		tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(body)), Typeflag: tar.TypeReg})
		tw.Write([]byte(body))
	}
	add("o-r-abc/main.go", "package main\n")
	add("o-r-abc/../../evil.go", "package evil\n")
	add("o-r-abc/vendor/v.go", "package v\n")
	add("o-r-abc/logo.png", "png")
	tw.Close()
	gz.Close()

	dest := filepath.Join(t.TempDir(), "repo")
	if err := extractTarball(&buf, dest); err != nil {
		t.Fatal(err)
	}
	cb, err := LoadCodebaseDir(dest)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(cb.Files, ",") != "main.go" {
		t.Errorf("files = %v", cb.Files)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(dest), "..", "evil.go")); err == nil {
		t.Error("path traversal escaped dest")
	}
}
