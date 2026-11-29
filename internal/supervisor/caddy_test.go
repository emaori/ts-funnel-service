package supervisor

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/emaori/ts-funnel-service/internal/config"
	"github.com/emaori/ts-funnel-service/internal/observability"
)

func TestNativeGeneratedAndReadOnlyCustomCaddyfile(t *testing.T) {
	bin := os.Getenv("TS_FUNNEL_NATIVE_CADDY")
	if bin == "" {
		t.Skip("native image supplies official Caddy")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	path := filepath.Join(t.TempDir(), "Caddyfile")
	c := config.Config{CaddyBin: bin, CaddyConfig: path, ServiceName: "web", ServicePort: "3000", AllowOrigin: true}
	if e := PrepareCaddy(ctx, c); e != nil {
		t.Fatal(e)
	}
	b, e := os.ReadFile(path)
	if e != nil {
		t.Fatal(e)
	}
	for _, want := range []string{"trusted_proxies static 127.0.0.1 ::1", "header_up X-Forwarded-For {client_ip}", "header_down Access-Control-Allow-Origin *"} {
		if !strings.Contains(string(b), want) {
			t.Fatal("lost existing Caddy behavior", want)
		}
	}
	if e := os.Chmod(path, 0400); e != nil {
		t.Fatal(e)
	}
	c.CustomCaddy = true
	if e := PrepareCaddy(ctx, c); e != nil {
		t.Fatal(e)
	}
	after, e := os.ReadFile(path)
	if e != nil || string(after) != string(b) {
		t.Fatal("custom read-only config changed")
	}
}

func TestNativeExistingCaddyListenerKeepsItsPort(t *testing.T) {
	caddy := os.Getenv("TS_FUNNEL_NATIVE_CADDY")
	seed := os.Getenv("TS_FUNNEL_NATIVE_BIN")
	if caddy == "" || seed == "" {
		t.Skip("native image supplies official binaries")
	}
	cfg, err := config.LoadEnv(func(k string) (string, bool) {
		switch k {
		case "TAILSCALE_HOSTNAME":
			return "offline-test", true
		case "USE_CUSTOM_CADDYFILE":
			return "true", true
		}
		return "", false
	})
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	cfg.CaddyBin = caddy
	cfg.SeedBin = seed
	cfg.CaddyConfig = filepath.Join(dir, "Caddyfile")
	cfg.StateRoot = filepath.Join(dir, "state")
	cfg.Socket = filepath.Join(dir, "api.sock")
	cfg.LogDir = filepath.Join(dir, "logs")
	text := "{\n auto_https off\n admin off\n}\n:8080 {\n respond ready\n}\n:9090 {\n respond application-owned\n}\n"
	if err := os.WriteFile(cfg.CaddyConfig, []byte(text), 0400); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	err = Run(ctx, cfg, observability.Build{Service: "native-test"})
	// Reaching enrollment proves Caddy acquired its existing 9090 listener;
	// telemetry must report its bind failure without preventing application startup.
	if err == nil || !strings.Contains(err.Error(), "TAILSCALE_AUTHKEY is required") {
		t.Fatalf("application listener was blocked by telemetry: %v", err)
	}
}
