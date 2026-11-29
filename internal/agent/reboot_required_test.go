package agent

import (
	"os"
	"syscall"
	"testing"
)

func TestRebootRequiredRecognizesSystemMarker(t *testing.T) {
	if os.Geteuid() != 0 || os.Getenv("LABSTATION_SETUP_E2E") != "1" {
		t.Skip("reboot marker filesystem checks run only in the privileged installer container")
	}
	paths := []string{"/run/reboot-required", "/var/run/reboot-required"}
	type rebootMarkerBackup struct {
		path string
		data []byte
		mode os.FileMode
		uid  int
		gid  int
	}
	var saved []rebootMarkerBackup
	for _, path := range paths {
		info, err := os.Lstat(path)
		if err == nil {
			if !info.Mode().IsRegular() {
				t.Skipf("preserving non-regular reboot marker %s", path)
			}
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("read reboot marker %s: %v", path, err)
			}
			stat, ok := info.Sys().(*syscall.Stat_t)
			if !ok {
				t.Fatalf("inspect reboot marker ownership %s", path)
			}
			saved = append(saved, rebootMarkerBackup{path: path, data: data, mode: info.Mode().Perm(), uid: int(stat.Uid), gid: int(stat.Gid)})
			if err := os.Remove(path); err != nil {
				t.Fatalf("isolate reboot marker %s: %v", path, err)
			}
		} else if !os.IsNotExist(err) {
			t.Fatalf("inspect reboot marker %s: %v", path, err)
		}
	}
	t.Cleanup(func() {
		for _, path := range paths {
			_ = os.Remove(path)
		}
		for _, previous := range saved {
			if err := os.WriteFile(previous.path, previous.data, previous.mode); err != nil {
				t.Errorf("restore reboot marker %s: %v", previous.path, err)
				continue
			}
			if err := os.Chown(previous.path, previous.uid, previous.gid); err != nil {
				t.Errorf("restore reboot marker ownership %s: %v", previous.path, err)
			}
			if err := os.Chmod(previous.path, previous.mode); err != nil {
				t.Errorf("restore reboot marker mode %s: %v", previous.path, err)
			}
		}
	})
	station := &Agent{}
	if station.rebootRequired() {
		t.Fatal("rebootRequired reported a marker when neither system path exists")
	}
	markerPath := paths[0]
	if err := os.WriteFile(markerPath, []byte("kernel update"), 0o600); err != nil {
		t.Fatalf("create reboot marker: %v", err)
	}
	if !station.rebootRequired() {
		t.Fatal("rebootRequired missed /run/reboot-required")
	}
}
