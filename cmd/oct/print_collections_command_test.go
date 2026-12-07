//go:build integration

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestPrintCollectionStdoutInBothLanes(t *testing.T) {
	fixture := filepath.Join("..", "..", "Language", "Builtins", "PrintCollections", "valid")
	source, err := os.ReadFile(filepath.Join(fixture, "print_collections.oct"))
	if err != nil {
		t.Fatal(err)
	}
	expected, err := os.ReadFile(filepath.Join(fixture, "print_collections.stdout"))
	if err != nil {
		t.Fatal(err)
	}
	want := strings.ReplaceAll(string(expected), "\r\n", "\n")
	path := writeSourceFile(t, "print_collections.oct", string(source))

	output, stderr, err := executeCLI("run", path)
	if err != nil || stderr != "" {
		t.Fatalf("oct run: %v, stderr %q", err, stderr)
	}
	if output != want {
		t.Fatalf("interpreted stdout: got %q, want %q", output, want)
	}
	if output, stderr, err := executeCLI("build", path); err != nil {
		t.Fatalf("oct build: %v, stdout %q, stderr %q", err, output, stderr)
	}
	native, err := exec.Command(nativeArtifactPath(path)).Output()
	if err != nil {
		t.Fatalf("compiled program: %v", err)
	}
	if string(native) != want {
		t.Fatalf("compiled stdout: got %q, want %q", native, want)
	}
}
