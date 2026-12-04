"""Unit tests for world-mirror Route A model service."""
from __future__ import annotations

import hashlib
import importlib.util
import sys
import tempfile
import unittest
from pathlib import Path

from fastapi.testclient import TestClient

SVC_DIR = Path(__file__).resolve().parents[1]
spec = importlib.util.spec_from_file_location("world_mirror_main", SVC_DIR / "main.py")
wm_main = importlib.util.module_from_spec(spec)
sys.modules["world_mirror_main"] = wm_main
spec.loader.exec_module(wm_main)


class TestWorldMirrorService(unittest.TestCase):
    def test_route_a_lease_idempotency_and_rejection_of_other_routes(self) -> None:
        calls = {"n": 0}
        payload_bytes = b"SPZ_WORLD_MIRROR_ROUTE_A"
        payload_sha = hashlib.sha256(payload_bytes).hexdigest()

        def fake_runner(req, out_dir: Path):
            calls["n"] += 1
            spz = out_dir / "scene.spz"
            spz.write_bytes(payload_bytes)
            return {
                "engine_version": "HY-WorldMirror-2.0",
                "elapsed_sec": 1.25,
                "peak_vram_mib": 4096.0,
                "spz_path": str(spz),
                "spz_bytes": len(payload_bytes),
                "spz_sha256": payload_sha,
                "exported_gaussians": 120000,
            }

        with tempfile.TemporaryDirectory() as td:
            client = TestClient(wm_main.create_app(workspace_root=td, runner=fake_runner))
            h = client.get("/health")
            self.assertEqual(h.status_code, 200)
            self.assertEqual(h.json()["service"], "world-mirror")
            self.assertEqual(h.json()["owner"], "world-mcp")

            body = {
                "project_id": "proj-mirror-1",
                "idempotency_key": "idem-wm-001",
                "input_dir": "/inputs/wm1",
                "route": "route_a",
            }
            r_nolease = client.post("/v1/reconstruct", json=body)
            self.assertEqual(r_nolease.status_code, 403)
            self.assertEqual(r_nolease.json()["detail"]["code"], "LEASE_REQUIRED")

            headers = {"X-VF-GPU-Lease-Id": "lease-wm-1", "X-VF-GPU-Fencing-Token": "9"}
            r1 = client.post("/v1/reconstruct", json=body, headers=headers)
            r2 = client.post("/v1/reconstruct", json=body, headers=headers)
            self.assertEqual(r1.status_code, 200)
            self.assertEqual(r1.json()["task_id"], r2.json()["task_id"])
            self.assertTrue(r1.json()["worker_settled"])
            self.assertTrue(r1.json()["reclaim_proof"]["token_sealed"])
            self.assertEqual(calls["n"], 1)

            tid = r1.json()["task_id"]
            f_ok = client.get(f"/v1/tasks/{tid}/files/scene.spz", headers={"X-Project-Id": "proj-mirror-1"})
            self.assertEqual(f_ok.status_code, 200)
            self.assertEqual(hashlib.sha256(f_ok.content).hexdigest(), payload_sha)

            f_deny = client.get(f"/v1/tasks/{tid}/files/scene.spz", headers={"X-Project-Id": "proj-other"})
            self.assertEqual(f_deny.status_code, 403)

            # Non-Route-A rejected with 400
            for bad_route in ("route_b", "route_c"):
                r_bad = client.post(
                    "/v1/reconstruct",
                    json={**body, "idempotency_key": "idem-" + bad_route, "route": bad_route},
                    headers=headers,
                )
                self.assertEqual(r_bad.status_code, 400)


if __name__ == "__main__":
    unittest.main()
