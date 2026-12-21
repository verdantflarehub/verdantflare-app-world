"""Unit tests for world-capture Route D service (source isolation 422, lease 403, shared PVC staging, jump filter, SPZ v2, dual metrics)."""
from __future__ import annotations

import base64
import hashlib
import io
import json
import sys
import tarfile
from pathlib import Path
from typing import Any

import numpy as np
from fastapi.testclient import TestClient

SERVICE_DIR = Path(__file__).resolve().parents[1]
if str(SERVICE_DIR) not in sys.path:
    sys.path.insert(0, str(SERVICE_DIR))

from main import CaptureManifest, build_capture_manifest, create_app  # noqa: E402
from pipeline import (  # noqa: E402
    _aggregate_held_out_group,
    _classify_held_out_coverage,
    _compute_bbox_alignment,
    _fill_mvs_holes_with_gs_depth,
    _longest_jump_free_segment,
    _read_colmap_mvs_array,
    _run_optional_mono_fill,
    _select_interior_views,
    _write_train_only_patchmatch_cfg,
    resolve_mesh_fill_flags,
)
from spz_v2 import decode_and_verify_spz_v2, encode_gaussians_to_spz_v2  # noqa: E402


def _make_frames_and_manifest(
    *,
    num_frames: int = 10,
    held_out_indices: set[int] | None = None,
    source_override: dict[int, str] | None = None,
    purpose_override: dict[int, str] | None = None,
    path_override: dict[int, str] | None = None,
) -> tuple[dict[str, Any], dict[str, bytes]]:
    held = held_out_indices if held_out_indices is not None else {0, 2, 4, 6, 8}
    frames = []
    blobs: dict[str, bytes] = {}
    for i in range(num_frames):
        raw = f"fake-jpeg-bytes-{i:04d}".encode("utf-8")
        rel = (path_override or {}).get(i, f"frames/img_{i:04d}.jpg")
        blobs[rel] = raw
        entry: dict[str, Any] = {
            "frame_id": f"img_{i:04d}",
            "source": (source_override or {}).get(i, "real_capture"),
            "route": "route_d",
            "purpose": (purpose_override or {}).get(i, "reconstruction"),
            "sha256": hashlib.sha256(raw).hexdigest(),
            "path": rel,
            "timestamp_sec": float(i) * 0.5,
            "held_out": i in held,
        }
        frames.append(entry)
    manifest = {
        "route": "route_d",
        "units": "meters",
        "scene_name": "unit_test_room",
        "train_steps": 30000,
        "frames": frames,
    }
    return manifest, blobs


def _make_tar_bytes(blobs: dict[str, bytes]) -> bytes:
    buf = io.BytesIO()
    with tarfile.open(fileobj=buf, mode="w") as tf:
        for rel, data in blobs.items():
            info = tarfile.TarInfo(name=rel)
            info.size = len(data)
            tf.addfile(info, io.BytesIO(data))
    return buf.getvalue()


def _fake_runner(manifest: CaptureManifest, inputs_dir: Path, out_dir: Path) -> dict[str, Any]:
    spz_path = out_dir / "scene.spz"
    n = 16
    spz_meta = encode_gaussians_to_spz_v2(
        xyz=np.zeros((n, 3), dtype=np.float32),
        opacities_01=np.full(n, 0.8, dtype=np.float32),
        rgb_01=np.full((n, 3), 0.5, dtype=np.float32),
        log_scales=np.full((n, 3), -3.0, dtype=np.float32),
        quats_wxyz=np.tile(np.array([1.0, 0.0, 0.0, 0.0], dtype=np.float32), (n, 1)),
        spz_path=spz_path,
    )
    decode_and_verify_spz_v2(spz_path)
    glb_path = out_dir / "scene_raw.glb"
    glb_path.write_bytes(b"glTF\x02\x00\x00\x00\x14\x00\x00\x00\x00\x00\x00\x00JSON")
    audit = {
        "route": "route_d",
        "sfm_same_submodel": True,
        "train_metrics": {"count": 5, "mean_psnr_db": 24.5, "median_psnr_db": 24.6, "mean_ssim": 0.90, "mean_lpips": 0.21},
        "held_out_metrics": {"count": 5, "mean_psnr_raw_db": 19.8, "mean_psnr_exp_db": 20.3, "median_psnr_db": 20.1, "mean_ssim": 0.81, "mean_lpips": 0.31, "max_empty_pixel_ratio": 0.0},
    }
    audit_path = out_dir / "capture_audit.json"
    audit_path.write_text(json.dumps(audit), encoding="utf-8")
    return {
        "engine_version": "glomap-gsplat-v1.5.3-capture-5090",
        "purpose": "real_capture_experimental",
        "elapsed_sec": 1.2,
        "peak_vram_mib": 5038.0,
        "mean_held_out_psnr": 19.8,
        "max_empty_pixel_ratio": 0.0,
        "exported_gaussians": n,
        "spz_bytes": spz_meta["spz_bytes"],
        "spz_sha256": spz_meta["sha256"],
        "capture_audit": audit,
        "files": [
            {"path": "scene.spz", "role": "world_splat", "mime": "model/spz", "size": spz_meta["spz_bytes"], "sha256": spz_meta["sha256"]},
            {"path": "scene_raw.glb", "role": "mesh_draft", "mime": "model/gltf-binary", "size": glb_path.stat().st_size, "sha256": hashlib.sha256(glb_path.read_bytes()).hexdigest()},
            {"path": "capture_audit.json", "role": "supporting", "mime": "application/json", "size": audit_path.stat().st_size, "sha256": hashlib.sha256(audit_path.read_bytes()).hexdigest()},
        ],
    }


def test_health_and_lease_required(tmp_path: Path) -> None:
    app = create_app(workspace_root=tmp_path, runner=_fake_runner, require_lease=True)
    cli = TestClient(app)
    h = cli.get("/health")
    assert h.status_code == 200
    assert h.json()["engine_route"] == "route_d"
    assert h.json()["peak_budget_mib"] == 10240

    manifest, blobs = _make_frames_and_manifest()
    r = cli.post("/v1/reconstruct", json={
        "project_id": "proj-1",
        "idempotency_key": "idem-no-lease",
        "route": "route_d",
        "source_manifest": manifest,
        "input_files_b64": {"bundle.tar": base64.b64encode(_make_tar_bytes(blobs)).decode("ascii")},
    })
    assert r.status_code == 403
    assert r.json()["detail"]["code"] == "LEASE_REQUIRED"

    r2 = cli.post(
        "/v1/reconstruct",
        headers={"X-Vf-Gpu-Lease-Id": "lease-1", "X-Vf-Gpu-Fencing-Token": "0"},
        json={
            "project_id": "proj-1",
            "idempotency_key": "idem-bad-ft",
            "route": "route_d",
            "source_manifest": manifest,
        },
    )
    assert r2.status_code == 403
    assert r2.json()["detail"]["code"] == "FENCING_TOKEN_INVALID"


def test_source_isolation_rejects_non_real_capture_and_route_c_with_422(tmp_path: Path) -> None:
    app = create_app(workspace_root=tmp_path, runner=_fake_runner, require_lease=False)
    cli = TestClient(app)

    # 1. Cycles source rejected
    m_cycles, b_cycles = _make_frames_and_manifest(source_override={1: "cycles_native_path_traced"})
    r = cli.post("/v1/reconstruct", json={"project_id": "p", "idempotency_key": "k1", "route": "route_d", "source_manifest": m_cycles})
    assert r.status_code == 422
    assert r.json()["detail"]["code"] == "INVALID_SOURCE_MANIFEST"

    # 2. Route C / display_only purpose rejected
    m_disp, _ = _make_frames_and_manifest(purpose_override={2: "display_only"})
    r2 = cli.post("/v1/reconstruct", json={"project_id": "p", "idempotency_key": "k2", "route": "route_d", "source_manifest": m_disp})
    assert r2.status_code == 422
    assert r2.json()["detail"]["code"] == "INVALID_SOURCE_MANIFEST"

    # 3. wdlss5_ path contamination rejected
    m_dlss, _ = _make_frames_and_manifest(path_override={3: "frames/wdlss5_frame_03.png"})
    r3 = cli.post("/v1/reconstruct", json={"project_id": "p", "idempotency_key": "k3", "route": "route_d", "source_manifest": m_dlss})
    assert r3.status_code == 422
    assert r3.json()["detail"]["code"] == "INVALID_SOURCE_MANIFEST"

    # 4. Fewer than 5 held_out frames rejected
    m_few_held, _ = _make_frames_and_manifest(held_out_indices={0, 1, 2, 3})
    r4 = cli.post("/v1/reconstruct", json={"project_id": "p", "idempotency_key": "k4", "route": "route_d", "source_manifest": m_few_held})
    assert r4.status_code == 422
    assert r4.json()["detail"]["code"] == "INVALID_SOURCE_MANIFEST"

    # 5. SHA-256 mismatch rejected with 422 INVALID_SOURCE_MANIFEST
    m_sha, b_sha = _make_frames_and_manifest()
    b_sha["frames/img_0000.jpg"] = b"tampered-bytes"
    r5 = cli.post("/v1/reconstruct", json={
        "project_id": "p",
        "idempotency_key": "k5",
        "route": "route_d",
        "source_manifest": m_sha,
        "input_files_b64": {"bundle.tar": base64.b64encode(_make_tar_bytes(b_sha)).decode("ascii")},
    })
    assert r5.status_code == 422
    assert r5.json()["detail"]["code"] == "INVALID_SOURCE_MANIFEST"

    # 6. train_steps < 1500 (e.g. 500 which skips refine_start_iter=500) rejected with 422
    m_low_steps, _ = _make_frames_and_manifest()
    m_low_steps["train_steps"] = 500
    r6 = cli.post("/v1/reconstruct", json={
        "project_id": "p",
        "idempotency_key": "k6",
        "route": "route_d",
        "source_manifest": m_low_steps,
    })
    assert r6.status_code == 422
    assert r6.json()["detail"]["code"] == "INVALID_SOURCE_MANIFEST"


def test_shared_pvc_staging_and_experimental_dual_metrics_delivery(tmp_path: Path) -> None:
    app = create_app(workspace_root=tmp_path, runner=_fake_runner, require_lease=True, min_psnr=0.0)
    cli = TestClient(app)

    manifest, blobs = _make_frames_and_manifest()
    # Stage tar shard in shared PVC directory (world-capture-inputs/<job_id>)
    job_shared = tmp_path / "world-capture-inputs" / "job-abc-123"
    job_shared.mkdir(parents=True, exist_ok=True)
    (job_shared / "frames_000.tar").write_bytes(_make_tar_bytes(blobs))

    # Block shared_inputs_dir traversal
    r_bad = cli.post(
        "/v1/reconstruct",
        headers={"X-Vf-Gpu-Lease-Id": "lease-1", "X-Vf-Gpu-Fencing-Token": "7"},
        json={
            "project_id": "proj-1",
            "idempotency_key": "idem-bad-dir",
            "route": "route_d",
            "source_manifest": manifest,
            "shared_inputs_dir": "world-capture-inputs/../escape",
        },
    )
    assert r_bad.status_code == 422

    # Valid shared PVC execution (even though PSNR=19.8 < 26, experimental min_psnr=0.0 records without blocking)
    r_ok = cli.post(
        "/v1/reconstruct",
        headers={"X-Vf-Gpu-Lease-Id": "lease-1", "X-Vf-Gpu-Fencing-Token": "7"},
        json={
            "project_id": "proj-1",
            "idempotency_key": "idem-ok-1",
            "route": "route_d",
            "source_manifest": manifest,
            "shared_inputs_dir": "world-capture-inputs/job-abc-123",
        },
    )
    assert r_ok.status_code == 200, r_ok.text
    doc = r_ok.json()
    assert doc["route"] == "route_d"
    assert doc["status"] == "completed"
    audit = doc["result"]["capture_audit"]
    assert audit["sfm_same_submodel"] is True
    assert audit["train_metrics"]["mean_psnr_db"] == 24.5
    assert audit["held_out_metrics"]["mean_psnr_raw_db"] == 19.8
    roles = {f["path"]: f["role"] for f in doc["result"]["files"]}
    assert roles["scene_raw.glb"] == "mesh_draft"
    assert roles["scene.spz"] == "world_splat"

    # Download SPZ and verify bytes
    tid = doc["task_id"]
    dl = cli.get(f"/v1/tasks/{tid}/files/scene.spz", headers={"X-Project-Id": "proj-1"})
    assert dl.status_code == 200
    assert len(dl.content) == doc["result"]["spz_bytes"]


def test_jump_free_segment_splits_glomap_translation_spikes() -> None:
    # 4 frames normal -> huge jump -> 12 frames normal
    pts = []
    for i in range(4):
        pts.append((f"f_{i:02d}", i, np.array([i * 0.1, 0.0, 0.0])))
    for i in range(4, 16):
        pts.append((f"f_{i:02d}", i, np.array([50.0 + (i - 4) * 0.1, 0.0, 0.0])))
    seg, stats = _longest_jump_free_segment(pts)
    assert stats["jumps_detected"] == 1
    assert len(seg) == 12
    assert seg[0][0] == "f_04"
    assert seg[-1][0] == "f_15"


def test_build_capture_manifest_excludes_boundary_by_default_and_configurable() -> None:
    specs = [
        {
            "frame_id": f"img_{i:04d}",
            "sha256": hashlib.sha256(f"f{i}".encode()).hexdigest(),
            "path": f"frames/img_{i:04d}.jpg",
            "timestamp_sec": i * 0.5,
        }
        for i in range(60)
    ]
    m_def = build_capture_manifest(specs, held_out_every=8, held_out_offset=0, held_out_boundary_margin=5)
    assert m_def["exclude_boundary_held_out"] is True
    held_def = [i for i, f in enumerate(m_def["frames"]) if f["held_out"]]
    assert all(5 <= i < 55 for i in held_def), f"boundary frames leaked into default held_out: {held_def}"
    assert len(held_def) >= 5
    CaptureManifest.model_validate(m_def)

    m_inc = build_capture_manifest(specs, held_out_every=8, held_out_offset=0, exclude_boundary_held_out=False)
    assert m_inc["exclude_boundary_held_out"] is False
    held_inc = [i for i, f in enumerate(m_inc["frames"]) if f["held_out"]]
    assert 0 in held_inc and 56 in held_inc


def test_classify_held_out_coverage_and_interior_view_selection() -> None:
    class _Pt2D:
        def __init__(self, pid: int) -> None:
            self.point3D_id = pid

        def has_point3D(self) -> bool:
            return self.point3D_id >= 0

    class _Img:
        def __init__(self, name: str, pids: list[int]) -> None:
            self.name = name
            self.has_pose = True
            self.points2D = [_Pt2D(p) for p in pids]

    class _Rec:
        def __init__(self, imgs: dict[int, _Img]) -> None:
            self.images = imgs

    names = [f"f_{i:03d}.jpg" for i in range(30)]
    imgs = {}
    for i, nm in enumerate(names):
        # Sliding window of 50 shared 3D points across neighboring frames; break covisibility at i=15
        if i == 15:
            pids = list(range(9000, 9040))  # no shared points with neighbors -> unilateral_covisibility
        else:
            pids = list(range(i * 5, i * 5 + 60))
        imgs[i] = _Img(nm, pids)

    held_set = {"f_001.jpg", "f_008.jpg", "f_015.jpg", "f_020.jpg", "f_028.jpg"}
    cov = _classify_held_out_coverage(_Rec(imgs), names, held_set, boundary_margin=5, min_covisible_each_side=3, min_shared_points=30)
    assert cov["f_001.jpg"]["split"] == "extrapolated"
    assert cov["f_001.jpg"]["split_reason"] == "trajectory_start_boundary"
    assert cov["f_028.jpg"]["split"] == "extrapolated"
    assert cov["f_028.jpg"]["split_reason"] == "trajectory_end_boundary"
    assert cov["f_015.jpg"]["split"] == "extrapolated"
    assert cov["f_015.jpg"]["split_reason"] == "unilateral_covisibility"
    assert cov["f_008.jpg"]["split"] == "interpolated"
    assert cov["f_020.jpg"]["split"] == "interpolated"

    agg_int = _aggregate_held_out_group([
        {"frame_id": "f_008.jpg", "psnr_raw_db": 26.0, "psnr_exp_db": 26.5, "ssim": 0.9, "lpips": 0.15, "empty_pixel_ratio": 0.0},
        {"frame_id": "f_020.jpg", "psnr_raw_db": 28.0, "psnr_exp_db": 28.5, "ssim": 0.92, "lpips": 0.12, "empty_pixel_ratio": 0.0},
    ])
    assert agg_int["count"] == 2 and agg_int["mean_psnr_raw_db"] == 27.0
    assert _aggregate_held_out_group([])["count"] == 0

    picks = _select_interior_views([10, 20, 30, 40, 50, 60], list(range(70)), count=3)
    assert len(picks) == 3 and 10 not in picks and 60 not in picks


def test_mesh_method_default_and_mvs_helpers(tmp_path: Path, monkeypatch: Any) -> None:
    # 1. Default mesh_method is colmap_mvs_plane_fill_tsdf (mono OFF by default); explicit opt-in enables mono
    m_raw, _ = _make_frames_and_manifest()
    parsed = CaptureManifest.model_validate(m_raw)
    assert parsed.mesh_method == "colmap_mvs_plane_fill_tsdf"
    assert parsed.enable_mono_depth_fill is False
    assert parsed.mvs_max_image_size == 960
    assert parsed.mvs_gs_fill_min_alpha == 0.95
    assert parsed.mono_fill_max_rel_residual == 0.12
    assert resolve_mesh_fill_flags(parsed) == {
        "enable_gs_fill": False,
        "enable_plane_fill": True,
        "enable_mono_fill": False,
    }

    # Explicit opt-in via boolean switch OR mesh_method="colmap_mvs_plane_mono_tsdf"
    parsed_opt_flag = CaptureManifest.model_validate(dict(m_raw, enable_mono_depth_fill=True))
    assert resolve_mesh_fill_flags(parsed_opt_flag) == {
        "enable_gs_fill": False,
        "enable_plane_fill": True,
        "enable_mono_fill": True,
    }
    parsed_opt_method = CaptureManifest.model_validate(dict(m_raw, mesh_method="colmap_mvs_plane_mono_tsdf"))
    assert resolve_mesh_fill_flags(parsed_opt_method) == {
        "enable_gs_fill": False,
        "enable_plane_fill": True,
        "enable_mono_fill": True,
    }

    # Verify disabled mono path NEVER loads Marigold Depth or UPerNet; enabled path invokes both
    import mesh_fill as mf_mod

    called = {"sky": 0, "mono": 0, "fuse": 0}

    def _boom_sky(*args: Any, **kwargs: Any) -> Any:
        called["sky"] += 1
        raise AssertionError("UPerNet sky model must NOT be loaded when mono fill is disabled")

    def _boom_mono(*args: Any, **kwargs: Any) -> Any:
        called["mono"] += 1
        raise AssertionError("Marigold Depth must NOT be loaded when mono fill is disabled")

    monkeypatch.setattr(mf_mod, "segment_sky_masks", _boom_sky)
    monkeypatch.setattr(mf_mod, "predict_marigold_depths", _boom_mono)
    mono_mesh_off, mono_audit_off = _run_optional_mono_fill(
        enable_mono_fill=False,
        mvs_views_cache=[],
        plus_plane_mesh=None,
        fill_aabb_min=np.zeros(3),
        fill_aabb_max=np.ones(3),
        depth_min=0.1,
        depth_max=5.0,
        voxel_length=0.02,
        trunc_mult=5.0,
        models_dir=tmp_path,
        mono_fill_opts={},
    )
    assert mono_mesh_off is None
    assert mono_audit_off == {"enabled": False}
    assert called == {"sky": 0, "mono": 0, "fuse": 0}

    # Exercise the default export at the old base-only limit, with a doorway.
    import trimesh

    mask = np.ones((4, 10), dtype=bool)
    mask[:, 4:6] = False
    wall = mf_mod._grid_cells_to_mesh(mask, 0, 0, 1, np.zeros(3), *np.eye(3))
    assert len(wall[1]) == 16

    class Base:
        def __init__(self, count: int):
            self.vertices = np.eye(3)
            self.triangles = np.tile([0, 1, 2], (count, 1))

        def simplify_quadric_decimation(self, target: int):
            return Base(target)

        def compute_vertex_normals(self):
            pass

        def has_vertex_colors(self):
            return False

    scene_args = mf_mod.budget_scene(Base(249999), {"wall": wall}, mono_mesh_off)
    path = tmp_path / "default.glb"
    counts = mf_mod.export_tagged_glb_scene(*scene_args, path)
    scene = trimesh.load(path, force="scene", process=False)
    assert sum(len(g.faces) for g in scene.geometry.values()) == counts["total"] <= 250000
    assert counts["plane_wall"] == 16 and counts["mono_depth_fill"] == 0
    assert np.isclose(scene.geometry["plane_patch_wall"].area, 32)
    assert called == {"sky": 0, "mono": 0, "fuse": 0}

    def _stub_sky(view_map: Any, mdir: Any, dilate_px: int = 11) -> tuple[dict[str, Any], float]:
        called["sky"] += 1
        return {}, 0.12

    def _stub_mono(view_map: Any, mdir: Any, denoising_steps: int = 4, processing_resolution: int = 768) -> tuple[dict[str, Any], float]:
        called["mono"] += 1
        return {}, 0.34

    def _stub_fuse(**kwargs: Any) -> tuple[str, dict[str, Any]]:
        called["fuse"] += 1
        return "stub_mono_mesh", {"enabled": True, "patch_triangles": 42}

    monkeypatch.setattr(mf_mod, "segment_sky_masks", _stub_sky)
    monkeypatch.setattr(mf_mod, "predict_marigold_depths", _stub_mono)
    monkeypatch.setattr(mf_mod, "fuse_mono_depth_remaining_holes", _stub_fuse)
    mono_mesh_on, mono_audit_on = _run_optional_mono_fill(
        enable_mono_fill=True,
        mvs_views_cache=[],
        plus_plane_mesh=None,
        fill_aabb_min=np.zeros(3),
        fill_aabb_max=np.ones(3),
        depth_min=0.1,
        depth_max=5.0,
        voxel_length=0.02,
        trunc_mult=5.0,
        models_dir=tmp_path,
        mono_fill_opts={"denoising_steps": 4},
    )
    assert mono_mesh_on == "stub_mono_mesh"
    assert mono_audit_on["enabled"] is True
    assert mono_audit_on["sky_seg_elapsed_sec"] == 0.12
    assert mono_audit_on["marigold_predict_elapsed_sec"] == 0.34
    assert called == {"sky": 1, "mono": 1, "fuse": 1}

    for valid_m in ("colmap_mvs_plane_fill_tsdf", "colmap_mvs_plane_mono_tsdf", "colmap_mvs_tsdf", "colmap_mvs_gs_fill_tsdf", "poisson_3dgs"):
        assert CaptureManifest.model_validate(dict(m_raw, mesh_method=valid_m)).mesh_method == valid_m

    app = create_app(workspace_root=tmp_path, runner=_fake_runner, require_lease=False)
    cli = TestClient(app)
    r_bad = cli.post("/v1/reconstruct", json={
        "project_id": "p",
        "idempotency_key": "k-bad-mesh",
        "route": "route_d",
        "source_manifest": dict(m_raw, mesh_method="unknown_method"),
    })
    assert r_bad.status_code == 422

    # 2. _read_colmap_mvs_array parses <w>&<h>&<c>& + float32 payload
    arr_gt = np.arange(12, dtype="<f4").reshape(3, 4)
    bin_path = tmp_path / "img.jpg.geometric.bin"
    bin_path.write_bytes(b"4&3&1&" + arr_gt.tobytes())
    arr_read = _read_colmap_mvs_array(bin_path)
    assert arr_read.shape == (3, 4)
    assert np.allclose(arr_read, arr_gt)

    # 3. _compute_bbox_alignment exact IoU=1.0 on identical clouds, <1.0 on shifted cloud
    rng = np.random.default_rng(42)
    cloud = rng.uniform(-1.0, 1.0, size=(2000, 3)).astype(np.float32)
    same = _compute_bbox_alignment(cloud, cloud)
    assert same["bbox_iou_3d"] == 1.0
    assert same["centroid_shift_norm"] == 0.0
    assert same["extent_ratio"] == 1.0

    shifted = cloud + np.array([0.5, 0.0, 0.0], dtype=np.float32)
    diff = _compute_bbox_alignment(shifted, cloud)
    assert 0.4 < diff["bbox_iou_3d"] < 0.7
    assert abs(diff["centroid_shift_norm"] - 0.5) < 0.05

    # 4. _write_train_only_patchmatch_cfg excludes held-out frames from ref AND src lines
    class _Pt2D:
        def __init__(self, pid: int) -> None:
            self.point3D_id = pid

        def has_point3D(self) -> bool:
            return self.point3D_id >= 0

    class _Img:
        def __init__(self, name: str, pids: list[int]) -> None:
            self.name = name
            self.has_pose = True
            self.points2D = [_Pt2D(p) for p in pids]

    class _Rec:
        def __init__(self, imgs: dict[int, _Img]) -> None:
            self.images = imgs

    all_names = [f"f_{i:02d}.jpg" for i in range(10)]
    rec = _Rec({i: _Img(nm, list(range(i * 3, i * 3 + 20))) for i, nm in enumerate(all_names)})
    train_names = [nm for i, nm in enumerate(all_names) if i not in (2, 7)]
    undist = tmp_path / "undist"
    cfg_meta = _write_train_only_patchmatch_cfg(undist, rec, train_names, top_k=4)
    assert cfg_meta["ref_views_configured"] == 8
    pm_txt = (undist / "stereo" / "patch-match.cfg").read_text(encoding="utf-8")
    fus_txt = (undist / "stereo" / "fusion.cfg").read_text(encoding="utf-8")
    assert "f_02.jpg" not in pm_txt and "f_07.jpg" not in pm_txt
    assert "f_02.jpg" not in fus_txt and "f_07.jpg" not in fus_txt

    # 5. Keyframe subsampling preserves full max_ref_views even under a 100x camera step jump
    class _JumpImg(_Img):
        def __init__(self, name: str, pids: list[int], pos: list[float]) -> None:
            super().__init__(name, pids)
            self._pos = np.asarray(pos, dtype=np.float64)

        def projection_center(self) -> np.ndarray:
            return self._pos

    jump_names = [f"j_{i:03d}.jpg" for i in range(160)]
    jump_imgs = {}
    for i, nm in enumerate(jump_names):
        x = i * 0.02 if i < 120 else 50.0 + (i - 120) * 0.02
        jump_imgs[i] = _JumpImg(nm, list(range(i * 2, i * 2 + 20)), [x, 0.0, 0.0])
    jump_meta = _write_train_only_patchmatch_cfg(tmp_path / "undist_jump", _Rec(jump_imgs), jump_names, top_k=6, max_ref_views=72)
    assert jump_meta["ref_views_configured"] == 72
    first_half_selected = sum(1 for nm in jump_meta["ref_names"] if int(nm[2:5]) < 120)
    assert first_half_selected >= 40, f"indoor segment starved: {first_half_selected}"


def test_mvs_3dgs_hole_fill_guards_and_multiview_consistency() -> None:
    dh, dw = 60, 80
    K = np.array([[80.0, 0.0, 40.0], [0.0, 80.0, 30.0], [0.0, 0.0, 1.0]], dtype=np.float64)
    c2w = np.eye(4, dtype=np.float64)
    aabb_min = np.array([-5.0, -5.0, 0.2], dtype=np.float64)
    aabb_max = np.array([5.0, 5.0, 5.0], dtype=np.float64)
    static_mask = np.ones((dh, dw), dtype=bool)

    # Left half: valid MVS wall at z=2.0 (40*60=2400 pixels > 500 overlap threshold)
    d_mvs = np.zeros((dh, dw), dtype=np.float32)
    mvs_valid = np.zeros((dh, dw), dtype=bool)
    d_mvs[:, :40] = 2.0
    mvs_valid[:, :40] = True

    # 3DGS agrees on left half (z=2.02, 1% diff) and fills right half with test regions:
    d_gs = np.full((dh, dw), 2.02, dtype=np.float32)
    alpha_gs = np.full((dh, dw), 0.99, dtype=np.float32)
    # Row 0..10 right half: low alpha (0.80 < 0.95) -> MUST reject
    alpha_gs[:10, 40:] = 0.80
    # Row 10..20 right half: near-camera lens plane (z=0.05) -> MUST reject
    d_gs[10:20, 40:] = 0.05
    # Row 20..30 right half: far sky (z=25.0) -> MUST reject
    d_gs[20:30, 40:] = 25.0
    # Row 30..45 right half: consistent wall (z=2.02, alpha=0.99) -> MUST fill
    # Row 45..60 right half: single-view floater (z=1.75 in current view, but neighbor sees z=3.5) -> MUST reject via MV check

    d_gs[45:60, 40:] = 1.75
    d_nb = np.full((dh, dw), 2.02, dtype=np.float32)
    d_nb[45:60, 40:] = 3.50  # disagrees with current view's 1.75 floater!
    nb = {
        "d_gs": d_nb,
        "alpha_gs": np.full((dh, dw), 0.98, dtype=np.float32),
        "K": K,
        "w2c": np.eye(4, dtype=np.float64),
    }

    d_out, fill_mask, info = _fill_mvs_holes_with_gs_depth(
        d_mvs, mvs_valid, d_gs, alpha_gs, static_mask, K, c2w,
        depth_min=0.1, depth_max=6.0, fill_aabb_min=aabb_min, fill_aabb_max=aabb_max,
        min_alpha=0.95, neighbor_views=[nb],
    )
    assert info["accepted"] is True
    assert info["rejected_reason"] is None
    # Valid MVS left half NEVER overwritten
    assert np.allclose(d_out[:, :40], 2.0)
    assert not np.any(fill_mask[:, :40])
    # Low-alpha, near-plane, far-sky, and multiview-inconsistent floater ALL rejected
    assert not np.any(fill_mask[:10, 40:])
    assert not np.any(fill_mask[10:20, 40:])
    assert not np.any(fill_mask[20:30, 40:])
    assert not np.any(fill_mask[45:60, 40:])
    assert info["reject_counts"]["low_alpha"] > 0
    assert info["reject_counts"]["depth_bounds"] > 0
    assert info["reject_counts"]["multiview_inconsistent"] > 0
    # Consistent wall interior (rows 32..43, cols 42..79) IS filled cleanly!
    assert fill_mask[35:42, 45:75].mean() > 0.95
    assert np.allclose(d_out[35:42, 45:75], 2.02)

    # Scale-mismatched view (3DGS depth 2x MVS) MUST reject entire view
    d_out_bad, fill_bad, info_bad = _fill_mvs_holes_with_gs_depth(
        d_mvs, mvs_valid, d_gs * 2.0, alpha_gs, static_mask, K, c2w,
        depth_min=0.1, depth_max=6.0, fill_aabb_min=aabb_min, fill_aabb_max=aabb_max,
    )
    assert info_bad["accepted"] is False
    assert info_bad["rejected_reason"] == "scale_offset_inconsistent"
    assert not np.any(fill_bad)
    assert np.allclose(d_out_bad[:, :40], 2.0)


def test_r6_gravity_ransac_affine_plane_fill_and_tagged_glb(tmp_path: Path) -> None:
    from mesh_fill import (
        estimate_gravity_up_dir,
        export_tagged_glb_scene,
        fit_affine_depth_ransac,
    )

    # 1. Gravity up-dir from OpenCV identity cameras is [0, -1, 0]
    up = estimate_gravity_up_dir([np.eye(4, dtype=np.float64), np.eye(4, dtype=np.float64)])
    assert np.allclose(up, np.array([0.0, -1.0, 0.0]), atol=1e-5)

    # 2. RANSAC affine depth calibration recovers (a=2.5, b=0.8) despite 15% gross outliers
    rng = np.random.default_rng(7)
    d_mono = rng.uniform(0.1, 1.0, size=(60, 80)).astype(np.float32)
    d_mvs = (2.5 * d_mono + 0.8 + rng.normal(0.0, 0.02, size=(60, 80))).astype(np.float32)
    # Corrupt 15% with wild outliers
    corrupt = rng.random((60, 80)) < 0.15
    d_mvs[corrupt] = 18.0
    fit = fit_affine_depth_ransac(d_mono, d_mvs, np.ones((60, 80), dtype=bool), inlier_rel_thr=0.12)
    assert fit["ok"] is True
    assert abs(fit["a"] - 2.5) < 0.15
    assert abs(fit["b"] - 0.8) < 0.10
    assert fit["rel_residual"] < 0.05
    assert fit["corr"] > 0.70

    # Negative correlation rejected
    fit_neg = fit_affine_depth_ransac(d_mono, 5.0 - 2.0 * d_mono, np.ones((60, 80), dtype=bool))
    assert fit_neg["ok"] is False

    # 3. Preferred view stems respected by _select_interior_views
    names = [f"frame_{i:05d}_img_{i:04d}.jpg" for i in range(40)]
    picks = _select_interior_views(
        [4, 8, 12, 16, 20, 24, 28, 32],
        list(range(40)),
        count=3,
        preferred_stems=["img_0012", "img_0024", "img_0028"],
        image_names=names,
    )
    assert picks == [12, 24, 28]

    # 4. Blender-tagged multi-node GLB export preserves distinct node names (when trimesh installed)
    try:
        import trimesh  # type: ignore
    except ImportError:
        return
    class _StubMesh:
        def __init__(self, v: np.ndarray, f: np.ndarray) -> None:
            self.vertices = v
            self.triangles = f
            self.vertex_colors = np.full((len(v), 3), 0.5, dtype=np.float32)

        def has_vertex_colors(self) -> bool:
            return True

    v0 = np.array([[0, 0, 0], [1, 0, 0], [0, 1, 0]], dtype=np.float32)
    f0 = np.array([[0, 1, 2]], dtype=np.int32)
    n0 = np.array([[0, 0, 1], [0, 0, 1], [0, 0, 1]], dtype=np.float32)
    glb = tmp_path / "tagged.glb"
    counts = export_tagged_glb_scene(
        mvs_mesh=_StubMesh(v0, f0),
        plane_patches={
            "floor": (v0 + 2.0, f0, n0),
            "wall": (v0 + 4.0, f0, n0),
            "ceiling": (np.zeros((0, 3), dtype=np.float32), np.zeros((0, 3), dtype=np.int32), np.zeros((0, 3), dtype=np.float32)),
        },
        mono_mesh=_StubMesh(v0 + 6.0, f0),
        glb_path=glb,
    )
    assert counts["mvs_base"] == 1 and counts["plane_floor"] == 1 and counts["plane_wall"] == 1 and counts["mono_depth_fill"] == 1
    loaded = trimesh.load(str(glb))
    assert isinstance(loaded, trimesh.Scene)
    node_names = set(loaded.graph.nodes_geometry)
    assert {"mvs_tsdf_base", "plane_patch_floor", "plane_patch_wall", "mono_depth_patch"}.issubset(node_names)


def test_scene_camera_projects_exported_glb(tmp_path):
    from types import SimpleNamespace as Obj

    import trimesh
    from pipeline import _export_cameras_extrinsics

    T = np.array([[0, -2, 0, 3], [2, 0, 0, -4], [0, 0, 2, 5], [0, 0, 0, 1.]])
    pose = Obj(rotation=Obj(matrix=lambda: np.diag([-1., -1., 1.])),
               translation=np.array([1., 2., -3.]))
    image = Obj(name="held.jpg", has_pose=True, camera_id=1, cam_from_world=pose)
    camera = Obj(width=640, height=480, model=Obj(name="PINHOLE"), params=[400, 420, 320, 240])
    rec = Obj(images={1: image}, cameras={1: camera})
    path = tmp_path / "cameras_extrinsics.json"
    audit = _export_cameras_extrinsics(rec, {image.name}, path, T)
    data = json.loads(path.read_text())
    assert data["world_transform"] == audit == {"colmap_to_scene": T.tolist(), "scale": 2}
    cam = data["cameras"][0]
    assert cam["held_out"] and data["frame"] == "scene"
    raw = np.array(cam["colmap_c2w_opencv"]).reshape(4, 4)
    np.testing.assert_allclose(raw[:3, 3], [1, 2, 3])
    scene = np.array(cam["c2w_opencv"]).reshape(4, 4)
    np.testing.assert_allclose(scene[:3, :3].T @ scene[:3, :3], np.eye(3))
    # COLMAP points (1,2,7), (0,2,7), (1,1,8) transformed independently.
    glb = tmp_path / "scene_raw.glb"
    trimesh.Trimesh([[-1, -2, 19], [-1, -4, 19], [1, -2, 21]], [[0, 1, 2]],
                    process=False).export(str(glb))
    points = trimesh.load(str(glb), force="mesh", process=False).vertices
    xyz = (points - scene[:3, 3]) @ scene[:3, :3]
    fx, fy, cx, cy = cam["params"]
    pixels = xyz[:, :2] / xyz[:, 2:] * [fx, fy] + [cx, cy]
    np.testing.assert_allclose(pixels, [[320, 240], [420, 240], [320, 324]])


def test_all_submodels_inventory(monkeypatch):
    import pipeline
    names = [str(i) for i in range(24)]
    trajectory = [(name, i, np.array([i * .1 + (8 if i >= 12 else 0), 0, 0]))
                  for i, name in enumerate(names)]
    monkeypatch.setattr(pipeline, "_camera_centers_ordered", lambda rec, names: rec)
    chosen = dict(recs={7: trajectory, 3: trajectory[:4]}, submodel_id=7,
                  solver="glomap", keep_set=set(names[:12]))
    rows = list(pipeline._inventory(chosen, names, set(names[::2])))
    assert [(r["model"], len(r["indices"])) for r in rows] == [(3, 4), (7, 12), (7, 12)]
    assert rows[0]["status"] == "insufficient_views"
    assert [r["primary"] for r in rows] == [False, True, False]
    assert all(r["registration"] == "unregistered" and r["scene_to_apartment"] is None for r in rows)
    assert pipeline._longest_jump_free_segment(trajectory)[0] == trajectory[:12]
    from main import CaptureManifest
    assert CaptureManifest.model_fields["all_submodels"].default is False


def test_segment_exit_preserves_prior_and_later_deliveries(tmp_path, monkeypatch):
    import pipeline
    import subprocess
    import time
    from types import SimpleNamespace

    names = [str(i) for i in range(30)]
    trajectory = [(name, i, np.array([i * .1 + (i // 10) * 8, 0, 0]))
                  for i, name in enumerate(names)]
    monkeypatch.setattr(pipeline, "_camera_centers_ordered", lambda rec, names: rec)
    monkeypatch.setattr(pipeline, "_save_sparse", lambda *args: None)
    chosen = dict(recs={1: trajectory}, submodel_id=1, submodel_count=1,
                  solver="glomap", keep_set=set(names[:10]))
    manifest = SimpleNamespace(model_dump=lambda: {}, frames=[
        SimpleNamespace(frame_id=n, timestamp_sec=i) for i, n in enumerate(names)])
    args = (manifest, None, names, set(names[::2]), None, {}, tmp_path, SimpleNamespace(peak_mib=3))

    def execute(path, timeout):
        if path.parent.name == "0001":
            subprocess.run([sys.executable, "-c", "import os; os._exit(17)"], check=True)
        (path.parent / "scene_raw.glb").write_bytes(b"test")
        return dict(files=[dict(path="scene_raw.glb")], capture_audit=dict(world_transform={}),
                    elapsed_sec=1, peak_vram_mib=2)

    monkeypatch.setattr(pipeline, "_execute_segment", execute)
    result = pipeline._run_all(chosen, tmp_path, args, time.perf_counter())
    rows = json.loads((tmp_path / "submodels/index.json").read_bytes())["segments"]
    assert [r["status"] for r in rows] == ["ok", "failed", "ok"]
    assert rows[1]["exitcode"] == 17 and rows[1]["retryable"]
    assert result["files"][0]["path"] == "scene_raw.glb"
    assert result["peak_vram_mib"] == 3
