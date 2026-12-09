package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"syscall"
	"time"
)

type tinyDeskWindowProbe struct {
	id      string
	pid     int
	started time.Time
}

func logTinyDeskStage(stage string, started time.Time, details string) {
	now := time.Now()
	fmt.Fprintf(os.Stderr, "%s tiny-desk stage=%s display=%q session=%q elapsed_ms=%d %s\n",
		now.UTC().Format(time.RFC3339Nano), stage, os.Getenv("DISPLAY"), os.Getenv("XDG_SESSION_ID"), now.Sub(started).Milliseconds(), details)
}

// Observe the first window Openbox manages for each application process group.
// This runs alongside startup. Applications which delegate to another process
// group may produce windows that cannot be attributed by this probe.
func observeTinyDeskWindows(parent context.Context, probes []tinyDeskWindowProbe) {
	started := time.Now()
	ctx, cancel := context.WithTimeout(parent, 45*time.Second)
	defer cancel()
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()

	openboxReady := false
	for {
		if !openboxReady && exec.CommandContext(ctx, wmctrlBinary, "-m").Run() == nil {
			openboxReady = true
			logTinyDeskStage("window-manager-ready", started, "")
		}
		if openboxReady {
			if output, err := exec.CommandContext(ctx, wmctrlBinary, "-lp").Output(); err == nil {
				pending := probes[:0]
				for _, probe := range probes {
					groups := map[int]struct{}{probe.pid: {}}
					if len(windowsForApplicationGroups(output, groups, syscall.Getpgid)) == 0 {
						pending = append(pending, probe)
						continue
					}
					logTinyDeskStage("application-first-window", probe.started, fmt.Sprintf("application=%q pid=%d", probe.id, probe.pid))
				}
				probes = pending
			}
			if len(probes) == 0 {
				return
			}
		}

		select {
		case <-ctx.Done():
			if parent.Err() == nil {
				if !openboxReady {
					logTinyDeskStage("window-manager-unobserved", started, "")
				}
				for _, probe := range probes {
					logTinyDeskStage("application-window-unobserved", probe.started, fmt.Sprintf("application=%q pid=%d", probe.id, probe.pid))
				}
			}
			return
		case <-ticker.C:
		}
	}
}
