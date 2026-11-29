package updater

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

const rootLayout = "root"

// ConfigureLogDir keeps independent diagnostics outside state snapshots, even
// when an existing deployment puts its log directory inside the state volume.
func (s *Store) ConfigureLogDir(dir string) {
	s.stateExcludes = map[string]bool{"updater": true}
	rel, err := filepath.Rel(s.Root, dir)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return
	}
	if rel == "." {
		s.stateExcludes["updates.log"] = true
		for i := 1; i <= 100; i++ {
			s.stateExcludes[fmt.Sprintf("updates.log.%d", i)] = true
		}
	} else {
		s.stateExcludes[rel] = true
	}
}
func (s *Store) stateSkips() map[string]bool {
	if s.stateExcludes == nil {
		return map[string]bool{"updater": true}
	}
	return s.stateExcludes
}
func (s *Store) skipStatePath(rel string) bool {
	top := strings.Split(rel, string(filepath.Separator))[0]
	skips := s.stateSkips()
	return skips[top] || skips[rel]
}

// EnsureRootLayout upgrades the unreleased slot-state layout once. Released
// images already use Root for live state and need no state relocation.
func (s *Store) EnsureRootLayout(v State) (State, error) {
	if v.StateLayout == rootLayout {
		return v, nil
	}
	if v.StateLayout != "" {
		return v, errors.New("unsupported live state layout")
	}
	if err := s.restoreTree(v.Active.StateDir(s.Root)); err != nil {
		return v, fmt.Errorf("restore live state layout: %w", err)
	}
	v.StateLayout = rootLayout
	if err := s.Save(v); err != nil {
		return v, err
	}
	return v, nil
}

func (s *Store) scratch(prefix string) (string, error) {
	if err := os.MkdirAll(s.Path("scratch"), 0700); err != nil {
		return "", err
	}
	return os.MkdirTemp(s.Path("scratch"), prefix)
}

type stateSnapshot struct {
	Slot        Slot              `json:"slot"`
	Files       map[string]string `json:"files"`
	Directories []string          `json:"directories"`
}

func snapshotManifest(dir string, slot Slot) (stateSnapshot, error) {
	m := stateSnapshot{Slot: slot, Files: map[string]string{}}
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		if d.IsDir() {
			m.Directories = append(m.Directories, rel)
		} else {
			if !d.Type().IsRegular() {
				return errors.New("invalid file in state snapshot")
			}
			hash, err := fileHash(path)
			if err != nil {
				return err
			}
			m.Files[rel] = hash
		}
		if len(m.Files)+len(m.Directories) > 10000 {
			return errors.New("state snapshot has too many entries")
		}
		return nil
	})
	return m, err
}
func snapshotRecord(root string, slot Slot) string {
	return filepath.Join(filepath.Dir(slot.StateDir(root)), "state-record")
}

// SnapshotState runs only after confirmed daemon exit. Until the complete
// snapshot and marker are durable, no candidate may touch live state.
func (s *Store) SnapshotState(slot Slot) error {
	stage, err := s.scratch("snapshot-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	if err := CopyTree(s.Root, stage, s.stateSkips()); err != nil {
		return err
	}
	manifest, err := snapshotManifest(stage, slot)
	if err != nil {
		return err
	}
	encoded, err := json.Marshal(manifest)
	if err != nil {
		return err
	}
	if len(encoded) > 2<<20 {
		return errors.New("state snapshot manifest exceeds size limit")
	}
	record := snapshotRecord(s.Root, slot)
	if err := os.Remove(record); err != nil && !os.IsNotExist(err) {
		return err
	}
	if err := os.RemoveAll(slot.StateDir(s.Root)); err != nil {
		return err
	}
	if err := os.Rename(stage, slot.StateDir(s.Root)); err != nil {
		return err
	}
	if err := s.SyncSlot(slot); err != nil {
		return err
	}
	return AtomicJSON(record, manifest)
}
func (s *Store) RestoreState(slot Slot) error {
	var recorded stateSnapshot
	if err := ReadJSON(snapshotRecord(s.Root, slot), &recorded); err != nil {
		return fmt.Errorf("rollback snapshot is incomplete: %w", err)
	}
	if recorded.Slot != slot || recorded.Files == nil || len(recorded.Directories) == 0 {
		return errors.New("rollback snapshot does not match outgoing version")
	}
	actual, err := snapshotManifest(slot.StateDir(s.Root), slot)
	if err != nil {
		return err
	}
	if !maps.Equal(actual.Files, recorded.Files) || !slices.Equal(actual.Directories, recorded.Directories) {
		return errors.New("rollback state snapshot is incomplete or changed")
	}
	return s.restoreTree(slot.StateDir(s.Root))
}

// A caller journals state restoration before calling this method. Repeating it
// after a crash is safe: the private snapshot is never modified or removed.
func (s *Store) restoreTree(src string) error {
	info, err := os.Lstat(src)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return errors.New("invalid state snapshot directory")
	}
	stage, err := s.scratch("restore-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	// Verify/read the entire source before modifying live files.
	if err := CopyTree(src, stage, s.stateSkips()); err != nil {
		return err
	}

	// Reconcile auxiliary files and atomically replace regular files. In
	// particular tailscaled.state is never temporarily removed during restoration.
	expected := map[string]bool{}
	if err := filepath.WalkDir(stage, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(stage, path)
		if err != nil {
			return err
		}
		expected[rel] = d.IsDir()
		return nil
	}); err != nil {
		return err
	}
	if err := filepath.WalkDir(s.Root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(s.Root, path)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		if s.skipStatePath(rel) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		wantDir, exists := expected[rel]
		if !exists || wantDir != d.IsDir() || d.Type()&os.ModeSymlink != 0 {
			if err := os.RemoveAll(path); err != nil {
				return err
			}
			if d.IsDir() {
				return filepath.SkipDir
			}
		}
		return nil
	}); err != nil {
		return err
	}
	if err := filepath.WalkDir(stage, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(stage, path)
		if err != nil {
			return err
		}
		dst := filepath.Join(s.Root, rel)
		if d.IsDir() {
			if rel == "." {
				return nil
			}
			if err := os.MkdirAll(dst, 0700); err != nil {
				return err
			}
			return SyncDir(filepath.Dir(dst))
		}
		return replaceFile(path, dst)
	}); err != nil {
		return err
	}
	return SyncDir(s.Root)
}

// replaceFile publishes a fully copied, synced file at the legacy pathname.
func replaceFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.CreateTemp(filepath.Dir(dst), ".restore-")
	if err != nil {
		return err
	}
	temp := out.Name()
	defer os.Remove(temp)
	_, err = io.Copy(out, in)
	if err == nil {
		err = out.Sync()
	}
	closed := out.Close()
	if err != nil {
		return err
	}
	if closed != nil {
		return closed
	}
	if err := os.Rename(temp, dst); err != nil {
		return err
	}
	return SyncDir(filepath.Dir(dst))
}
