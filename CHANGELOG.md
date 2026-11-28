# Changelog

## Unreleased

- Enable in-container stable Tailscale updates by default; opt out with `TAILSCALE_AUTO_UPDATE_ENABLED=false` at creation.
- Add official signature verification, isolated preflight, alternating binary slots and state snapshots, bounded rollback and crash recovery. Brief Funnel interruptions and dropped existing connections are possible.
- Add OpenMetrics, human-readable rotating logs, configurable log mounts, local quarantine retry and one reusable multi-service Grafana dashboard.
- Keep live state at existing paths for image upgrade/downgrade compatibility; A/B slots hold binaries and outgoing rollback snapshots. Committed versions take precedence over image seeds. Preserve legacy empty settings, hostname changes and retained-profile reauthentication.
- Replace shell lifecycle management with Go while retaining userspace networking and generated/custom Caddy support.
- Caddy/Alpine updates and dependency-triggered image publishing remain deferred. See [rollout validation limits](docs/testing.md).
