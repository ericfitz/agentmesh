package diaglog

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// fileName matches <kind>-<pid>.log (kind: mcp, tui or hook) and lumberjack's backup
// <kind>-<pid>-<2006-01-02T15-04-05.000>.log.
var fileName = regexp.MustCompile(`^(?:` + kinds + `)-(\d+)(-\d{4}-\d{2}-\d{2}T\d{2}-\d{2}-\d{2}\.\d{3})?\.log$`)

// Sweep removes the files and backups in dir whose modification time is more
// than MaxAgeDays before now and whose process is not alive, plus the backups
// of a live pid older than that. A dead process's file younger than MaxAgeDays
// stays, so a crash or a failing hook leaves its evidence for a week; the
// current (unrotated) file of a live pid stays at any age. It looks only at
// regular files directly in dir whose names match the pattern: a symlink, a
// directory or any other name is left alone, and nothing outside dir is
// touched. A missing dir removes nothing and is not an error.
func Sweep(dir string, alive func(pid int) bool, now time.Time) (int, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	cutoff := now.Add(-MaxAgeDays * 24 * time.Hour)
	removed := 0
	var errs []error
	for _, e := range entries {
		m := fileName.FindStringSubmatch(e.Name())
		if m == nil || !e.Type().IsRegular() {
			continue
		}
		pid, err := strconv.Atoi(m[1])
		if err != nil {
			continue
		}
		p := filepath.Join(dir, e.Name())
		fi, err := os.Lstat(p)
		if err != nil || !fi.Mode().IsRegular() {
			continue
		}
		backup := m[2] != ""
		if fi.ModTime().After(cutoff) {
			continue // younger than MaxAgeDays: kept, dead pid or not
		}
		if alive(pid) && !backup {
			continue // a live process's current file stays at any age
		}
		if err := os.Remove(p); err != nil {
			if !errors.Is(err, fs.ErrNotExist) {
				errs = append(errs, err)
			}
			continue
		}
		removed++
	}
	return removed, errors.Join(errs...)
}

// List returns the full paths of the regular *.log files directly in dir
// (current logs and backups), sorted by name. A missing dir lists nothing.
func List(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range entries {
		if e.Type().IsRegular() && strings.HasSuffix(e.Name(), ".log") {
			out = append(out, filepath.Join(dir, e.Name()))
		}
	}
	sort.Strings(out)
	return out, nil
}
