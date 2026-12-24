"""Unit tests for world-3dgs Route B service (SPZ v2 roundtrip, path sandbox, OpenGL->OpenCV, PSNR gate)."""
from __future__ import annotations

import base64
import hashlib
import importlib.util
import json
import struct
import sys
import tempfile
import unittest
from pathlib import Path

import numpy as np
from fastapi.testclient import TestClient

SVC_DIR = Path(__file__).resolve().parents[1]
if str(SVC_DIR) not in sys.path:
    sys.path.insert(0, str(SVC_DIR))
spec = importlib.util.spec_from_file_location("w3dgs_main", SVC_DIR / "main.py")
w3dgs_main = importlib.util.module_from_spec(spec)
sys.modules["w3dgs_main"] = w3dgs_main
spec.loader.exec_module(w3dgs_main)

from spz_v2 import decode_and_verify_spz_v2, encode_gaussians_to_spz_v2


def _make_valid_dual_uv_glb() -> bytes:
    doc = json.dumps({
        "asset": {"version": "2.0"},
        "materials": [{"name": "Mat_Baked"}],
        "meshes": [{"primitives": [{"attributes": {"POSITION": 0, "TEXCOORD_0": 1, "TEXCOORD_1": 2}, "material": 0}]}],
    }).encode("utf-8")
    while len(doc) % 4 != 0:
        doc += b" "
    total = 12 + 8 + len(doc)
    return b"glTF" + struct.pack("<II", 2, total) + struct.pack("<I", len(doc)) + b"JSON" + doc


def _sample_manifest(held_out_count: int = 3, source: str = "cycles_native_path_traced", glb_path: str = "scene.glb") -> dict:
    frames = []
    for i in range(5):
        frames.append({
            "camera_id": f"CAM_{i}",
            "world_from_camera": [1.0, 0, 0, 0, 0, 1.0, 0, 0, 0, 0, 1.0, 0, 0, 0, 0, 1.0],
            "intrinsics": [500.0, 0, 320.0, 0, 500.0, 180.0, 0, 0, 1.0],
            "exposure_ev": 0.0,
            "route": "route_b",
            "source": source,
            "sha256": "a" * 64,
            "path": f"cam_{i}.png",
            "held_out": i < held_out_count,
        })
    return {
        "route": "route_b",
        "scene_sha256": hashlib.sha256(_make_valid_dual_uv_glb()).hexdigest(),
        "frozen_camera_table_sha256": "c" * 64,
        "units": "meters",
        "camera_convention": "opengl",
        "scene_glb_path": glb_path,
        "frames": frames,
    }


class TestWorld3DGSService(unittest.TestCase):
    def test_background_contract(self):
        validate = w3dgs_main.CyclesManifest.model_validate
        self.assertIsNone(validate(_sample_manifest()).viewer_background_rgb8)
        indoor = dict(_sample_manifest(), sky_dome=False)
        bg = dict(viewer_background_rgb8=[216, 229, 227])
        ref = dict(reference_spz_path="ref.spz", reference_spz_sha256="a" * 64)
        validate(dict(indoor, **bg, **ref))
        for bad in (dict(_sample_manifest(), **bg), dict(indoor, **ref),
                    dict(indoor, **bg, reference_spz_path="ref.spz"),
                    dict(indoor, viewer_background_rgb8=[0, 0, 256]),
                    dict(indoor, viewer_background_rgb8=[1, True, 1]),
                    dict(indoor, viewer_background_rgb8=[0, 1])):
            with self.assertRaises(ValueError):
                validate(bad)

    def test_premultiplied_composite(self):
        rgb = np.array([[0.2, 0.1, 0.1]])
        bg = np.array([0.8, 0.6, 0.2])
        self.assertIs(w3dgs_main.composite_rgb(rgb, 0.5, None), rgb)
        np.testing.assert_allclose(w3dgs_main.composite_rgb(rgb, 0.5, bg), [[0.6, 0.4, 0.2]])
        np.testing.assert_allclose(w3dgs_main.composite_rgb(rgb, 1, bg), rgb)
        stats = w3dgs_main.alpha_stats(np.linspace(0, 1, 1001))
        self.assertAlmostEqual(stats["p001"], 0.001)
        self.assertAlmostEqual(stats["p01"], 0.01)

    def test_training_controls(self):
        from unittest.mock import patch
        validate = w3dgs_main.CyclesManifest.model_validate
        legacy = validate(_sample_manifest())
        self.assertEqual(legacy.dssim_weight, 0)
        with patch.dict("os.environ", WORLD_3DGS_MAX_GAUSSIANS="450000"):
            self.assertEqual(w3dgs_main.export_limit(legacy), 450000)
            indoor = validate(dict(_sample_manifest(), sky_dome=False, max_gaussians=2500000,
                                   dssim_weight=0.2, train_steps=45000))
            self.assertEqual(w3dgs_main.export_limit(indoor), 2500000)
        for bad in [dict(max_gaussians=3000001), dict(max_gaussians=True), dict(max_gaussians=0),
                    dict(dssim_weight=0.2), dict(sky_dome=False, dssim_weight=-1),
                    dict(sky_dome=False, dssim_weight=1.1), dict(train_steps=60001)]:
            with self.assertRaises(ValueError):
                validate(dict(_sample_manifest(), **bad))

    @unittest.skipUnless(importlib.util.find_spec("torch"), "training runtime only")
    def test_structural_loss(self):
        import torch
        torch.set_num_threads(2)
        x = torch.linspace(0, 1, 768).reshape(16, 16, 3).requires_grad_()
        y = x.detach().flip(0)
        old, mse = w3dgs_main.reconstruction_loss(x, y, 0)
        self.assertTrue(torch.equal(old, 0.85 * (x-y).abs().mean() + 0.15 * mse))
        self.assertAlmostEqual(w3dgs_main._ssim_loss_torch(y, y).item(), 0, places=5)
        mixed, _ = w3dgs_main.reconstruction_loss(x, y, 0.2)
        self.assertGreater(mixed.item(), old.item())
        mixed.backward()
        self.assertTrue(torch.isfinite(x.grad).all())

    def test_indoor_clearance(self):
        import torch

        validate = w3dgs_main.CyclesManifest.model_validate
        self.assertIsNone(validate(_sample_manifest()).clearance_path_m)
        route = [[0., 1., 0.]]
        for bad in [dict(clearance_path_m=route), dict(sky_dome=False, clearance_path_m=[]),
                    dict(sky_dome=False, clearance_path_m=[[0, 1]])]:
            with self.assertRaises(ValueError):
                validate(dict(_sample_manifest(), **bad))
        m = validate(dict(_sample_manifest(), sky_dome=False, clearance_path_m=route))
        xyz = torch.tensor([[0., 1., z] for z in [0.1, 0.18, 0.2, 0.01]])
        keep = torch.tensor([True, True, True, False])
        stats = w3dgs_main.remove_walk_floaters(xyz, torch.zeros_like(xyz), keep, m.clearance_path_m)
        self.assertEqual(keep.tolist(), [False, False, True, False])
        self.assertEqual((stats["before"], stats["after"], stats["removed_large"]), (3, 1, 2))

    def test_frozen_enclosure_and_sh(self):
        validate = w3dgs_main.CyclesManifest.model_validate
        default = validate(_sample_manifest())
        self.assertIsNone(default.fixed_enclosure_rgb8)
        self.assertEqual(default.sh_rest_l2, 0)
        m = dict(_sample_manifest(), sky_dome=False, fixed_enclosure_rgb8=[154]*3, sh_rest_l2=.001)
        validate(m)
        for bad in (dict(sky_dome=True), dict(sh_rest_l2=-.1), dict(sh_rest_l2=True),
                    dict(sh_rest_l2=float("nan")), dict(fixed_enclosure_rgb8=[0, 256, 1])):
            with self.assertRaises(ValueError):
                validate({**m, **bad})
        bounds = [[0, -.14, -1.30], [11.26, 2.99, 9.67]]
        g = w3dgs_main.fixed_enclosure(bounds, [154]*3, 2500000)
        self.assertTrue(w3dgs_main.indoor_mask(g["means"], np.ones(len(g["means"])), np.array(bounds)).all())
        self.assertFalse(g["shN"].any())
        self.assertTrue(np.allclose(g["means"].min(0), np.array(bounds[0]) - .03))
        self.assertTrue(np.allclose(g["means"].max(0), np.array(bounds[1]) + .03))
        self.assertTrue(np.allclose(g["sh0"]*.28209479177387814+.5, 154/255))
        with self.assertRaises(ValueError):
            w3dgs_main.fixed_enclosure(bounds, [154]*3, 1024)

    def test_indoor_depth_replay(self):
        from depth_audit import summarize
        result = summarize(np.array([2.21, 2.19, 3.]), np.array([2., 2., 2.]), np.array([True, True, False]))
        self.assertEqual(result, dict(valid=2, behind=1, ratio=0.5))
        spec = dict(spz_path="local.spz", sha256="a"*64, poses=[np.eye(4).flatten().tolist()],
                    width=1280, height=720, fov_y=65)
        validate = w3dgs_main.CyclesManifest.model_validate
        m = dict(_sample_manifest(), sky_dome=False, viewer_background_rgb8=[216, 229, 227], depth_audit=spec)
        self.assertEqual(validate(m).depth_audit.width, 1280)
        for bad in (dict(sky_dome=True), dict(depth_audit=dict(spec, sha256="bad")),
                    dict(depth_audit=dict(spec, width=9999)), dict(depth_audit=dict(spec, poses=[]))):
            with self.assertRaises(ValueError):
                validate({**m, **bad})

    def test_refine_stop_schedule(self):
        validate = w3dgs_main.CyclesManifest.model_validate
        end = w3dgs_main.refinement_end
        self.assertEqual(end(validate(dict(_sample_manifest(), train_steps=60000))), 45000)
        self.assertEqual(end(validate(dict(_sample_manifest(), train_steps=7000))), 7500)
        for value in (True, 500, "15000", 15000.5, 60001):
            with self.assertRaises(ValueError):
                validate(dict(_sample_manifest(), train_steps=60000, sky_dome=False, refine_stop_step=value))
        for sky, steps in [(True, 60000), (False, 14000)]:
            with self.assertRaises(ValueError):
                validate(dict(_sample_manifest(), sky_dome=sky, train_steps=steps, refine_stop_step=15000))
        m = validate(dict(_sample_manifest(), sky_dome=False, train_steps=60000,
                          refine_stop_step=15000, reset_every=3000))
        self.assertEqual(end(m), 15000)
        self.assertEqual([i for i in range(60000) if w3dgs_main.should_reset_opacity(i, m.reset_every, end(m))],
                         [3000, 6000, 9000, 12000])

    def test_opt_in_reset_schedule(self):
        validate = w3dgs_main.CyclesManifest.model_validate
        self.assertIsNone(validate(_sample_manifest()).reset_every)
        self.assertEqual(validate(dict(_sample_manifest(), sky_dome=False, reset_every=3000)).reset_every, 3000)
        for value in (True, 999, 60001, "3000", 3000.5):
            with self.assertRaises(ValueError):
                validate(dict(_sample_manifest(), sky_dome=False, reset_every=value))
        with self.assertRaises(ValueError):
            validate(dict(_sample_manifest(), reset_every=3000))
        reset = w3dgs_main.should_reset_opacity
        self.assertEqual([i for i in range(15000) if reset(i, 3000, 11250)], [3000, 6000, 9000])
        self.assertFalse(reset(6000, 3000, 6000))
        self.assertFalse(reset(3000, None, 11250))

    def test_indoor_refinement_controls(self):
        validate = w3dgs_main.CyclesManifest.model_validate
        old = validate(_sample_manifest())
        self.assertIsNone(old.grow_grad2d)
        self.assertIsNone(old.sh_rest_lr)
        chosen = validate(dict(_sample_manifest(), sky_dome=False, grow_grad2d=0.0001, sh_rest_lr=0.0001))
        self.assertEqual((chosen.grow_grad2d, chosen.sh_rest_lr), (0.0001, 0.0001))
        for bad in (dict(grow_grad2d=0.0001), dict(sh_rest_lr=0.0),
                    dict(sky_dome=False, grow_grad2d=0.0), dict(sky_dome=False, grow_grad2d=True),
                    dict(sky_dome=False, sh_rest_lr="0.0001"), dict(sky_dome=False, sh_rest_lr=float("nan"))):
            with self.assertRaises(ValueError):
                validate(dict(_sample_manifest(), **bad))

    def test_indoor_manifest_strict_opt_in(self):
        validate = w3dgs_main.CyclesManifest.model_validate
        self.assertTrue(validate(_sample_manifest()).sky_dome)
        self.assertFalse(validate(dict(_sample_manifest(), sky_dome=False)).sky_dome)
        for bad in ("false", None, 0):
            with self.assertRaises(ValueError):
                validate(dict(_sample_manifest(), sky_dome=bad))

    def test_indoor_prunes_in_world_space_and_after_position_quantization(self):
        mask = w3dgs_main.indoor_mask
        bounds = [np.array([-1., 0., 0.]), np.array([1., 1., 1.])]
        xyz = np.array([[0., 0., 0.], [-1.051, 0., 0.], [1.05, 0., 0.],
                        [0., 0., 0.], [-1.049, 0., 0.]])
        alpha = np.array([.9, .8, .7, .049, .05])
        # 1.05 rounds up to 1.0500488 at 12 fractional bits.
        np.testing.assert_array_equal(mask(xyz, alpha, bounds), [True, False, False, False, True])
        with self.assertRaises(ValueError):
            mask(xyz, alpha, [])

    def test_directional_spz_color_and_readback(self):
        from spz_v2 import decode_for_evaluation
        import gzip
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp) / "scene.spz"
            ac = np.arange(-12, 12, dtype=np.float32).reshape(1, 8, 3) / 128
            rgb = np.array([[.1, .5, .9]], dtype=np.float32)
            encode_gaussians_to_spz_v2(np.array([[-1.25, 0., 2.5]]), np.array([.8]),
                                      rgb, np.zeros((1, 3)), np.array([[-1., 0., 0., 0.]]),
                                      path, sh_rest=ac)
            raw = gzip.decompress(path.read_bytes())
            self.assertEqual(raw[12], 2)
            self.assertEqual(list(raw[26:29]), [73, 128, 182])
            self.assertEqual(len(raw), 16 + 43)
            xyz, rot, scales, alpha, sh = decode_for_evaluation(path)
            np.testing.assert_allclose(xyz, [[-1.25, 0., 2.5]])
            np.testing.assert_allclose(np.linalg.norm(rot, axis=1), 1., atol=1e-6)
            np.testing.assert_allclose(scales, 1.)
            np.testing.assert_allclose(alpha, [.8])
            np.testing.assert_allclose(sh[:, 0] * 0.28209479177387814 + .5, rgb, atol=.004)
            np.testing.assert_array_equal(sh[:, 1:], ac)


    def test_spz_v2_complete_16_plus_19n_roundtrip(self) -> None:
        with tempfile.TemporaryDirectory() as td:
            spz_p = Path(td) / "scene.spz"
            n = 128
            meta = encode_gaussians_to_spz_v2(
                xyz=np.random.randn(n, 3).astype(np.float32),
                opacities_01=np.full((n,), 0.85, dtype=np.float32),
                rgb_01=np.full((n, 3), 0.5, dtype=np.float32),
                log_scales=np.full((n, 3), -2.5, dtype=np.float32),
                quats_wxyz=np.tile(np.array([[1.0, 0.0, 0.0, 0.0]], dtype=np.float32), (n, 1)),
                spz_path=spz_p,
            )
            self.assertEqual(meta["raw_bytes"], 16 + 19 * n)
            decoded = decode_and_verify_spz_v2(spz_p)
            self.assertTrue(decoded["decodable"])
            self.assertEqual(decoded["gaussians"], n)
            self.assertEqual(decoded["raw_bytes"], 16 + 19 * n)

    def test_opengl_to_opencv_camera_reprojection(self) -> None:
        # Camera at origin looking down -Z in OpenGL; a world point at (0, 0, -5) must have +Z = +5 in OpenCV camera space
        w2c = w3dgs_main.world_from_camera_to_opencv_w2c(
            [1, 0, 0, 0, 0, 1, 0, 0, 0, 0, 1, 0, 0, 0, 0, 1],
            "opengl",
        )
        pt_cam = w2c @ np.array([0.0, 0.0, -5.0, 1.0], dtype=np.float32)
        self.assertAlmostEqual(float(pt_cam[2]), 5.0, places=4)

    def test_sandbox_contamination_psnr_gate_and_dual_layer_files(self) -> None:
        glb_bytes = _make_valid_dual_uv_glb()

        def ok_runner(_manifest, _inputs_dir: Path, out_dir: Path):
            spz_p = out_dir / "scene.spz"
            spz_meta = encode_gaussians_to_spz_v2(
                xyz=np.zeros((16, 3), dtype=np.float32),
                opacities_01=np.ones((16,), dtype=np.float32),
                rgb_01=np.full((16, 3), 0.6, dtype=np.float32),
                log_scales=np.full((16, 3), -3.0, dtype=np.float32),
                quats_wxyz=np.tile(np.array([[1.0, 0.0, 0.0, 0.0]], dtype=np.float32), (16, 1)),
                spz_path=spz_p,
            )
            glb_p = out_dir / "scene.glb"
            glb_p.write_bytes(glb_bytes)
            glb_audit = w3dgs_main.inspect_glb_dual_uv(glb_p)
            glb_sha = hashlib.sha256(glb_bytes).hexdigest()
            return {
                "engine_version": "gsplat-cycles-dualuv-5090",
                "elapsed_sec": 12.4,
                "peak_vram_mib": 9800.0,
                "mean_held_out_psnr": 28.5,
                "max_empty_pixel_ratio": 0.01,
                "exported_gaussians": 16,
                "spz_bytes": spz_meta["spz_bytes"],
                "spz_sha256": spz_meta["sha256"],
                "glb_bytes": len(glb_bytes),
                "glb_sha256": glb_sha,
                "audit": {
                    "spz_decodable": decode_and_verify_spz_v2(spz_p)["decodable"],
                    **{k: glb_audit[k] for k in ("glb_geometry", "glb_materials", "uv0", "uv1")},
                    "camera_registration": True,
                },
                "files": [
                    {"path": "scene.spz", "role": "world_splat", "mime": "model/spz", "size": spz_meta["spz_bytes"], "sha256": spz_meta["sha256"]},
                    {"path": "scene.glb", "role": "geometry", "mime": "model/gltf-binary", "size": len(glb_bytes), "sha256": glb_sha},
                ],
            }

        with tempfile.TemporaryDirectory() as td:
            client = TestClient(w3dgs_main.create_app(workspace_root=td, runner=ok_runner))
            hdrs = {"X-Vf-Gpu-Lease-Id": "lease-1", "X-Vf-Gpu-Fencing-Token": "9"}
            body = {
                "project_id": "proj-ad01",
                "idempotency_key": "k1",
                "route": "route_b",
                "source_manifest": _sample_manifest(),
                "input_files_b64": {"scene.glb": base64.b64encode(glb_bytes).decode("ascii")},
            }
            # Missing lease -> 403
            self.assertEqual(client.post("/v1/reconstruct", json=body).status_code, 403)
            # Absolute /models weight leak attempt -> 422
            leak = {**body, "idempotency_key": "k-leak", "source_manifest": _sample_manifest(glb_path="/models/weights.safetensors")}
            self.assertEqual(client.post("/v1/reconstruct", json=leak, headers=hdrs).status_code, 422)
            # wdlss5 contamination path -> 422
            dlss_path = {**body, "idempotency_key": "k-dlss", "source_manifest": _sample_manifest(glb_path="wdlss5_abc/scene.glb")}
            self.assertEqual(client.post("/v1/reconstruct", json=dlss_path, headers=hdrs).status_code, 422)

            # Happy path returns files[] manifest and verifiable SPZ + Dual-UV GLB
            r1 = client.post("/v1/reconstruct", json=body, headers=hdrs)
            self.assertEqual(r1.status_code, 200, r1.text)
            res = r1.json()["result"]
            self.assertEqual(len(res["files"]), 2)
            self.assertTrue(res["audit"]["spz_decodable"])
            self.assertTrue(res["audit"]["uv1"])
            tid = r1.json()["task_id"]
            self.assertEqual(client.get(f"/v1/tasks/{tid}/files/scene.glb", headers={"X-Project-Id": "proj-ad01"}).content, glb_bytes)
            self.assertEqual(client.get(f"/v1/tasks/{tid}/files/gaussians.ply", headers={"X-Project-Id": "proj-ad01"}).status_code, 400)

    def test_low_psnr_quality_gate_rejected_422(self) -> None:
        glb_bytes = _make_valid_dual_uv_glb()

        def low_psnr_runner(_manifest, _inputs_dir: Path, _out_dir: Path):
            return {
                "engine_version": "gsplat-cycles-dualuv-5090",
                "elapsed_sec": 3.0,
                "peak_vram_mib": 1024.0,
                "mean_held_out_psnr": 19.2,
                "max_empty_pixel_ratio": 0.01,
                "exported_gaussians": 16,
                "spz_bytes": 512,
                "files": [],
            }

        with tempfile.TemporaryDirectory() as td:
            client = TestClient(w3dgs_main.create_app(workspace_root=td, runner=low_psnr_runner, min_psnr=26.0))
            hdrs = {"X-Vf-Gpu-Lease-Id": "lease-low", "X-Vf-Gpu-Fencing-Token": "2"}
            body = {
                "project_id": "proj-low",
                "idempotency_key": "k-low-psnr",
                "route": "route_b",
                "source_manifest": _sample_manifest(),
                "input_files_b64": {"scene.glb": base64.b64encode(glb_bytes).decode("ascii")},
            }
            resp = client.post("/v1/reconstruct", json=body, headers=hdrs)
            self.assertEqual(resp.status_code, 422, resp.text)
            self.assertEqual(resp.json()["detail"]["code"], "QUALITY_GATE_FAILED")

    def test_safe_extract_tar_and_frame_sha256_mismatch_422(self) -> None:
        import io
        import tarfile

        # 1. Tar path traversal & symlink must be rejected
        buf_trav = io.BytesIO()
        with tarfile.open(fileobj=buf_trav, mode="w") as tf:
            info = tarfile.TarInfo(name="../escape.png")
            info.size = 4
            tf.addfile(info, io.BytesIO(b"evil"))
        with tempfile.TemporaryDirectory() as td:
            with self.assertRaises(ValueError):
                w3dgs_main.safe_extract_tar_bytes(buf_trav.getvalue(), Path(td))

        buf_sym = io.BytesIO()
        with tarfile.open(fileobj=buf_sym, mode="w") as tf:
            info = tarfile.TarInfo(name="link.png")
            info.type = tarfile.SYMTYPE
            info.linkname = "/etc/passwd"
            tf.addfile(info)
        with tempfile.TemporaryDirectory() as td:
            with self.assertRaises(ValueError):
                w3dgs_main.safe_extract_tar_bytes(buf_sym.getvalue(), Path(td))

        # 2. Frame SHA-256 mismatch must return 422 (not 500)
        glb_bytes = _make_valid_dual_uv_glb()
        with tempfile.TemporaryDirectory() as td:
            client = TestClient(w3dgs_main.create_app(workspace_root=td, runner=lambda *_: {}))
            hdrs = {"X-Vf-Gpu-Lease-Id": "lease-sha", "X-Vf-Gpu-Fencing-Token": "3"}
            body = {
                "project_id": "proj-sha",
                "idempotency_key": "k-sha-bad",
                "route": "route_b",
                "source_manifest": _sample_manifest(),
                "input_files_b64": {
                    "scene.glb": base64.b64encode(glb_bytes).decode("ascii"),
                    "cam_0.png": base64.b64encode(b"tampered-frame-bytes").decode("ascii"),
                },
            }
            resp = client.post("/v1/reconstruct", json=body, headers=hdrs)
            self.assertEqual(resp.status_code, 422, resp.text)
            self.assertIn("FRAME_SHA256_MISMATCH", resp.json()["detail"]["message"])


if __name__ == "__main__":
    unittest.main()
