"""Unit tests for world-dlss5 Route C service (Same-Pod Sidecar, input staging/sandbox, SHA-256, 6-Cam BEV, 503)."""
from __future__ import annotations

import base64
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
spec = importlib.util.spec_from_file_location("wdlss5_main", SVC_DIR / "main.py")
wdlss5_main = importlib.util.module_from_spec(spec)
sys.modules["wdlss5_main"] = wdlss5_main
spec.loader.exec_module(wdlss5_main)


def _sample_inputs_and_manifest(mode: str = "6_cam_bev", count: int = 6) -> tuple[dict, dict[str, str]]:
    cam_names = list(wdlss5_main.CANONICAL_6CAM_ORDER[:count])
    frames = []
    files_b64: dict[str, str] = {}
    for i, cid in enumerate(cam_names):
        raw = f"\x89PNG\r\n\x1a\nFRAME_{i}_{cid}".encode("latin1")
        rel = f"frames/{cid}.png"
        files_b64[rel] = base64.b64encode(raw).decode("ascii")
        frames.append({
            "camera_id": cid,
            "world_from_camera": [1.0, 0, 0, 0, 0, 1.0, 0, 0, 0, 0, 1.0, 0, 0, 0, 0, 1.0],
            "intrinsics": [500.0, 0, 320.0, 0, 500.0, 180.0, 0, 0, 1.0],
            "exposure_ev": 0.0,
            "parent_sha256": hashlib.sha256(raw).hexdigest(),
            "native_buffers": {"color": "b" * 64},
            "input_path": rel,
        })
    manifest = {
        "route": "route_c",
        "runtime_version": "5.0-honest_tench",
        "capability": "dlss5_sim2real",
        "mode": mode,
        "purpose": "display_only",
        "passes": 2,
        "frames": frames,
    }
    return manifest, files_b64


class TestWorldDLSS5Service(unittest.TestCase):
    def test_probes_503_sandbox_and_6cam_bev_multifile(self) -> None:
        with tempfile.TemporaryDirectory() as td:
            # 1. /livez returns 200; /readyz returns 503 when sidecar TCP probe is false
            client_down = TestClient(
                wdlss5_main.create_app(workspace_root=td, require_lease=False, daemon_probe=lambda _h, _p: False)
            )
            self.assertEqual(client_down.get("/livez").status_code, 200)
            self.assertEqual(client_down.get("/readyz").status_code, 503)

            # 2. Missing daemon -> strict 503 ROUTE_RUNTIME_UNAVAILABLE (no proxy filter fallback)
            m1, f1 = _sample_inputs_and_manifest("still", 1)

            def failing_runner(_m, _out, _fp):
                raise ConnectionError("dlss5 sidecar 127.0.0.1:19502 refused")

            client_503 = TestClient(
                wdlss5_main.create_app(workspace_root=td, runner=failing_runner, require_lease=False)
            )
            r503 = client_503.post("/v1/reconstruct", json={
                "project_id": "proj-ad01",
                "idempotency_key": "k-503",
                "route": "route_c",
                "source_manifest": m1,
                "input_files_b64": f1,
            })
            self.assertEqual(r503.status_code, 503)
            self.assertEqual(r503.json()["detail"]["code"], "ROUTE_RUNTIME_UNAVAILABLE")

            # 3. SHA-256 tamper -> 422 INVALID_INPUT_FILES
            bad_m1 = dict(m1)
            bad_m1["frames"] = [dict(m1["frames"][0], parent_sha256="f" * 64)]
            r_sha = client_503.post("/v1/reconstruct", json={
                "project_id": "proj-ad01",
                "idempotency_key": "k-bad-sha",
                "route": "route_c",
                "source_manifest": bad_m1,
                "input_files_b64": f1,
            })
            self.assertEqual(r_sha.status_code, 422)

            # 4. Path traversal in input_path -> 422
            esc_m1 = dict(m1)
            esc_m1["frames"] = [dict(m1["frames"][0], input_path="../../etc/passwd")]
            r_esc = client_503.post("/v1/reconstruct", json={
                "project_id": "proj-ad01",
                "idempotency_key": "k-esc",
                "route": "route_c",
                "source_manifest": esc_m1,
                "input_files_b64": f1,
            })
            self.assertEqual(r_esc.status_code, 422)

            # 5. Happy path with mock 5090 sidecar runner + enhanced/<cam>_dlss5.png nested download
            png_bytes = b"\x89PNG\r\n\x1a\nFAKE_BEV"
            frame_bytes = b"\x89PNG\r\n\x1a\nFAKE_ENH_FRAME"

            def ok_runner(manifest, out_dir: Path, frame_paths: dict[str, Path]):
                self.assertEqual(len(frame_paths), 6)
                enh_dir = out_dir / "enhanced"
                enh_dir.mkdir(parents=True, exist_ok=True)
                files = []
                for f in manifest.frames:
                    rel = f"enhanced/{f.camera_id}_dlss5.png"
                    (out_dir / rel).write_bytes(frame_bytes)
                    files.append({
                        "path": rel,
                        "role": "display_frame",
                        "mime": "image/png",
                        "size": len(frame_bytes),
                        "sha256": hashlib.sha256(frame_bytes).hexdigest(),
                    })
                (out_dir / "6cam_bev_dlss5.png").write_bytes(png_bytes)
                files.append({
                    "path": "6cam_bev_dlss5.png",
                    "role": "display_bev",
                    "mime": "image/png",
                    "size": len(png_bytes),
                    "sha256": hashlib.sha256(png_bytes).hexdigest(),
                })
                return {
                    "engine_version": f"DLSS5-honest_tench-{manifest.runtime_version}",
                    "purpose": "display_only",
                    "mode": manifest.mode,
                    "frames": [{"camera_id": f.camera_id, "gpu_ms": 6.3, "delta_pixel": 17.2} for f in manifest.frames],
                    "bev_grid_file": "6cam_bev_dlss5.png",
                    "files": files,
                }

            client = TestClient(
                wdlss5_main.create_app(workspace_root=td, runner=ok_runner, daemon_probe=lambda _h, _p: True)
            )
            self.assertEqual(client.get("/readyz").status_code, 200)
            hdrs = {"X-Vf-Gpu-Lease-Id": "lease-c", "X-Vf-Gpu-Fencing-Token": "3"}
            m6, f6 = _sample_inputs_and_manifest("6_cam_bev", 6)
            r_ok = client.post("/v1/reconstruct", json={
                "project_id": "proj-ad01",
                "idempotency_key": "k-bev-ok",
                "route": "route_c",
                "source_manifest": m6,
                "input_files_b64": f6,
            }, headers=hdrs)
            self.assertEqual(r_ok.status_code, 200, r_ok.text)
            body = r_ok.json()
            self.assertEqual(body["result"]["purpose"], "display_only")
            self.assertEqual(len(body["result"]["files"]), 7)  # 6 frames + 1 BEV
            tid = body["task_id"]
            # Nested enhanced/ path works
            self.assertEqual(
                client.get(f"/v1/tasks/{tid}/files/enhanced/CAM_FRONT_dlss5.png", headers={"X-Project-Id": "proj-ad01"}).content,
                frame_bytes,
            )
            self.assertEqual(
                client.get(f"/v1/tasks/{tid}/files/6cam_bev_dlss5.png", headers={"X-Project-Id": "proj-ad01"}).content,
                png_bytes,
            )
            # Staged inputs/ cannot be downloaded
            self.assertEqual(
                client.get(f"/v1/tasks/{tid}/files/inputs/frames/CAM_FRONT.png", headers={"X-Project-Id": "proj-ad01"}).status_code,
                400,
            )
            # Cross-project denied
            self.assertEqual(
                client.get(f"/v1/tasks/{tid}/files/6cam_bev_dlss5.png", headers={"X-Project-Id": "other"}).status_code,
                403,
            )


if __name__ == "__main__":
    unittest.main()
