package tailscale

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/emaori/ts-funnel-service/internal/config"
	"github.com/emaori/ts-funnel-service/internal/observability"
	"github.com/emaori/ts-funnel-service/internal/updater"
)

type bootstrapTransport func(*http.Request) (*http.Response, error)

func (f bootstrapTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestBootstrapRetainedProfileAndSingleUseKeys(t *testing.T) {
	for _, tt := range []struct {
		name, profile, expected, returned   string
		fresh, running, wantAuth, wantError bool
	}{
		{"legacy renewal", "node-1", "", "node-1", true, false, true, false},
		{"known renewal", "node-1", "node-1", "node-1", false, false, true, false},
		{"fresh enrollment", "", "", "new-node", true, false, true, false},
		{"active node ignores spent key", "node-1", "node-1", "node-1", false, true, false, false},
		{"lost identity", "", "node-1", "new-node", false, false, false, true},
		{"wrong retained profile", "other-node", "node-1", "other-node", false, false, false, true},
		{"renewal changed node ID", "node-1", "node-1", "new-node", false, false, true, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			slot := updater.Slot{ID: "a", Version: "v1.104.1"}
			bin := slot.Bin(root, "tailscale")
			if err := os.MkdirAll(filepath.Dir(bin), 0700); err != nil {
				t.Fatal(err)
			}
			// Test-only CLI double records that authentication occurred, never its key.
			script := "#!/bin/sh\nfor arg do\n case \"$arg\" in --authkey=*) printf authenticated > \"$TS_FUNNEL_TEST_AUTH_MARKER\";; esac\ndone\n"
			if err := os.WriteFile(bin, []byte(script), 0755); err != nil {
				t.Fatal(err)
			}
			marker := filepath.Join(root, "auth-marker")
			t.Setenv("TS_FUNNEL_TEST_AUTH_MARKER", marker)
			var output bytes.Buffer
			r := &Runtime{Config: config.Config{StateRoot: root, Socket: "test.sock", Hostname: "renamed", AuthKey: "test-only-key"}, ExpectedNodeID: tt.expected, slot: slot, Log: observability.NewLogger(t.TempDir(), 4096, 2, &output, "test-only-key")}
			r.api = &API{client: &http.Client{Transport: bootstrapTransport(func(req *http.Request) (*http.Response, error) {
				var data any
				switch req.URL.Path {
				case "/localapi/v0/prefs":
					data = map[string]any{"Config": map[string]string{"NodeID": tt.profile}}
				case "/localapi/v0/status":
					_, err := os.Stat(marker)
					running := tt.running || err == nil
					backend := "NeedsLogin"
					id := tt.profile
					if running {
						backend = "Running"
						id = tt.returned
					}
					data = map[string]any{"BackendState": backend, "Self": map[string]string{"ID": id, "DNSName": "renamed.example.ts.net."}}
				default:
					t.Fatalf("unexpected LocalAPI request %s", req.URL.Path)
				}
				b, err := json.Marshal(data)
				return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(b)), Header: make(http.Header)}, err
			})}}
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			err := r.Bootstrap(ctx, tt.fresh)
			if (err != nil) != tt.wantError {
				t.Fatalf("bootstrap error=%v, wantError=%v", err, tt.wantError)
			}
			_, markerErr := os.Stat(marker)
			if (markerErr == nil) != tt.wantAuth {
				t.Fatalf("authentication happened=%v, want=%v", markerErr == nil, tt.wantAuth)
			}
			if strings.Contains(output.String(), "test-only-key") {
				t.Fatal("authentication key logged")
			}
		})
	}
}
