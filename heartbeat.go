package brewless

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// When the scheduler last ticked and the queue was last looked at.
//
// Kept outside the database on purpose: it is written every minute, and a
// tick that finds nothing to do should not touch the database to say so. A
// small file in the application's storage directory, and the memory of this
// process when there is none or it cannot be written. Either way it is this
// container's own: one that starts fresh has seen nothing yet.
const (
	// HeartbeatSchedule is written when the scheduler ticked.
	HeartbeatSchedule = "schedule"
	// HeartbeatQueue is written when the queue was looked at, whether or not
	// there was work.
	HeartbeatQueue = "queue"
)

var remembered sync.Map

func heartbeatFile(storage, name string) string {
	return filepath.Join(storage, "framework", "brewless-heartbeat-"+name)
}

// Beat writes down that it happened now. storage is the application's
// storage directory; the package makes none of its own.
func Beat(storage, name string) {
	path := heartbeatFile(storage, name)
	moment := Now()

	if info, err := os.Stat(storage); err == nil && info.IsDir() {
		if os.MkdirAll(filepath.Dir(path), 0o755) == nil && os.WriteFile(path, []byte(moment), 0o644) == nil {
			return
		}
	}

	remembered.Store(path, moment)
}

// LastBeat is when it last happened, as ISO 8601, or empty when it never did
// on this container.
func LastBeat(storage, name string) string {
	path := heartbeatFile(storage, name)

	if read, err := os.ReadFile(path); err == nil {
		if moment := strings.TrimSpace(string(read)); isMoment(moment) {
			return moment
		}
	}
	if moment, found := remembered.Load(path); found {
		return moment.(string)
	}

	return ""
}

// isMoment says whether text is 2026-12-01T20:15:00+00:00: nothing else is
// read back from a file anyone could have written.
func isMoment(text string) bool {
	const shape = "0000-00-00T00:00:00+00:00"
	if len(text) != len(shape) {
		return false
	}
	for i := range len(shape) {
		if shape[i] == '0' {
			if text[i] < '0' || text[i] > '9' {
				return false
			}
		} else if text[i] != shape[i] {
			return false
		}
	}

	return true
}
