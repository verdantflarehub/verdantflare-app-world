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


def _longest_jump_free_segment(ordered: list[tuple[str, int, np.ndarray]]) -> tuple[list[tuple[str, int, np.ndarray]], dict[str, Any]]:
    """Split camera trajectory at translation jumps > max(12 * median_step, 1.5) and keep longest contiguous segment."""
    if len(ordered) <= 2:
        return ordered, {"total_registered": len(ordered), "jumps_detected": 0, "max_step": 0.0, "median_step": 0.0}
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
) -> tuple[Path, dict[str, Any], list[str], list[str], Any]:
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


def _export_cameras_extrinsics(undist_rec: Any, held_out_set: set[str], out_path: Path) -> None:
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
        cams.append({
            "name": im.name,
            "held_out": im.name in held_out_set,
            "width": int(cam.width),
            "height": int(cam.height),
            "model": cam.model.name,
            "params": [float(x) for x in cam.params],
            "c2w_opencv": [round(float(v), 6) for v in c2w.reshape(-1)],
        })
    out_path.write_text(json.dumps({"convention": "opencv", "cameras": cams}, indent=2), encoding="utf-8")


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


def _select_interior_views(interp_indices: list[int], train_indices: list[int], count: int = 3) -> list[int]:
    """Select `count` evenly spaced interior views from interpolated held-out frames (never trajectory endpoints)."""
    pool = list(interp_indices)
    if len(pool) < count and len(train_indices) >= count + 6:
        pool = list(train_indices[3:-3])
    if len(pool) <= count:
        return pool
    if len(pool) >= count + 2:
        # Avoid first/last element of pool when enough interior candidates exist
        inner = pool[1:-1]
    else:
        inner = pool
    if len(inner) <= count:
        return inner
    picks = [inner[int(round(i * (len(inner) - 1) / (count - 1)))] for i in range(count)]
    return picks


def _extract_poisson_mesh_and_overlays(state: dict[str, Any], out_dir: Path) -> tuple[dict[str, Any], list[dict[str, Any]]]:
    """D5: M2 3DGS Expected-Depth + camera-oriented Open3D Screened Poisson mesh draft (role=mesh_draft)
    + side-by-side GT | Shaded Clay Mesh visual verification on 3 interpolated interior views.
    """
    import cv2
    import open3d as o3d
    import trimesh

    t0 = time.perf_counter()
    parser = state["parser"]
    train_indices = state["train_indices_all"]
    held_indices = state["held_indices"]
    interp_held_indices = state.get("interpolated_held_indices") or held_indices
    render_view = state["render_view"]

    # Subsample up to 48 training views for expected-depth point cloud fusion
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
        # Stride 4px grid for clean fusion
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
    # Preserve camera-facing view direction normals before PCA estimation to prevent sign flips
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
    vnormals = np.asarray(mesh.vertex_normals, dtype=np.float32)
    vcols = np.asarray(mesh.vertex_colors, dtype=np.float32) if mesh.has_vertex_colors() else None
    tm = trimesh.Trimesh(vertices=verts, faces=faces, vertex_colors=(vcols * 255).astype(np.uint8) if vcols is not None and len(vcols) == len(verts) else None)
    glb_path = out_dir / "scene_raw.glb"
    tm.export(str(glb_path))

    # Render Shaded Clay Mesh side-by-side with Real-Capture GT on 3 strictly interpolated interior views
    shaded_dir = out_dir / "mesh_shaded_comparisons"
    shaded_dir.mkdir(parents=True, exist_ok=True)
    scene_rc = o3d.t.geometry.RaycastingScene()
    tmesh = o3d.t.geometry.TriangleMesh.from_legacy(mesh)
    scene_rc.add_triangles(tmesh)

    covs: list[float] = []
    depth_rel_diffs: list[float] = []
    shaded_views_audit: list[dict[str, Any]] = []
    out_files: list[dict[str, Any]] = [{
        "path": "scene_raw.glb",
        "role": "mesh_draft",
        "mime": "model/gltf-binary",
        "size": glb_path.stat().st_size,
        "sha256": _sha256_file(glb_path),
    }]

    selected_indices = _select_interior_views(interp_held_indices, train_indices, count=3)
    # Studio clay lights in OpenCV camera frame (+X right, +Y down, +Z forward; camera looks along +Z so surface normals facing camera have -Z)
    key_l = np.array([-0.32, -0.46, -0.83], dtype=np.float32)
    key_l /= np.linalg.norm(key_l)
    fill_l = np.array([0.48, -0.22, -0.85], dtype=np.float32)
    fill_l /= np.linalg.norm(fill_l)

    for idx in selected_indices:
        img_name = os.path.basename(parser.image_names[idx])
        gt_pil = Image.open(parser.image_paths[idx]).convert("RGB")
        _, depth_gs, _, _ = render_view(idx)
        c2w = parser.camtoworlds[idx].astype(np.float32)
        cam_id = parser.camera_ids[idx]
        K = parser.Ks_dict[cam_id].astype(np.float32)
        h, w = depth_gs.shape
        scale = min(1.0, 960.0 / max(w, h))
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
        ans = scene_rc.cast_rays(rays)
        t_hit = ans["t_hit"].numpy()
        prim_ids = ans["primitive_ids"].numpy()
        prim_uvs = ans["primitive_uvs"].numpy()
        hit_mask = np.isfinite(t_hit) & (prim_ids < len(faces))
        hit_cov = float(hit_mask.mean())
        covs.append(hit_cov)

        # Compute smooth barycentric normals -> clay diffuse render
        clay = np.full((rh, rw, 3), np.array([24, 28, 36], dtype=np.uint8), dtype=np.uint8)
        if np.any(hit_mask):
            pids = prim_ids[hit_mask]
            uvs = prim_uvs[hit_mask]
            u = uvs[:, 0:1]
            v = uvs[:, 1:2]
            w0 = 1.0 - u - v
            f_hit = faces[pids]
            n_w = w0 * vnormals[f_hit[:, 0]] + u * vnormals[f_hit[:, 1]] + v * vnormals[f_hit[:, 2]]
            n_w /= np.maximum(np.linalg.norm(n_w, axis=-1, keepdims=True), 1e-6)
            # Transform world normal to camera frame
            n_c = n_w @ c2w[:3, :3]
            # Double-sided clay readability: orient hit normal toward camera (-Z in OpenCV cam frame)
            back = n_c[:, 2] > 0.0
            n_c[back] *= -1.0
            nd_key = np.clip(np.sum(n_c * key_l[None, :], axis=-1), 0.0, 1.0)
            nd_fill = np.clip(np.sum(n_c * fill_l[None, :], axis=-1), 0.0, 1.0)
            hemi = 0.5 + 0.5 * np.clip(-n_c[:, 1], -1.0, 1.0)
            lum = np.clip(0.16 + 0.14 * hemi + 0.56 * nd_key + 0.22 * nd_fill, 0.0, 1.0)
            # Slight cool-neutral clay tint for crisp architectural relief
            rgb_hit = np.stack([lum * 0.94, lum * 0.96, lum * 1.0], axis=-1)
            clay[hit_mask] = np.clip(rgb_hit * 255.0, 0, 255).astype(np.uint8)

        d_gs_s = cv2.resize(depth_gs, (rw, rh), interpolation=cv2.INTER_LINEAR)
        valid_d = hit_mask & (d_gs_s > 0.05) & np.isfinite(d_gs_s)
        d_rel = float(np.median(np.abs(t_hit[valid_d] - d_gs_s[valid_d]) / d_gs_s[valid_d])) if np.any(valid_d) else 1.0
        depth_rel_diffs.append(d_rel)

        gt_s = np.asarray(gt_pil.resize((rw, rh), Image.Resampling.LANCZOS), dtype=np.uint8)
        side = np.concatenate([gt_s, clay], axis=1)
        rel_cmp = f"mesh_shaded_comparisons/mesh_cmp_{Path(img_name).stem}.png"
        dst_cmp = out_dir / rel_cmp
        Image.fromarray(side).save(dst_cmp, optimize=True)
        out_files.append({
            "path": rel_cmp,
            "role": "mesh_shaded_comparison",
            "mime": "image/png",
            "size": dst_cmp.stat().st_size,
            "sha256": _sha256_file(dst_cmp),
        })
        shaded_views_audit.append({
            "frame_id": img_name,
            "comparison_path": rel_cmp,
            "hit_coverage_ratio": round(hit_cov, 4),
            "median_depth_rel_diff": round(d_rel, 4),
        })

    mesh_audit = {
        "method": "3dgs_expected_depth_oriented_screened_poisson",
        "license": "Apache-2.0 + MIT",
        "role": "mesh_draft",
        "triangles": int(len(faces)),
        "glb_bytes": int(glb_path.stat().st_size),
        "coverage_ratio": round(float(np.mean(covs)) if covs else 0.0, 4),
        "median_depth_rel_diff": round(float(np.median(depth_rel_diffs)) if depth_rel_diffs else 1.0, 4),
        "shaded_views": shaded_views_audit,
        "elapsed_sec": round(time.perf_counter() - t0, 2),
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
            undist_dir, sfm_audit, train_names, held_names, undist_rec = _run_sfm(
                images_dir=images_dir,
                sfm_dir=work_dir / "sfm",
                ordered_names=ordered_names,
                held_out_names=held_out_names,
                overlap=manifest.sfm_overlap,
                masks_dir=masks_dir,
                exclude_boundary_held_out=manifest.exclude_boundary_held_out,
                boundary_margin=manifest.held_out_boundary_margin,
            )

            cam_ext_path = out_dir / "cameras_extrinsics.json"
            _export_cameras_extrinsics(undist_rec, set(held_names), cam_ext_path)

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

            # Stage D5: M2 Mesh draft (Screened Poisson -> scene_raw.glb) + overlays
            mesh_audit, mesh_files = _extract_poisson_mesh_and_overlays(gs_state, out_dir)

            # Release 3DGS tensors before optional D6 delighting
            gs_state.clear()
            gc.collect()
            torch.cuda.empty_cache()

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
                "mesh": "MIT (Open3D + trimesh)",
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
        Path(result_file_str).write_text(json.dumps(result_doc), encoding="utf-8")
    except ValueError as exc:
        Path(err_file_str).write_text(json.dumps({"kind": "validation", "message": str(exc)}), encoding="utf-8")
        sys.exit(2)
    except Exception as exc:
        Path(err_file_str).write_text(json.dumps({"kind": "runtime", "message": f"{type(exc).__name__}: {exc}"}), encoding="utf-8")
        sys.exit(1)
