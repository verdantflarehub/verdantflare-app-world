"""Isolated GPU worker pipeline for Route D (world-capture).

Stages:
  D3 (optional): Offline DeepLabV3-ResNet101 dynamic person masking
  D1: pycolmap GLOMAP Global (with COLMAP incremental fallback) + largest single
      submodel + jump-free continuity audit + strict same-submodel held-out check
  D2 (optional): Multi-view triangulated points3D metric scale calibration
  D4: Official gsplat v1.5.3 simple_trainer.py (default strategy, 30,000 steps)
      + SPZ v2 export + dual train/held-out metrics + GT|Render comparisons
  D5: M2 Mesh Draft (3DGS Expected-Depth + Open3D Screened Poisson -> scene_raw.glb)
      + held-out overlay edge misalignment measurement
  D6 (optional): Offline commercial-allowed delighting (Marigold IID Appearance /
      Lighting, StableDelight, Baked Shading Division) + 2-light relighting
  D7: Complete capture_audit.json + deliverables manifest
"""
from __future__ import annotations

import base64
import gc
import hashlib
import io
import json
import math
import os
import shutil
import statistics
import subprocess
import sys
import threading
import time
from pathlib import Path
from typing import Any

import numpy as np
from PIL import Image

from spz_v2 import decode_and_verify_spz_v2, encode_gaussians_to_spz_v2


def _sha256_file(path: Path) -> str:
    h = hashlib.sha256()
    with path.open("rb") as f:
        for chunk in iter(lambda: f.read(1 << 20), b""):
            h.update(chunk)
    return h.hexdigest()


class _VRAMTracker:
    """Polls nvidia-smi in a background thread to record real process-wide peak VRAM (MiB)."""

    def __init__(self, interval: float = 0.5) -> None:
        self.interval = interval
        self.peak_mib = 0.0
        self._stop = threading.Event()
        self._thread: threading.Thread | None = None

    def _poll(self) -> None:
        while not self._stop.is_set():
            try:
                out = subprocess.check_output(
                    ["nvidia-smi", "--query-gpu=memory.used", "--format=csv,noheader,nounits"],
                    stderr=subprocess.DEVNULL,
                    text=True,
                    timeout=3,
                )
                vals = [float(x.strip()) for x in out.splitlines() if x.strip()]
                if vals:
                    self.peak_mib = max(self.peak_mib, max(vals))
            except Exception:
                pass
            self._stop.wait(self.interval)

    def __enter__(self) -> "_VRAMTracker":
        self._stop.clear()
        self._thread = threading.Thread(target=self._poll, daemon=True)
        self._thread.start()
        return self

    def __exit__(self, *exc: Any) -> None:
        self._stop.set()
        if self._thread is not None:
            self._thread.join(timeout=2)


def _camera_centers_ordered(rec: Any, ordered_names: list[str]) -> list[tuple[str, int, np.ndarray]]:
    by_name: dict[str, tuple[int, np.ndarray]] = {}
    for iid, im in rec.images.items():
        if not im.has_pose:
            continue
        pose = im.cam_from_world() if callable(im.cam_from_world) else im.cam_from_world
        R = np.asarray(pose.rotation.matrix(), dtype=np.float64)
        t = np.asarray(pose.translation, dtype=np.float64)
        center = -R.T @ t
        by_name[im.name] = (iid, center)
    out: list[tuple[str, int, np.ndarray]] = []
    for name in ordered_names:
        if name in by_name:
            iid, c = by_name[name]
            out.append((name, iid, c))
    return out


def _jump_segments(ordered):
    """Split registered cameras using the legacy translation threshold."""
    if len(ordered) <= 2:
        return [ordered], 0, 0.0, 0.0
    steps = [float(np.linalg.norm(ordered[i + 1][2] - ordered[i][2])) for i in range(len(ordered) - 1)]
    pos_steps = [s for s in steps if s > 1e-6]
    med_step = float(statistics.median(pos_steps)) if pos_steps else 0.1
    thresh = max(12.0 * med_step, 1.5)

    segments: list[list[tuple[str, int, np.ndarray]]] = [[ordered[0]]]
    jumps = 0
    for i, s in enumerate(steps):
        if s > thresh:
            jumps += 1
            segments.append([ordered[i + 1]])
        else:
            segments[-1].append(ordered[i + 1])

    return segments, jumps, thresh, med_step


def _longest_jump_free_segment(ordered: list[tuple[str, int, np.ndarray]]) -> tuple[list[tuple[str, int, np.ndarray]], dict[str, Any]]:
    if len(ordered) <= 2:
        return ordered, {"total_registered": len(ordered), "jumps_detected": 0, "max_step": 0.0, "median_step": 0.0}
    segments, jumps, thresh, med_step = _jump_segments(ordered)
    best = max(segments, key=len)
    best_steps = [float(np.linalg.norm(best[i + 1][2] - best[i][2])) for i in range(len(best) - 1)]
    return best, {
        "total_registered": len(ordered),
        "segment_length": len(best),
        "jumps_detected": jumps,
        "jump_threshold": round(thresh, 4),
        "median_step": round(med_step, 4),
        "max_step": round(max(best_steps) if best_steps else 0.0, 4),
    }


def _deregister_outside_names(rec: Any, keep_names: set[str]) -> None:
    """Prune images outside the chosen jump-free segment using pycolmap 4.2 API."""
    to_drop = [im for im in rec.images.values() if im.has_pose and im.name not in keep_names]
    for im in to_drop:
        if hasattr(rec, "deregister_frame") and hasattr(im, "frame_id"):
            rec.deregister_frame(im.frame_id)
        elif hasattr(rec, "deregister_image"):
            rec.deregister_image(im.image_id)


def _run_person_masks(images_dir: Path, masks_dir: Path, ordered_names: list[str], models_dir: Path) -> dict[str, Any]:
    """D3: Offline DeepLabV3-ResNet101 person segmentation (1=static, 0=person)."""
    import cv2
    import torch
    import torchvision
    from torchvision import transforms

    t0 = time.perf_counter()
    masks_dir.mkdir(parents=True, exist_ok=True)
    weights_path = models_dir / "torchvision" / "deeplabv3_resnet101_coco.pth"
    model = torchvision.models.segmentation.deeplabv3_resnet101(weights=None, weights_backbone=None)
    if weights_path.is_file():
        sd = torch.load(str(weights_path), map_location="cpu", weights_only=True)
        model.load_state_dict(sd, strict=False)
    else:
        raise RuntimeError(f"OFFLINE_WEIGHT_MISSING: {weights_path}")

    device = torch.device("cuda")
    model.eval().to(device)
    tfm = transforms.Compose([
        transforms.ToTensor(),
        transforms.Normalize(mean=[0.485, 0.456, 0.406], std=[0.229, 0.224, 0.225]),
    ])
    kernel = cv2.getStructuringElement(cv2.MORPH_ELLIPSE, (31, 31))
    person_frames = 0
    ratios: list[float] = []

    with torch.no_grad():
        for name in ordered_names:
            im = Image.open(images_dir / name).convert("RGB")
            orig_w, orig_h = im.size
            scale = min(1.0, 640.0 / max(orig_w, orig_h))
            im_small = im.resize((max(32, int(orig_w * scale)), max(32, int(orig_h * scale))), Image.Resampling.BILINEAR)
            inp = tfm(im_small).unsqueeze(0).to(device)
            pred = model(inp)["out"][0].argmax(0).byte().cpu().numpy()
            person_small = (pred == 15).astype(np.uint8) * 255
            person_full = cv2.resize(person_small, (orig_w, orig_h), interpolation=cv2.INTER_NEAREST)
            person_dil = cv2.dilate(person_full, kernel, iterations=1)
            ratio = float((person_dil > 127).mean())
            ratios.append(ratio)
            if ratio > 0.001:
                person_frames += 1
            static_mask = np.where(person_dil > 127, 0, 255).astype(np.uint8)
            cv2.imwrite(str(masks_dir / f"{name}.png"), static_mask)

    del model
    gc.collect()
    torch.cuda.empty_cache()
    return {
        "enabled": True,
        "model": "torchvision/deeplabv3_resnet101",
        "license": "BSD-3-Clause",
        "frames_processed": len(ordered_names),
        "frames_with_person": person_frames,
        "mean_person_ratio": round(float(np.mean(ratios)) if ratios else 0.0, 4),
        "max_person_ratio": round(float(np.max(ratios)) if ratios else 0.0, 4),
        "elapsed_sec": round(time.perf_counter() - t0, 2),
    }


def _run_sfm(
    images_dir: Path,
    sfm_dir: Path,
    ordered_names: list[str],
    held_out_names: set[str],
    overlap: int,
    masks_dir: Path | None,
    exclude_boundary_held_out: bool = True,
    boundary_margin: int = 5,
) -> dict[str, Any]:
    """D1: GLOMAP Global (with COLMAP incremental fallback) + largest jump-free single submodel."""
    import pycolmap

    t0 = time.perf_counter()
    sfm_dir.mkdir(parents=True, exist_ok=True)
    db_path = sfm_dir / "database.db"
    if db_path.exists():
        db_path.unlink()

    reader_opts = pycolmap.ImageReaderOptions()
    reader_opts.camera_model = 'OPENCV'
    if masks_dir is not None and masks_dir.is_dir():
        reader_opts.mask_path = str(masks_dir)

    ext_opts = pycolmap.FeatureExtractionOptions()
    ext_opts.use_gpu = False
    ext_opts.sift.max_num_features = 8192

    pycolmap.extract_features(
        database_path=str(db_path),
        image_path=str(images_dir),
        camera_mode=pycolmap.CameraMode.SINGLE,

        reader_options=reader_opts,
        extraction_options=ext_opts,
    )

    match_opts = pycolmap.FeatureMatchingOptions()
    match_opts.use_gpu = False
    seq_opts = pycolmap.SequentialPairingOptions()
    seq_opts.overlap = overlap
    seq_opts.quadratic_overlap = True

    pycolmap.match_sequential(
        database_path=str(db_path),
        pairing_options=seq_opts,
        matching_options=match_opts,
    )

    def _eval_candidate(name: str, recs: dict[int, Any]) -> dict[str, Any] | None:
        if not recs:
            return None
        best_id, best_rec = max(recs.items(), key=lambda kv: kv[1].num_reg_images())
        ordered = _camera_centers_ordered(best_rec, ordered_names)
        seg, seg_stats = _longest_jump_free_segment(ordered)
        keep_set = {x[0] for x in seg}
        held_in_seg = [n for n in ordered_names if n in keep_set and n in held_out_names]
        train_in_seg = [n for n in ordered_names if n in keep_set and n not in held_out_names]
        return {
            "solver": name,
            "submodel_id": int(best_id),
            "submodel_count": len(recs),
            "recs": recs,
            "rec": best_rec,
            "keep_set": keep_set,
            "held_in_seg": held_in_seg,
            "train_in_seg": train_in_seg,
            "seg_stats": seg_stats,
            "reproj_error_px": round(float(best_rec.compute_mean_reprojection_error()), 4) if best_rec.num_points3D() > 0 else 99.0,
            "num_points3d": int(best_rec.num_points3D()),
        }

    glomap_out = sfm_dir / "glomap_sparse"
    glomap_out.mkdir(exist_ok=True)
    glomap_cand = None
    try:
        gm_recs = pycolmap.global_mapping(str(db_path), str(images_dir), str(glomap_out))
        glomap_cand = _eval_candidate("glomap", gm_recs)
    except Exception:
        glomap_cand = None

    chosen = glomap_cand
    # Fallback to COLMAP incremental if GLOMAP failed or had >3 jumps or <50% contiguous retention
    need_fallback = (
        chosen is None
        or chosen["seg_stats"]["jumps_detected"] > 3
        or len(chosen["keep_set"]) < max(10, int(0.5 * len(ordered_names)))
        or len(chosen["held_in_seg"]) < 5
    )
    colmap_cand = None
    if need_fallback:
        colmap_out = sfm_dir / "colmap_sparse"
        colmap_out.mkdir(exist_ok=True)
        try:
            cm_recs = pycolmap.incremental_mapping(str(db_path), str(images_dir), str(colmap_out))
            colmap_cand = _eval_candidate("colmap_incremental", cm_recs)
        except Exception:
            colmap_cand = None
        if colmap_cand is not None:
            if chosen is None:
                chosen = colmap_cand
            else:
                # Prefer candidate with >=1 held-out and larger jump-free segment (tie-break: fewer jumps)
                c_score = (len(colmap_cand["held_in_seg"]) >= 5, len(colmap_cand["keep_set"]), -colmap_cand["seg_stats"]["jumps_detected"])
                g_score = (len(chosen["held_in_seg"]) >= 5, len(chosen["keep_set"]), -chosen["seg_stats"]["jumps_detected"])
                if c_score > g_score:
                    chosen = colmap_cand

    if chosen is None:
        raise ValueError("SFM_SUBMODEL_INSUFFICIENT: solver=none train=0 held_out=0")
    return chosen


def _prepare_segment(chosen, images_dir, sfm_dir, ordered_names, held_out_names,
                     masks_dir, exclude_boundary_held_out, boundary_margin, t0):
    import pycolmap

    sfm_dir.mkdir(parents=True, exist_ok=True)
    if chosen is None or len(chosen["train_in_seg"]) < 5 or len(chosen["held_in_seg"]) < 5:
        raise ValueError(
            f"SFM_SUBMODEL_INSUFFICIENT: solver={chosen['solver'] if chosen else 'none'} "
            f"train={len(chosen['train_in_seg']) if chosen else 0} held_out={len(chosen['held_in_seg']) if chosen else 0}"
        )

    rec = chosen["rec"]
    keep_set: set[str] = chosen["keep_set"]
    _deregister_outside_names(rec, keep_set)

    pruned_sparse = sfm_dir / "pruned_sparse"
    pruned_sparse.mkdir(exist_ok=True)
    rec.write(str(pruned_sparse))

    undist_dir = sfm_dir / "undistorted"
    undist_dir.mkdir(exist_ok=True)
    pycolmap.undistort_images(str(undist_dir), str(pruned_sparse), str(images_dir))

    # Write explicit held_out_list.txt so official gsplat simple_trainer splits train/val identically
    held_in_seg: list[str] = list(chosen["held_in_seg"])
    train_in_seg: list[str] = list(chosen["train_in_seg"])
    seg_ordered = [n for n in ordered_names if n in keep_set]
    demoted_boundary_held: list[str] = []
    if exclude_boundary_held_out and boundary_margin > 0 and len(seg_ordered) > 2 * boundary_margin:
        interior_set = set(seg_ordered[boundary_margin : len(seg_ordered) - boundary_margin])
        interior_held = [n for n in held_in_seg if n in interior_set]
        if len(interior_held) >= 5:
            demoted_boundary_held = [n for n in held_in_seg if n not in interior_set]
            held_in_seg = interior_held
            held_in_seg_set = set(held_in_seg)
            train_in_seg = [n for n in seg_ordered if n not in held_in_seg_set]
    (undist_dir / "held_out_list.txt").write_text("\n".join(held_in_seg) + "\n", encoding="utf-8")

    if masks_dir is not None and masks_dir.is_dir():
        dst_masks = undist_dir / "masks"
        dst_masks.mkdir(exist_ok=True)
        for n in keep_set:
            src_m = masks_dir / f"{n}.png"
            if src_m.is_file():
                shutil.copy2(src_m, dst_masks / f"{n}.png")

    undist_rec = pycolmap.Reconstruction(str(undist_dir / "sparse"))
    excluded_held = sorted(n for n in held_out_names if n not in keep_set)

    sfm_audit = {
        "solver": chosen["solver"],
        "license": "BSD-3-Clause",
        "submodel_count": chosen["submodel_count"],
        "selected_submodel_id": chosen["submodel_id"],
        "total_input_frames": len(ordered_names),
        "registered_before_jump_prune": chosen["seg_stats"]["total_registered"],
        "surviving_single_submodel_frames": len(keep_set),
        "registration_ratio": round(len(keep_set) / max(len(ordered_names), 1), 4),
        "train_frames_in_submodel": len(train_in_seg),
        "held_out_frames_in_submodel": len(held_in_seg),
        "excluded_held_out_frames": excluded_held,
        "demoted_boundary_held_out_frames": demoted_boundary_held,
        "same_submodel_verified": True,
        "jumps_detected": chosen["seg_stats"]["jumps_detected"],
        "max_step_after_prune": chosen["seg_stats"]["max_step"],
        "mean_reprojection_error_px": round(float(undist_rec.compute_mean_reprojection_error()), 4) if undist_rec.num_points3D() > 0 else chosen["reproj_error_px"],
        "num_points3d": int(undist_rec.num_points3D()),
        "elapsed_sec": round(time.perf_counter() - t0, 2),
    }
    return undist_dir, sfm_audit, train_in_seg, held_in_seg, undist_rec


def _export_cameras_extrinsics(undist_rec: Any, held_out_set: set[str], out_path: Path,
                               transform: np.ndarray) -> dict[str, Any]:
    # gsplat maps points by a similarity, but a camera basis must stay rigid.
    T = np.asarray(transform, dtype=np.float64)
    if (T.shape != (4, 4) or not np.isfinite(T).all()
            or not np.allclose(T[3], [0, 0, 0, 1])):
        raise ValueError("Invalid COLMAP-to-scene transform")
    scale = float(np.linalg.norm(T[:3, 0]))
    if scale <= 0:
        raise ValueError("Invalid scene scale")
    rotation = T[:3, :3] / scale
    if not np.allclose(rotation.T @ rotation, np.eye(3), atol=1e-5) or np.linalg.det(rotation) < 0:
        raise ValueError("Expected a proper similarity transform")
    world = {"colmap_to_scene": T.tolist(), "scale": scale}
    cams = []
    for iid, im in sorted(undist_rec.images.items(), key=lambda kv: kv[1].name):
        if not im.has_pose:
            continue
        cam = undist_rec.cameras[im.camera_id]
        pose = im.cam_from_world() if callable(im.cam_from_world) else im.cam_from_world
        R = np.asarray(pose.rotation.matrix(), dtype=np.float64)
        t = np.asarray(pose.translation, dtype=np.float64)
        w2c = np.eye(4, dtype=np.float64)
        w2c[:3, :3] = R
        w2c[:3, 3] = t
        c2w = np.linalg.inv(w2c)
        scene_pose = T @ c2w
        scene_pose[:3, :3] = rotation @ c2w[:3, :3]
        cams.append({
            "name": im.name,
            "held_out": im.name in held_out_set,
            "width": int(cam.width),
            "height": int(cam.height),
            "model": cam.model.name,
            "params": [float(x) for x in cam.params],
            "c2w_opencv": scene_pose.ravel().tolist(),
            "colmap_c2w_opencv": c2w.ravel().tolist(),
        })
    out_path.write_text(json.dumps({
        "convention": "opencv", "frame": "scene", "world_transform": world,
        "cameras": cams,
    }, indent=2, allow_nan=False), encoding="utf-8")
    return world


def _calibrate_metric_scale(undist_rec: Any, scale_hints: list[dict[str, Any]]) -> dict[str, Any]:
    """D2: Multi-view triangulated points3D ray picking (filters >4x median depth outliers)."""
    if not scale_hints:
        return {"status": "scale_unverified", "scale_factor": 1.0, "hints_used": 0}

    pts3d = np.array([p.xyz for p in undist_rec.points3D.values()], dtype=np.float64)
    if len(pts3d) < 10:
        return {"status": "scale_unverified", "scale_factor": 1.0, "hints_used": 0, "reason": "insufficient_points3d"}

    by_name = {im.name: im for im in undist_rec.images.values() if im.has_pose}
    by_stem = {Path(im.name).stem: im for im in undist_rec.images.values() if im.has_pose}

    def _pick_3d(im: Any, px: float, py: float) -> np.ndarray | None:
        cam = undist_rec.cameras[im.camera_id]
        p = cam.params
        fx, fy, cx, cy = (p[0], p[1], p[2], p[3]) if len(p) >= 4 else (p[0], p[0], cam.width / 2.0, cam.height / 2.0)
        pose = im.cam_from_world() if callable(im.cam_from_world) else im.cam_from_world
        R = np.asarray(pose.rotation.matrix(), dtype=np.float64)
        t = np.asarray(pose.translation, dtype=np.float64)
        cam_pts = (pts3d @ R.T) + t[None, :]
        z = cam_pts[:, 2]
        valid = z > 0.1
        if not np.any(valid):
            return None
        med_z = float(np.median(z[valid]))
        valid &= z < (4.0 * med_z)
        if not np.any(valid):
            return None
        vc = cam_pts[valid]
        vw = pts3d[valid]
        u = fx * (vc[:, 0] / vc[:, 2]) + cx
        v = fy * (vc[:, 1] / vc[:, 2]) + cy
        dist2 = (u - px) ** 2 + (v - py) ** 2
        k = min(15, len(dist2))
        idx = np.argpartition(dist2, k - 1)[:k]
        if float(np.min(dist2[idx])) > 60.0 ** 2:
            return None
        return np.median(vw[idx], axis=0)

    estimates: list[dict[str, Any]] = []
    for h in scale_hints:
        fid = h["frame_id"]
        im = by_name.get(fid) or by_stem.get(Path(fid).stem)
        if im is None:
            continue
        p1 = _pick_3d(im, float(h["p1"][0]), float(h["p1"][1]))
        p2 = _pick_3d(im, float(h["p2"][0]), float(h["p2"][1]))
        if p1 is None or p2 is None:
            continue
        d_sfm = float(np.linalg.norm(p2 - p1))
        if d_sfm < 1e-5:
            continue
        sf = float(h["length_meters"]) / d_sfm
        estimates.append({"label": h.get("label", "anchor"), "frame_id": fid, "scale_m_per_unit": round(sf, 6)})

    if not estimates:
        return {"status": "scale_unverified", "scale_factor": 1.0, "hints_used": 0}

    scales = [e["scale_m_per_unit"] for e in estimates]
    med_scale = float(statistics.median(scales))
    rel_spread = float(max(abs(s - med_scale) / max(med_scale, 1e-6) for s in scales)) if len(scales) >= 2 else 0.0
    return {
        "status": "scale_calibrated" if len(scales) >= 2 else "single_anchor_calibrated",
        "scale_factor": round(med_scale, 6),
        "hints_used": len(estimates),
        "cross_anchor_rel_error": round(rel_spread, 4),
        "estimates": estimates,
    }


def _exposure_align(pred: np.ndarray, gt: np.ndarray, mask: np.ndarray | None = None) -> np.ndarray:
    """Affine per-channel exposure/WB alignment for real-capture held-out evaluation."""
    out = np.empty_like(pred)
    for c in range(3):
        p = pred[:, :, c]
        g = gt[:, :, c]
        if mask is not None and mask.any():
            pm, gm = p[mask], g[mask]
        else:
            pm, gm = p.ravel(), g.ravel()
        A = np.stack([pm, np.ones_like(pm)], axis=-1)
        coef, _, _, _ = np.linalg.lstsq(A, gm, rcond=None)
        a = float(np.clip(coef[0], 0.5, 2.0))
        b = float(np.clip(coef[1], -0.25, 0.25))
        out[:, :, c] = np.clip(a * p + b, 0.0, 1.0)
    return out


def _psnr_np(a: np.ndarray, b: np.ndarray, mask: np.ndarray | None = None) -> float:
    diff = (a - b) ** 2
    if mask is not None and mask.any():
        mse = float(np.mean(diff[mask]))
    else:
        mse = float(np.mean(diff))
    return 99.0 if mse < 1e-10 else round(10.0 * math.log10(1.0 / mse), 2)


def _ssim_np(a: np.ndarray, b: np.ndarray) -> float:
    from skimage.metrics import structural_similarity as ssim
    return round(float(ssim(a, b, channel_axis=-1, data_range=1.0)), 4)


def _classify_held_out_coverage(
    undist_rec: Any,
    ordered_names: list[str],
    held_set: set[str],
    boundary_margin: int = 5,
    min_covisible_each_side: int = 3,
    min_shared_points: int = 30,
) -> dict[str, dict[str, Any]]:
    """Classify each held-out frame into 'interpolated' vs 'extrapolated' using trajectory
    bracketing and bidirectional SfM 3D-point covisibility with training frames.
    """
    pts_by_name: dict[str, set[int]] = {}
    for im in undist_rec.images.values():
        if not im.has_pose:
            continue
        p3d_ids = {int(p.point3D_id) for p in im.points2D if p.has_point3D()}
        pts_by_name[im.name] = p3d_ids

    surviving = [n for n in ordered_names if n in pts_by_name]
    train_set = {n for n in surviving if n not in held_set}
    pt_train_cnt: dict[int, int] = {}
    for tn in train_set:
        for pid in pts_by_name.get(tn, ()):
            pt_train_cnt[pid] = pt_train_cnt.get(pid, 0) + 1

    out: dict[str, dict[str, Any]] = {}
    for pos, name in enumerate(surviving):
        if name not in held_set:
            continue
        pts = pts_by_name.get(name, set())
        train_before = sum(1 for i in range(pos) if surviving[i] in train_set)
        train_after = sum(1 for i in range(pos + 1, len(surviving)) if surviving[i] in train_set)
        cov_before = sum(
            1
            for i in range(pos)
            if surviving[i] in train_set and len(pts & pts_by_name.get(surviving[i], set())) >= min_shared_points
        )
        cov_after = sum(
            1
            for i in range(pos + 1, len(surviving))
            if surviving[i] in train_set and len(pts & pts_by_name.get(surviving[i], set())) >= min_shared_points
        )
        cov2_pts = sum(1 for pid in pts if pt_train_cnt.get(pid, 0) >= 2)

        if train_before < boundary_margin:
            split, reason = "extrapolated", "trajectory_start_boundary"
        elif train_after < boundary_margin:
            split, reason = "extrapolated", "trajectory_end_boundary"
        elif cov_before < min_covisible_each_side or cov_after < min_covisible_each_side:
            split, reason = "extrapolated", "unilateral_covisibility"
        else:
            split, reason = "interpolated", "bidirectional_train_coverage"

        out[name] = {
            "split": split,
            "split_reason": reason,
            "trajectory_pos": pos,
            "trajectory_len": len(surviving),
            "train_before_count": train_before,
            "train_after_count": train_after,
            "covisible_train_before": cov_before,
            "covisible_train_after": cov_after,
            "covisible_points3d_count": cov2_pts,
        }
    return out


def _aggregate_held_out_group(views: list[dict[str, Any]]) -> dict[str, Any]:
    if not views:
        return {
            "count": 0,
            "frame_ids": [],
            "mean_psnr_raw_db": None,
            "mean_psnr_exp_db": None,
            "median_psnr_db": None,
            "max_psnr_db": None,
            "mean_ssim": None,
            "mean_lpips": None,
            "max_empty_pixel_ratio": None,
        }
    raw_list = [v["psnr_raw_db"] for v in views]
    exp_list = [v["psnr_exp_db"] for v in views]
    agg: dict[str, Any] = {
        "count": len(views),
        "frame_ids": [v["frame_id"] for v in views],
        "mean_psnr_raw_db": round(float(np.mean(raw_list)), 2),
        "mean_psnr_exp_db": round(float(np.mean(exp_list)), 2),
        "median_psnr_db": round(float(np.median(raw_list)), 2),
        "max_psnr_db": round(float(np.max(raw_list)), 2),
        "mean_ssim": round(float(np.mean([v["ssim"] for v in views])), 4),
        "mean_lpips": round(float(np.mean([v["lpips"] for v in views])), 4),
        "max_empty_pixel_ratio": max(v["empty_pixel_ratio"] for v in views),
    }
    static_raws = [v["static_psnr_raw_db"] for v in views if "static_psnr_raw_db" in v]
    if static_raws:
        agg["static_mean_psnr_raw_db"] = round(float(np.mean(static_raws)), 2)
        agg["static_mean_psnr_exp_db"] = round(
            float(np.mean([v["static_psnr_exp_db"] for v in views if "static_psnr_exp_db" in v])),
            2,
        )
    return agg


def _train_official_gsplat_and_eval(
    undist_dir: Path,
    work_dir: Path,
    out_dir: Path,
    train_steps: int,
    train_names: list[str],
    held_names: list[str],
    enable_person_mask: bool,
    held_coverage: dict[str, dict[str, Any]] | None = None,
) -> tuple[dict[str, Any], list[dict[str, Any]], dict[str, Any]]:
    """D4: Run official gsplat v1.5.3 simple_trainer.py default + dual train/held-out eval + SPZ v2."""
    import torch
    import lpips
    from gsplat.rendering import rasterization

    t0 = time.perf_counter()
    examples_dir = Path(os.environ.get("WORLD_CAPTURE_GSPLAT_EXAMPLES", "/app/gsplat_official"))
    trainer_py = examples_dir / "simple_trainer.py"
    if not trainer_py.is_file():
        raise RuntimeError(f"GSPLAT_SIMPLE_TRAINER_MISSING: {trainer_py}")

    gsplat_out = work_dir / "gsplat_run"
    gsplat_out.mkdir(parents=True, exist_ok=True)

    env = os.environ.copy()
    env["PYTHONPATH"] = str(examples_dir) + (":" + env["PYTHONPATH"] if env.get("PYTHONPATH") else "")
    cmd = [
        sys.executable,
        str(trainer_py),
        "default",
        "--data_dir", str(undist_dir),
        "--data_factor", "1",
        "--result_dir", str(gsplat_out),
        "--max_steps", str(train_steps),
        "--eval_steps", str(train_steps),
        "--save_steps", str(train_steps),
        "--disable_viewer",
        "--test_every", "16",
    ]
    proc = subprocess.run(cmd, env=env, capture_output=True, text=True)
    rc = proc.returncode
    ckpt_path = gsplat_out / "ckpts" / f"ckpt_{train_steps - 1}_rank0.pt"
    if rc != 0 or not ckpt_path.is_file():
        tail_err = (proc.stderr or proc.stdout or "")[-800:].strip()
        raise RuntimeError(f"OFFICIAL_GSPLAT_FAILED: rc={rc} ckpt_exists={ckpt_path.is_file()} detail={tail_err}")

    train_elapsed = round(time.perf_counter() - t0, 2)

    # Load checkpoint and official Parser to guarantee identical camera normalization
    sys.path.insert(0, str(examples_dir))
    from datasets.colmap import Parser  # type: ignore

    parser = Parser(data_dir=str(undist_dir), factor=1, normalize=True, test_every=16)
    ckpt = torch.load(str(ckpt_path), map_location="cuda", weights_only=True)
    splats = ckpt["splats"]
    means = splats["means"].cuda()
    quats = splats["quats"].cuda()
    scales = splats["scales"].cuda()
    opacities = splats["opacities"].cuda()
    sh0 = splats["sh0"].cuda()
    shN = splats["shN"].cuda()
    colors_sh = torch.cat([sh0, shN], dim=1)
    sh_degree = int(round(math.sqrt(colors_sh.shape[1]) - 1))

    # Export SPZ v2 (roundtrip verified)
    sh_c0 = 0.28209479177387814
    rgb_dc_01 = (sh0[:, 0, :] * sh_c0 + 0.5).clamp(0.0, 1.0)
    spz_path = out_dir / "scene.spz"
    spz_meta = encode_gaussians_to_spz_v2(
        xyz=means.detach().cpu().numpy(),
        opacities_01=torch.sigmoid(opacities).detach().cpu().numpy(),
        rgb_01=rgb_dc_01.detach().cpu().numpy(),
        log_scales=scales.detach().cpu().numpy(),
        quats_wxyz=torch.nn.functional.normalize(quats, dim=-1).detach().cpu().numpy(),
        spz_path=spz_path,
    )
    spz_verify = decode_and_verify_spz_v2(spz_path)

    # Dual evaluation: BOTH training views AND held-out views
    lpips_fn = lpips.LPIPS(net="alex").cuda().eval()
    held_set = set(held_names)
    held_indices = [i for i, n in enumerate(parser.image_names) if os.path.basename(n) in held_set or n in held_set]
    train_indices_all = [i for i in range(len(parser.image_names)) if i not in set(held_indices)]
    # Sample up to 24 evenly spaced training views for fast, accurate train PSNR/SSIM/LPIPS
    if len(train_indices_all) > 24:
        step = len(train_indices_all) / 24.0
        train_eval_indices = [train_indices_all[int(k * step)] for k in range(24)]
    else:
        train_eval_indices = train_indices_all

    cmp_dir = out_dir / "held_out_comparisons"
    cmp_dir.mkdir(parents=True, exist_ok=True)

    def _render_view(idx: int) -> tuple[np.ndarray, np.ndarray, np.ndarray, float]:
        c2w = parser.camtoworlds[idx]
        w2c = np.linalg.inv(c2w).astype(np.float32)
        cam_id = parser.camera_ids[idx]
        K = parser.Ks_dict[cam_id].astype(np.float32)
        w, h = parser.imsize_dict[cam_id]
        viewmat = torch.from_numpy(w2c).unsqueeze(0).cuda()
        K_t = torch.from_numpy(K).unsqueeze(0).cuda()
        with torch.no_grad():
            renders, alphas, _ = rasterization(
                means=means,
                quats=quats,
                scales=torch.exp(scales),
                opacities=torch.sigmoid(opacities),
                colors=colors_sh,
                sh_degree=sh_degree,
                viewmats=viewmat,
                Ks=K_t,
                width=w,
                height=h,
                render_mode="RGB+ED",
                packed=False,
            )
        rgb = renders[0, :, :, :3].clamp(0.0, 1.0).cpu().numpy()
        depth = renders[0, :, :, 3].cpu().numpy()
        alpha = alphas[0, :, :, 0].cpu().numpy()
        empty_ratio = round(float((alpha < 0.05).mean()), 4)
        return rgb, depth, alpha, empty_ratio

    def _compute_lpips(pred_np: np.ndarray, gt_np: np.ndarray) -> float:
        p_t = torch.from_numpy(pred_np).permute(2, 0, 1).unsqueeze(0).cuda() * 2.0 - 1.0
        g_t = torch.from_numpy(gt_np).permute(2, 0, 1).unsqueeze(0).cuda() * 2.0 - 1.0
        with torch.no_grad():
            return round(float(lpips_fn(p_t, g_t).item()), 4)

    train_psnrs, train_ssims, train_lpipss = [], [], []
    for idx in train_eval_indices:
        gt = np.asarray(Image.open(parser.image_paths[idx]).convert("RGB"), dtype=np.float32) / 255.0
        pred, _, _, _ = _render_view(idx)
        train_psnrs.append(_psnr_np(pred, gt))
        train_ssims.append(_ssim_np(pred, gt))
        train_lpipss.append(_compute_lpips(pred, gt))

    held_per_view: list[dict[str, Any]] = []
    cmp_files: list[dict[str, Any]] = []
    output_preview_b64 = ""
    masks_root = undist_dir / "masks"

    for k, idx in enumerate(held_indices):
        img_name = os.path.basename(parser.image_names[idx])
        gt = np.asarray(Image.open(parser.image_paths[idx]).convert("RGB"), dtype=np.float32) / 255.0
        pred, _, _, empty_ratio = _render_view(idx)
        pred_exp = _exposure_align(pred, gt)
        psnr_raw = _psnr_np(pred, gt)
        psnr_exp = _psnr_np(pred_exp, gt)
        ssim_v = _ssim_np(pred, gt)
        lpips_v = _compute_lpips(pred, gt)

        cov_info = (held_coverage or {}).get(img_name) or {
            "split": "interpolated",
            "split_reason": "unclassified",
        }
        entry: dict[str, Any] = {
            "frame_id": img_name,
            "split": cov_info["split"],
            "split_reason": cov_info["split_reason"],
            "train_before_count": cov_info.get("train_before_count"),
            "train_after_count": cov_info.get("train_after_count"),
            "covisible_train_before": cov_info.get("covisible_train_before"),
            "covisible_train_after": cov_info.get("covisible_train_after"),
            "covisible_points3d_count": cov_info.get("covisible_points3d_count"),
            "psnr_raw_db": psnr_raw,
            "psnr_exp_db": psnr_exp,
            "ssim": ssim_v,
            "lpips": lpips_v,
            "empty_pixel_ratio": empty_ratio,
        }
        if enable_person_mask:
            mpath = masks_root / f"{img_name}.png"
            if mpath.is_file():
                m_arr = np.asarray(Image.open(mpath).convert("L")) > 127
                if m_arr.shape != gt.shape[:2]:
                    m_arr = np.asarray(Image.open(mpath).convert("L").resize((gt.shape[1], gt.shape[0]), Image.Resampling.NEAREST)) > 127
                pred_exp_s = _exposure_align(pred, gt, mask=m_arr)
                entry["static_psnr_raw_db"] = _psnr_np(pred, gt, mask=m_arr)
                entry["static_psnr_exp_db"] = _psnr_np(pred_exp_s, gt, mask=m_arr)
        held_per_view.append(entry)

        # Save side-by-side GT | Render PNG (up to 10 held-out frames)
        if k < 10:
            side = np.concatenate([(gt * 255).astype(np.uint8), (pred * 255).astype(np.uint8)], axis=1)
            pil_side = Image.fromarray(side)
            if pil_side.width > 1920:
                nh = int(round(pil_side.height * 1920.0 / pil_side.width))
                pil_side = pil_side.resize((1920, nh), Image.Resampling.LANCZOS)
            rel_cmp = f"held_out_comparisons/cmp_{Path(img_name).stem}.png"
            dst_cmp = out_dir / rel_cmp
            pil_side.save(dst_cmp, optimize=True)
            cmp_files.append({
                "path": rel_cmp,
                "role": "held_out_comparison",
                "mime": "image/png",
                "size": dst_cmp.stat().st_size,
                "sha256": _sha256_file(dst_cmp),
            })
            if k == 0:
                thumb = Image.fromarray((pred * 255).astype(np.uint8))
                thumb.thumbnail((640, 360), Image.Resampling.LANCZOS)
                buf = io.BytesIO()
                thumb.save(buf, format="JPEG", quality=85)
                output_preview_b64 = "data:image/jpeg;base64," + base64.b64encode(buf.getvalue()).decode("ascii")

    train_metrics = {
        "count": len(train_eval_indices),
        "mean_psnr_db": round(float(np.mean(train_psnrs)), 2) if train_psnrs else 0.0,
        "median_psnr_db": round(float(np.median(train_psnrs)), 2) if train_psnrs else 0.0,
        "mean_ssim": round(float(np.mean(train_ssims)), 4) if train_ssims else 0.0,
        "mean_lpips": round(float(np.mean(train_lpipss)), 4) if train_lpipss else 1.0,
    }
    raw_list = [v["psnr_raw_db"] for v in held_per_view]
    exp_list = [v["psnr_exp_db"] for v in held_per_view]
    held_metrics: dict[str, Any] = {
        "count": len(held_per_view),
        "mean_psnr_raw_db": round(float(np.mean(raw_list)), 2) if raw_list else 0.0,
        "mean_psnr_exp_db": round(float(np.mean(exp_list)), 2) if exp_list else 0.0,
        "median_psnr_db": round(float(np.median(raw_list)), 2) if raw_list else 0.0,
        "max_psnr_db": round(float(np.max(raw_list)), 2) if raw_list else 0.0,
        "mean_ssim": round(float(np.mean([v["ssim"] for v in held_per_view])), 4) if held_per_view else 0.0,
        "mean_lpips": round(float(np.mean([v["lpips"] for v in held_per_view])), 4) if held_per_view else 1.0,
        "max_empty_pixel_ratio": max((v["empty_pixel_ratio"] for v in held_per_view), default=0.0),
        "per_view": held_per_view,
    }
    static_raws = [v["static_psnr_raw_db"] for v in held_per_view if "static_psnr_raw_db" in v]
    if static_raws:
        held_metrics["static_mean_psnr_raw_db"] = round(float(np.mean(static_raws)), 2)
        held_metrics["static_mean_psnr_exp_db"] = round(float(np.mean([v["static_psnr_exp_db"] for v in held_per_view if "static_psnr_exp_db" in v])), 2)

    interp_views = [v for v in held_per_view if v.get("split") == "interpolated"]
    extrap_views = [v for v in held_per_view if v.get("split") != "interpolated"]
    held_metrics["interpolated"] = _aggregate_held_out_group(interp_views)
    held_metrics["extrapolated"] = _aggregate_held_out_group(extrap_views)

    interp_frame_set = {v["frame_id"] for v in interp_views}
    interp_held_indices = [
        idx for idx in held_indices if os.path.basename(parser.image_names[idx]) in interp_frame_set
    ]

    state = {
        "parser": parser,
        "means": means,
        "quats": quats,
        "scales": scales,
        "opacities": opacities,
        "colors_sh": colors_sh,
        "sh_degree": sh_degree,
        "train_indices_all": train_indices_all,
        "held_indices": held_indices,
        "interpolated_held_indices": interp_held_indices,
        "render_view": _render_view,
    }
    summary = {
        "train_steps": train_steps,
        "train_elapsed_sec": train_elapsed,
        "spz_meta": spz_meta,
        "spz_verify": spz_verify,
        "train_metrics": train_metrics,
        "held_out_metrics": held_metrics,
        "output_preview": output_preview_b64,
    }
    del lpips_fn
    return summary, cmp_files, state


def _select_interior_views(
    interp_indices: list[int],
    train_indices: list[int],
    count: int = 3,
    *,
    preferred_stems: list[str] | None = None,
    image_names: list[str] | None = None,
) -> list[int]:
    """Select `count` interior views from interpolated held-out frames (honoring preferred stems when present)."""
    pool = list(interp_indices)
    if len(pool) < count and len(train_indices) >= count + 6:
        pool = list(train_indices[3:-3])
    if len(pool) <= count:
        return pool
    if preferred_stems and image_names:
        picked: list[int] = []
        used: set[int] = set()
        for stem in preferred_stems:
            for idx in pool:
                if idx in used:
                    continue
                if stem in os.path.basename(image_names[idx]):
                    picked.append(idx)
                    used.add(idx)
                    break
            if len(picked) >= count:
                return picked
        # Fill remaining slots from evenly spaced interior pool
        rem = [idx for idx in (pool[1:-1] if len(pool) >= count + 2 else pool) if idx not in used]
        if rem:
            need = count - len(picked)
            if len(rem) <= need:
                picked.extend(rem)
            else:
                for i in range(need):
                    picked.append(rem[int(round(i * (len(rem) - 1) / max(need - 1, 1)))])
        if len(picked) >= count:
            return picked[:count]
    if len(pool) >= count + 2:
        # Avoid first/last element of pool when enough interior candidates exist
        inner = pool[1:-1]
    else:
        inner = pool
    if len(inner) <= count:
        return inner
    picks = [inner[int(round(i * (len(inner) - 1) / (count - 1)))] for i in range(count)]
    return picks


def _read_colmap_mvs_array(path: Path) -> np.ndarray:
    """Read COLMAP binary depth/normal map (<width>&<height>&<channels>& + float32 row-major)."""
    raw = path.read_bytes()
    pos = 0
    parts: list[str] = []
    for _ in range(3):
        nxt = raw.find(b"&", pos)
        if nxt == -1:
            raise ValueError(f"INVALID_COLMAP_MVS_HEADER: {path}")
        parts.append(raw[pos:nxt].decode("ascii"))
        pos = nxt + 1
    width, height, channels = int(parts[0]), int(parts[1]), int(parts[2])
    arr = np.frombuffer(raw, dtype="<f4", offset=pos)
    expected = width * height * channels
    if arr.size != expected:
        raise ValueError(f"INVALID_COLMAP_MVS_SIZE: {path} got={arr.size} expected={expected}")
    if channels == 1:
        return arr.reshape((height, width)).copy()
    return arr.reshape((height, width, channels)).copy()


def _write_train_only_patchmatch_cfg(
    undist_dir: Path,
    undist_rec: Any,
    train_names: list[str],
    top_k: int = 12,
    max_ref_views: int = 72,
) -> dict[str, Any]:
    """Write parallax-aware, training-only stereo/patch-match.cfg & stereo/fusion.cfg.

    Uses COLMAP's triangulation-angle weighting (preferring 3–35 deg stereo parallax
    rather than near-zero-baseline adjacent video frames) and spatial keyframe
    subsampling so PatchMatch produces dense real-depth maps on 4–5 fps video walkthroughs
    while keeping held-out frames 100% unseen.
    """
    train_set = set(train_names)
    name_to_im = {im.name: im for im in undist_rec.images.values() if im.has_pose and im.name in train_set}
    ordered_train = [n for n in train_names if n in name_to_im]
    if len(ordered_train) < 2:
        raise RuntimeError(f"MVS_INSUFFICIENT_TRAIN_IMAGES: {len(ordered_train)}")

    # Extract camera centers, sparse 3D points & per-image 3D point IDs
    centers: dict[str, np.ndarray] = {}
    img_pts: dict[str, set[int]] = {}
    pt_to_imgs: dict[int, list[str]] = {}
    pt_xyz: dict[int, np.ndarray] = {}
    if hasattr(undist_rec, "points3D"):
        for pid, pt in undist_rec.points3D.items():
            pt_xyz[int(pid)] = np.asarray(pt.xyz, dtype=np.float64)

    sparse_z_samples: list[float] = []
    for n in ordered_train:
        im = name_to_im[n]
        if hasattr(im, "projection_center"):
            centers[n] = np.asarray(im.projection_center(), dtype=np.float64)
        else:
            centers[n] = np.zeros(3, dtype=np.float64)
        pose = None
        if hasattr(im, "cam_from_world"):
            pose = im.cam_from_world() if callable(im.cam_from_world) else im.cam_from_world
        R = np.asarray(pose.rotation.matrix(), dtype=np.float64) if pose is not None else None
        t = np.asarray(pose.translation, dtype=np.float64) if pose is not None else None
        pids: set[int] = set()
        for p2d in im.points2D:
            if p2d.has_point3D():
                pid = int(p2d.point3D_id)
                pids.add(pid)
                pt_to_imgs.setdefault(pid, []).append(n)
                if R is not None and pid in pt_xyz:
                    z = float((R @ pt_xyz[pid] + t)[2])
                    if z > 1e-3 and np.isfinite(z):
                        sparse_z_samples.append(z)
        img_pts[n] = pids

    # Spatial+temporal keyframe subsampling along camera trajectory.
    # Clips extreme step outliers (e.g. doorway jumps) and uses nearest-unused
    # greedy selection so we ALWAYS preserve min(len(ordered_train), max_ref_views)
    # keyframes spanning 100% of the trajectory without starving indoor segments.
    if len(ordered_train) <= max_ref_views:
        ref_names = list(ordered_train)
    else:
        c_arr = np.stack([centers[n] for n in ordered_train], axis=0)
        seg_d = np.linalg.norm(np.diff(c_arr, axis=0), axis=1)
        pos_seg = seg_d[seg_d > 1e-6]
        cap = max(float(np.percentile(pos_seg, 85)) * 2.5, 1e-4) if pos_seg.size > 0 else 1.0
        seg_d_cap = np.minimum(seg_d, cap)
        cum_d = np.concatenate([[0.0], np.cumsum(seg_d_cap)])
        total_d = float(cum_d[-1])
        idx_u = np.linspace(0.0, 1.0, len(ordered_train))
        if total_d > 1e-5:
            u = 0.5 * (cum_d / total_d) + 0.5 * idx_u
        else:
            u = idx_u
        targets = np.linspace(0.0, 1.0, max_ref_views)
        available = list(range(len(ordered_train)))
        chosen_idx: list[int] = []
        for td in targets:
            best_pos = min(range(len(available)), key=lambda k: abs(u[available[k]] - td))
            chosen_idx.append(available.pop(best_pos))
        ref_names = [ordered_train[i] for i in sorted(chosen_idx)]

    # Pre-index ref_names for fast source filtering (prefer other keyframes so geom consistency pairs exist!)
    ref_set = set(ref_names)
    stereo_dir = undist_dir / "stereo"
    (stereo_dir / "depth_maps").mkdir(parents=True, exist_ok=True)
    (stereo_dir / "normal_maps").mkdir(parents=True, exist_ok=True)
    (stereo_dir / "consistency_graphs").mkdir(parents=True, exist_ok=True)

    pm_lines: list[str] = []
    fusion_lines: list[str] = []
    chosen_parallax_degs: list[float] = []

    for pos, ref_name in enumerate(ref_names):
        c0 = centers[ref_name]
        # Count shared 3D points with OTHER reference keyframes (required for geometric consistency!)
        counts: dict[str, list[int]] = {}
        for pid in img_pts[ref_name]:
            for other in pt_to_imgs[pid]:
                if other != ref_name and other in ref_set:
                    counts.setdefault(other, []).append(pid)

        scored: list[tuple[float, float, int, str]] = []
        for other, shared_pids in counts.items():
            if len(shared_pids) < 12:
                continue
            c1 = centers[other]
            if pt_xyz:
                sample_pids = shared_pids[:: max(1, len(shared_pids) // 120)][:120]
                pts = np.stack([pt_xyz[p] for p in sample_pids if p in pt_xyz], axis=0)
                if len(pts) >= 5:
                    v0 = pts - c0[None, :]
                    v0 /= np.maximum(np.linalg.norm(v0, axis=-1, keepdims=True), 1e-8)
                    v1 = pts - c1[None, :]
                    v1 /= np.maximum(np.linalg.norm(v1, axis=-1, keepdims=True), 1e-8)
                    angs = np.degrees(np.arccos(np.clip(np.sum(v0 * v1, axis=-1), -1.0, 1.0)))
                    med_ang = float(np.median(angs))
                    # COLMAP triangulation-angle Gaussian preference centered around 6–25 deg
                    # Strongly penalize near-zero baseline (<1.5 deg) frames that break stereo triangulation
                    ang_w = np.where(
                        angs < 5.0,
                        np.exp(-0.5 * ((angs - 5.0) / 1.5) ** 2),
                        np.exp(-0.5 * ((angs - 5.0) / 18.0) ** 2),
                    )
                    score = float(np.sum(ang_w)) * (len(shared_pids) / float(len(pts)))
                    if med_ang < 1.2:
                        score *= 0.05
                    elif med_ang > 55.0:
                        score *= 0.1
                else:
                    med_ang = 5.0
                    score = float(len(shared_pids))
            else:
                med_ang = 5.0
                score = float(len(shared_pids))
            scored.append((score, med_ang, len(shared_pids), other))

        scored.sort(key=lambda x: (-x[0], -x[2], x[3]))
        ranked_entries = scored[:top_k]
        ranked = [x[3] for x in ranked_entries]
        if ranked_entries:
            chosen_parallax_degs.extend(x[1] for x in ranked_entries)

        if len(ranked) < min(4, len(ref_names) - 1):
            neighbors = sorted(
                (abs(j - pos), ref_names[j])
                for j in range(len(ref_names))
                if j != pos and ref_names[j] not in ranked
            )
            for _, nb in neighbors:
                ranked.append(nb)
                if len(ranked) >= min(top_k, len(ref_names) - 1):
                    break

        pm_lines.append(ref_name)
        pm_lines.append(", ".join(ranked))
        fusion_lines.append(ref_name)

    (stereo_dir / "patch-match.cfg").write_text("\n".join(pm_lines) + "\n", encoding="utf-8")
    (stereo_dir / "fusion.cfg").write_text("\n".join(fusion_lines) + "\n", encoding="utf-8")

    z_arr = np.asarray(sparse_z_samples, dtype=np.float64) if sparse_z_samples else np.array([], dtype=np.float64)
    sparse_z_p01 = float(np.percentile(z_arr, 1)) if z_arr.size >= 20 else -1.0
    sparse_z_p50 = float(np.percentile(z_arr, 50)) if z_arr.size >= 20 else -1.0
    sparse_z_p99 = float(np.percentile(z_arr, 99)) if z_arr.size >= 20 else -1.0

    return {
        "ref_names": ref_names,
        "ref_views_configured": len(ref_names),
        "total_train_views": len(ordered_train),
        "median_source_parallax_deg": round(float(np.median(chosen_parallax_degs)), 2) if chosen_parallax_degs else 0.0,
        "p90_source_parallax_deg": round(float(np.percentile(chosen_parallax_degs, 90)), 2) if chosen_parallax_degs else 0.0,
        "sparse_z_p01": round(sparse_z_p01, 4),
        "sparse_z_p50": round(sparse_z_p50, 4),
        "sparse_z_p99": round(sparse_z_p99, 4),
    }


def _compute_bbox_alignment(mesh_verts: np.ndarray, gs_means_core: np.ndarray) -> dict[str, Any]:
    """Compare core (p05..p95) 3D AABB alignment between mesh vertices and opaque 3DGS Gaussians."""
    if len(mesh_verts) == 0 or len(gs_means_core) == 0:
        return {
            "mesh_bbox_min": [0.0, 0.0, 0.0],
            "mesh_bbox_max": [0.0, 0.0, 0.0],
            "mesh_bbox_extent": [0.0, 0.0, 0.0],
            "mesh_core_diag": 0.0,
            "gs_bbox_min": [0.0, 0.0, 0.0],
            "gs_bbox_max": [0.0, 0.0, 0.0],
            "gs_bbox_extent": [0.0, 0.0, 0.0],
            "gs_core_diag": 0.0,
            "centroid_shift_norm": 0.0,
            "centroid_shift_rel_diag": 1.0,
            "extent_ratio": 0.0,
            "bbox_iou_3d": 0.0,
        }

    m_min = np.percentile(mesh_verts, 5, axis=0).astype(np.float64)
    m_max = np.percentile(mesh_verts, 95, axis=0).astype(np.float64)
    g_min = np.percentile(gs_means_core, 5, axis=0).astype(np.float64)
    g_max = np.percentile(gs_means_core, 95, axis=0).astype(np.float64)

    m_ext = np.maximum(m_max - m_min, 1e-6)
    g_ext = np.maximum(g_max - g_min, 1e-6)
    m_diag = float(np.linalg.norm(m_ext))
    g_diag = float(np.linalg.norm(g_ext))

    m_ctr = 0.5 * (m_min + m_max)
    g_ctr = 0.5 * (g_min + g_max)
    c_shift = float(np.linalg.norm(m_ctr - g_ctr))

    inter_min = np.maximum(m_min, g_min)
    inter_max = np.minimum(m_max, g_max)
    inter_ext = np.maximum(inter_max - inter_min, 0.0)
    inter_vol = float(np.prod(inter_ext))
    m_vol = float(np.prod(m_ext))
    g_vol = float(np.prod(g_ext))
    union_vol = max(m_vol + g_vol - inter_vol, 1e-12)
    iou_3d = inter_vol / union_vol

    return {
        "mesh_bbox_min": [round(float(x), 4) for x in m_min],
        "mesh_bbox_max": [round(float(x), 4) for x in m_max],
        "mesh_bbox_extent": [round(float(x), 4) for x in m_ext],
        "mesh_core_diag": round(m_diag, 4),
        "gs_bbox_min": [round(float(x), 4) for x in g_min],
        "gs_bbox_max": [round(float(x), 4) for x in g_max],
        "gs_bbox_extent": [round(float(x), 4) for x in g_ext],
        "gs_core_diag": round(g_diag, 4),
        "centroid_shift_norm": round(c_shift, 4),
        "centroid_shift_rel_diag": round(c_shift / max(g_diag, 1e-6), 4),
        "extent_ratio": round(m_diag / max(g_diag, 1e-6), 4),
        "bbox_iou_3d": round(float(iou_3d), 4),
    }


def _prepare_gs_alignment_ctx(state: dict[str, Any], preferred_view_stems: list[str] | None = None) -> dict[str, Any]:
    """Snapshot CPU-only 3DGS alignment context (opaque core cloud + 3 interior views' depths) before freeing GPU tensors."""
    import torch

    parser = state["parser"]
    train_indices = state["train_indices_all"]
    held_indices = state["held_indices"]
    interp_held_indices = state.get("interpolated_held_indices") or held_indices
    render_view = state["render_view"]

    with torch.no_grad():
        opa = torch.sigmoid(state["opacities"]).detach().cpu().numpy()
        means_np = state["means"].detach().cpu().numpy()
    opaque_mask = opa > 0.3
    gs_means_core = means_np[opaque_mask] if np.sum(opaque_mask) >= 100 else means_np
    if len(gs_means_core) > 200000:
        stride = max(1, len(gs_means_core) // 200000)
        gs_means_core = gs_means_core[::stride]

    selected_indices = _select_interior_views(
        interp_held_indices,
        train_indices,
        count=3,
        preferred_stems=preferred_view_stems,
        image_names=list(parser.image_names),
    )
    alignment_views: list[dict[str, Any]] = []
    for idx in selected_indices:
        img_name = os.path.basename(parser.image_names[idx])
        _, depth_gs, alpha_gs, _ = render_view(idx)
        cam_id = parser.camera_ids[idx]
        alignment_views.append({
            "idx": int(idx),
            "frame_id": img_name,
            "image_path": str(parser.image_paths[idx]),
            "c2w": parser.camtoworlds[idx].astype(np.float32).copy(),
            "K": parser.Ks_dict[cam_id].astype(np.float32).copy(),
            "depth_gs": depth_gs.astype(np.float32).copy(),
            "alpha_gs": alpha_gs.astype(np.float32).copy(),
        })

    transform = np.asarray(parser.transform, dtype=np.float64)
    norm_scale = float(np.linalg.norm(transform[:3, 0]))
    sfm_pts_norm = np.asarray(parser.points, dtype=np.float64)
    image_lookup: dict[str, dict[str, Any]] = {}
    for idx, raw_name in enumerate(parser.image_names):
        bname = os.path.basename(raw_name)
        cam_id = parser.camera_ids[idx]
        orig_w, orig_h = parser.imsize_dict[cam_id]
        image_lookup[bname] = {
            "idx": int(idx),
            "image_path": str(parser.image_paths[idx]),
            "c2w": parser.camtoworlds[idx].astype(np.float64).copy(),
            "K": parser.Ks_dict[cam_id].astype(np.float64).copy(),
            "orig_w": int(orig_w),
            "orig_h": int(orig_h),
        }

    return {
        "gs_means_core": gs_means_core.astype(np.float32).copy(),
        "alignment_views": alignment_views,
        "transform": transform,
        "norm_scale": norm_scale,
        "sfm_pts_norm": sfm_pts_norm,
        "image_lookup": image_lookup,
    }


def _render_gs_ref_depths_to_disk(
    state: dict[str, Any],
    ref_names: list[str],
    max_image_size: int,
    out_dir: Path,
) -> tuple[dict[str, Path], float]:
    """Render 3DGS expected depth + accumulated alpha for TSDF keyframes and store on disk before freeing GPU."""
    import torch
    from gsplat.rendering import rasterization

    t0 = time.perf_counter()
    out_dir.mkdir(parents=True, exist_ok=True)
    parser = state["parser"]
    means = state["means"]
    quats = state["quats"]
    scales_exp = torch.exp(state["scales"])
    opacities_sig = torch.sigmoid(state["opacities"])
    colors_sh = state["colors_sh"]
    sh_degree = state["sh_degree"]

    name_to_idx = {os.path.basename(nm): i for i, nm in enumerate(parser.image_names)}
    saved: dict[str, Path] = {}

    with torch.no_grad():
        for nm in ref_names:
            idx = name_to_idx.get(nm)
            if idx is None:
                continue
            c2w = parser.camtoworlds[idx]
            w2c = np.linalg.inv(c2w).astype(np.float32)
            cam_id = parser.camera_ids[idx]
            K = parser.Ks_dict[cam_id].astype(np.float32).copy()
            orig_w, orig_h = parser.imsize_dict[cam_id]
            scale = min(1.0, float(max_image_size) / float(max(orig_w, orig_h)))
            rw = max(64, int(round(orig_w * scale)))
            rh = max(64, int(round(orig_h * scale)))
            K[0, :] *= rw / float(orig_w)
            K[1, :] *= rh / float(orig_h)

            viewmat = torch.from_numpy(w2c).unsqueeze(0).cuda()
            K_t = torch.from_numpy(K).unsqueeze(0).cuda()
            renders, alphas, _ = rasterization(
                means=means,
                quats=quats,
                scales=scales_exp,
                opacities=opacities_sig,
                colors=colors_sh,
                sh_degree=sh_degree,
                viewmats=viewmat,
                Ks=K_t,
                width=rw,
                height=rh,
                render_mode="RGB+ED",
                packed=False,
            )
            depth_np = renders[0, :, :, 3].detach().cpu().numpy().astype(np.float32)
            alpha_np = alphas[0, :, :, 0].detach().cpu().numpy().astype(np.float16)
            dst = out_dir / f"{nm}.npz"
            np.savez(dst, depth=depth_np, alpha=alpha_np)
            saved[nm] = dst

    return saved, round(time.perf_counter() - t0, 2)


def _fill_mvs_holes_with_gs_depth(
    d_mvs_norm: np.ndarray,
    mvs_valid: np.ndarray,
    d_gs: np.ndarray,
    alpha_gs: np.ndarray,
    static_mask: np.ndarray,
    K: np.ndarray,
    c2w: np.ndarray,
    depth_min: float,
    depth_max: float,
    fill_aabb_min: np.ndarray,
    fill_aabb_max: np.ndarray,
    *,
    min_alpha: float = 0.95,
    min_overlap_pixels: int = 500,
    max_scale_dev: float = 0.15,
    max_overlap_rel_diff: float = 0.18,
    max_rel_grad: float = 0.08,
    neighbor_views: list[dict[str, Any]] | None = None,
    min_multiview_hits: int = 1,
) -> tuple[np.ndarray, np.ndarray, dict[str, Any]]:
    """Fill ONLY invalid-MVS pixels using strictly gated 3DGS expected depth.

    Guards:
    1. View-level scale/offset consistency against valid MVS overlap (rejects whole view on mismatch).
    2. Never overwrites valid MVS pixels.
    3. Pixel-level: static_mask, alpha >= min_alpha (0.95), bounded [fill_dmin, fill_dmax],
       smooth depth gradient (<= max_rel_grad), 3D core AABB bound, and cross-view 3DGS consistency.
    """
    dh, dw = d_mvs_norm.shape
    total_px = float(max(dh * dw, 1))
    d_out = np.where(mvs_valid, d_mvs_norm, 0.0).astype(np.float32)
    empty_fill = np.zeros((dh, dw), dtype=bool)
    mvs_count = int(np.sum(mvs_valid))

    reject_counts: dict[str, int] = {
        "person_mask": 0,
        "low_alpha": 0,
        "depth_bounds": 0,
        "depth_discontinuity": 0,
        "outside_core_aabb": 0,
        "multiview_inconsistent": 0,
    }

    ov = (
        mvs_valid
        & np.isfinite(d_gs)
        & np.isfinite(alpha_gs)
        & (alpha_gs >= min_alpha)
        & (d_gs >= depth_min)
        & (d_gs <= depth_max)
    )
    ov_count = int(np.sum(ov))
    if ov_count < min_overlap_pixels:
        return d_out, empty_fill, {
            "accepted": False,
            "rejected_reason": "insufficient_mvs_overlap",
            "overlap_pixels": ov_count,
            "scale_ratio": None,
            "offset_med": None,
            "overlap_rel_diff": None,
            "mvs_valid_ratio": round(mvs_count / total_px, 4),
            "gs_filled_ratio": 0.0,
            "combined_valid_ratio": round(mvs_count / total_px, 4),
            "reject_counts": reject_counts,
        }

    mvs_ov = d_mvs_norm[ov].astype(np.float64)
    gs_ov = d_gs[ov].astype(np.float64)
    scale_ratio = float(np.median(mvs_ov / np.maximum(gs_ov, 1e-6)))
    offset_med = float(np.median(mvs_ov - gs_ov))
    rel_diff = float(np.median(np.abs(gs_ov - mvs_ov) / np.maximum(mvs_ov, 1e-6)))

    if not ((1.0 - max_scale_dev) <= scale_ratio <= (1.0 + max_scale_dev) and rel_diff <= max_overlap_rel_diff):
        return d_out, empty_fill, {
            "accepted": False,
            "rejected_reason": "scale_offset_inconsistent",
            "overlap_pixels": ov_count,
            "scale_ratio": round(scale_ratio, 4),
            "offset_med": round(offset_med, 4),
            "overlap_rel_diff": round(rel_diff, 4),
            "mvs_valid_ratio": round(mvs_count / total_px, 4),
            "gs_filled_ratio": 0.0,
            "combined_valid_ratio": round(mvs_count / total_px, 4),
            "reject_counts": reject_counts,
        }

    hole = ~mvs_valid
    # Gate 1: static (non-person)
    cand = hole & static_mask
    reject_counts["person_mask"] = int(np.sum(hole & ~static_mask))

    # Gate 2: high accumulated opacity (alpha >= 0.95)
    alpha_ok = np.isfinite(d_gs) & np.isfinite(alpha_gs) & (alpha_gs >= min_alpha)
    reject_counts["low_alpha"] = int(np.sum(cand & ~alpha_ok))
    cand &= alpha_ok

    # Gate 3: bounded depth range (excludes near-camera lens planes & distant sky/floaters)
    mvs_p02_v = float(np.percentile(d_mvs_norm[mvs_valid], 2))
    mvs_p95_v = float(np.percentile(d_mvs_norm[mvs_valid], 95))
    fill_dmin = max(float(depth_min), mvs_p02_v * 0.75, 0.12)
    fill_dmax = min(float(depth_max), mvs_p95_v * 1.12)
    depth_ok = (d_gs >= fill_dmin) & (d_gs <= fill_dmax)
    reject_counts["depth_bounds"] = int(np.sum(cand & ~depth_ok))
    cand &= depth_ok

    # Gate 4: smooth depth gradient (rejects floating Gaussian silhouettes & roofline jumps)
    gx = np.abs(np.diff(d_gs, axis=1, prepend=d_gs[:, :1]))
    gy = np.abs(np.diff(d_gs, axis=0, prepend=d_gs[:1, :]))
    rel_grad = np.maximum(gx, gy) / np.maximum(d_gs, 1e-4)
    grad_ok = rel_grad <= max_rel_grad
    reject_counts["depth_discontinuity"] = int(np.sum(cand & ~grad_ok))
    cand &= grad_ok

    # Gate 5: 3D core AABB containment (anchored on real SfM/MVS surfaces, never sky dome)
    fill_mask = np.zeros((dh, dw), dtype=bool)
    cand_ys, cand_xs = np.nonzero(cand)
    if cand_ys.size > 0:
        zv = d_gs[cand_ys, cand_xs].astype(np.float64)
        xv = (cand_xs.astype(np.float64) - K[0, 2]) * zv / K[0, 0]
        yv = (cand_ys.astype(np.float64) - K[1, 2]) * zv / K[1, 1]
        pts_w = (np.stack([xv, yv, zv], axis=-1) @ c2w[:3, :3].T) + c2w[:3, 3][None, :]
        in_aabb = np.all((pts_w >= fill_aabb_min[None, :]) & (pts_w <= fill_aabb_max[None, :]), axis=-1)
        reject_counts["outside_core_aabb"] = int(np.sum(~in_aabb))

        kept_ys = cand_ys[in_aabb]
        kept_xs = cand_xs[in_aabb]
        kept_pts = pts_w[in_aabb]

        # Gate 6: cross-view 3DGS depth consistency against neighboring keyframes
        if neighbor_views and len(neighbor_views) > 0 and kept_pts.shape[0] > 0:
            mv_hits = np.zeros(kept_pts.shape[0], dtype=np.int32)
            for nb in neighbor_views:
                w2c_nb = nb["w2c"]
                K_nb = nb["K"]
                d_nb = nb["d_gs"]
                a_nb = nb["alpha_gs"]
                nh, nw = d_nb.shape
                p_nb = (kept_pts @ w2c_nb[:3, :3].T) + w2c_nb[:3, 3][None, :]
                z_nb = p_nb[:, 2]
                in_front = z_nb > 0.05
                if not np.any(in_front):
                    continue
                u_nb = np.rint(K_nb[0, 0] * p_nb[:, 0] / np.maximum(z_nb, 1e-6) + K_nb[0, 2]).astype(np.int32)
                v_nb = np.rint(K_nb[1, 1] * p_nb[:, 1] / np.maximum(z_nb, 1e-6) + K_nb[1, 2]).astype(np.int32)
                in_img = in_front & (u_nb >= 0) & (u_nb < nw) & (v_nb >= 0) & (v_nb < nh)
                if not np.any(in_img):
                    continue
                idx_in = np.nonzero(in_img)[0]
                d_s = d_nb[v_nb[idx_in], u_nb[idx_in]]
                a_s = a_nb[v_nb[idx_in], u_nb[idx_in]]
                rel_e = np.abs(z_nb[idx_in] - d_s) / np.maximum(z_nb[idx_in], 1e-4)
                ok_nb = (a_s >= 0.90) & np.isfinite(d_s) & (d_s > 0.05) & (rel_e <= 0.08)
                mv_hits[idx_in[ok_nb]] += 1
            mv_ok = mv_hits >= min_multiview_hits
            reject_counts["multiview_inconsistent"] = int(np.sum(~mv_ok))
            kept_ys = kept_ys[mv_ok]
            kept_xs = kept_xs[mv_ok]

        if kept_ys.size > 0:
            fill_mask[kept_ys, kept_xs] = True
            d_out[kept_ys, kept_xs] = d_gs[kept_ys, kept_xs].astype(np.float32)

    fill_count = int(np.sum(fill_mask))
    return d_out, fill_mask, {
        "accepted": True,
        "rejected_reason": None,
        "overlap_pixels": ov_count,
        "scale_ratio": round(scale_ratio, 4),
        "offset_med": round(offset_med, 4),
        "overlap_rel_diff": round(rel_diff, 4),
        "mvs_valid_ratio": round(mvs_count / total_px, 4),
        "gs_filled_ratio": round(fill_count / total_px, 4),
        "combined_valid_ratio": round((mvs_count + fill_count) / total_px, 4),
        "reject_counts": reject_counts,
    }


def _clean_tsdf_mesh(vbg: Any, weight_threshold: float = 2.0, fallback_min_tris: int = 25000) -> tuple[Any, int]:
    """Extract, clean, remove small floating clusters, and decimate <=250k triangles from VoxelBlockGrid."""
    mesh = vbg.extract_triangle_mesh(weight_threshold=weight_threshold).to_legacy()
    if len(mesh.triangles) < fallback_min_tris:
        mesh = vbg.extract_triangle_mesh(weight_threshold=1.0).to_legacy()
    mesh.remove_degenerate_triangles()
    mesh.remove_duplicated_triangles()
    mesh.remove_duplicated_vertices()
    mesh.remove_non_manifold_edges()
    raw_tris = int(len(mesh.triangles))

    if len(mesh.triangles) > 0:
        tri_clusters, cluster_n_tris, _ = mesh.cluster_connected_triangles()
        tri_clusters_np = np.asarray(tri_clusters)
        cluster_n_np = np.asarray(cluster_n_tris)
        if len(cluster_n_np) > 1:
            min_tris = max(100, int(0.005 * int(cluster_n_np.max())))
            remove_mask = cluster_n_np[tri_clusters_np] < min_tris
            if not np.all(remove_mask):
                mesh.remove_triangles_by_mask(remove_mask)
                mesh.remove_unreferenced_vertices()

    if len(mesh.triangles) > 250000:
        mesh = mesh.simplify_quadric_decimation(250000)
    mesh.compute_vertex_normals()
    return mesh, raw_tris


def _render_shaded_mesh_and_alignment(
    mesh: Any,
    glb_path: Path,
    alignment_views: list[dict[str, Any]],
    gs_means_core: np.ndarray,
    out_dir: Path,
    compare_mesh: Any | None = None,
) -> tuple[dict[str, Any], list[dict[str, Any]]]:
    """Render side-by-side GT | Shaded Clay Mesh (or 3-panel GT | Pure MVS | MVS+3DGS Fill) and measure 3DGS alignment."""
    import cv2
    import open3d as o3d
    from PIL import ImageDraw

    verts = np.asarray(mesh.vertices, dtype=np.float32)
    faces = np.asarray(mesh.triangles, dtype=np.int32)
    vnormals = np.asarray(mesh.vertex_normals, dtype=np.float32)

    shaded_dir = out_dir / "mesh_shaded_comparisons"
    shaded_dir.mkdir(parents=True, exist_ok=True)
    scene_rc = o3d.t.geometry.RaycastingScene()
    if len(faces) > 0:
        scene_rc.add_triangles(o3d.t.geometry.TriangleMesh.from_legacy(mesh))

    has_cmp = compare_mesh is not None
    scene_rc_cmp = None
    faces_cmp = np.zeros((0, 3), dtype=np.int32)
    vnormals_cmp = np.zeros((0, 3), dtype=np.float32)
    verts_cmp = np.zeros((0, 3), dtype=np.float32)
    if has_cmp:
        verts_cmp = np.asarray(compare_mesh.vertices, dtype=np.float32)
        faces_cmp = np.asarray(compare_mesh.triangles, dtype=np.int32)
        vnormals_cmp = np.asarray(compare_mesh.vertex_normals, dtype=np.float32)
        scene_rc_cmp = o3d.t.geometry.RaycastingScene()
        if len(faces_cmp) > 0:
            scene_rc_cmp.add_triangles(o3d.t.geometry.TriangleMesh.from_legacy(compare_mesh))

    covs: list[float] = []
    depth_rel_diffs: list[float] = []
    depth_abs_diffs: list[float] = []
    cmp_covs: list[float] = []
    cmp_depth_rel_diffs: list[float] = []
    cmp_depth_abs_diffs: list[float] = []
    shaded_views_audit: list[dict[str, Any]] = []
    out_files: list[dict[str, Any]] = [{
        "path": "scene_raw.glb",
        "role": "mesh_draft",
        "mime": "model/gltf-binary",
        "size": glb_path.stat().st_size,
        "sha256": _sha256_file(glb_path),
    }]

    # Studio clay lights in OpenCV camera frame (+X right, +Y down, +Z forward)
    key_l = np.array([-0.32, -0.46, -0.83], dtype=np.float32)
    key_l /= np.linalg.norm(key_l)
    fill_l = np.array([0.48, -0.22, -0.85], dtype=np.float32)
    fill_l /= np.linalg.norm(fill_l)

    def _raycast_clay(rc_scene: Any, f_arr: np.ndarray, vn_arr: np.ndarray, rays_t: Any, c2w_m: np.ndarray, ray_n: np.ndarray, rw_i: int, rh_i: int, d_gs_r: np.ndarray, a_gs_r: np.ndarray) -> tuple[np.ndarray, float, float, float]:
        clay_img = np.full((rh_i, rw_i, 3), np.array([24, 28, 36], dtype=np.uint8), dtype=np.uint8)
        if len(f_arr) == 0:
            return clay_img, 0.0, 1.0, 1.0
        ans = rc_scene.cast_rays(rays_t)
        t_hit = ans["t_hit"].numpy()
        prim_ids = ans["primitive_ids"].numpy()
        prim_uvs = ans["primitive_uvs"].numpy()
        hit_mask = np.isfinite(t_hit) & (prim_ids < len(f_arr))
        hit_cov = float(hit_mask.mean())
        z_mesh = t_hit / ray_n
        if np.any(hit_mask):
            pids = prim_ids[hit_mask]
            uvs = prim_uvs[hit_mask]
            u = uvs[:, 0:1]
            v = uvs[:, 1:2]
            w0 = 1.0 - u - v
            f_hit = f_arr[pids]
            n_w = w0 * vn_arr[f_hit[:, 0]] + u * vn_arr[f_hit[:, 1]] + v * vn_arr[f_hit[:, 2]]
            n_w /= np.maximum(np.linalg.norm(n_w, axis=-1, keepdims=True), 1e-6)
            n_c = n_w @ c2w_m[:3, :3]
            back = n_c[:, 2] > 0.0
            n_c[back] *= -1.0
            nd_key = np.clip(np.sum(n_c * key_l[None, :], axis=-1), 0.0, 1.0)
            nd_fill = np.clip(np.sum(n_c * fill_l[None, :], axis=-1), 0.0, 1.0)
            hemi = 0.5 + 0.5 * np.clip(-n_c[:, 1], -1.0, 1.0)
            lum = np.clip(0.16 + 0.14 * hemi + 0.56 * nd_key + 0.22 * nd_fill, 0.0, 1.0)
            rgb_hit = np.stack([lum * 0.94, lum * 0.96, lum * 1.0], axis=-1)
            clay_img[hit_mask] = np.clip(rgb_hit * 255.0, 0, 255).astype(np.uint8)
        valid_d = hit_mask & (a_gs_r > 0.85) & (d_gs_r > 0.05) & np.isfinite(d_gs_r) & np.isfinite(z_mesh)
        if np.any(valid_d):
            abs_err = np.abs(z_mesh[valid_d] - d_gs_r[valid_d])
            d_rel = float(np.median(abs_err / d_gs_r[valid_d]))
            d_abs = float(np.median(abs_err))
        else:
            d_rel = 1.0
            d_abs = 1.0
        return clay_img, hit_cov, d_rel, d_abs

    panel_max_w = 640.0 if has_cmp else 960.0
    for vinfo in alignment_views:
        img_name = vinfo["frame_id"]
        gt_pil = Image.open(vinfo["image_path"]).convert("RGB")
        depth_gs = vinfo["depth_gs"]
        alpha_gs = vinfo["alpha_gs"]
        c2w = vinfo["c2w"]
        K = vinfo["K"]
        h, w = depth_gs.shape
        scale = min(1.0, panel_max_w / max(w, h))
        rw, rh = max(64, int(round(w * scale))), max(64, int(round(h * scale)))
        Ks = K.copy()
        Ks[0, :] *= rw / float(w)
        Ks[1, :] *= rh / float(h)
        w2c = np.linalg.inv(c2w).astype(np.float32)
        rays = o3d.t.geometry.RaycastingScene.create_rays_pinhole(
            intrinsic_matrix=o3d.core.Tensor(Ks, dtype=o3d.core.Dtype.Float64),
            extrinsic_matrix=o3d.core.Tensor(w2c, dtype=o3d.core.Dtype.Float64),
            width_px=rw,
            height_px=rh,
        )
        yy, xx = np.mgrid[0:rh, 0:rw]
        ray_x = (xx.astype(np.float32) - Ks[0, 2]) / Ks[0, 0]
        ray_y = (yy.astype(np.float32) - Ks[1, 2]) / Ks[1, 1]
        ray_norm = np.sqrt(ray_x * ray_x + ray_y * ray_y + 1.0)
        d_gs_s = cv2.resize(depth_gs, (rw, rh), interpolation=cv2.INTER_LINEAR)
        a_gs_s = cv2.resize(alpha_gs, (rw, rh), interpolation=cv2.INTER_LINEAR)

        clay, hit_cov, d_rel, d_abs = _raycast_clay(scene_rc, faces, vnormals, rays, c2w, ray_norm, rw, rh, d_gs_s, a_gs_s)
        covs.append(hit_cov)
        depth_rel_diffs.append(d_rel)
        depth_abs_diffs.append(d_abs)

        gt_s = np.asarray(gt_pil.resize((rw, rh), Image.Resampling.LANCZOS), dtype=np.uint8)
        view_entry: dict[str, Any] = {
            "frame_id": img_name,
            "comparison_path": f"mesh_shaded_comparisons/mesh_cmp_{Path(img_name).stem}.png",
            "hit_coverage_ratio": round(hit_cov, 4),
            "median_depth_rel_diff": round(d_rel, 4),
            "median_depth_abs_diff": round(d_abs, 4),
        }

        if has_cmp and scene_rc_cmp is not None:
            clay_cmp, cmp_cov, cmp_rel, cmp_abs = _raycast_clay(
                scene_rc_cmp, faces_cmp, vnormals_cmp, rays, c2w, ray_norm, rw, rh, d_gs_s, a_gs_s
            )
            cmp_covs.append(cmp_cov)
            cmp_depth_rel_diffs.append(cmp_rel)
            cmp_depth_abs_diffs.append(cmp_abs)
            view_entry["mvs_only_hit_coverage_ratio"] = round(cmp_cov, 4)
            view_entry["mvs_only_median_depth_rel_diff"] = round(cmp_rel, 4)
            body = np.concatenate([gt_s, clay_cmp, clay], axis=1)
            bar_h = 26
            header = Image.new("RGB", (body.shape[1], bar_h), (18, 22, 30))
            draw = ImageDraw.Draw(header)
            draw.text((8, 6), f"GT ({Path(img_name).stem})", fill=(235, 240, 248))
            draw.text((rw + 8, 6), f"Pure MVS Clay (cov {cmp_cov*100:.1f}%)", fill=(210, 222, 238))
            draw.text((2 * rw + 8, 6), f"MVS+3DGS Fill Clay (cov {hit_cov*100:.1f}%, d_rel {d_rel*100:.1f}%)", fill=(150, 238, 190))
            side = np.concatenate([np.asarray(header, dtype=np.uint8), body], axis=0)
        else:
            side = np.concatenate([gt_s, clay], axis=1)

        rel_cmp = view_entry["comparison_path"]
        dst_cmp = out_dir / rel_cmp
        Image.fromarray(side).save(dst_cmp, optimize=True)
        out_files.append({
            "path": rel_cmp,
            "role": "mesh_shaded_comparison",
            "mime": "image/png",
            "size": dst_cmp.stat().st_size,
            "sha256": _sha256_file(dst_cmp),
        })
        shaded_views_audit.append(view_entry)

    bbox_alignment = _compute_bbox_alignment(verts, gs_means_core)
    eval_summary: dict[str, Any] = {
        "triangles": int(len(faces)),
        "vertices": int(len(verts)),
        "glb_bytes": int(glb_path.stat().st_size),
        "coverage_ratio": round(float(np.mean(covs)) if covs else 0.0, 4),
        "median_depth_rel_diff": round(float(np.median(depth_rel_diffs)) if depth_rel_diffs else 1.0, 4),
        "median_depth_abs_diff": round(float(np.median(depth_abs_diffs)) if depth_abs_diffs else 1.0, 4),
        "bbox_alignment": bbox_alignment,
        "shaded_views": shaded_views_audit,
    }
    if has_cmp:
        eval_summary["mvs_only_baseline"] = {
            "triangles": int(len(faces_cmp)),
            "vertices": int(len(verts_cmp)),
            "coverage_ratio": round(float(np.mean(cmp_covs)) if cmp_covs else 0.0, 4),
            "median_depth_rel_diff": round(float(np.median(cmp_depth_rel_diffs)) if cmp_depth_rel_diffs else 1.0, 4),
            "median_depth_abs_diff": round(float(np.median(cmp_depth_abs_diffs)) if cmp_depth_abs_diffs else 1.0, 4),
            "bbox_alignment": _compute_bbox_alignment(verts_cmp, gs_means_core),
        }
    return eval_summary, out_files


def resolve_mesh_fill_flags(manifest: Any) -> dict[str, bool]:
    """Resolve D5 mesh fill flags; Route D defaults to Pure MVS + RANSAC Plane Fill with mono fill OFF."""
    method = str(getattr(manifest, "mesh_method", "colmap_mvs_plane_fill_tsdf"))
    enable_gs_fill = method == "colmap_mvs_gs_fill_tsdf"
    enable_plane_fill = method in ("colmap_mvs_plane_fill_tsdf", "colmap_mvs_plane_mono_tsdf")
    explicit_mono = bool(getattr(manifest, "enable_mono_depth_fill", False))
    enable_mono_fill = (method == "colmap_mvs_plane_mono_tsdf") or (explicit_mono and enable_plane_fill)
    return {
        "enable_gs_fill": enable_gs_fill,
        "enable_plane_fill": enable_plane_fill,
        "enable_mono_fill": enable_mono_fill,
    }


def _run_optional_mono_fill(
    *,
    enable_mono_fill: bool,
    mvs_views_cache: list[dict[str, Any]],
    plus_plane_mesh: Any,
    fill_aabb_min: np.ndarray,
    fill_aabb_max: np.ndarray,
    depth_min: float,
    depth_max: float,
    voxel_length: float,
    trunc_mult: float,
    models_dir: Path | None,
    mono_fill_opts: dict[str, Any] | None,
) -> tuple[Any | None, dict[str, Any]]:
    """Run optional Marigold Depth + UPerNet sky fill ONLY when explicitly enabled (zero model load when disabled)."""
    if not enable_mono_fill:
        return None, {"enabled": False}
    from mesh_fill import fuse_mono_depth_remaining_holes, predict_marigold_depths, segment_sky_masks

    mdir = models_dir or Path(os.environ.get("WORLD_CAPTURE_MODELS_DIR", "/models/world-capture"))
    m_opts = mono_fill_opts or {}
    view_img_map = {mv["frame_id"]: mv["image_path"] for mv in mvs_views_cache}
    sky_masks, sky_sec = segment_sky_masks(view_img_map, mdir, dilate_px=11)
    mono_depths, mono_pred_sec = predict_marigold_depths(
        view_img_map,
        mdir,
        denoising_steps=int(m_opts.get("denoising_steps", 4)),
        processing_resolution=768,
    )
    mono_mesh, mono_fill_audit = fuse_mono_depth_remaining_holes(
        mvs_views=mvs_views_cache,
        mono_depths=mono_depths,
        sky_masks=sky_masks,
        plus_plane_mesh=plus_plane_mesh,
        fill_aabb_min=fill_aabb_min,
        fill_aabb_max=fill_aabb_max,
        depth_min=depth_min,
        depth_max=depth_max,
        voxel_length=voxel_length,
        trunc_mult=trunc_mult,
        max_rel_residual=float(m_opts.get("max_rel_residual", 0.12)),
        min_corr=float(m_opts.get("min_corr", 0.70)),
    )
    mono_fill_audit["sky_seg_elapsed_sec"] = sky_sec
    mono_fill_audit["marigold_predict_elapsed_sec"] = mono_pred_sec
    mono_depths.clear()
    sky_masks.clear()
    return mono_mesh, mono_fill_audit


def _extract_colmap_mvs_tsdf_mesh(
    undist_dir: Path,
    undist_rec: Any,
    gs_ctx: dict[str, Any],
    train_names: list[str],
    enable_person_mask: bool,
    max_image_size: int,
    out_dir: Path,
    *,
    enable_gs_hole_fill: bool = False,
    gs_ref_depths_map: dict[str, Path] | None = None,
    gs_depth_render_elapsed: float = 0.0,
    gs_fill_min_alpha: float = 0.95,
    precomputed_cfg_meta: dict[str, Any] | None = None,
    enable_plane_fill: bool = False,
    enable_mono_fill: bool = False,
    models_dir: Path | None = None,
    plane_fill_opts: dict[str, Any] | None = None,
    mono_fill_opts: dict[str, Any] | None = None,
) -> tuple[dict[str, Any], list[dict[str, Any]]]:
    """D5: CUDA COLMAP 4.2.1 PatchMatch MVS + Bounded TSDF + optional RANSAC Plane Fill + Marigold Mono Depth Fill."""
    import cv2
    import open3d as o3d
    import trimesh
    from mesh_fill import (
        build_combined_legacy_mesh,
        budget_scene,
        export_tagged_glb_scene,
        extract_planes_and_fill_tsdf_holes,
        fuse_mono_depth_remaining_holes,
        predict_marigold_depths,
        render_staged_comparison_and_alignment,
        segment_sky_masks,
    )

    t0 = time.perf_counter()
    colmap_mvs_bin = Path(os.environ.get("WORLD_CAPTURE_COLMAP_MVS_BIN", "/opt/colmap-mvs/bin/colmap-mvs"))
    if not colmap_mvs_bin.is_file():
        raise RuntimeError(f"COLMAP_MVS_BIN_MISSING: {colmap_mvs_bin}")

    with _VRAMTracker(interval=0.25) as d5_vram:
        cfg_meta = precomputed_cfg_meta or _write_train_only_patchmatch_cfg(undist_dir, undist_rec, train_names, top_k=12, max_ref_views=72)
        ref_names = cfg_meta["ref_names"]

        # 1. CUDA PatchMatch Stereo (parallax-selected keyframes + COLMAP native per-image SfM depth bounds)
        t_pm = time.perf_counter()
        pm_cmd = [
            str(colmap_mvs_bin),
            "patch_match_stereo",
            "--workspace_path", str(undist_dir),
            "--max_image_size", str(max_image_size),
            "--window_radius", "7",
            "--window_step", "2",
            "--num_samples", "15",
            "--num_iterations", "5",
            "--geom_consistency", "1",
            "--filter", "1",
            "--filter_min_ncc", "0.05",
            "--filter_min_triangulation_angle", "1.0",
            "--filter_min_num_consistent", "1",
            "--filter_geom_consistency_max_cost", "2.0",
            "--cache_size", "8.0",
            "--gpu_index", "0",
        ]
        pm_proc = subprocess.run(pm_cmd, capture_output=True, text=True)
        if pm_proc.returncode != 0:
            tail = (pm_proc.stderr or pm_proc.stdout or "")[-1000:].strip()
            raise RuntimeError(f"COLMAP_PATCHMATCH_FAILED: rc={pm_proc.returncode} detail={tail}")
        pm_elapsed = round(time.perf_counter() - t_pm, 2)

        # 2. COLMAP StereoFusion (produces multi-view consistent fused.ply reference)
        t_sf = time.perf_counter()
        fused_ply = undist_dir / "stereo" / "fused.ply"
        sf_cmd = [
            str(colmap_mvs_bin),
            "stereo_fusion",
            "--workspace_path", str(undist_dir),
            "--output_path", str(fused_ply),
            "--input_type", "geometric",
            "--max_image_size", str(max_image_size),
            "--min_num_pixels", "3",
            "--max_reproj_error", "2.0",
            "--max_depth_error", "0.02",
            "--max_normal_error", "15.0",
            "--cache_size", "8.0",
        ]
        masks_root = undist_dir / "masks"
        if enable_person_mask and masks_root.is_dir():
            sf_cmd.extend(["--mask_path", str(masks_root)])
        sf_proc = subprocess.run(sf_cmd, capture_output=True, text=True)
        fused_points = 0
        if sf_proc.returncode == 0:
            for line in (sf_proc.stdout or "").splitlines():
                if line.startswith("STEREO_FUSION_POINTS="):
                    try:
                        fused_points = int(line.split("=", 1)[1].strip())
                    except ValueError:
                        pass
        sf_elapsed = round(time.perf_counter() - t_sf, 2)

        # 3. Bounded Open3D Tensor VoxelBlockGrid TSDF Fusion (Pure MVS + optional strictly-gated 3DGS hole-fill)
        t_tsdf = time.perf_counter()
        import open3d.core as o3c

        norm_scale = float(gs_ctx["norm_scale"])
        sfm_pts_norm = gs_ctx["sfm_pts_norm"]
        gs_means_core = gs_ctx["gs_means_core"]
        image_lookup = gs_ctx["image_lookup"]
        depth_dir = undist_dir / "stereo" / "depth_maps"

        # Compute robust core AABB (p05..p95) for TSDF clipping and tight SfM/MVS AABB for 3DGS hole-fill
        if len(gs_means_core) >= 100:
            core_min = np.percentile(gs_means_core, 5, axis=0).astype(np.float64)
            core_max = np.percentile(gs_means_core, 95, axis=0).astype(np.float64)
        elif len(sfm_pts_norm) >= 20:
            core_min = np.percentile(sfm_pts_norm, 5, axis=0).astype(np.float64)
            core_max = np.percentile(sfm_pts_norm, 95, axis=0).astype(np.float64)
        else:
            cam_centers = np.stack([v["c2w"][:3, 3] for v in image_lookup.values()], axis=0)
            core_min = np.min(cam_centers, axis=0) - 1.0
            core_max = np.max(cam_centers, axis=0) + 1.0
        sfm_core_diag = max(float(np.linalg.norm(core_max - core_min)), 0.5)
        pad = 0.45 * sfm_core_diag
        clip_min = core_min - pad
        clip_max = core_max + pad

        # Tight surface-anchored AABB for 3DGS hole-filling (uses real SfM/fused points, never sky Gaussians)
        anchor_pts = sfm_pts_norm
        if fused_ply.is_file() and fused_points >= 1000:
            try:
                pcd_anchor = o3d.io.read_point_cloud(str(fused_ply))
                pts_ac = np.asarray(pcd_anchor.points, dtype=np.float64)
                if len(pts_ac) >= 1000:
                    stride_a = max(1, len(pts_ac) // 50000)
                    T_norm_a = gs_ctx["transform"]
                    pts_an = (pts_ac[::stride_a] @ T_norm_a[:3, :3].T) + T_norm_a[:3, 3][None, :]
                    anchor_pts = np.concatenate([sfm_pts_norm, pts_an], axis=0) if len(sfm_pts_norm) > 0 else pts_an
            except Exception:
                pass
        if len(anchor_pts) >= 20:
            anc_min = np.percentile(anchor_pts, 2, axis=0).astype(np.float64)
            anc_max = np.percentile(anchor_pts, 98, axis=0).astype(np.float64)
            anc_diag = max(float(np.linalg.norm(anc_max - anc_min)), 0.5)
            fill_aabb_min = anc_min - 0.15 * anc_diag
            fill_aabb_max = anc_max + 0.15 * anc_diag
        else:
            fill_aabb_min = core_min - 0.15 * sfm_core_diag
            fill_aabb_max = core_max + 0.15 * sfm_core_diag

        # Pass 1: gather global depth quantiles across keyframe geometric depth maps
        valid_entries: list[tuple[str, Path, dict[str, Any]]] = []
        depth_samples: list[np.ndarray] = []
        geo_valid_ratios: list[float] = []
        for n in ref_names:
            meta = image_lookup.get(n)
            if meta is None:
                continue
            dpath = depth_dir / f"{n}.geometric.bin"
            if not dpath.is_file():
                dpath = depth_dir / f"{n}.photometric.bin"
            if not dpath.is_file():
                continue
            d_raw = _read_colmap_mvs_array(dpath)
            d_norm = d_raw * norm_scale
            pos = d_norm[(d_norm > 0.02) & np.isfinite(d_norm)]
            geo_valid_ratios.append(float(pos.size) / max(float(d_norm.size), 1.0))
            if pos.size < 256:
                continue
            valid_entries.append((n, dpath, meta))
            step = max(1, pos.size // 4000)
            depth_samples.append(pos[::step])

        if not valid_entries or not depth_samples:
            raise RuntimeError("COLMAP_MVS_NO_VALID_DEPTH_MAPS")

        all_d = np.concatenate(depth_samples, axis=0)
        p01 = float(np.percentile(all_d, 1))
        p50 = float(np.percentile(all_d, 50))
        p95 = float(np.percentile(all_d, 95))
        depth_min = max(0.05, p01 * 0.5)
        depth_max = min(p95 * 1.25, sfm_core_diag * 1.45)
        if depth_max <= depth_min + 0.1:
            depth_max = depth_min + max(1.0, sfm_core_diag)

        # Anchor voxel resolution and plane scale to median scene depth (p50) when far outdoor points inflate core_diag
        eff_scene_diag = float(min(sfm_core_diag, max(p50 * 4.2, 2.0)))
        voxel_length = float(np.clip(eff_scene_diag / 240.0, 0.015, 0.045))
        trunc_mult = 5.0
        sdf_trunc = voxel_length * trunc_mult

        tsdf_dev = o3c.Device("CPU:0")
        vbg_mvs = o3d.t.geometry.VoxelBlockGrid(
            attr_names=("tsdf", "weight", "color"),
            attr_dtypes=(o3c.float32, o3c.float32, o3c.float32),
            attr_channels=((1,), (1,), (3,)),
            voxel_size=voxel_length,
            block_resolution=16,
            block_count=60000,
            device=tsdf_dev,
        )
        vbg_filled = (
            o3d.t.geometry.VoxelBlockGrid(
                attr_names=("tsdf", "weight", "color"),
                attr_dtypes=(o3c.float32, o3c.float32, o3c.float32),
                attr_channels=((1,), (1,), (3,)),
                voxel_size=voxel_length,
                block_resolution=16,
                block_count=100000,
                device=tsdf_dev,
            )
            if enable_gs_hole_fill and gs_ref_depths_map
            else None
        )

        # Preload 3DGS ref depth/alpha maps resized to each keyframe's MVS (dw, dh) for fast cross-view checks
        gs_view_cache: list[dict[str, Any] | None] = [None] * len(valid_entries)
        if vbg_filled is not None and gs_ref_depths_map:
            for idx_e, (n, dpath, meta) in enumerate(valid_entries):
                npz_p = gs_ref_depths_map.get(n)
                if npz_p is None or not npz_p.is_file():
                    continue
                d_raw_hdr = _read_colmap_mvs_array(dpath)
                dh, dw = d_raw_hdr.shape
                with np.load(npz_p) as zf:
                    d_gs_r = zf["depth"].astype(np.float32)
                    a_gs_r = zf["alpha"].astype(np.float32)
                if d_gs_r.shape != (dh, dw):
                    d_gs_r = cv2.resize(d_gs_r, (dw, dh), interpolation=cv2.INTER_LINEAR)
                    a_gs_r = cv2.resize(a_gs_r, (dw, dh), interpolation=cv2.INTER_LINEAR)
                K_c = meta["K"].copy()
                K_c[0, :] *= dw / float(meta["orig_w"])
                K_c[1, :] *= dh / float(meta["orig_h"])
                c2w_c = meta["c2w"]
                gs_view_cache[idx_e] = {
                    "d_gs": d_gs_r,
                    "alpha_gs": a_gs_r,
                    "K": K_c,
                    "c2w": c2w_c,
                    "w2c": np.linalg.inv(c2w_c),
                }

        # Pass 2: integrate pure MVS (vbg_mvs) and optional 3DGS hole-fill (vbg_filled), caching MVS views for plane/mono stages
        integrated_views = 0
        mvs_views_cache: list[dict[str, Any]] = []
        hole_fill_per_view: list[dict[str, Any]] = []
        agg_rejects: dict[str, int] = {
            "person_mask": 0,
            "low_alpha": 0,
            "depth_bounds": 0,
            "depth_discontinuity": 0,
            "outside_core_aabb": 0,
            "multiview_inconsistent": 0,
        }
        view_reject_reasons: dict[str, int] = {}

        for idx_e, (n, dpath, meta) in enumerate(valid_entries):
            d_raw = _read_colmap_mvs_array(dpath)
            dh, dw = d_raw.shape
            d_norm = d_raw.astype(np.float32) * np.float32(norm_scale)

            static_mask = np.ones((dh, dw), dtype=bool)
            if enable_person_mask:
                mpath = masks_root / f"{n}.png"
                if mpath.is_file():
                    m_im = np.asarray(Image.open(mpath).convert("L").resize((dw, dh), Image.Resampling.NEAREST))
                    static_mask = m_im > 127

            valid = static_mask & np.isfinite(d_norm) & (d_norm >= depth_min) & (d_norm <= depth_max)
            if np.sum(valid) < 256:
                continue

            p95_v = float(np.percentile(d_norm[valid], 95))
            valid &= d_norm <= (p95_v * 1.15)

            rgb_pil = Image.open(meta["image_path"]).convert("RGB")
            actual_w, actual_h = rgb_pil.size
            K = meta["K"].copy()
            K[0, :] *= dw / float(actual_w)
            K[1, :] *= dh / float(actual_h)
            c2w = meta["c2w"]

            # Frustum + core AABB clipping in world coordinates for MVS valid pixels
            yy, xx = np.mgrid[0:dh, 0:dw]
            zv = d_norm[valid].astype(np.float64)
            xv = (xx[valid].astype(np.float64) - K[0, 2]) * zv / K[0, 0]
            yv = (yy[valid].astype(np.float64) - K[1, 2]) * zv / K[1, 1]
            pts_w = (np.stack([xv, yv, zv], axis=-1) @ c2w[:3, :3].T) + c2w[:3, 3][None, :]
            in_box = np.all((pts_w >= clip_min[None, :]) & (pts_w <= clip_max[None, :]), axis=-1)
            d_mvs_clean = np.zeros((dh, dw), dtype=np.float32)
            mvs_valid_final = np.zeros((dh, dw), dtype=bool)
            v_ys, v_xs = np.nonzero(valid)
            d_mvs_clean[v_ys[in_box], v_xs[in_box]] = d_norm[v_ys[in_box], v_xs[in_box]]
            mvs_valid_final[v_ys[in_box], v_xs[in_box]] = True
            if int(np.sum(in_box)) < 256:
                continue

            rgb_im = np.asarray(rgb_pil.resize((dw, dh), Image.Resampling.BILINEAR), dtype=np.float32) / 255.0
            color_t = o3d.t.geometry.Image(o3c.Tensor(np.ascontiguousarray(rgb_im), dtype=o3c.float32, device=tsdf_dev))
            K_t = o3c.Tensor(np.ascontiguousarray(K, dtype=np.float64), dtype=o3c.float64, device=tsdf_dev)
            w2c_t = o3c.Tensor(np.ascontiguousarray(np.linalg.inv(c2w), dtype=np.float64), dtype=o3c.float64, device=tsdf_dev)
            depth_max_v = float(min(depth_max, p95_v * 1.2))

            depth_mvs_t = o3d.t.geometry.Image(o3c.Tensor(np.ascontiguousarray(d_mvs_clean[:, :, None]), dtype=o3c.float32, device=tsdf_dev))
            fb_mvs = vbg_mvs.compute_unique_block_coordinates(depth_mvs_t, K_t, w2c_t, 1.0, depth_max_v, trunc_mult)
            if len(fb_mvs) > 0:
                vbg_mvs.integrate(fb_mvs, depth_mvs_t, color_t, K_t, K_t, w2c_t, 1.0, depth_max_v, trunc_mult)

            if enable_plane_fill or enable_mono_fill:
                mvs_views_cache.append({
                    "frame_id": n,
                    "image_path": meta["image_path"],
                    "d_mvs": d_mvs_clean,
                    "static_mask": static_mask,
                    "rgb_im": rgb_im,
                    "K": K,
                    "c2w": c2w,
                    "w2c": np.linalg.inv(c2w),
                    "cam_center": c2w[:3, 3].copy(),
                })

            if vbg_filled is not None:
                gs_cur = gs_view_cache[idx_e]
                if gs_cur is not None:
                    nbs = [
                        gs_view_cache[j]
                        for j in range(max(0, idx_e - 3), min(len(valid_entries), idx_e + 4))
                        if j != idx_e and gs_view_cache[j] is not None
                    ]
                    d_filled, _, hf_info = _fill_mvs_holes_with_gs_depth(
                        d_mvs_norm=d_mvs_clean,
                        mvs_valid=mvs_valid_final,
                        d_gs=gs_cur["d_gs"],
                        alpha_gs=gs_cur["alpha_gs"],
                        static_mask=static_mask,
                        K=K,
                        c2w=c2w,
                        depth_min=depth_min,
                        depth_max=depth_max,
                        fill_aabb_min=fill_aabb_min,
                        fill_aabb_max=fill_aabb_max,
                        min_alpha=gs_fill_min_alpha,
                        neighbor_views=nbs,
                    )
                    hf_info["frame_id"] = n
                    hole_fill_per_view.append(hf_info)
                    if hf_info["rejected_reason"]:
                        rr = hf_info["rejected_reason"]
                        view_reject_reasons[rr] = view_reject_reasons.get(rr, 0) + 1
                    for rk, rv in hf_info["reject_counts"].items():
                        agg_rejects[rk] = agg_rejects.get(rk, 0) + int(rv)
                else:
                    d_filled = d_mvs_clean
                depth_fill_t = o3d.t.geometry.Image(o3c.Tensor(np.ascontiguousarray(d_filled[:, :, None]), dtype=o3c.float32, device=tsdf_dev))
                fb_fill = vbg_filled.compute_unique_block_coordinates(depth_fill_t, K_t, w2c_t, 1.0, depth_max_v, trunc_mult)
                if len(fb_fill) > 0:
                    vbg_filled.integrate(fb_fill, depth_fill_t, color_t, K_t, K_t, w2c_t, 1.0, depth_max_v, trunc_mult)

            integrated_views += 1

        gs_view_cache.clear()
        if integrated_views == 0:
            raise RuntimeError("TSDF_NO_INTEGRATED_VIEWS")

        mesh_mvs, raw_tris_mvs = _clean_tsdf_mesh(vbg_mvs, weight_threshold=2.0, fallback_min_tris=25000)
        del vbg_mvs
        gc.collect()
        tsdf_elapsed = round(time.perf_counter() - t_tsdf, 2)

        plane_fill_audit: dict[str, Any] = {"enabled": False}
        mono_fill_audit: dict[str, Any] = {"enabled": False}
        triangles_by_tag: dict[str, int] = {}
        glb_path = out_dir / "scene_raw.glb"

        if enable_plane_fill or enable_mono_fill:
            plane_patches: dict[str, tuple[np.ndarray, np.ndarray, np.ndarray]] = {
                "floor": (np.zeros((0, 3), dtype=np.float32), np.zeros((0, 3), dtype=np.int32), np.zeros((0, 3), dtype=np.float32)),
                "wall": (np.zeros((0, 3), dtype=np.float32), np.zeros((0, 3), dtype=np.int32), np.zeros((0, 3), dtype=np.float32)),
                "ceiling": (np.zeros((0, 3), dtype=np.float32), np.zeros((0, 3), dtype=np.int32), np.zeros((0, 3), dtype=np.float32)),
            }
            if enable_plane_fill and fused_ply.is_file() and fused_points >= 200:
                pcd_pf = o3d.io.read_point_cloud(str(fused_ply))
                pts_pc = np.asarray(pcd_pf.points, dtype=np.float64)
                nrms_pc = np.asarray(pcd_pf.normals, dtype=np.float64) if pcd_pf.has_normals() else None
                T_norm_p = gs_ctx["transform"]
                pts_pn = (pts_pc @ T_norm_p[:3, :3].T) + T_norm_p[:3, 3][None, :]
                R_only = T_norm_p[:3, :3] / max(norm_scale, 1e-8)
                nrms_pn = (nrms_pc @ R_only.T) if nrms_pc is not None and len(nrms_pc) == len(pts_pc) else None
                if nrms_pn is not None:
                    nrms_pn /= np.maximum(np.linalg.norm(nrms_pn, axis=-1, keepdims=True), 1e-8)
                cam_c2ws_all = [v["c2w"] for v in image_lookup.values()]
                p_opts = plane_fill_opts or {}
                plane_patches, plane_fill_audit = extract_planes_and_fill_tsdf_holes(
                    pts_norm=pts_pn,
                    nrms_norm=nrms_pn,
                    mvs_mesh=mesh_mvs,
                    cam_c2ws=cam_c2ws_all,
                    mvs_views=mvs_views_cache,
                    core_diag=eff_scene_diag,
                    voxel_length=voxel_length,
                    max_planes=int(p_opts.get("max_planes", 12)),
                    min_inliers=int(p_opts.get("min_inliers", 2500)),
                    min_area_frac=float(p_opts.get("min_area_frac", 0.015)),
                    distance_frac=float(p_opts.get("distance_frac", 0.008)),
                    allow_ceiling=bool(p_opts.get("allow_ceiling", True)),
                )

            plus_plane_mesh, _ = build_combined_legacy_mesh(mesh_mvs, plane_patches, None)
            mono_mesh, mono_fill_audit = _run_optional_mono_fill(
                enable_mono_fill=enable_mono_fill,
                mvs_views_cache=mvs_views_cache,
                plus_plane_mesh=plus_plane_mesh,
                fill_aabb_min=fill_aabb_min,
                fill_aabb_max=fill_aabb_max,
                depth_min=depth_min,
                depth_max=depth_max,
                voxel_length=voxel_length,
                trunc_mult=trunc_mult,
                models_dir=models_dir,
                mono_fill_opts=mono_fill_opts,
            )

            mvs_views_cache.clear()
            raw_tris_before_clean = raw_tris_mvs
            mesh_mvs, plane_patches, mono_mesh = budget_scene(mesh_mvs, plane_patches, mono_mesh)
            triangles_by_tag = export_tagged_glb_scene(mesh_mvs, plane_patches, mono_mesh, glb_path)
            eval_summary, out_files = render_staged_comparison_and_alignment(
                mvs_mesh=mesh_mvs,
                plane_patches=plane_patches,
                mono_mesh=mono_mesh,
                glb_path=glb_path,
                alignment_views=gs_ctx["alignment_views"],
                gs_means_core=gs_ctx["gs_means_core"],
                out_dir=out_dir,
                include_mono_panel=enable_mono_fill,
                compute_bbox_fn=_compute_bbox_alignment,
                sha256_fn=_sha256_file,
            )
            if plane_fill_audit.get("enabled"):
                plane_fill_audit["coverage_before_fill"] = eval_summary["coverage_stages"]["pure_mvs"]
                plane_fill_audit["coverage_after_fill"] = eval_summary["coverage_stages"]["plus_plane"]
            if mono_fill_audit.get("enabled"):
                mono_fill_audit["coverage_before_mono"] = eval_summary["coverage_stages"]["plus_plane"]
                mono_fill_audit["coverage_after_mono"] = eval_summary["coverage_stages"]["plus_plane_mono"]
        else:
            mvs_views_cache.clear()
            if vbg_filled is not None:
                mesh_final, raw_tris_before_clean = _clean_tsdf_mesh(vbg_filled, weight_threshold=2.0, fallback_min_tris=25000)
                compare_mesh = mesh_mvs
            else:
                mesh_final = mesh_mvs
                raw_tris_before_clean = raw_tris_mvs
                compare_mesh = None

            verts = np.asarray(mesh_final.vertices, dtype=np.float32)
            faces = np.asarray(mesh_final.triangles, dtype=np.int32)
            vcols = np.asarray(mesh_final.vertex_colors, dtype=np.float32) if mesh_final.has_vertex_colors() else None
            tm = trimesh.Trimesh(
                vertices=verts,
                faces=faces,
                vertex_colors=(np.clip(vcols, 0.0, 1.0) * 255).astype(np.uint8) if vcols is not None and len(vcols) == len(verts) else None,
            )
            tm.export(str(glb_path))

            eval_summary, out_files = _render_shaded_mesh_and_alignment(
                mesh=mesh_final,
                glb_path=glb_path,
                alignment_views=gs_ctx["alignment_views"],
                gs_means_core=gs_ctx["gs_means_core"],
                out_dir=out_dir,
                compare_mesh=compare_mesh,
            )

        # 4. Project COLMAP fused.ply back onto first interior view to verify MVS-to-GT & 3DGS alignment
        fused_proj_stats: dict[str, Any] = {}
        if fused_ply.is_file() and fused_points > 0 and gs_ctx["alignment_views"]:
            try:
                pcd_f = o3d.io.read_point_cloud(str(fused_ply))
                pts_c = np.asarray(pcd_f.points, dtype=np.float64)
                cols_c = np.asarray(pcd_f.colors, dtype=np.float32) if pcd_f.has_colors() else None
                if len(pts_c) > 0:
                    T_norm = gs_ctx["transform"]
                    pts_n = (pts_c @ T_norm[:3, :3].T) + T_norm[:3, 3][None, :]
                    v0 = gs_ctx["alignment_views"][0]
                    gt_pil0 = Image.open(v0["image_path"]).convert("RGB")
                    d_gs0 = v0["depth_gs"]
                    h0, w0 = d_gs0.shape
                    sc0 = min(1.0, 960.0 / max(w0, h0))
                    rw0, rh0 = max(64, int(round(w0 * sc0))), max(64, int(round(h0 * sc0)))
                    K0 = v0["K"].astype(np.float64).copy()
                    K0[0, :] *= rw0 / float(w0)
                    K0[1, :] *= rh0 / float(h0)
                    w2c0 = np.linalg.inv(v0["c2w"].astype(np.float64))
                    p_cam = (pts_n @ w2c0[:3, :3].T) + w2c0[:3, 3][None, :]
                    in_front = p_cam[:, 2] > 0.05
                    p_cam = p_cam[in_front]
                    c_keep = cols_c[in_front] if cols_c is not None and len(cols_c) == len(pts_c) else None
                    us = np.round(K0[0, 0] * p_cam[:, 0] / p_cam[:, 2] + K0[0, 2]).astype(np.int32)
                    vs = np.round(K0[1, 1] * p_cam[:, 1] / p_cam[:, 2] + K0[1, 2]).astype(np.int32)
                    in_img = (us >= 0) & (us < rw0) & (vs >= 0) & (vs < rh0)
                    us, vs, zs = us[in_img], vs[in_img], p_cam[in_img, 2]
                    c_keep = c_keep[in_img] if c_keep is not None else None
                    # Z-buffer splat (far-to-near sort)
                    order = np.argsort(-zs)
                    canvas = np.full((rh0, rw0, 3), np.array([24, 28, 36], dtype=np.uint8), dtype=np.uint8)
                    zbuf = np.full((rh0, rw0), np.inf, dtype=np.float32)
                    us_o, vs_o, zs_o = us[order], vs[order], zs[order]
                    if c_keep is not None:
                        rgb_u8 = np.clip(c_keep[order] * 255.0, 0, 255).astype(np.uint8)
                    else:
                        rgb_u8 = np.full((len(order), 3), 210, dtype=np.uint8)
                    canvas[vs_o, us_o] = rgb_u8
                    zbuf[vs_o, us_o] = zs_o.astype(np.float32)
                    hit_f = np.isfinite(zbuf)
                    d_gs_r = cv2.resize(d_gs0, (rw0, rh0), interpolation=cv2.INTER_LINEAR)
                    vf = hit_f & (d_gs_r > 0.05) & np.isfinite(d_gs_r)
                    f_rel = float(np.median(np.abs(zbuf[vf] - d_gs_r[vf]) / d_gs_r[vf])) if np.any(vf) else 1.0
                    gt_r0 = np.asarray(gt_pil0.resize((rw0, rh0), Image.Resampling.LANCZOS), dtype=np.uint8)
                    rel_fp = f"mesh_shaded_comparisons/fused_ply_proj_{Path(v0['frame_id']).stem}.png"
                    dst_fp = out_dir / rel_fp
                    Image.fromarray(np.concatenate([gt_r0, canvas], axis=1)).save(dst_fp, optimize=True)
                    out_files.append({
                        "path": rel_fp,
                        "role": "mesh_shaded_comparison",
                        "mime": "image/png",
                        "size": dst_fp.stat().st_size,
                        "sha256": _sha256_file(dst_fp),
                    })
                    fused_proj_stats = {
                        "frame_id": v0["frame_id"],
                        "comparison_path": rel_fp,
                        "projected_points": int(len(us)),
                        "pixel_hit_ratio": round(float(hit_f.mean()), 4),
                        "median_depth_rel_diff_vs_3dgs": round(f_rel, 4),
                    }
            except Exception:
                pass

    d5_peak_vram = round(float(d5_vram.peak_mib), 2)
    d5_elapsed = round(time.perf_counter() - t0 + gs_depth_render_elapsed, 2)
    hole_fill_audit: dict[str, Any] = {"enabled": bool(vbg_filled is not None)}
    if vbg_filled is not None:
        accepted_views = [v for v in hole_fill_per_view if v["accepted"]]
        hole_fill_audit.update({
            "min_alpha": float(gs_fill_min_alpha),
            "gs_depth_render_elapsed_sec": gs_depth_render_elapsed,
            "views_evaluated": len(hole_fill_per_view),
            "views_accepted": len(accepted_views),
            "views_rejected": len(hole_fill_per_view) - len(accepted_views),
            "view_reject_reasons": view_reject_reasons,
            "mean_mvs_valid_ratio": round(float(np.mean([v["mvs_valid_ratio"] for v in hole_fill_per_view])) if hole_fill_per_view else 0.0, 4),
            "mean_gs_filled_ratio": round(float(np.mean([v["gs_filled_ratio"] for v in hole_fill_per_view])) if hole_fill_per_view else 0.0, 4),
            "mean_combined_valid_ratio": round(float(np.mean([v["combined_valid_ratio"] for v in hole_fill_per_view])) if hole_fill_per_view else 0.0, 4),
            "median_scale_ratio": round(float(np.median([v["scale_ratio"] for v in accepted_views if v["scale_ratio"] is not None])), 4) if accepted_views else None,
            "median_overlap_rel_diff": round(float(np.median([v["overlap_rel_diff"] for v in accepted_views if v["overlap_rel_diff"] is not None])), 4) if accepted_views else None,
            "pixel_reject_totals": agg_rejects,
            "coverage_before_fill": (eval_summary.get("mvs_only_baseline") or {}).get("coverage_ratio", 0.0),
            "coverage_after_fill": eval_summary.get("coverage_ratio", 0.0),
            "per_view": hole_fill_per_view,
        })
    if enable_plane_fill and enable_mono_fill:
        method_label = "colmap_mvs_plane_mono_bounded_tsdf"
        lic_label = (
            "BSD-3-Clause (COLMAP 4.2.1 MVS + SciPy) + Apache-2.0 (OpenImageIO 2.5 + OpenCV + Marigold code) "
            "+ CreativeML Open RAIL++-M (marigold-depth-v1-1 weights) + MIT (Open3D + trimesh + openmmlab/upernet-convnext-small)"
        )
    elif enable_plane_fill:
        method_label = "colmap_mvs_plane_fill_bounded_tsdf"
        lic_label = "BSD-3-Clause (COLMAP 4.2.1 MVS + SciPy) + Apache-2.0 (OpenImageIO 2.5 + OpenCV) + MIT (Open3D + trimesh)"
    elif vbg_filled is not None:
        method_label = "colmap_mvs_gs_fill_bounded_tsdf"
        lic_label = "BSD-3-Clause (COLMAP 4.2.1 MVS) + Apache-2.0 (OpenImageIO 2.5 + gsplat 1.5.3) + MIT (Open3D + trimesh)"
    else:
        method_label = "colmap_patchmatch_mvs_bounded_tsdf"
        lic_label = "BSD-3-Clause (COLMAP 4.2.1 MVS) + Apache-2.0 (OpenImageIO 2.5) + MIT (Open3D + trimesh)"

    mesh_audit = {
        "method": method_label,
        "license": lic_label,
        "role": "mesh_draft",
        **eval_summary,
        "triangles_by_tag": triangles_by_tag,
        "plane_fill": plane_fill_audit,
        "mono_depth_fill": mono_fill_audit,
        "hole_fill": hole_fill_audit,
        "mvs_stats": {
            "train_views_total": cfg_meta["total_train_views"],
            "train_views_configured": cfg_meta["ref_views_configured"],
            "median_source_parallax_deg": cfg_meta["median_source_parallax_deg"],
            "p90_source_parallax_deg": cfg_meta["p90_source_parallax_deg"],
            "sparse_z_p50_colmap": cfg_meta["sparse_z_p50"],
            "geo_z_p50_norm": round(p50, 4),
            "mean_geo_valid_ratio": round(float(np.mean(geo_valid_ratios)) if geo_valid_ratios else 0.0, 4),
            "valid_depth_maps": len(valid_entries),
            "integrated_views": integrated_views,
            "fused_ply_points": fused_points,
            "max_image_size": int(max_image_size),
            "norm_scale": round(norm_scale, 6),
            "sfm_core_diag_norm": round(sfm_core_diag, 4),
            "depth_min_norm": round(depth_min, 4),
            "depth_max_norm": round(depth_max, 4),
            "voxel_length_norm": round(voxel_length, 5),
            "sdf_trunc_norm": round(sdf_trunc, 5),
            "raw_triangles_before_clean": raw_tris_before_clean,
            "raw_triangles_mvs_only": raw_tris_mvs,
            "patchmatch_elapsed_sec": pm_elapsed,
            "stereo_fusion_elapsed_sec": sf_elapsed,
            "tsdf_cleanup_elapsed_sec": tsdf_elapsed,
            "fused_ply_projection": fused_proj_stats,
        },
        "d5_elapsed_sec": d5_elapsed,
        "elapsed_sec": d5_elapsed,
        "d5_peak_vram_mib": d5_peak_vram,
        "recommended_vram_budget_mib": round(d5_peak_vram * 1.2, 2),
    }
    return mesh_audit, out_files


def _extract_poisson_mesh_and_overlays(
    state: dict[str, Any],
    gs_ctx: dict[str, Any],
    out_dir: Path,
) -> tuple[dict[str, Any], list[dict[str, Any]]]:
    """D5 (optional legacy comparison): M2 3DGS Expected-Depth + Screened Poisson mesh draft (disabled by default)."""
    import open3d as o3d
    import trimesh

    t0 = time.perf_counter()
    parser = state["parser"]
    train_indices = state["train_indices_all"]
    render_view = state["render_view"]

    stride = max(1, len(train_indices) // 48)
    sample_idx = train_indices[::stride][:48]
    pts_list, cols_list, nrms_list = [], [], []

    for idx in sample_idx:
        rgb, depth, alpha, _ = render_view(idx)
        c2w = parser.camtoworlds[idx].astype(np.float64)
        cam_id = parser.camera_ids[idx]
        K = parser.Ks_dict[cam_id].astype(np.float64)
        fx, fy, cx, cy = K[0, 0], K[1, 1], K[0, 2], K[1, 2]
        h, w = depth.shape
        ys, xs = np.mgrid[0:h:4, 0:w:4]
        d = depth[ys, xs]
        a = alpha[ys, xs]
        c = rgb[ys, xs]
        valid = (a > 0.85) & (d > 0.1) & np.isfinite(d)
        if not np.any(valid):
            continue
        p90 = float(np.percentile(d[valid], 90))
        valid &= d <= (p90 * 1.35)
        if not np.any(valid):
            continue
        xv = xs[valid].astype(np.float64)
        yv = ys[valid].astype(np.float64)
        dv = d[valid].astype(np.float64)
        xc = (xv - cx) * dv / fx
        yc = (yv - cy) * dv / fy
        pts_cam = np.stack([xc, yc, dv], axis=-1)
        pts_w = (pts_cam @ c2w[:3, :3].T) + c2w[:3, 3][None, :]
        cam_pos = c2w[:3, 3]
        to_cam = cam_pos[None, :] - pts_w
        to_cam /= np.maximum(np.linalg.norm(to_cam, axis=-1, keepdims=True), 1e-6)
        pts_list.append(pts_w)
        cols_list.append(c[valid])
        nrms_list.append(to_cam)

    if not pts_list:
        raise RuntimeError("MESH_DRAFT_EMPTY_POINTCLOUD")

    pcd = o3d.geometry.PointCloud()
    pcd.points = o3d.utility.Vector3dVector(np.concatenate(pts_list, axis=0))
    pcd.colors = o3d.utility.Vector3dVector(np.concatenate(cols_list, axis=0))
    pcd.normals = o3d.utility.Vector3dVector(np.concatenate(nrms_list, axis=0))
    bbox = pcd.get_axis_aligned_bounding_box()
    diag = float(np.linalg.norm(bbox.get_extent()))
    voxel = max(diag / 450.0, 1e-4)
    pcd = pcd.voxel_down_sample(voxel_size=voxel)
    view_nrms = np.asarray(pcd.normals).copy()
    pcd.estimate_normals(search_param=o3d.geometry.KDTreeSearchParamHybrid(radius=voxel * 3.0, max_nn=30))
    est_nrms = np.asarray(pcd.normals).copy()
    flip = np.sum(est_nrms * view_nrms, axis=-1) < 0.0
    est_nrms[flip] *= -1.0
    pcd.normals = o3d.utility.Vector3dVector(est_nrms)

    mesh, densities = o3d.geometry.TriangleMesh.create_from_point_cloud_poisson(pcd, depth=9, linear_fit=False)
    dens = np.asarray(densities)
    mesh.remove_vertices_by_mask(dens < np.quantile(dens, 0.08))
    if len(mesh.triangles) > 250000:
        mesh = mesh.simplify_quadric_decimation(250000)
    mesh.compute_vertex_normals()

    verts = np.asarray(mesh.vertices, dtype=np.float32)
    faces = np.asarray(mesh.triangles, dtype=np.int32)
    vcols = np.asarray(mesh.vertex_colors, dtype=np.float32) if mesh.has_vertex_colors() else None
    tm = trimesh.Trimesh(vertices=verts, faces=faces, vertex_colors=(vcols * 255).astype(np.uint8) if vcols is not None and len(vcols) == len(verts) else None)
    glb_path = out_dir / "scene_raw.glb"
    tm.export(str(glb_path))

    eval_summary, out_files = _render_shaded_mesh_and_alignment(
        mesh=mesh,
        glb_path=glb_path,
        alignment_views=gs_ctx["alignment_views"],
        gs_means_core=gs_ctx["gs_means_core"],
        out_dir=out_dir,
    )
    d5_elapsed = round(time.perf_counter() - t0, 2)
    mesh_audit = {
        "method": "3dgs_expected_depth_oriented_screened_poisson",
        "license": "Apache-2.0 + MIT",
        "role": "mesh_draft",
        **eval_summary,
        "d5_elapsed_sec": d5_elapsed,
        "elapsed_sec": d5_elapsed,
    }
    return mesh_audit, out_files


def _srgb_to_linear(x: np.ndarray) -> np.ndarray:
    x = np.clip(x, 0.0, 1.0)
    return np.where(x <= 0.04045, x / 12.92, ((x + 0.055) / 1.055) ** 2.4)


def _linear_to_srgb(x: np.ndarray) -> np.ndarray:
    x = np.clip(x, 0.0, 1.0)
    return np.where(x <= 0.0031308, x * 12.92, 1.055 * (x ** (1.0 / 2.4)) - 0.055)


def _aces_tonemap(x: np.ndarray) -> np.ndarray:
    return np.clip((x * (2.51 * x + 0.03)) / (x * (2.43 * x + 0.59) + 0.14), 0.0, 1.0)


def _relight_pbr(albedo_srgb: np.ndarray, normal_xyz: np.ndarray, light_dir: list[float], light_color: list[float], ambient_color: list[float]) -> np.ndarray:
    albedo = _srgb_to_linear(albedo_srgb.astype(np.float32))
    N = normal_xyz.astype(np.float32)
    N = N / np.maximum(np.linalg.norm(N, axis=-1, keepdims=True), 1e-6)
    L = np.asarray(light_dir, dtype=np.float32)
    L = L / np.linalg.norm(L)
    V = np.array([0.0, 0.0, 1.0], dtype=np.float32)
    H = (L + V) / np.linalg.norm(L + V)
    NdotL = np.clip(np.sum(N * L[None, None, :], axis=-1, keepdims=True), 0.0, 1.0)
    NdotH = np.clip(np.sum(N * H[None, None, :], axis=-1, keepdims=True), 0.0, 1.0)
    NdotV = np.clip(np.sum(N * V[None, None, :], axis=-1, keepdims=True), 0.05, 1.0)
    VdotH = float(np.clip(np.dot(V, H), 0.0, 1.0))
    alpha = 0.55 * 0.55
    a2 = alpha * alpha
    denom = (NdotH * NdotH) * (a2 - 1.0) + 1.0
    D = a2 / (math.pi * denom * denom + 1e-6)
    k = ((0.55 + 1.0) ** 2) / 8.0
    G = (NdotV / (NdotV * (1.0 - k) + k)) * (NdotL / (NdotL * (1.0 - k) + k))
    F = 0.04 + 0.96 * ((1.0 - VdotH) ** 5)
    spec = (D * G * F) / (4.0 * NdotV * np.maximum(NdotL, 0.05) + 1e-5)
    lc = np.asarray(light_color, dtype=np.float32)[None, None, :]
    ac = np.asarray(ambient_color, dtype=np.float32)[None, None, :]
    hemi = 0.85 + 0.15 * np.clip(N[:, :, 1:2], -1.0, 1.0)
    radiance = albedo * (ac * hemi + 0.96 * lc * NdotL * 1.15) + lc * spec * NdotL * 0.45
    return _linear_to_srgb(_aces_tonemap(radiance))


def _baked_shading_delight(rgb_srgb: np.ndarray, normal_xyz: np.ndarray) -> np.ndarray:
    import cv2

    lin = _srgb_to_linear(rgb_srgb.astype(np.float32))
    lum = 0.2126 * lin[:, :, 0] + 0.7152 * lin[:, :, 1] + 0.0722 * lin[:, :, 2]
    N = normal_xyz.astype(np.float32)
    H, W = lum.shape
    X = np.stack([np.ones((H, W), np.float32), N[:, :, 0], N[:, :, 1], N[:, :, 2]], axis=-1).reshape(-1, 4)
    y = lum.reshape(-1)
    valid = (y > 0.03) & (y < 0.88)
    if valid.sum() > 200:
        coef, _, _, _ = np.linalg.lstsq(X[valid], y[valid], rcond=None)
        s_geom = (X @ coef).reshape(H, W)
    else:
        s_geom = np.full((H, W), float(np.median(y) + 1e-3), dtype=np.float32)
    s_geom = np.clip(s_geom, 0.12, 1.5)
    ratio = np.clip(lum / (s_geom + 1e-4), 0.1, 4.0)
    sigma = max(min(H, W) * 0.06, 15.0)
    s_cast = cv2.GaussianBlur(ratio, (0, 0), sigmaX=sigma, sigmaY=sigma)
    shading = np.clip(s_geom * (0.45 + 0.55 * s_cast), 0.12, 1.8)
    shading_norm = shading / max(float(np.median(shading)), 0.15)
    albedo_lin = lin / (shading_norm[:, :, None] * 0.85 + 0.15)
    peak = np.max(albedo_lin, axis=-1, keepdims=True)
    compress = np.where(peak > 0.85, (0.85 + 0.15 * np.tanh((peak - 0.85) / 0.35)) / np.maximum(peak, 1e-6), 1.0)
    return _linear_to_srgb(np.clip(albedo_lin * compress, 0.0, 1.0))


def _delight_metrics(orig_srgb: np.ndarray, delight_srgb: np.ndarray) -> dict[str, float]:
    import cv2

    def _lf(im: np.ndarray) -> tuple[float, np.ndarray]:
        lab = cv2.cvtColor((np.clip(im, 0, 1) * 255).astype(np.uint8), cv2.COLOR_RGB2LAB).astype(np.float32)
        L = lab[:, :, 0] / 255.0
        return float(np.std(cv2.GaussianBlur(L, (0, 0), sigmaX=21, sigmaY=21))), L

    o_std, o_L = _lf(orig_srgb)
    d_std, d_L = _lf(delight_srgb)
    illum_red = (1.0 - (d_std ** 2) / max(o_std ** 2, 1e-6)) * 100.0
    o_hsv = cv2.cvtColor((np.clip(orig_srgb, 0, 1) * 255).astype(np.uint8), cv2.COLOR_RGB2HSV).astype(np.float32) / 255.0
    d_hsv = cv2.cvtColor((np.clip(delight_srgb, 0, 1) * 255).astype(np.uint8), cv2.COLOR_RGB2HSV).astype(np.float32) / 255.0
    sat_ratio = float(np.mean(d_hsv[:, :, 1]) / max(float(np.mean(o_hsv[:, :, 1])), 1e-4))
    g_o = cv2.cvtColor((np.clip(orig_srgb, 0, 1) * 255).astype(np.uint8), cv2.COLOR_RGB2GRAY).astype(np.float32) / 255.0
    g_d = cv2.cvtColor((np.clip(delight_srgb, 0, 1) * 255).astype(np.uint8), cv2.COLOR_RGB2GRAY).astype(np.float32) / 255.0
    hp_o = (g_o - cv2.GaussianBlur(g_o, (0, 0), sigmaX=3.0)).ravel()
    hp_d = (g_d - cv2.GaussianBlur(g_d, (0, 0), sigmaX=3.0)).ravel()
    hf_corr = float(np.corrcoef(hp_o, hp_d)[0, 1]) if np.std(hp_o) > 1e-5 and np.std(hp_d) > 1e-5 else 0.0
    dark_mask = o_L < np.percentile(o_L, 15)
    dark_lift = float(np.mean(d_L[dark_mask]) - np.mean(o_L[dark_mask])) if dark_mask.any() else 0.0
    return {
        "illum_var_reduction_pct": round(illum_red, 1),
        "chroma_sat_ratio": round(sat_ratio, 3),
        "highfreq_detail_corr": round(hf_corr, 4),
        "dark_shadow_lift": round(dark_lift, 4),
    }


def _run_delighting(
    images_dir: Path,
    sample_names: list[str],
    methods: list[str],
    models_dir: Path,
    out_dir: Path,
) -> tuple[dict[str, Any], list[dict[str, Any]]]:
    """D6: Offline commercial-allowed delighting + 2-new-lighting relight renders."""
    import torch
    from diffusers import MarigoldIntrinsicsPipeline, MarigoldNormalsPipeline

    t0 = time.perf_counter()
    del_dir = out_dir / "delighting"
    del_dir.mkdir(parents=True, exist_ok=True)
    device = torch.device("cuda")
    files_out: list[dict[str, Any]] = []

    patches = []
    for name in sample_names[:3]:
        im = Image.open(images_dir / name).convert("RGB")
        w, h = im.size
        s = min(1.0, 768.0 / max(w, h))
        im = im.resize((max(64, int(round(w * s / 8)) * 8), max(64, int(round(h * s / 8)) * 8)), Image.Resampling.LANCZOS)
        arr = np.asarray(im, dtype=np.float32) / 255.0
        stem = Path(name).stem
        patches.append({"id": stem, "pil": im, "arr": arr})

    # Shared Marigold normals for fair relighting & baked shading geometry prior
    import cv2
    normals_dir = models_dir / "marigold-normals-v1-1"
    normals_map: dict[str, np.ndarray] = {}
    if normals_dir.is_dir():
        n_pipe = MarigoldNormalsPipeline.from_pretrained(str(normals_dir), torch_dtype=torch.float16, local_files_only=True).to(device)
        for p in patches:
            n_out = n_pipe(p["pil"], num_inference_steps=4, ensemble_size=1)
            nrm = np.asarray(n_out.prediction[0], dtype=np.float32)
            if nrm.shape[:2] != p["arr"].shape[:2]:
                nrm = cv2.resize(nrm, (p["arr"].shape[1], p["arr"].shape[0]), interpolation=cv2.INTER_LINEAR)
            normals_map[p["id"]] = nrm
        del n_pipe
        gc.collect()
        torch.cuda.empty_cache()
    else:
        for p in patches:
            H, W = p["arr"].shape[:2]
            normals_map[p["id"]] = np.broadcast_to(np.array([0.0, 0.0, 1.0], dtype=np.float32), (H, W, 3)).copy()

    L1 = ([0.15, 0.85, 0.50], [0.85, 0.95, 1.15], [0.22, 0.25, 0.30])
    L2 = ([-0.85, 0.25, 0.45], [1.20, 0.92, 0.65], [0.20, 0.17, 0.14])

    def _save_strip(sample_id: str, method: str, orig: np.ndarray, albedo: np.ndarray, nrm: np.ndarray) -> str:
        rel1 = _relight_pbr(albedo, nrm, *L1)
        rel2 = _relight_pbr(albedo, nrm, *L2)
        strip = np.concatenate([orig, albedo, rel1, rel2], axis=1)
        rel_p = f"delighting/{sample_id}_{method}_strip.jpg"
        dst = out_dir / rel_p
        Image.fromarray((np.clip(strip, 0, 1) * 255).astype(np.uint8)).save(dst, quality=92)
        files_out.append({
            "path": rel_p,
            "role": "material_source",
            "mime": "image/jpeg",
            "size": dst.stat().st_size,
            "sha256": _sha256_file(dst),
        })
        return rel_p

    method_results: dict[str, Any] = {}
    # Baseline un-delighted relight strips on shared geometry normals
    for p in patches:
        _save_strip(p["id"], "orig_baseline", p["arr"], p["arr"], normals_map[p["id"]])

    for method in methods:
        mt0 = time.perf_counter()
        per_sample: list[dict[str, Any]] = []
        if method in ("marigold_iid_appearance", "marigold_iid_lighting"):
            slug = "marigold-iid-appearance-v1-1" if method == "marigold_iid_appearance" else "marigold-iid-lighting-v1-1"
            mdir = models_dir / slug
            if not mdir.is_dir():
                method_results[method] = {"status": "skipped_missing_weights", "expected_dir": str(mdir)}
                continue
            pipe = MarigoldIntrinsicsPipeline.from_pretrained(str(mdir), torch_dtype=torch.float16, local_files_only=True).to(device)
            for p in patches:
                out = pipe(p["pil"], num_inference_steps=4, ensemble_size=1)
                vis = pipe.image_processor.visualize_intrinsics(out.prediction, pipe.target_properties)[0]
                alb = np.asarray(vis["albedo"].convert("RGB").resize(p["pil"].size, Image.Resampling.LANCZOS), dtype=np.float32) / 255.0
                m = _delight_metrics(p["arr"], alb)
                m["sample_id"] = p["id"]
                m["strip_path"] = _save_strip(p["id"], method, p["arr"], alb, normals_map[p["id"]])
                per_sample.append(m)
            del pipe
            gc.collect()
            torch.cuda.empty_cache()
        elif method == "stable_delight":
            sdir = models_dir / "yoso-delight-v0-4-base"
            if not sdir.is_dir():
                method_results[method] = {"status": "skipped_missing_weights", "expected_dir": str(sdir)}
                continue
            import diffusers.models.controlnets.controlnet as _cn_mod
            sys.modules["diffusers.models.controlnet"] = _cn_mod
            vendor_dir = sdir / "vendor_stabledelight"
            if vendor_dir.is_dir():
                if str(vendor_dir) not in sys.path:
                    sys.path.insert(0, str(vendor_dir))
                from stabledelight.system.pipeline_yoso_delight import YosoDelightPipeline  # type: ignore
                from hubconf import Predictor as SDPredictor  # type: ignore
                sd_pipe = YosoDelightPipeline.from_pretrained(str(sdir), torch_dtype=torch.float16, local_files_only=True, trust_remote_code=True).to(device)
                predictor = SDPredictor(sd_pipe)
                for p in patches:
                    pred_img = predictor(p["pil"], processing_resolution=768)
                    if isinstance(pred_img, Image.Image):
                        alb = np.asarray(pred_img.convert("RGB").resize(p["pil"].size, Image.Resampling.LANCZOS), dtype=np.float32) / 255.0
                    else:
                        alb = np.clip(np.asarray(pred_img, dtype=np.float32), 0.0, 1.0)
                        if alb.max() > 1.5:
                            alb /= 255.0
                    m = _delight_metrics(p["arr"], alb)
                    m["sample_id"] = p["id"]
                    m["strip_path"] = _save_strip(p["id"], method, p["arr"], alb, normals_map[p["id"]])
                    per_sample.append(m)
                del predictor, sd_pipe
            else:
                from diffusers import DiffusionPipeline
                pipe = DiffusionPipeline.from_pretrained(str(sdir), trust_remote_code=True, torch_dtype=torch.float16, local_files_only=True).to(device)
                for p in patches:
                    out = pipe(p["pil"], processing_resolution=768)
                    pred_img = out.prediction if hasattr(out, "prediction") else out.images[0]
                    if isinstance(pred_img, Image.Image):
                        alb = np.asarray(pred_img.convert("RGB").resize(p["pil"].size, Image.Resampling.LANCZOS), dtype=np.float32) / 255.0
                    else:
                        alb = np.clip(np.asarray(pred_img, dtype=np.float32), 0.0, 1.0)
                    m = _delight_metrics(p["arr"], alb)
                    m["sample_id"] = p["id"]
                    m["strip_path"] = _save_strip(p["id"], method, p["arr"], alb, normals_map[p["id"]])
                    per_sample.append(m)
                del pipe
            gc.collect()
            torch.cuda.empty_cache()
        elif method == "baked_shading":
            for p in patches:
                alb = _baked_shading_delight(p["arr"], normals_map[p["id"]])
                m = _delight_metrics(p["arr"], alb)
                m["sample_id"] = p["id"]
                m["strip_path"] = _save_strip(p["id"], method, p["arr"], alb, normals_map[p["id"]])
                per_sample.append(m)

        method_results[method] = {
            "status": "completed",
            "elapsed_sec": round(time.perf_counter() - mt0, 2),
            "samples": per_sample,
        }

    return {"enabled": True, "elapsed_sec": round(time.perf_counter() - t0, 2), "methods": method_results}, files_out


def run_capture_worker_proc(manifest_json: str, inputs_dir_str: str, out_dir_str: str, result_file_str: str, err_file_str: str) -> None:
    """Entrypoint invoked inside an isolated child subprocess."""
    from main import CaptureManifest

    t0 = time.perf_counter()
    inputs_dir = Path(inputs_dir_str)
    out_dir = Path(out_dir_str)
    models_dir = Path(os.environ.get("WORLD_CAPTURE_MODELS_DIR", "/models/world-capture"))
    work_dir = out_dir / "_work"
    work_dir.mkdir(parents=True, exist_ok=True)

    try:
        import torch
        if not torch.cuda.is_available():
            raise RuntimeError("CUDA_UNAVAILABLE: world-capture requires RTX 5090 CUDA GPU")

        manifest = CaptureManifest.model_validate_json(manifest_json)

        # Stage normalized image filenames in chronological order
        images_dir = work_dir / "images"
        images_dir.mkdir(parents=True, exist_ok=True)
        ordered_names: list[str] = []
        held_out_names: set[str] = set()
        for idx, frame in enumerate(manifest.frames):
            src = (inputs_dir / frame.path).resolve()
            ext = src.suffix.lower() if src.suffix else ".jpg"
            norm_name = f"frame_{idx:05d}_{frame.frame_id}{ext}"
            norm_name = "".join(ch if ch.isalnum() or ch in "._-" else "_" for ch in norm_name)
            shutil.copy2(src, images_dir / norm_name)
            ordered_names.append(norm_name)
            if frame.held_out:
                held_out_names.add(norm_name)

        with _VRAMTracker() as vram:
            # Stage D3 (optional): dynamic person mask
            mask_audit: dict[str, Any] = {"enabled": False}
            masks_dir: Path | None = None
            if manifest.enable_person_mask:
                masks_dir = work_dir / "masks"
                mask_audit = _run_person_masks(images_dir, masks_dir, ordered_names, models_dir)

            # Stage D1: SfM (GLOMAP + COLMAP fallback + single submodel + jump audit)
            chosen = _run_sfm(
                images_dir=images_dir,
                sfm_dir=work_dir / "sfm",
                ordered_names=ordered_names,
                held_out_names=held_out_names,
                overlap=manifest.sfm_overlap,
                masks_dir=masks_dir,
                exclude_boundary_held_out=manifest.exclude_boundary_held_out,
                boundary_margin=manifest.held_out_boundary_margin,
            )

            args = (manifest, images_dir, ordered_names, held_out_names, masks_dir,
                    mask_audit, models_dir, vram)
            if manifest.all_submodels:
                result_doc = _run_all(chosen, out_dir, args, t0)
            else:
                result_doc = _run_segment(chosen, out_dir, args, t0)
        Path(result_file_str).write_text(json.dumps(result_doc), encoding="utf-8")
    except ValueError as exc:
        Path(err_file_str).write_text(json.dumps({"kind": "validation", "message": str(exc)}), encoding="utf-8")
        sys.exit(2)
    except Exception as exc:
        Path(err_file_str).write_text(json.dumps({"kind": "runtime", "message": f"{type(exc).__name__}: {exc}"}), encoding="utf-8")
        sys.exit(1)



def _run_segment(chosen, out_dir, args, t0):
    import torch
    manifest, images_dir, ordered_names, held_out_names, masks_dir, mask_audit, models_dir, vram = args
    work_dir = out_dir / "_work"
    undist_dir, sfm_audit, train_names, held_names, undist_rec = _prepare_segment(
        chosen, images_dir, work_dir / "sfm", ordered_names, held_out_names,
        masks_dir, manifest.exclude_boundary_held_out, manifest.held_out_boundary_margin, t0)
    cam_ext_path = out_dir / "cameras_extrinsics.json"

    # Classify held-out frames into interpolated vs extrapolated by SfM training covisibility
    held_coverage = _classify_held_out_coverage(
        undist_rec=undist_rec,
        ordered_names=ordered_names,
        held_set=set(held_names),
        boundary_margin=manifest.held_out_boundary_margin,
    )

    # Stage D2: metric scale calibration
    scale_audit = _calibrate_metric_scale(undist_rec, [h.model_dump() for h in manifest.scale_hints])

    # Stage D4: Official gsplat v1.5.3 simple_trainer + dual train/held-out eval + SPZ v2
    gs_summary, cmp_files, gs_state = _train_official_gsplat_and_eval(
        undist_dir=undist_dir,
        work_dir=work_dir,
        out_dir=out_dir,
        train_steps=manifest.train_steps,
        train_names=train_names,
        held_names=held_names,
        enable_person_mask=manifest.enable_person_mask,
        held_coverage=held_coverage,
    )

    # Snapshot CPU-only 3DGS alignment context before freeing 3DGS GPU tensors
    gs_ctx = _prepare_gs_alignment_ctx(
        gs_state,
        preferred_view_stems=list(manifest.plane_fill_preferred_view_stems) if manifest.plane_fill_preferred_view_stems else None,
    )

    world_transform = _export_cameras_extrinsics(
        undist_rec, set(held_names), cam_ext_path, gs_ctx["transform"]
    )
    if manifest.mesh_method == "poisson_3dgs":
        # Optional legacy M2 comparison (disabled by default)
        mesh_audit, mesh_files = _extract_poisson_mesh_and_overlays(gs_state, gs_ctx, out_dir)
        gs_state.clear()
        gc.collect()
        torch.cuda.empty_cache()
    else:
        fill_flags = resolve_mesh_fill_flags(manifest)
        enable_gs_fill = fill_flags["enable_gs_fill"]
        enable_plane_fill = fill_flags["enable_plane_fill"]
        enable_mono_fill = fill_flags["enable_mono_fill"]
        pre_cfg_meta = None
        gs_ref_depths_map = None
        gs_render_sec = 0.0
        if enable_gs_fill:
            pre_cfg_meta = _write_train_only_patchmatch_cfg(
                undist_dir, undist_rec, train_names, top_k=12, max_ref_views=72
            )
            gs_ref_depths_map, gs_render_sec = _render_gs_ref_depths_to_disk(
                gs_state,
                pre_cfg_meta["ref_names"],
                max_image_size=manifest.mvs_max_image_size,
                out_dir=work_dir / "gs_ref_depths",
            )
        # Release 3DGS GPU tensors BEFORE Stage D5 so D5 VRAM peak is isolated and accurate
        gs_state.clear()
        gc.collect()
        torch.cuda.empty_cache()
        mesh_audit, mesh_files = _extract_colmap_mvs_tsdf_mesh(
            undist_dir=undist_dir,
            undist_rec=undist_rec,
            gs_ctx=gs_ctx,
            train_names=train_names,
            enable_person_mask=manifest.enable_person_mask,
            max_image_size=manifest.mvs_max_image_size,
            out_dir=out_dir,
            enable_gs_hole_fill=enable_gs_fill,
            gs_ref_depths_map=gs_ref_depths_map,
            gs_depth_render_elapsed=gs_render_sec,
            gs_fill_min_alpha=manifest.mvs_gs_fill_min_alpha,
            precomputed_cfg_meta=pre_cfg_meta,
            enable_plane_fill=enable_plane_fill,
            enable_mono_fill=enable_mono_fill,
            models_dir=models_dir,
            plane_fill_opts={
                "max_planes": manifest.plane_fill_max_planes,
                "min_inliers": manifest.plane_fill_min_inliers,
                "min_area_frac": manifest.plane_fill_min_area_frac,
                "distance_frac": manifest.plane_fill_distance_frac,
                "allow_ceiling": manifest.plane_fill_allow_ceiling,
            },
            mono_fill_opts={
                "max_rel_residual": manifest.mono_fill_max_rel_residual,
                "min_corr": manifest.mono_fill_min_corr,
                "denoising_steps": manifest.mono_fill_denoising_steps,
            },
        )

    # Stage D6 (optional): offline commercial-allowed delighting
    delight_audit: dict[str, Any] = {"enabled": False}
    delight_files: list[dict[str, Any]] = []
    if manifest.enable_delighting:
        sample_names = [n for n in held_names[:3]] if not manifest.delight_sample_frame_ids else [
            n for n in ordered_names if any(fid in n for fid in manifest.delight_sample_frame_ids)
        ][:3]
        if not sample_names:
            sample_names = ordered_names[:: max(1, len(ordered_names) // 3)][:3]
        delight_audit, delight_files = _run_delighting(
            images_dir=images_dir,
            sample_names=sample_names,
            methods=list(manifest.delight_methods),
            models_dir=models_dir,
            out_dir=out_dir,
        )

    peak_vram_mib = round(max(vram.peak_mib, torch.cuda.max_memory_allocated() / (1024 * 1024)), 2)
    elapsed_sec = round(time.perf_counter() - t0, 2)

    spz_meta = gs_summary["spz_meta"]
    initial_gaussians = int(sfm_audit["num_points3d"])
    final_gaussians = int(spz_meta["exported_gaussians"])
    capture_audit = {
        "route": "route_d",
        "scene_name": manifest.scene_name,
        "sfm": sfm_audit,
        "sfm_same_submodel": bool(sfm_audit["same_submodel_verified"]),
        "scale": scale_audit,
        "world_transform": world_transform,
        "dynamic_mask": mask_audit,
        "training": {
            "trainer": "gsplat_official/simple_trainer.py",
            "strategy": "DefaultStrategy",
            "steps": int(gs_summary["train_steps"]),
            "refine_start_iter": 500,
            "refine_every": 100,
            "refine_stop_iter": 15000,
            "initial_gaussians": initial_gaussians,
            "final_gaussians": final_gaussians,
            "densify_triggered": bool(final_gaussians > initial_gaussians and int(gs_summary["train_steps"]) > 500),
            "train_elapsed_sec": gs_summary["train_elapsed_sec"],
        },
        "train_metrics": gs_summary["train_metrics"],
        "held_out_metrics": gs_summary["held_out_metrics"],
        "mesh_draft": mesh_audit,
        "delighting": delight_audit,
        "spz_verify": gs_summary["spz_verify"],
        "peak_vram_mib": peak_vram_mib,
        "elapsed_sec": elapsed_sec,
        "licenses": {
            "sfm": "BSD-3-Clause (pycolmap/GLOMAP)",
            "3dgs": "Apache-2.0 (gsplat 1.5.3)",
            "mesh": mesh_audit.get("license", "BSD-3-Clause (COLMAP 4.2.1 MVS) + Apache-2.0 (OpenImageIO 2.5) + MIT (Open3D + trimesh)"),
            "person_mask": "BSD-3-Clause (torchvision DeepLabV3-ResNet101)",
            "delighting": "Apache-2.0 / CreativeML Open RAIL++-M / MIT",
        },
    }
    audit_path = out_dir / "capture_audit.json"
    audit_path.write_text(json.dumps(capture_audit, indent=2, ensure_ascii=False), encoding="utf-8")

    files_list: list[dict[str, Any]] = [
        {
            "path": "scene.spz",
            "role": "world_splat",
            "mime": "model/spz",
            "size": spz_meta["spz_bytes"],
            "sha256": spz_meta["sha256"],
        },
        {
            "path": "cameras_extrinsics.json",
            "role": "supporting",
            "mime": "application/json",
            "size": cam_ext_path.stat().st_size,
            "sha256": _sha256_file(cam_ext_path),
        },
        {
            "path": "capture_audit.json",
            "role": "supporting",
            "mime": "application/json",
            "size": audit_path.stat().st_size,
            "sha256": _sha256_file(audit_path),
        },
    ]
    files_list.extend(mesh_files)
    files_list.extend(cmp_files)
    files_list.extend(delight_files)

    result_doc = {
        "engine_version": "glomap-gsplat-v1.5.3-capture-5090",
        "purpose": "real_capture_experimental",
        "elapsed_sec": elapsed_sec,
        "peak_vram_mib": peak_vram_mib,
        "mean_held_out_psnr": gs_summary["held_out_metrics"]["mean_psnr_raw_db"],
        "max_empty_pixel_ratio": gs_summary["held_out_metrics"]["max_empty_pixel_ratio"],
        "exported_gaussians": spz_meta["exported_gaussians"],
        "spz_bytes": spz_meta["spz_bytes"],
        "spz_sha256": spz_meta["sha256"],
        "output_preview": gs_summary["output_preview"],
        "capture_audit": capture_audit,
        "files": files_list,
    }
    return result_doc


def _inventory(chosen, names, held):
    positions = {n: i for i, n in enumerate(names)}
    for mid, rec in sorted(chosen["recs"].items()):
        ordered = _camera_centers_ordered(rec, names)
        segments, jumps, _, _ = _jump_segments(ordered)
        for sid, segment in enumerate(segments):
            indices = [positions[row[0]] for row in segment]
            keep = {names[i] for i in indices}
            val = len(keep & held)
            usable = min(val, len(indices) - val) >= 5
            yield dict(model=int(mid), segment=sid, indices=indices, jumps=jumps,
                       path=f"submodels/{chosen['solver']}/{mid:04d}/{sid:04d}",
                       primary=mid == chosen["submodel_id"] and keep == chosen["keep_set"],
                       held_out=val, status="pending" if usable else "insufficient_views",
                       retryable=False, scene_to_apartment=None, registration="unregistered")


def _delivery(root, path):
    return dict(path=path.relative_to(root).as_posix(), role="supporting",
                mime="application/json", size=path.stat().st_size, sha256=_sha256_file(path))


def _save_sparse(root, chosen, files):
    # Independently compressed chunks keep each supporting artifact below 16 MiB.
    import zlib
    for mid, rec in sorted(chosen["recs"].items()):
        raw = root / "_work" / "raw" / str(mid)
        raw.mkdir(parents=True, exist_ok=True)
        rec.write(str(raw))
        dest = root / "submodels" / chosen["solver"] / f"{mid:04d}" / "sparse"
        dest.mkdir(parents=True, exist_ok=True)
        for src in sorted(raw.glob("*.bin")):
            with src.open("rb") as stream:
                part = 0
                while chunk := stream.read(10 * 1024**2):
                    target = dest / f"{src.name}.{part:05d}.json"
                    target.write_text(json.dumps(dict(name=src.name, part=part,
                        zlib_base64=base64.b64encode(zlib.compress(chunk)).decode("ascii"))))
                    files.append(_delivery(root, target))
                    part += 1


def _segment_child(request_path):
    """Reopen the immutable sparse model in a fresh interpreter and CUDA context."""
    import pycolmap
    from main import CaptureManifest

    started = time.perf_counter()
    req = json.loads(Path(request_path).read_bytes())
    root = Path(req["root"])
    dest = Path(request_path).parent
    manifest = CaptureManifest.model_validate(req["manifest"])
    names = req["names"]
    ordered = [names[i] for i in req["row"]["indices"]]
    held = {n for n, f in zip(names, manifest.frames) if f.held_out}
    mid = req["row"]["model"]
    rec = pycolmap.Reconstruction(str(root / "_work" / "raw" / str(mid)))
    cameras = _camera_centers_ordered(rec, names)
    stats = _longest_jump_free_segment(_camera_centers_ordered(rec, ordered))[1]
    stats.update(total_registered=len(cameras), jumps_detected=req["row"]["jumps"])
    candidate = dict(rec=rec, solver=req["solver"], submodel_count=req["count"],
                     submodel_id=mid, keep_set=set(ordered), seg_stats=stats,
                     held_in_seg=[n for n in ordered if n in held],
                     train_in_seg=[n for n in ordered if n not in held],
                     reproj_error_px=float(rec.compute_mean_reprojection_error()))
    with _VRAMTracker() as tracker:
        args = (manifest, root / "_work" / "images", names, held,
                root / "_work" / "masks" if manifest.enable_person_mask else None,
                req["mask_audit"], Path(req["models_dir"]), tracker)
        doc = _run_segment(candidate, dest, args, started)
    (dest / "_segment_result.json").write_text(json.dumps(doc), encoding="utf-8")


def _execute_segment(request_path, timeout):
    # Inherit the worker process group so service cancellation also stops descendants.
    cmd = [sys.executable, "-X", "faulthandler", "-c",
           "import sys, pipeline; pipeline._segment_child(sys.argv[1])", str(request_path)]
    subprocess.run(cmd, check=True, timeout=timeout)
    return json.loads((request_path.parent / "_segment_result.json").read_bytes())


def _run_all(chosen, root, args, started):
    manifest, _, names, held, *_ = args
    rows = list(_inventory(chosen, names, held))
    files = []
    _save_sparse(root, chosen, files)
    result = None
    for row in sorted(rows, key=lambda r: (not r["primary"], -len(r["indices"]))):
        if row["status"] != "pending":
            continue
        now = time.perf_counter()
        remaining = 2580 - (now - started)
        if remaining < 120:
            row.update(status="time_budget", retryable=True)
            continue
        dest = root / row["path"]
        dest.mkdir(parents=True, exist_ok=True)
        request = dest / "_segment_request.json"
        request.write_text(json.dumps(dict(root=str(root), row=row, names=names,
            manifest=manifest.model_dump(), solver=chosen["solver"], count=chosen["submodel_count"],
            mask_audit=args[5], models_dir=str(args[6]))), encoding="utf-8")
        try:
            doc = _execute_segment(request, remaining)
            if not (dest / "scene_raw.glb").is_file():
                raise ValueError("MESH_MISSING")
            transform = doc["capture_audit"]["world_transform"]
            additions = [dict(f, path=row["path"] + "/" + f["path"], role="supporting")
                         for f in doc["files"] if f["path"] != "scene.spz"]
            if result is None:
                for f in doc["files"]:
                    target = root / f["path"]
                    target.parent.mkdir(parents=True, exist_ok=True)
                    shutil.copyfile(dest / f["path"], target)
                result = doc
                row["root_delivery"] = True
            files.extend(additions)
            row.update(status="ok", world_transform=transform, elapsed_sec=doc["elapsed_sec"],
                       peak_vram_mib=doc["peak_vram_mib"])
        except subprocess.CalledProcessError as exc:
            row.update(status="failed", error="worker_exit", exitcode=exc.returncode, retryable=True)
        except subprocess.TimeoutExpired:
            row.update(status="time_budget", retryable=True)
        except Exception as exc:
            row.update(status="failed", error=type(exc).__name__, retryable=True)
        row["elapsed_sec"] = round(time.perf_counter() - now, 2)
    if result is None:
        raise ValueError("SFM_SUBMODEL_INSUFFICIENT: no segment produced a mesh")
    result["elapsed_sec"] = round(time.perf_counter() - started, 2)
    result["peak_vram_mib"] = max(result["peak_vram_mib"], args[-1].peak_mib)
    index = root / "submodels" / "index.json"
    index.write_text(json.dumps(dict(solver=chosen["solver"], largest_model=chosen["submodel_id"],
        frames=[dict(name=n, frame_id=f.frame_id, timestamp_sec=f.timestamp_sec)
                for n, f in zip(names, manifest.frames)], segments=rows,
        elapsed_sec=result["elapsed_sec"], peak_vram_mib=result["peak_vram_mib"]), indent=2))
    result["files"].extend([_delivery(root, index), *files])
    return result
