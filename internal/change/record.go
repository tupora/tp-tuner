// SPDX-License-Identifier: FSL-1.1-ALv2

package change

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"time"

	"github.com/tupora/tp-tuner/internal/engine"
	"github.com/tupora/tp-tuner/internal/knobs"
)

// EnvDir overrides the directory of the rollback files.
const EnvDir = "TP_TUNER_CHANGES"

const (
	recordFormat = 1
	maxRecord    = 1 << 20
)

// Status says how far the change of one setting got.
type Status string

// The statuses a change goes through. Started is written before the server is
// touched.
const (
	StatusPlanned  Status = "planned"
	StatusStarted  Status = "started"
	StatusApplied  Status = "applied"
	StatusRestored Status = "restored"
)

// Entry is the change of one setting.
type Entry struct {
	Knob              string  `json:"knob"`
	PreviousLive      string  `json:"previous_live"`
	PreviousPersisted *string `json:"previous_persisted"`
	New               string  `json:"new"`
	Status            Status  `json:"status"`
	// RestoreBegun is saved before a rollback sends the first statement that
	// restores the buffer pool, after which it can be found anywhere between
	// the two sizes with the earlier persisted value back in place.
	RestoreBegun bool `json:"restore_begun,omitempty"`
}

// Server is the engine.Identity of the changed server.
type Server struct {
	ID       string `json:"id"`
	Endpoint string `json:"endpoint"`
	Role     string `json:"role"`
	Instance string `json:"instance"`
}

// Record is what a rollback needs. It holds no user name, password or
// connection settings.
type Record struct {
	Format        int       `json:"format"`
	ID            string    `json:"id"`
	Target        string    `json:"target"`
	Engine        string    `json:"engine"`
	ServerVersion string    `json:"server_version"`
	Created       time.Time `json:"created"`
	Server        Server    `json:"server"`
	Changes       []Entry   `json:"changes"`
	// KeepOpen makes Rollback leave the file as it is: the server process is
	// not the one that was changed.
	KeepOpen bool `json:"-"`
}

var changeID = regexp.MustCompile(`^[0-9]{8}T[0-9]{6}Z-[0-9a-f]{12}$`)

// CheckID rejects a change ID that tp-tuner did not make, before it becomes
// part of a path.
func CheckID(id string) error {
	if !changeID.MatchString(id) {
		return fmt.Errorf("%q is not a change ID, such as 20260102T150405Z-0a1b2c3d4e5f", id)
	}
	return nil
}

// NewID returns an ID for a change made at now.
func NewID(now time.Time) (string, error) {
	b := make([]byte, 6)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return now.UTC().Format("20060102T150405Z") + "-" + hex.EncodeToString(b), nil
}

// DefaultDir returns $TP_TUNER_CHANGES, or changes under
// $XDG_DATA_HOME/tp-tuner or ~/.local/share/tp-tuner.
func DefaultDir() (string, error) {
	if p := os.Getenv(EnvDir); p != "" {
		return filepath.Abs(p)
	}
	data := os.Getenv("XDG_DATA_HOME")
	if data == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("locate the rollback files: %w", err)
		}
		data = filepath.Join(home, ".local", "share")
	}
	return filepath.Abs(filepath.Join(data, "tp-tuner", "changes"))
}

// checkDir is replaced by a test to stand for a system whose file modes say
// nothing about who may write.
var checkDir = checkOwnerOnlyWrite

// currentUser is the effective user, who must own the rollback files. Replaced
// in tests.
var currentUser = os.Geteuid

// ensureDir creates dir for its owner alone. A directory that others may write
// to could hold planted rollback files.
func ensureDir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if err := checkDir(dir); err != nil {
		return err
	}
	return syncDir(filepath.Dir(dir))
}

// writeSynced writes content to the open file f, syncs and closes it.
func writeSynced(f *os.File, content []byte) error {
	_, err := f.Write(content)
	if err == nil {
		err = f.Sync()
	}
	return errors.Join(err, f.Close())
}

// createFile writes a new file for its owner alone, and fails if it exists.
func createFile(dir, name string, content []byte) (string, error) {
	if err := ensureDir(dir); err != nil {
		return "", err
	}
	path := filepath.Join(dir, name)
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", err
	}
	if err := writeSynced(f, content); err != nil {
		_ = os.Remove(path)
		return "", err
	}
	return path, syncDir(dir)
}

func (r *Record) encode() ([]byte, error) {
	b, err := json.MarshalIndent(r, "", "  ")
	return append(b, '\n'), err
}

// create writes a new rollback file and returns its path.
func (r *Record) create(dir string) (string, error) {
	b, err := r.encode()
	if err != nil {
		return "", err
	}
	return createFile(dir, r.ID+".json", b)
}

// save replaces the rollback file.
func (r *Record) save(dir string) error {
	b, err := r.encode()
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, r.ID+".*.tmp")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(f.Name()) }()
	if err := writeSynced(f, b); err != nil {
		return err
	}
	if err := os.Rename(f.Name(), filepath.Join(dir, r.ID+".json")); err != nil {
		return err
	}
	return syncDir(dir)
}

// Load reads and validates the rollback file of a change. Nothing in it can
// make tp-tuner run other statements than setting knobs of its catalog.
func Load(dir, id string) (*Record, error) {
	if err := CheckID(id); err != nil {
		return nil, err
	}
	path := filepath.Join(dir, id+".json")
	f, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("no change %s: there is no %s (set %s if the file is elsewhere)", id, path, EnvDir)
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	if err := errors.Join(checkOwnerOnlyWrite(dir), checkOwnerOnlyWrite(path)); err != nil {
		return nil, fmt.Errorf("not trusting the rollback file: %w", err)
	}
	b, err := io.ReadAll(io.LimitReader(f, maxRecord+1))
	if err != nil {
		return nil, err
	}
	if len(b) > maxRecord {
		return nil, fmt.Errorf("%s is too large to be a rollback file", path)
	}
	var r Record
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&r); err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	if err := r.validate(id); err != nil {
		return nil, fmt.Errorf("%s is not a valid rollback file: %w", path, err)
	}
	return &r, nil
}

func (r *Record) validate(id string) error {
	if r.Format != recordFormat {
		return fmt.Errorf("format %d is not supported", r.Format)
	}
	if r.ID != id {
		return errors.New("it records another change")
	}
	if r.Engine != "mysql" && r.Engine != "postgres" {
		return fmt.Errorf("unknown engine %q", r.Engine)
	}
	if r.Server.ID == "" || r.Target == "" {
		return errors.New("it does not name the target and the server")
	}
	catalog, err := knobs.Load(r.Engine)
	if err != nil {
		return err
	}
	seen := map[string]bool{}
	for _, c := range r.Changes {
		if err := engine.CheckName(c.Knob); err != nil {
			return err
		}
		if _, ok := catalog.Get(c.Knob, ""); !ok || seen[c.Knob] || c.Knob == redoCapacity {
			return fmt.Errorf("setting %q is not one tp-tuner changes, or appears twice", c.Knob)
		}
		seen[c.Knob] = true
		values := []string{c.PreviousLive, c.New}
		if c.PreviousPersisted != nil {
			values = append(values, *c.PreviousPersisted)
		}
		for _, v := range values {
			if err := engine.CheckValue(r.Engine, v); err != nil {
				return err
			}
		}
		if !slices.Contains([]Status{StatusPlanned, StatusStarted, StatusApplied, StatusRestored}, c.Status) {
			return fmt.Errorf("unknown status %q", c.Status)
		}
	}
	return nil
}
