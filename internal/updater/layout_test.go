package updater

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func writeState(t *testing.T, root, name, data string) {
	t.Helper()
	path := filepath.Join(root, name)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
}
func assertState(t *testing.T, root, name, want string) {
	t.Helper()
	got, err := os.ReadFile(filepath.Join(root, name))
	if err != nil || string(got) != want {
		t.Fatalf("%s: got %q, want %q, error %v", name, got, want, err)
	}
}
func TestLiveStateStaysCompatibleAcrossImageRoundTrips(t *testing.T) {
	store, e, d := fixture(t)
	writeState(t, store.Root, "certs/site.key", "existing certificate")
	writeState(t, store.Root, "tka/key", "tailnet lock")
	for _, version := range []string{"v1.102.0", "v1.104.0"} {
		d.release.Version = version
		if err := e.Check(context.Background()); err != nil {
			t.Fatal(err)
		}
		// A released entrypoint sees the current state at its original path.
		assertState(t, store.Root, "tailscaled.state", "original identity")
		assertState(t, store.Root, "certs/site.key", "existing certificate")
	}
	// Simulate an older image writing updated credentials/preferences, then
	// start this image again. No migration may restore an old slot snapshot.
	writeState(t, store.Root, "tailscaled.state", "state updated by older image")
	loaded, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	loaded, err = store.EnsureRootLayout(loaded)
	if err != nil {
		t.Fatal(err)
	}
	assertState(t, store.Root, "tailscaled.state", "state updated by older image")
	reloaded := NewEngine(store, loaded, d, e.log, e.opts)
	if err := reloaded.RecoverBeforeStart(); err != nil {
		t.Fatal(err)
	}
	if err := reloaded.RestoreBeforeStart(); err != nil {
		t.Fatal(err)
	}
	d.release.Version = "v1.106.0"
	if err := reloaded.Check(context.Background()); err != nil {
		t.Fatal(err)
	}
	assertState(t, store.Root, "tailscaled.state", "state updated by older image")
	assertState(t, store.Root, "tka/key", "tailnet lock")
}
func TestUnreleasedSlotLayoutMovesBackToLegacyPathsOnce(t *testing.T) {
	store, e, _ := fixture(t)
	s := e.Snapshot().State
	s.StateLayout = ""
	writeState(t, s.Active.StateDir(store.Root), "tailscaled.state", "accepted slot identity")
	writeState(t, s.Active.StateDir(store.Root), "certs/cert.key", "accepted certificate")
	writeState(t, store.Root, "tailscaled.state", "stale flat state")
	writeState(t, store.Root, "obsolete-candidate", "obsolete")
	if err := store.Save(s); err != nil {
		t.Fatal(err)
	}
	next, err := store.EnsureRootLayout(s)
	if err != nil {
		t.Fatal(err)
	}
	assertState(t, store.Root, "tailscaled.state", "accepted slot identity")
	assertState(t, store.Root, "certs/cert.key", "accepted certificate")
	if _, err := os.Stat(filepath.Join(store.Root, "obsolete-candidate")); !os.IsNotExist(err) {
		t.Fatal("stale candidate data survived")
	}
	if next.StateLayout != rootLayout {
		t.Fatal("layout transition not persisted")
	}
	// A subsequent start never overwrites newer live state.
	writeState(t, store.Root, "tailscaled.state", "new live credentials")
	if _, err := store.EnsureRootLayout(next); err != nil {
		t.Fatal(err)
	}
	assertState(t, store.Root, "tailscaled.state", "new live credentials")
}
func TestInterruptedCandidateRestoresRootBeforeStarting(t *testing.T) {
	for _, phase := range []string{"switching", "validating", "rolling_back"} {
		t.Run(phase, func(t *testing.T) {
			store, e, d := fixture(t)
			s := e.Snapshot().State
			writeState(t, store.Root, "certs/site.key", "old certificate")
			if err := store.SnapshotState(s.Active); err != nil {
				t.Fatal(err)
			}
			a := Attempt{ID: "20261128T120000.000000000", From: s.Active, To: Slot{ID: "b", Version: "v1.102.0"}, Started: time.Now().Add(-time.Minute), Phase: phase, StateMayHaveChanged: true}
			if err := store.SaveAttempt(a); err != nil {
				t.Fatal(err)
			}
			writeState(t, store.Root, "tailscaled.state", "candidate changed state")
			writeState(t, store.Root, "candidate-only", "new format")
			restored := NewEngine(store, s, d, e.log, e.opts)
			if err := restored.RecoverBeforeStart(); err != nil {
				t.Fatal(err)
			}
			if err := restored.RestoreBeforeStart(); err != nil {
				t.Fatal(err)
			}
			assertState(t, store.Root, "tailscaled.state", "original identity")
			assertState(t, store.Root, "certs/site.key", "old certificate")
			if _, err := os.Stat(filepath.Join(store.Root, "candidate-only")); !os.IsNotExist(err) {
				t.Fatal("candidate file survived rollback")
			}
			// Simulate a kill before the restoration-complete marker is published.
			if err := store.SaveAttempt(a); err != nil {
				t.Fatal(err)
			}
			writeState(t, store.Root, "tailscaled.state", "partial restoration")
			loaded, err := store.Load()
			if err != nil {
				t.Fatal(err)
			}
			again := NewEngine(store, loaded, d, e.log, e.opts)
			if err := again.RecoverBeforeStart(); err != nil {
				t.Fatal(err)
			}
			if err := again.RestoreBeforeStart(); err != nil {
				t.Fatal(err)
			}
			assertState(t, store.Root, "tailscaled.state", "original identity")
			if err := again.CompleteRecovery(context.Background()); err != nil {
				t.Fatal(err)
			}
			if again.Snapshot().State.Attempts["interrupted"] != 1 {
				t.Fatal("recovery counted twice")
			}
		})
	}
}
func TestFailedRollbackRetainsRecoverableSnapshot(t *testing.T) {
	store, e, d := fixture(t)
	d.failVersion = d.release.Version
	outgoing := e.Snapshot().State.Active
	e.driver = &damagedSnapshotDriver{fakeDriver: d, outgoing: outgoing}
	if err := e.Check(context.Background()); err != nil {
		t.Fatal(err)
	}
	s := e.Snapshot().State
	if s.LastResult != "rollback_failed" {
		t.Fatal(s.LastResult)
	}
	if _, err := os.Stat(store.Path("transaction-record")); err != nil {
		t.Fatal("failed rollback discarded recovery journal", err)
	}
	d.failVersion = ""
	writeState(t, outgoing.StateDir(store.Root), "tailscaled.state", "original identity")
	recovered := NewEngine(store, s, d, e.log, e.opts)
	if err := recovered.RecoverBeforeStart(); err != nil {
		t.Fatal(err)
	}
	if err := recovered.RestoreBeforeStart(); err != nil {
		t.Fatal(err)
	}
	assertState(t, store.Root, "tailscaled.state", "original identity")
	if _, err := os.Stat(filepath.Join(store.Root, "candidate-migration")); !os.IsNotExist(err) {
		t.Fatal("failed candidate data survived")
	}
	s = recovered.Snapshot().State
	if s.Attempts["rollback_failed"] != 1 || !s.Halted || s.LastAttempt.StateMayHaveChanged {
		t.Fatal("failed result/recovery not retained", s)
	}
	// Once restoration succeeds, later legitimate root writes must survive restart.
	writeState(t, store.Root, "tailscaled.state", "reauthenticated state")
	next := NewEngine(store, s, d, e.log, e.opts)
	if err := next.RecoverBeforeStart(); err != nil {
		t.Fatal(err)
	}
	if err := next.RestoreBeforeStart(); err != nil {
		t.Fatal(err)
	}
	assertState(t, store.Root, "tailscaled.state", "reauthenticated state")
}
func TestHostnameChangesKeepTheSameNodeIdentity(t *testing.T) {
	store, e, d := fixture(t)
	renamed := Identity{NodeID: d.identity.NodeID, DNSName: "renamed.example.ts.net"}
	if err := e.SetIdentity(renamed); err != nil {
		t.Fatal("valid rename rejected", err)
	}
	loaded, err := store.Load()
	if err != nil || loaded.Identity != renamed {
		t.Fatal(loaded.Identity, err)
	}
	d.identity = renamed
	if err := e.Check(context.Background()); err != nil {
		t.Fatal(err)
	}
	if e.Snapshot().State.LastResult != "success" {
		t.Fatal("renamed node could not update")
	}
	if err := e.SetIdentity(Identity{NodeID: "different", DNSName: renamed.DNSName}); err == nil {
		t.Fatal("node replacement accepted")
	}
}

func TestRollbackDoesNotRewindLogsInsideStateVolume(t *testing.T) {
	for _, rel := range []string{"logs", "custom/logs", "."} {
		t.Run(rel, func(t *testing.T) {
			store, e, _ := fixture(t)
			dir := filepath.Join(store.Root, rel)
			store.ConfigureLogDir(dir)
			writeState(t, dir, "updates.log", "before attempt")
			if err := store.SnapshotState(e.Snapshot().State.Active); err != nil {
				t.Fatal(err)
			}
			writeState(t, dir, "updates.log", "candidate failed, restoring service")
			writeState(t, dir, "updates.log.1", "rotated during attempt")
			writeState(t, store.Root, "tailscaled.state", "candidate state")
			writeState(t, store.Root, "z-candidate-extra", "must be removed")
			if err := store.RestoreState(e.Snapshot().State.Active); err != nil {
				t.Fatal(err)
			}
			assertState(t, store.Root, "tailscaled.state", "original identity")
			if _, err := os.Stat(filepath.Join(store.Root, "z-candidate-extra")); !os.IsNotExist(err) {
				t.Fatal("extra state survived rollback")
			}
			assertState(t, dir, "updates.log", "candidate failed, restoring service")
			assertState(t, dir, "updates.log.1", "rotated during attempt")
		})
	}
}

func TestCorruptSnapshotNeverReplacesLiveCredentials(t *testing.T) {
	store, e, _ := fixture(t)
	slot := e.Snapshot().State.Active
	if err := store.SnapshotState(slot); err != nil {
		t.Fatal(err)
	}
	writeState(t, store.Root, "tailscaled.state", "current live credentials")
	if err := os.Remove(filepath.Join(slot.StateDir(store.Root), "tailscaled.state")); err != nil {
		t.Fatal(err)
	}
	if err := store.RestoreState(slot); err == nil {
		t.Fatal("incomplete state snapshot accepted")
	}
	assertState(t, store.Root, "tailscaled.state", "current live credentials")
}

type damagedSnapshotDriver struct {
	*fakeDriver
	outgoing Slot
}

func (d *damagedSnapshotDriver) Validate(ctx context.Context, slot Slot, base Baseline) error {
	if slot.Version == d.release.Version {
		if err := os.Remove(filepath.Join(d.outgoing.StateDir(d.root), "tailscaled.state")); err != nil {
			return err
		}
	}
	return d.fakeDriver.Validate(ctx, slot, base)
}

type renewedCredentialDriver struct{ *fakeDriver }

func (d *renewedCredentialDriver) Start(ctx context.Context, slot Slot) error {
	if err := d.fakeDriver.Start(ctx, slot); err != nil {
		return err
	}
	if slot.Version != d.release.Version {
		return os.WriteFile(filepath.Join(d.root, "tailscaled.state"), []byte("renewed credentials"), 0600)
	}
	return nil
}
func TestFailedPublicRecoveryDoesNotUndoRenewedCredentials(t *testing.T) {
	store, e, d := fixture(t)
	d.failAll = true
	e.driver = &renewedCredentialDriver{fakeDriver: d}
	if err := e.Check(context.Background()); err != nil {
		t.Fatal(err)
	}
	state := e.Snapshot().State
	if state.LastResult != "rollback_failed" || state.LastAttempt.StateMayHaveChanged {
		t.Fatal("restored committed state still marked dirty")
	}
	next := NewEngine(store, state, d, e.log, e.opts)
	if err := next.RecoverBeforeStart(); err != nil {
		t.Fatal(err)
	}
	if err := next.RestoreBeforeStart(); err != nil {
		t.Fatal(err)
	}
	assertState(t, store.Root, "tailscaled.state", "renewed credentials")
}
