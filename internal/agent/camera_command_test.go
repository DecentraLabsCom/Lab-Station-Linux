package agent

import (
	"strings"
	"testing"
)

func TestCameraCommandsOnlyAllowInventoryAndSingleCameraExport(t *testing.T) {
	for _, args := range [][]string{{"catalog"}, {"export", "workbench-1"}} {
		if err := ValidateCommand("camera", args); err != nil {
			t.Errorf("camera command %v rejected: %v", args, err)
		}
	}
	for _, args := range [][]string{{}, {"configure", "workbench"}, {"export", "../secret"}, {"export", "UPPER"}, {"catalog", "extra"}} {
		if err := ValidateCommand("camera", args); err == nil {
			t.Errorf("camera command %v was accepted", args)
		}
	}
}

func TestCameraSourceIsRedactedFromPersistedOperation(t *testing.T) {
	const source = "rtsp://gateway:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa@192.168.10.32:8554/cam-workbench-low"
	stored := operationResultForStorage(Result{
		Command: "camera", Options: []string{"export", "workbench"},
		Message: source, Stdout: source, Stderr: source,
	})
	if stored.Stdout != "" || stored.Stderr != "" || stored.Message != "Station camera source exported" ||
		strings.Contains(stored.Message, source) {
		t.Fatalf("camera source was retained in operation result: %#v", stored)
	}
	if strings.Contains(strings.Join(stored.Options, " "), "aaaaaaaa") {
		t.Fatal("camera source credential was copied into command options")
	}
}
