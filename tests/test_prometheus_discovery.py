"""Exercise discovery against synthetic Docker inventory; no live changes."""
import json
import os
from pathlib import Path
import subprocess
import tempfile
import unittest

SCRIPT = Path(__file__).resolve().parents[1] / "tools/discover-prometheus-targets.sh"


def container(name="ts-funnel-example", ip="192.0.2.10"):
    return {
        "Id": "abc123",
        "Name": "/" + name,
        "Config": {
            "Image": "ghcr.io/emaori/ts-funnel-service:latest",
            "Labels": {},
            "Env": [],
        },
        "State": {"Running": True},
        "NetworkSettings": {"Networks": {"monitoring-net": {"IPAddress": ip}}},
    }


class DiscoveryTest(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.root = Path(self.tmp.name)
        self.fixture = self.root / "inventory.json"
        self.output = self.root / "targets" / "ts-funnel.json"
        fake = self.root / "docker"
        fake.write_text("""#!/bin/sh
if [ "$1" = ps ]; then
    if [ "${EMPTY_DOCKER:-}" = 1 ]; then exit 0; fi
    printf 'abc123\\n'
elif [ "$1" = inspect ]; then
    if [ "${FAIL_DOCKER:-}" = 1 ]; then exit 1; fi
    cat "$DOCKER_FIXTURE"
else
    exit 2
fi
""")
        fake.chmod(0o755)
        self.env = dict(os.environ, PATH=str(self.root) + ":" + os.environ["PATH"],
                        DOCKER_FIXTURE=str(self.fixture),
                        TS_FUNNEL_TARGET_FILE=str(self.output),
                        TS_FUNNEL_DISCOVERY_NETWORK="monitoring-net",
                        TS_FUNNEL_DISCOVERY_HOST="test-host",
                        TS_FUNNEL_DISCOVERY_ENVIRONMENT="test")

    def run_discovery(self, inventory, **extra):
        self.fixture.write_text(json.dumps(inventory))
        return subprocess.run(["bash", str(SCRIPT)], env=dict(self.env, **extra),
                              capture_output=True, text=True, timeout=5)

    def targets(self):
        return json.loads(self.output.read_text())

    def test_new_container_and_ip_change_preserve_identity(self):
        first = container()
        self.assertEqual(self.run_discovery([first]).returncode, 0)
        labels = self.targets()[0]["labels"]
        first["NetworkSettings"]["Networks"]["monitoring-net"]["IPAddress"] = "192.0.2.20"
        self.assertEqual(self.run_discovery([first, container("ts-funnel-extra")]).returncode, 0)
        self.assertEqual(len(self.targets()), 2)
        self.assertEqual(self.targets()[0]["labels"], labels)
        self.assertEqual(self.targets()[0]["targets"], ["192.0.2.20:9090"])
        self.assertEqual(self.targets()[1]["labels"]["service_name"], "extra")

    def test_image_metadata_and_explicit_opt_in_or_out(self):
        metadata = container("custom")
        metadata["Config"].update(Image="sha256:123", Labels={
            "org.opencontainers.image.source": "https://github.com/emaori/ts-funnel-service"})
        opted_in = container("replica")
        opted_in["Config"].update(Image="local/build", Labels={
            "io.ts-funnel-service.monitoring.enabled": "true",
            "io.ts-funnel-service.monitoring.service": "shared-service"})
        opted_out = container("excluded")
        opted_out["Config"]["Labels"]["io.ts-funnel-service.monitoring.enabled"] = "false"
        unrelated = container("database")
        unrelated["Config"].update(Image="postgres:18", Labels=None)
        self.assertEqual(self.run_discovery([metadata, opted_in, opted_out, unrelated]).returncode, 0)
        self.assertEqual([x["labels"]["instance"] for x in self.targets()], ["custom", "replica"])
        self.assertEqual(self.targets()[1]["labels"]["service_name"], "shared-service")

    def test_preferred_network_and_custom_metrics_port(self):
        item = container()
        item["Config"]["Env"] = ["METRICS_LISTEN_ADDRESS=[::]:9092", "SECRET=not-exposed"]
        item["NetworkSettings"]["Networks"]["aaa-other"] = {"IPAddress": "198.51.100.10"}
        self.assertEqual(self.run_discovery([item]).returncode, 0)
        self.assertEqual(self.targets()[0]["targets"], ["192.0.2.10:9092"])
        self.assertNotIn("SECRET", self.output.read_text())
        self.assertEqual(self.output.stat().st_mode & 0o777, 0o644)

    def test_network_selection_without_a_preferred_network(self):
        item = container()
        item["NetworkSettings"]["Networks"]["aaa-other"] = {"IPAddress": "198.51.100.10"}
        self.assertEqual(self.run_discovery([item], TS_FUNNEL_DISCOVERY_NETWORK="").returncode, 0)
        self.assertEqual(self.targets()[0]["targets"], ["198.51.100.10:9090"])

    def test_stopped_container_is_down_without_reusing_old_ip(self):
        item = container()
        item["State"]["Running"] = False
        self.assertEqual(self.run_discovery([item]).returncode, 0)
        self.assertEqual(self.targets()[0]["targets"], ["127.0.0.1:0"])
        self.assertEqual(self.targets()[0]["labels"]["instance"], "ts-funnel-example")

    def test_docker_or_invalid_port_failure_preserves_last_good_targets(self):
        item = container()
        self.assertEqual(self.run_discovery([item]).returncode, 0)
        before = self.output.read_bytes()
        self.assertNotEqual(self.run_discovery([item], FAIL_DOCKER="1").returncode, 0)
        self.assertEqual(self.output.read_bytes(), before)
        item["Config"]["Env"] = ["METRICS_LISTEN_ADDRESS=0.0.0.0:99999"]
        self.assertNotEqual(self.run_discovery([item]).returncode, 0)
        self.assertEqual(self.output.read_bytes(), before)
        item["Config"]["Env"] = ["METRICS_LISTEN_ADDRESS=invalid"]
        self.assertNotEqual(self.run_discovery([item]).returncode, 0)
        self.assertEqual(self.output.read_bytes(), before)

    def test_no_containers_or_removed_container_updates_inventory(self):
        self.assertEqual(self.run_discovery([container()]).returncode, 0)
        self.assertEqual(self.run_discovery([], EMPTY_DOCKER="1").returncode, 0)
        self.assertEqual(self.targets(), [])

    def test_unchanged_inventory_does_not_replace_file(self):
        self.assertEqual(self.run_discovery([container()]).returncode, 0)
        before = self.output.stat().st_mtime_ns
        result = self.run_discovery([container()])
        self.assertEqual(result.returncode, 0)
        self.assertIn("changed=false", result.stdout)
        self.assertEqual(self.output.stat().st_mtime_ns, before)


if __name__ == "__main__":
    unittest.main()
