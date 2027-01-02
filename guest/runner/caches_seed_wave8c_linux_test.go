package main

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestWave8CReaderGoModFindsMonorepoInGHARunnerWorkCheckout(t *testing.T) {
	upper := t.TempDir()
	// Runner metadata directories must be ignored even if they contain stray files.
	for _, meta := range []string{"_temp/nested", "_actions/checkout", "_tool/go"} {
		dir := filepath.Join(upper, "root/actions-runner/_work", meta)
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
	}
	// Monorepo checkout: _work/shorted/shorted/services/shorted-api/go.mod
	// (depth 4 below _work, depth 2 below the <repo>/<repo> checkout root).
	modDir := filepath.Join(upper, "root/actions-runner/_work/shorted/shorted/services/shorted-api")
	if err := os.MkdirAll(modDir, 0755); err != nil {
		t.Fatal(err)
	}
	wantMod := []byte("module github.com/castlemilk/shorted/services/shorted-api\n\ngo 1.27.5\n\nrequire github.com/google/uuid v1.6.0\n")
	if err := os.WriteFile(filepath.Join(modDir, "go.mod"), wantMod, 0644); err != nil {
		t.Fatal(err)
	}

	oldOpen := openRootFSUpperForHarvest
	t.Cleanup(func() { openRootFSUpperForHarvest = oldOpen })
	openRootFSUpperForHarvest = func(_ *dockerEngine, _ *dockerContainer) *os.File {
		f, err := os.Open(upper)
		if err != nil {
			t.Fatalf("open upper: %v", err)
		}
		return f
	}

	eng := &dockerEngine{}
	c := &dockerContainer{dockerRecord: dockerRecord{ID: "gha-monorepo-1"}}
	got, why := eng.readerGoMod(c, nil)
	if why != "" {
		t.Fatalf("readerGoMod returned why=%q, want empty", why)
	}
	if !bytes.Equal(got, wantMod) {
		t.Fatalf("readerGoMod = %q, want %q", got, wantMod)
	}

	// A go.work beside the nested go.mod must still refuse harvesting.
	if err := os.WriteFile(filepath.Join(modDir, "go.work"), []byte("go 1.27.5\nuse .\n"), 0644); err != nil {
		t.Fatal(err)
	}
	_, why = eng.readerGoMod(c, nil)
	if why != harvestRefused+"go-work" {
		t.Fatalf("readerGoMod with go.work returned why=%q, want %q", why, harvestRefused+"go-work")
	}
}
