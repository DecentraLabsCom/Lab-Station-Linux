package agent

import (
	"os"
	"path/filepath"
	"testing"
)

func TestPrepareCleanupClearsSharedEphemeralCategories(t *testing.T) {
	matrix := loadPortableParityMatrix(t)
	cleanup := matrix.PrepareCleanup
	managedRoot := t.TempDir()
	workHome := filepath.Join(managedRoot, "tiny-desk-home")
	if err := os.MkdirAll(workHome, 0o700); err != nil {
		t.Fatal(err)
	}

	categoryPaths := map[string]string{
		"temporary":         "tmp",
		"application-cache": ".cache",
		"downloads":         "Downloads",
		"scratch":           filepath.Join("Documents", "LabStationScratch"),
		"recent-items":      filepath.Join(".local", "share", "recently-used.xbel"),
	}
	for _, category := range cleanup.RequiredCategories {
		relativePath, ok := categoryPaths[category]
		if !ok {
			t.Fatalf("Linux cleanup has no workspace mapping for shared category %q", category)
		}
		path := filepath.Join(workHome, relativePath)
		if category == "recent-items" {
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte("recent item"), 0o600); err != nil {
				t.Fatal(err)
			}
			continue
		}
		if err := os.MkdirAll(path, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(path, "session-data.tmp"), []byte("reservation data"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	managedConfig := filepath.Join(workHome, ".config", "labstation", "application.conf")
	if err := os.MkdirAll(filepath.Dir(managedConfig), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(managedConfig, []byte("managed application settings"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := cleanTinyDeskWorkingDataAt(workHome, managedRoot); err != nil {
		t.Fatalf("clean reservation workspaces: %v", err)
	}
	for _, category := range cleanup.RequiredCategories {
		path := filepath.Join(workHome, categoryPaths[category])
		if category == "recent-items" {
			if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Errorf("recent-items data remains after cleanup: %v", err)
			}
			continue
		}
		entries, err := os.ReadDir(path)
		if err != nil {
			t.Errorf("inspect %s data: %v", category, err)
			continue
		}
		if len(entries) != 0 {
			t.Errorf("%s data remains after cleanup: %v", category, entries)
		}
	}
	if _, err := os.Stat(managedConfig); err != nil {
		t.Errorf("cleanup removed managed application configuration: %v", err)
	}
	if !containsParityValue(cleanup.PreserveCategories, "managed-application-configuration") {
		t.Fatal("shared cleanup matrix does not protect managed application configuration")
	}
}

func TestTinyDeskCleanupRejectsSymlinkedWorkDirectoryWithoutTouchingTarget(t *testing.T) {
	managedRoot := t.TempDir()
	workHome := filepath.Join(managedRoot, "tiny-desk-home")
	outside := t.TempDir()
	protected := filepath.Join(outside, "keep.txt")
	if err := os.Mkdir(workHome, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(protected, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(workHome, ".cache")); err != nil {
		t.Fatal(err)
	}
	if err := cleanTinyDeskWorkingDataAt(workHome, managedRoot); err == nil {
		t.Fatal("Tiny Desk cleaner accepted a symlinked work directory")
	}
	if contents, err := os.ReadFile(protected); err != nil || string(contents) != "keep" {
		t.Fatalf("Tiny Desk cleanup changed data outside its work directory: contents=%q err=%v", contents, err)
	}
}

func TestTinyDeskCleanupAllowsAbsentEphemeralCategoriesAndRejectsUnsafeRoots(t *testing.T) {
	managedRoot := t.TempDir()
	workHome := filepath.Join(managedRoot, "tiny-desk-home")
	if err := os.Mkdir(workHome, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cleanTinyDeskWorkingDataAt(workHome, managedRoot); err != nil {
		t.Fatalf("cleanup should tolerate categories that have never been created: %v", err)
	}
	if err := cleanTinyDeskWorkingDataAt(filepath.Join(managedRoot, "other"), managedRoot); err == nil {
		t.Fatal("cleanup accepted a path outside the fixed Tiny Desk work home")
	}
	if err := cleanTinyDeskWorkingDataAt(filepath.Join(managedRoot, "missing", "tiny-desk-home"), filepath.Join(managedRoot, "missing")); err == nil {
		t.Fatal("cleanup accepted a work home that does not exist")
	}
	if err := os.Remove(workHome); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(workHome, []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := cleanTinyDeskWorkingDataAt(workHome, managedRoot); err == nil {
		t.Fatal("cleanup accepted a regular file as its root")
	}
}

func TestResolveManagedCleanupPathRejectsTraversalAndSymlinkedParents(t *testing.T) {
	root := t.TempDir()
	for _, relative := range []string{"", ".", "../outside", filepath.Join("nested", "..", "..", "outside"), filepath.Join(root, "absolute")} {
		if _, _, err := resolveManagedPath(root, relative); err == nil {
			t.Errorf("resolveManagedPath(%q) accepted an unsafe relative path", relative)
		}
	}
	if _, exists, err := resolveManagedPath(root, filepath.Join("missing", "file")); err != nil || exists {
		t.Fatalf("missing cleanup targets should be a no-op: exists=%t err=%v", exists, err)
	}
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(root, "linked")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := resolveManagedPath(root, filepath.Join("linked", "secret")); err == nil {
		t.Fatal("cleanup path followed a symlinked parent")
	}
	if err := os.WriteFile(filepath.Join(root, "not-a-directory"), []byte("data"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := resolveManagedPath(root, filepath.Join("not-a-directory", "child")); err == nil {
		t.Fatal("cleanup path traversed a regular file as a parent")
	}
}
