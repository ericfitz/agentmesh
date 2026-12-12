package storetest

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"
)

// WithCopyLock runs fn while holding .local/test-db.json.lock under localDir
// (shared with the provisioning script, scripts/dev-db.sh, adbsetup and
// dbreset), waiting up to about 10 seconds for it.
func WithCopyLock(localDir string, fn func() error) error {
	lock := filepath.Join(localDir, "test-db.json.lock")
	deadline := time.Now().Add(10 * time.Second)
	for {
		err := os.Mkdir(lock, 0o700)
		if err == nil {
			break
		}
		if !errors.Is(err, fs.ErrExist) {
			// Only an existing lock directory is contention.
			return fmt.Errorf("could not create the lock: %w", err) // the *PathError names the path
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("another run holds the lock %s (if none is running, remove that directory)", lock)
		}
		time.Sleep(200 * time.Millisecond)
	}
	defer func() { _ = os.Remove(lock) }()
	return fn()
}

// MergeCopy edits the copy's oracle object under the copy's lock, keeping
// every other key, and publishes it through an exclusive temporary file in
// localDir. A symlinked file or directory is refused.
func MergeCopy(localDir string, edit func(o map[string]any)) error {
	return WithCopyLock(localDir, func() error {
		top, oraw, err := ReadCopy(localDir)
		if err != nil {
			return err
		}
		o := map[string]any{}
		for k, v := range oraw {
			var x any
			if err := json.Unmarshal(v, &x); err != nil {
				return err
			}
			o[k] = x
		}
		edit(o)
		raw, err := json.Marshal(o)
		if err != nil {
			return err
		}
		top["oracle"] = raw
		out, err := json.MarshalIndent(top, "", "  ")
		if err != nil {
			return err
		}
		f, err := os.CreateTemp(localDir, ".test-db.json.")
		if err != nil {
			return fmt.Errorf("could not create a temporary file in %s", localDir)
		}
		tmp := f.Name()
		_, err = f.Write(append(out, '\n'))
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err == nil {
			err = os.Rename(tmp, filepath.Join(localDir, "test-db.json"))
		}
		if err != nil {
			_ = os.Remove(tmp)
			return err
		}
		return nil
	})
}

// ListedNames builds the RunNames of an acceptance record's list (the names
// whose CREATE returned nil); ok is false when a name is not a run name of
// id with the suffix o, u or g.
func ListedNames(id string, listed []string) (RunNames, bool) {
	n := RunNames{RunID: id}
	for _, name := range listed {
		// Exact spelling: the record lists the names as created (lower case);
		// nothing is case-folded.
		got, suffix, _, ok := ParseRunName(name)
		if !ok || got != id {
			return RunNames{}, false
		}
		switch suffix {
		case "o":
			n.Owner.Name = name
		case "u":
			n.Runtime.Name = name
		case "g":
			n.Role = name
		default:
			return RunNames{}, false
		}
	}
	return n, true
}
