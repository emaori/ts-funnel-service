package tailscale

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"tailscale.com/types/key"

	"github.com/emaori/ts-funnel-service/internal/config"
	"github.com/emaori/ts-funnel-service/internal/observability"
	"github.com/emaori/ts-funnel-service/internal/process"
	"github.com/emaori/ts-funnel-service/internal/updater"
)

func TestNativeRootlessPreflightAndNativeUpdaterDisabled(t *testing.T) {
	bin := os.Getenv("TS_FUNNEL_NATIVE_BIN")
	if bin == "" {
		t.Skip("run tests/Dockerfile.native with the official binaries")
	}
	if os.Geteuid() == 0 {
		t.Fatal("native test must exercise an unprivileged UID")
	}
	dir, e := os.MkdirTemp("", "tsf-native-")
	if e != nil {
		t.Fatal(e)
	}
	defer os.RemoveAll(dir)
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	version, e := BinaryVersion(ctx, bin)
	if e != nil {
		t.Fatal(e)
	}
	root := filepath.Join(dir, "state")
	store, e := updater.OpenStore(root)
	if e != nil {
		t.Fatal(e)
	}
	defer store.Close()
	state, e := store.Seed(bin, version)
	if e != nil {
		t.Fatal(e)
	}
	var output bytes.Buffer
	log := observability.NewLogger(filepath.Join(dir, "logs"), 1<<20, 2, &output)
	socket := filepath.Join(dir, "api.sock")
	cfg := config.Config{StateRoot: root, Socket: socket, StopTimeout: 3 * time.Second}
	r := &Runtime{Config: cfg, Log: log}
	if e := r.Preflight(ctx, bin, version); e != nil {
		t.Fatal(e)
	}
	if e := r.Start(ctx, state.Active); e != nil {
		t.Fatal(e)
	}
	defer r.Shutdown()
	api := NewAPI(socket)
	defer api.Close()
	var prefs struct{ AutoUpdate struct{ Apply *bool } }
	if e := api.get(ctx, "prefs", &prefs); e != nil {
		t.Fatal(e)
	}
	if prefs.AutoUpdate.Apply == nil || *prefs.AutoUpdate.Apply {
		t.Fatal("native updater is not explicitly disabled")
	}
	st, e := api.Status(ctx)
	if e != nil {
		t.Fatal(e)
	}
	if st.BackendState != "NeedsLogin" || st.Self == nil || st.Self.ID != "" {
		t.Fatal("test unexpectedly enrolled an identity")
	}
	if e := r.Bootstrap(ctx, false); e == nil || !strings.Contains(e.Error(), "refusing automatic new-node enrollment") {
		t.Fatal("persisted node requiring login was silently re-enrolled", e)
	}
	if e := r.Stop(ctx); e != nil {
		t.Fatal(e)
	}
	if r.Running() {
		t.Fatal("daemon stop was not confirmed")
	}
	t.Logf("UID %d: isolated preflight and real daemon %s verified without node registration", os.Geteuid(), version)
}

func TestNativeLegacyStateRoundTrip(t *testing.T) {
	bin := os.Getenv("TS_FUNNEL_NATIVE_BIN")
	if bin == "" {
		t.Skip("native image supplies official binaries")
	}
	if os.Geteuid() == 0 {
		t.Fatal("test must run unprivileged")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	dir, err := os.MkdirTemp("", "tsf-roundtrip-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	root := filepath.Join(dir, "state")
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	// A logged-out, persisted test profile exercises actual on-disk preferences
	// without enrolling or contacting a real coordination server.
	encode := func(v any) []byte {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	privateKey, err := key.NewNode().MarshalText()
	if err != nil {
		t.Fatal(err)
	}
	user := map[string]any{"ID": 1, "LoginName": "offline-test@example.invalid"}
	profile := map[string]any{"ID": "native", "Key": "profile-native", "Name": "offline-test", "NodeID": "native-test-node", "UserProfile": user}
	prefs := map[string]any{"Hostname": "before-upgrade", "ControlURL": "http://127.0.0.1:1", "WantRunning": false, "LoggedOut": true,
		"Config": map[string]any{"NodeID": "native-test-node", "PrivateNodeKey": string(privateKey), "UserProfile": user}}
	disk := map[string][]byte{"_profiles": encode(map[string]any{"native": profile}), "_current-profile": []byte("profile-native"), "profile-native": encode(prefs)}
	if err := os.WriteFile(filepath.Join(root, "tailscaled.state"), encode(disk), 0600); err != nil {
		t.Fatal(err)
	}
	socket := filepath.Join(dir, "api.sock")
	var output bytes.Buffer
	log := observability.NewLogger(filepath.Join(dir, "logs"), 1<<20, 2, &output)
	legacy := func() *process.Child {
		t.Helper()
		child, err := process.Start(filepath.Join(bin, "tailscaled"), []string{"--state=" + filepath.Join(root, "tailscaled.state"), "--socket=" + socket, "--tun=userspace-networking", "--port=0"}, &observability.ChildWriter{Logger: log, Source: "legacy-test"})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { child.Shutdown(3 * time.Second) })
		api := NewAPI(socket)
		defer api.Close()
		if err := waitFor(ctx, 100*time.Millisecond, func() error { _, err := api.Status(ctx); return err }); err != nil {
			t.Fatal(err)
		}
		return child
	}
	cli := func(hostname string) {
		t.Helper()
		if _, err := process.Command(ctx, filepath.Join(bin, "tailscale"), []string{"--socket=" + socket, "set", "--hostname=" + hostname, "--auto-update=false"}); err != nil {
			t.Fatal(err)
		}
	}
	check := func(want string) {
		t.Helper()
		api := NewAPI(socket)
		defer api.Close()
		var prefs struct{ Hostname string }
		if nodeID, err := api.PersistedNodeID(ctx); err != nil || nodeID != "native-test-node" {
			t.Fatalf("retained node profile not readable: %s, %v", nodeID, err)
		}
		if err := api.get(ctx, "prefs", &prefs); err != nil || prefs.Hostname != want {
			t.Fatalf("hostname=%s, want=%s, error=%v", prefs.Hostname, want, err)
		}
	}
	old := legacy()
	cli("before-upgrade")
	check("before-upgrade")
	if err := old.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	version, err := BinaryVersion(ctx, bin)
	if err != nil {
		t.Fatal(err)
	}
	store, err := updater.OpenStore(root)
	if err != nil {
		t.Fatal(err)
	}
	state, err := store.Seed(bin, version)
	if err != nil {
		t.Fatal(err)
	}
	var r Runtime
	r.Config = config.Config{StateRoot: root, Socket: socket, StopTimeout: 3 * time.Second}
	r.Log = log
	if err := r.Start(ctx, state.Active); err != nil {
		t.Fatal(err)
	}
	defer r.Shutdown()
	check("before-upgrade")
	cli("after-upgrade")
	if err := r.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	store.Close()
	// Restart the released daemon using its original state pathname.
	old = legacy()
	check("after-upgrade")
	cli("after-old-image")
	if err := old.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	store, err = updater.OpenStore(root)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	state, err = store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if _, err = store.EnsureRootLayout(state); err != nil {
		t.Fatal(err)
	}
	if err := r.Start(ctx, state.Active); err != nil {
		t.Fatal(err)
	}
	check("after-old-image")
	if err := r.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "tailscaled.state")); err != nil {
		t.Fatal("legacy state pathname missing", err)
	}
	t.Log("UID 1000: released daemon -> supervisor -> released daemon -> supervisor preserved live preferences")
}
