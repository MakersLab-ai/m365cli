package watch

import (
	"os"
	"path/filepath"
	"strings"
	"time"
)

// The agent's own requests come first. Interactive commands (mail list/read,
// calendar, ...) share the mailbox's EWS throttling budget with the watcher,
// so they leave a marker in the watch state dir and the watcher skips its poll
// while one ran for that mailbox recently. File-based on purpose: no daemon,
// no IPC; a missing or unreadable marker means "no interactive use".

// interactivePath is keyed by the lowercased mailbox: the CLI and the watcher
// may spell the same address differently.
func interactivePath(dir, mailbox string) string {
	return filepath.Join(dir, sanitize(strings.ToLower(mailbox))+".interactive")
}

// MarkInteractive records that an interactive command is using mailbox now.
// The marker's mtime is the signal; errors are returned for the caller to
// ignore (a missing marker only means the watcher does not yield).
func MarkInteractive(dir, mailbox string, now time.Time) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	p := interactivePath(dir, mailbox)
	if err := os.WriteFile(p, []byte(now.UTC().Format(time.RFC3339)+"\n"), 0o600); err != nil {
		return err
	}
	return os.Chtimes(p, now, now)
}

// interactiveSince is how long ago an interactive command marked mailbox, or
// ok=false when there is no marker.
func interactiveSince(dir, mailbox string, now time.Time) (time.Duration, bool) {
	info, err := os.Stat(interactivePath(dir, mailbox))
	if err != nil {
		return 0, false
	}
	return now.Sub(info.ModTime()), true
}
