"""Unit tests for video-world-reconstruct HTTP runtime (idempotency, Route B 501, project-scoped read & 403)."""
from __future__ import annotations

import hashlib
import importlib.util
import sys
import tempfile
import unittest
from pathlib import Path

from fastapi.testclient import TestClient

SVC_DIR = Path(__file__).resolve().parents[1]
if str(SVC_DIR) not in sys.path:
    sys.path.insert(0, str(SVC_DIR))
spec = importlib.util.spec_from_file_location("vwr_main", SVC_DIR / "main.py")
vwr_main = importlib.util.module_from_spec(spec)
sys.modules["vwr_main"] = vwr_main
spec.loader.exec_module(vwr_main)


class TestWorldReconstructService(unittest.TestCase):
    def test_reconstruct_idempotency_scoped_read_and_403(self) -> None:
        calls = {"n": 0}
        payload_bytes = b"SPZ_FAKE_DELIVERY_BYTES"
        payload_sha = hashlib.sha256(payload_bytes).hexdigest()

        def fake_runner(req, out_dir: Path):
            calls["n"] += 1
            spz = out_dir / "scene.spz"
            spz.write_bytes(payload_bytes)
            return {
                "engine_version": "HY-WorldMirror-2.0",
                "elapsed_sec": 1.95,
                "peak_vram_mib": 4428.07,
                "spz_path": str(spz),
                "spz_bytes": len(payload_bytes),
                "spz_sha256": payload_sha,
                "exported_gaussians": 250000,
            }

        with tempfile.TemporaryDirectory() as td:
            client = TestClient(vwr_main.create_app(workspace_root=td, runner=fake_runner))
            h = client.get("/health")
            self.assertEqual(h.status_code, 200)
            self.assertEqual(h.json()["owner"], "verdantflare-app-world")

            body = {
                "project_id": "proj-e1",
                "idempotency_key": "idem-001",
                "input_dir": "/inputs/e1",
                "route": "route_a_worldmirror2",
            }
            # Missing lease rejected with 403 LEASE_REQUIRED
            r_nolease = client.post("/v1/reconstruct", json=body)
            self.assertEqual(r_nolease.status_code, 403)
            self.assertEqual(r_nolease.json()["detail"]["code"], "LEASE_REQUIRED")

            r1 = client.post("/v1/reconstruct", json=body, headers={"X-Station-Lease-Id": "lease-1", "X-Station-Fencing-Token": "7"})
            r2 = client.post("/v1/reconstruct", json=body, headers={"X-Station-Lease-Id": "lease-1", "X-Station-Fencing-Token": "7"})
            self.assertEqual(r1.status_code, 200)
            self.assertEqual(r1.json()["task_id"], r2.json()["task_id"])
            self.assertIn("reclaim_proof", r1.json())
            self.assertEqual(calls["n"], 1)

            tid = r1.json()["task_id"]
            # Authorized project read verifies size & SHA-256
            f_ok = client.get(f"/v1/tasks/{tid}/files/scene.spz", headers={"X-Project-Id": "proj-e1"})
            self.assertEqual(f_ok.status_code, 200)
            self.assertEqual(len(f_ok.content), len(payload_bytes))
            self.assertEqual(hashlib.sha256(f_ok.content).hexdigest(), payload_sha)

            # Cross-project unauthorized read rejected with 403
            f_deny = client.get(f"/v1/tasks/{tid}/files/scene.spz", headers={"X-Project-Id": "proj-other"})
            self.assertEqual(f_deny.status_code, 403)
            self.assertEqual(f_deny.json()["detail"]["code"], "PERMISSION_DENIED")

            # Route B returns 501
            r_b = client.post("/v1/reconstruct", json={**body, "idempotency_key": "idem-rb", "route": "route_b_projection_stub"})
            self.assertEqual(r_b.status_code, 501)


if __name__ == "__main__":
    unittest.main()

class TestRouteContracts(unittest.TestCase):
    def setUp(self):
        self.camera = dict(camera_id="C1", world_from_camera=[1]*16,
                           intrinsics=[1]*9, exposure_ev=0)
        frame = dict(**self.camera, route="route_b", source="cycles_native_path_traced",
                     sha256="a"*64)
        self.cycles = dict(route="route_b", scene_sha256="b"*64, units="meters",
                           frozen_camera_table_sha256="c"*64,
                           frames=[frame, dict(frame, camera_id="C2")])
        enhanced = dict(**self.camera, sha256="d"*64, parent_sha256="e"*64,
                        native_buffers={"color": "f"*64})
        self.dlss = dict(route="route_c", mode="still", purpose="display_only",
                         capability="dlss5_sim2real", runtime_version="5",
                         frames=[enhanced])

    def test_trainer_rejects_mixed_unknown_and_display_sources(self):
        from routes.dlss import validate_training_manifest
        validate_training_manifest(self.cycles)
        for invalid in (self.dlss, {}, dict(self.cycles, frames=[
                self.cycles["frames"][0], self.dlss["frames"][0]])):
            with self.subTest(invalid=invalid), self.assertRaises(ValueError):
                validate_training_manifest(invalid)

    def test_dispatch(self):
        def engine(manifest, _):
            return {"engine": manifest.route}

        with tempfile.TemporaryDirectory() as tmp:
            app = vwr_main.create_app(workspace_root=tmp, require_lease=False,
                                      cycles_runner=engine, dlss_runner=engine,
                                      runner=lambda *_: {"engine": "route_a"})
            client = TestClient(app)
            for route, manifest in [("route_a", None), ("route_b", self.cycles),
                                    ("route_c", self.dlss)]:
                body = dict(project_id="proj", idempotency_key=route,
                            route=route, source_manifest=manifest)
                response = client.post("/v1/reconstruct", json=body)
                self.assertEqual(response.status_code, 200, response.text)
                self.assertEqual(response.json()["result"]["engine"], route)

    def test_bev_requires_six_distinct_views(self):
        from routes.dlss import DLSSManifest
        bev = dict(self.dlss, mode="6_cam_bev")
        with self.assertRaises(ValueError):
            DLSSManifest.model_validate(bev)
        bev["frames"] = [dict(self.dlss["frames"][0], camera_id=str(i)) for i in range(6)]
        DLSSManifest.model_validate(bev)

    def test_dlss5_unavailable_without_daemon_returns_503(self):
        with tempfile.TemporaryDirectory() as tmp:
            app = vwr_main.create_app(workspace_root=tmp, require_lease=False)
            client = TestClient(app)
            body = dict(project_id="proj", idempotency_key="dlss-no-daemon",
                        route="route_c", source_manifest=self.dlss)
            resp = client.post("/v1/reconstruct", json=body)
            self.assertEqual(resp.status_code, 503)
            self.assertEqual(resp.json()["detail"]["code"], "ROUTE_RUNTIME_UNAVAILABLE")

    def test_cycles_runner_verifies_frame_hashes_and_glb(self):
        from routes.cycles import CyclesManifest, run_cycles_dual_layer
        with tempfile.TemporaryDirectory() as tmp:
            tmp_p = Path(tmp)
            f1 = tmp_p / "cam1.png"
            f2 = tmp_p / "cam2.png"
            glb = tmp_p / "scene.glb"
            f1.write_bytes(b"FRAME_ONE")
            f2.write_bytes(b"FRAME_TWO")
            glb.write_bytes(b"glTF_DUAL_UV_MOCK")
            out_dir = tmp_p / "out"
            out_dir.mkdir()
            manifest = CyclesManifest.model_validate({
                "route": "route_b",
                "scene_sha256": hashlib.sha256(glb.read_bytes()).hexdigest(),
                "frozen_camera_table_sha256": "c" * 64,
                "units": "meters",
                "scene_glb_path": str(glb),
                "frames": [
                    {**self.camera, "camera_id": "CAM_FRONT", "route": "route_b",
                     "source": "cycles_native_path_traced",
                     "sha256": hashlib.sha256(f1.read_bytes()).hexdigest(), "path": str(f1)},
                    {**self.camera, "camera_id": "CAM_REAR", "route": "route_b",
                     "source": "cycles_native_path_traced",
                     "sha256": hashlib.sha256(f2.read_bytes()).hexdigest(), "path": str(f2)},
                ],
            })
            # Inject fake worldmirror runner via monkeypatch on main module
            orig_runner = vwr_main._default_worldmirror_runner
            sys.modules["main"] = vwr_main
            try:
                def _fake_wm(_req, od: Path):
                    spz = od / "scene.spz"
                    spz.write_bytes(b"SPZ_BYTES")
                    return {
                        "engine_version": "HY-WorldMirror-2.0",
                        "spz_bytes": 9,
                        "spz_sha256": hashlib.sha256(b"SPZ_BYTES").hexdigest(),
                        "exported_gaussians": 1234,
                        "output_preview": "",
                    }
                vwr_main._default_worldmirror_runner = _fake_wm
                res = run_cycles_dual_layer(manifest, out_dir)
                self.assertEqual(res["frame_count"], 2)
                self.assertEqual(res["glb_bytes"], len(b"glTF_DUAL_UV_MOCK"))
                self.assertEqual(res["spz_bytes"], 9)
                self.assertTrue((out_dir / "scene.glb").is_file())
                self.assertTrue((out_dir / "scene.spz").is_file())
                self.assertTrue((out_dir / "dual_layer_manifest.json").is_file())
            finally:
                vwr_main._default_worldmirror_runner = orig_runner
