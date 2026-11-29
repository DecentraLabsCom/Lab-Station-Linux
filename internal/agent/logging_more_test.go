package agent

import (
	"bufio"
	"compress/gzip"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/decentralabs/lab-station-linux/internal/config"
)

func TestStationLogLevelPolicyHandlesSupportedAndUnknownValues(t *testing.T) {
	for _, tc := range []struct {
		configured string
		level      string
		want       bool
	}{
		{"", "INFO", true},
		{"info", "INFO", true},
		{"INFO", "DEBUG", false},
		{"warning", "WARNING", true},
		{"warning", "INFO", false},
		{"error", "WARNING", false},
		{"error", "ERROR", true},
		{"debug", "DEBUG", true},
		{"debug", "INFO", true},
		{"quiet", "INFO", true}, // Unknown settings safely fall back to INFO.
		{"quiet", "DEBUG", false},
		{"info", "TRACE", false},
	} {
		t.Run(tc.configured+"/"+tc.level, func(t *testing.T) {
			t.Setenv("LABSTATION_LOG_LEVEL", tc.configured)
			if got := stationLogLevelEnabled(tc.level); got != tc.want {
				t.Fatalf("stationLogLevelEnabled(%q) = %t, want %t", tc.level, got, tc.want)
			}
		})
	}
}

func TestStructuredWarningLogDeduplicatesAndSummarizesRepeats(t *testing.T) {
	logDir := t.TempDir()
	station := newLogTestAgent(logDir, "systemd")
	t.Setenv("LABSTATION_LOG_LEVEL", "DEBUG")
	fields := map[string]any{
		"message":       "gateway is not reachable",
		"event":         "spoofed-event",
		"host":          "spoofed-host",
		"schemaVersion": 99,
		"gatewayId":     "gateway-7",
	}
	station.logWarning("gateway-unreachable", fields)
	station.logWarning("gateway-unreachable", fields)
	if len(station.logWarnings) != 1 {
		t.Fatalf("warning dedup state = %#v", station.logWarnings)
	}
	for key, state := range station.logWarnings {
		state.lastLogged = time.Now().Add(-stationLogWarningPeriod - time.Second)
		station.logWarnings[key] = state
	}
	station.logWarning("gateway-unreachable", fields)

	lines := readLogRecords(t, logDir)
	if len(lines) != 2 {
		t.Fatalf("warning record count = %d, want initial and repeat summary", len(lines))
	}
	if lines[0]["event"] != "gateway-unreachable" || lines[1]["event"] != "warning-repeat-summary" {
		t.Fatalf("warning events = %#v, %#v", lines[0]["event"], lines[1]["event"])
	}
	if lines[1]["message"] != "Repeated warning gateway-unreachable 2 times in the last five minutes" {
		t.Fatalf("repeat summary = %#v", lines[1]["message"])
	}
	details := lines[1]["details"].(map[string]any)
	if details["repeatCount"] != float64(2) || details["gatewayId"] != "gateway-7" || details["event"] != nil {
		t.Fatalf("repeat details = %#v", details)
	}
	if lines[0]["host"] != "station-test" || lines[0]["schemaVersion"] != float64(stationLogSchemaVersion) {
		t.Fatalf("caller fields replaced reserved log fields: %#v", lines[0])
	}
}

func TestStationLogRotationPreservesActiveFileAndArchivesPreviousDay(t *testing.T) {
	logDir := t.TempDir()
	station := newLogTestAgent(logDir, "systemd")
	activePath := filepath.Join(logDir, stationLogFilename)
	previous := `{"schemaVersion":1,"event":"previous-day"}` + "\n"
	if err := os.WriteFile(activePath, []byte(previous), 0o640); err != nil {
		t.Fatal(err)
	}
	old := time.Date(2026, time.October, 25, 12, 0, 0, 0, time.Local)
	if err := os.Chtimes(activePath, old, old); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(activePath)
	if err != nil {
		t.Fatal(err)
	}

	station.log("today", map[string]any{"ready": true})

	after, err := os.Stat(activePath)
	if err != nil {
		t.Fatal(err)
	}
	if before.Sys().(*syscall.Stat_t).Ino != after.Sys().(*syscall.Stat_t).Ino {
		t.Fatal("active log inode changed during copy-and-truncate rotation")
	}
	archive := filepath.Join(logDir, "labstation-20261025.log.gz")
	compressed, err := os.Open(archive)
	if err != nil {
		t.Fatalf("previous-day archive is missing: %v", err)
	}
	reader, err := gzip.NewReader(compressed)
	if err != nil {
		t.Fatal(err)
	}
	archived, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	_ = reader.Close()
	_ = compressed.Close()
	if string(archived) != previous {
		t.Fatalf("archive content = %q, want %q", archived, previous)
	}
	if lines := readLogRecords(t, logDir); len(lines) != 1 || lines[0]["event"] != "today" {
		t.Fatalf("new active log records = %#v", lines)
	}
}

func TestStationLogMaintenanceArchivesLegacyFilesAndPrunesExpiredArchives(t *testing.T) {
	logDir := t.TempDir()
	legacyPath := filepath.Join(logDir, stationLogFilename)
	if err := os.WriteFile(legacyPath, []byte("legacy plaintext\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	old := time.Date(2026, time.October, 24, 10, 0, 0, 0, time.Local)
	if err := os.Chtimes(legacyPath, old, old); err != nil {
		t.Fatal(err)
	}
	station := newLogTestAgent(logDir, "systemd")
	station.log("post-upgrade", nil)
	if _, err := os.Stat(filepath.Join(logDir, "labstation-legacy-20261024.log.gz")); err != nil {
		t.Fatalf("legacy log was not archived with its legacy marker: %v", err)
	}

	now := time.Date(2026, time.November, 29, 12, 0, 0, 0, time.Local)
	expired := filepath.Join(logDir, "labstation-20260501.log.gz")
	retained := filepath.Join(logDir, "labstation-20260701.log")
	unrelated := filepath.Join(logDir, "manual-backup.log")
	for _, path := range []string{expired, retained, unrelated} {
		if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := pruneStationLogArchives(logDir, now); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(expired); !os.IsNotExist(err) {
		t.Fatalf("expired archive remains: %v", err)
	}
	for _, path := range []string{retained, unrelated} {
		if _, err := os.Stat(path); err != nil {
			t.Errorf("pruning removed non-expired or unrelated file %s: %v", path, err)
		}
	}
}

func TestStationLogArchiveHelpersHandleCollisionsAndInvalidNames(t *testing.T) {
	logDir := t.TempDir()
	first := filepath.Join(logDir, "labstation-20261129.log.gz")
	second := filepath.Join(logDir, "labstation-20261129-2.log")
	for _, path := range []string{first, second} {
		if err := os.WriteFile(path, []byte("occupied"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if got, want := uniqueStationLogArchivePath(logDir, "labstation", "20261129"), filepath.Join(logDir, "labstation-20261129-3.log.gz"); got != want {
		t.Fatalf("collision-safe archive name = %q, want %q", got, want)
	}
	for name, want := range map[string]bool{
		"labstation-20200101.log.gz":     true,
		"labstation-legacy-20200101.log": true,
		"labstation-20200101-2.log.gz":   true,
		"labstation-20201340.log":        false,
		"labstation-20200101.tmp":        false,
		"other-20200101.log.gz":          false,
		"labstation-202001011.log.gz":    false,
	} {
		_, ok := stationLogArchiveDate(name)
		if ok != want {
			t.Errorf("stationLogArchiveDate(%q) valid = %t, want %t", name, ok, want)
		}
	}
}

func TestLogHeartbeatSummaryOnlyWritesOnReadinessChangeOrPeriod(t *testing.T) {
	logDir := t.TempDir()
	station := newLogTestAgent(logDir, "systemd")
	station.logHeartbeatSummary(true)
	station.logHeartbeatSummary(true)
	station.logHeartbeatSummary(false)
	if records := readLogRecords(t, logDir); len(records) != 2 || records[0]["details"].(map[string]any)["ready"] != true || records[1]["details"].(map[string]any)["ready"] != false {
		t.Fatalf("heartbeat summary records = %#v", records)
	}
}

func TestLogProcessFailurePersistsStructuredErrorDetails(t *testing.T) {
	logDir := t.TempDir()
	station := newLogTestAgent(logDir, "systemd")
	oldStderr := os.Stderr
	stderrPath := filepath.Join(t.TempDir(), "stderr")
	stderr, err := os.Create(stderrPath)
	if err != nil {
		t.Fatal(err)
	}
	os.Stderr = stderr
	t.Cleanup(func() { _ = stderr.Close(); os.Stderr = oldStderr })

	station.LogProcessFailure("worker-failed", errors.New("temporary runtime failure"))
	if err := stderr.Sync(); err != nil {
		t.Fatal(err)
	}
	if records := readLogRecords(t, logDir); len(records) != 1 || records[0]["level"] != "ERROR" || records[0]["details"].(map[string]any)["error"] != "temporary runtime failure" {
		t.Fatalf("process failure log records = %#v", records)
	}
	if output, err := os.ReadFile(stderrPath); err != nil || !strings.Contains(string(output), "worker failed") {
		t.Fatalf("stderr diagnostic = %q, %v", output, err)
	}
}

func TestOpenRCLoggingFallsBackToSupervisorJournalOutput(t *testing.T) {
	station := &Agent{Config: config.Config{LogDir: t.TempDir(), Name: "station-test", Profile: "dedicated", Supervisor: "openrc"}}
	station.logSupervisorOnce.Do(func() { station.logToSupervisor = true })
	if !station.usesOpenRCLogOutput() {
		t.Fatal("OpenRC output mode was not retained when no host supervisor was detected")
	}
	oldStdout := os.Stdout
	stdoutPath := filepath.Join(t.TempDir(), "stdout")
	stdout, err := os.Create(stdoutPath)
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = stdout
	t.Cleanup(func() { _ = stdout.Close(); os.Stdout = oldStdout })

	station.log("journal-event", nil)
	if err := stdout.Sync(); err != nil {
		t.Fatal(err)
	}
	output, err := os.ReadFile(stdoutPath)
	if err != nil || !strings.Contains(string(output), "journal-event") {
		t.Fatalf("OpenRC output = %q, %v", output, err)
	}
	if _, err := os.Stat(filepath.Join(station.Config.LogDir, stationLogFilename)); !os.IsNotExist(err) {
		t.Fatalf("OpenRC log unexpectedly created a file: %v", err)
	}
}

func TestCopyAndTruncateFallbackPreservesArchiveAndCurrentInode(t *testing.T) {
	directory := t.TempDir()
	currentPath := filepath.Join(directory, stationLogFilename)
	archivePath := filepath.Join(directory, "legacy-copy.log")
	want := []byte("legacy content\n")
	if err := os.WriteFile(currentPath, want, 0o640); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(currentPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := copyAndTruncate(currentPath, archivePath); err != nil {
		t.Fatal(err)
	}
	archived, err := os.ReadFile(archivePath)
	if err != nil || string(archived) != string(want) {
		t.Fatalf("plain archive = %q, %v", archived, err)
	}
	current, err := os.Stat(currentPath)
	if err != nil || current.Size() != 0 {
		t.Fatalf("current log was not truncated: info=%v err=%v", current, err)
	}
	if before.Sys().(*syscall.Stat_t).Ino != current.Sys().(*syscall.Stat_t).Ino {
		t.Fatal("plain fallback rotation replaced the active log inode")
	}
}

func TestLogRotationKeepsCurrentDataWhenArchiveCannotBeCreated(t *testing.T) {
	for _, rotate := range []struct {
		name string
		fn   func(string, string) error
	}{
		{name: "gzip", fn: gzipAndTruncate},
		{name: "plain fallback", fn: copyAndTruncate},
	} {
		t.Run(rotate.name, func(t *testing.T) {
			directory := t.TempDir()
			current := filepath.Join(directory, stationLogFilename)
			want := []byte("current log records remain available\n")
			if err := os.WriteFile(current, want, 0o640); err != nil {
				t.Fatal(err)
			}
			archiveDirectory := filepath.Join(directory, "archive-target")
			if err := os.Mkdir(archiveDirectory, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := rotate.fn(current, archiveDirectory); err == nil {
				t.Fatal("rotation unexpectedly replaced an archive directory")
			}
			if got, err := os.ReadFile(current); err != nil || string(got) != string(want) {
				t.Fatalf("failed archive rotation damaged the active log: %q, %v", got, err)
			}
		})
	}
}

func TestStartupFailureUsesConfiguredStructuredLogPath(t *testing.T) {
	logDir := t.TempDir()
	cfg := config.Defaults()
	cfg.LogDir = logDir
	cfg.Name = "startup-test"
	cfg.Supervisor = "systemd"
	oldStderr := os.Stderr
	stderr, err := os.Create(filepath.Join(t.TempDir(), "stderr"))
	if err != nil {
		t.Fatal(err)
	}
	os.Stderr = stderr
	t.Cleanup(func() { _ = stderr.Close(); os.Stderr = oldStderr })

	LogStartupFailure(cfg, "startup-failed", errors.New("configuration unavailable"))
	if records := readLogRecords(t, logDir); len(records) != 1 || records[0]["host"] != "startup-test" || records[0]["details"].(map[string]any)["error"] != "configuration unavailable" {
		t.Fatalf("startup failure records = %#v", records)
	}
}

func newLogTestAgent(logDir, supervisor string) *Agent {
	a := &Agent{Config: config.Config{LogDir: logDir, Name: "station-test", Profile: "dedicated", Supervisor: supervisor}}
	a.logSupervisorOnce.Do(func() { a.logToSupervisor = false })
	return a
}

func readLogRecords(t *testing.T, directory string) []map[string]any {
	t.Helper()
	file, err := os.Open(filepath.Join(directory, stationLogFilename))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	var records []map[string]any
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		var record map[string]any
		if err := json.Unmarshal(scanner.Bytes(), &record); err != nil {
			t.Fatalf("invalid structured log record %q: %v", scanner.Text(), err)
		}
		records = append(records, record)
	}
	if err := scanner.Err(); err != nil {
		t.Fatal(err)
	}
	return records
}
