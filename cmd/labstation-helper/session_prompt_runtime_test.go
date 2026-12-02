package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestInspectLocalGraphicalEnvironmentUsesLeaderOwnedSessionValues(t *testing.T) {
	root := t.TempDir()
	oldProcfs, oldLoginctl := procfsRoot, loginctlBinary
	t.Cleanup(func() { procfsRoot, loginctlBinary = oldProcfs, oldLoginctl })
	procfsRoot = root
	loginctlBinary = filepath.Join(root, "loginctl")
	writeExecutable(t, loginctlBinary, "#!/bin/sh\nprintf 'Leader=4201\\nDisplay=:91\\n'\n")
	leaderDir := filepath.Join(root, "4201")
	if err := os.Mkdir(leaderDir, 0700); err != nil {
		t.Fatal(err)
	}
	uid := uint32(os.Getuid())
	status := "Name:\ttest-session\nUid:\t" + fmt.Sprint(uid, "\t", uid, "\t", uid, "\t", uid, "\n")
	if err := os.WriteFile(filepath.Join(leaderDir, "status"), []byte(status), 0600); err != nil {
		t.Fatal(err)
	}
	environment := "WAYLAND_DISPLAY=wayland-7\x00XDG_RUNTIME_DIR=/run/user/" + fmt.Sprint(uid) + "\x00SECRET_TOKEN=do-not-forward\x00"
	if err := os.WriteFile(filepath.Join(leaderDir, "environ"), []byte(environment), 0600); err != nil {
		t.Fatal(err)
	}
	got, err := inspectLocalGraphicalEnvironment(context.Background(), "session-1", uid)
	if err != nil {
		t.Fatal(err)
	}
	if got["DISPLAY"] != ":91" || got["WAYLAND_DISPLAY"] != "wayland-7" || got["XDG_RUNTIME_DIR"] != "/run/user/"+fmt.Sprint(uid) {
		t.Fatalf("session environment = %#v", got)
	}
	if _, exists := got["SECRET_TOKEN"]; exists {
		t.Fatal("unapproved process environment variable escaped into the GUI prompt")
	}

	if err := os.WriteFile(filepath.Join(leaderDir, "status"), []byte("Uid:\t99999\t99999\t99999\t99999\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := inspectLocalGraphicalEnvironment(context.Background(), "session-1", uid); err == nil {
		t.Fatal("graphical environment was accepted from a process owned by a different user")
	}
}

func TestPromptPropertyAndEnvironmentReadersRejectInvalidData(t *testing.T) {
	root := t.TempDir()
	oldLoginctl := loginctlBinary
	t.Cleanup(func() { loginctlBinary = oldLoginctl })
	loginctlBinary = filepath.Join(root, "loginctl")
	writeExecutable(t, loginctlBinary, "#!/bin/sh\nprintf 'Leader=321\\nDisplay=:7\\n'\n")
	leader, display, err := readSessionPromptProperties(context.Background(), "xrdp-7")
	if err != nil || leader != 321 || display != ":7" {
		t.Fatalf("session leader/display = %d/%q, error = %v", leader, display, err)
	}
	writeExecutable(t, loginctlBinary, "#!/bin/sh\nprintf 'Display=:7\\n'\n")
	if _, _, err := readSessionPromptProperties(context.Background(), "xrdp-7"); err == nil {
		t.Fatal("missing session leader was accepted")
	}
	writeExecutable(t, loginctlBinary, "#!/bin/sh\nexit 4\n")
	if _, _, err := readSessionPromptProperties(context.Background(), "xrdp-7"); err == nil {
		t.Fatal("logind command failure was ignored")
	}

	environmentFile := filepath.Join(root, "environ")
	data := "DISPLAY=:42\x00WAYLAND_DISPLAY=wayland-2\x00PATH=/tmp/hostile\x00DISPLAY=:bad\nvalue\x00DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/1000/bus\x00BROKER_TOKEN=private\x00"
	if err := os.WriteFile(environmentFile, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	environment, err := readSessionProcessEnvironment(environmentFile)
	if err != nil {
		t.Fatal(err)
	}
	if environment["DISPLAY"] != ":42" || environment["WAYLAND_DISPLAY"] != "wayland-2" || environment["DBUS_SESSION_BUS_ADDRESS"] == "" {
		t.Fatalf("approved environment values were lost: %#v", environment)
	}
	if _, exists := environment["PATH"]; exists {
		t.Fatal("host PATH was copied into the privileged graphical process")
	}
	if _, exists := environment["BROKER_TOKEN"]; exists {
		t.Fatal("unapproved token variable was copied")
	}
	if _, err := readSessionProcessEnvironment(filepath.Join(root, "missing")); err == nil {
		t.Fatal("missing process environment was treated as available")
	}
}

func TestRuntimeDirectoryMustBeRealAndOwnedByTheSessionUser(t *testing.T) {
	root := t.TempDir()
	if err := validateUserRuntimeDirectory(root, uint32(os.Getuid())); err != nil {
		t.Fatalf("current user's runtime directory was rejected: %v", err)
	}
	if err := validateUserRuntimeDirectory(root, uint32(os.Getuid()+1)); err == nil {
		t.Fatal("runtime directory with a different owner was accepted")
	}
	file := filepath.Join(root, "not-a-directory")
	if err := os.WriteFile(file, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := validateUserRuntimeDirectory(file, uint32(os.Getuid())); err == nil {
		t.Fatal("regular file was accepted as an XDG runtime directory")
	}
	link := filepath.Join(root, "linked-runtime")
	if err := os.Symlink(root, link); err != nil {
		t.Fatal(err)
	}
	if err := validateUserRuntimeDirectory(link, uint32(os.Getuid())); err == nil {
		t.Fatal("symlinked XDG runtime directory was accepted")
	}
}

func TestZenityPromptUsesTargetSessionEnvironmentAndRequiresAffirmativeExit(t *testing.T) {
	oldBinary, oldRequireRoot := zenityBinary, requirePrivilegedHelper
	t.Cleanup(func() { zenityBinary, requirePrivilegedHelper = oldBinary, oldRequireRoot })
	root := t.TempDir()
	capture := filepath.Join(root, "prompt-args")
	zenityBinary = filepath.Join(root, "zenity")
	requirePrivilegedHelper = func() bool { return true }
	writeExecutable(t, zenityBinary, "#!/bin/sh\nprintf '%s\\n' \"$@\" > "+capture+"\nprintf 'DISPLAY=%s\\n' \"$DISPLAY\" >> "+capture+"\n")
	uid, gid := uint32(os.Getuid()), uint32(os.Getgid())
	if err := runZenityPrompt(context.Background(), []string{"--question", "--timeout=30"}, []string{"PATH=/usr/bin:/bin", "DISPLAY=:66"}, uid, gid, nil); err != nil {
		t.Fatal(err)
	}
	args, err := os.ReadFile(capture)
	if err != nil || string(args) != "--question\n--timeout=30\nDISPLAY=:66\n" {
		t.Fatalf("Zenity invocation = %q, error = %v", args, err)
	}
	writeExecutable(t, zenityBinary, "#!/bin/sh\nexit 1\n")
	if err := runZenityPrompt(context.Background(), nil, nil, uid, gid, nil); err == nil || !strings.Contains(err.Error(), "affirmatively acknowledged") {
		t.Fatalf("cancelled prompt error = %v", err)
	}
	requirePrivilegedHelper = func() bool { return false }
	if err := runZenityPrompt(context.Background(), nil, nil, uid, gid, nil); err == nil || !strings.Contains(err.Error(), "privileged helper") {
		t.Fatalf("non-privileged prompt launch error = %v", err)
	}
}
