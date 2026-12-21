"""R6 Mesh Hole-Filling: Pure MVS TSDF -> Iterative RANSAC Plane Fitting -> Marigold Depth Mono Fill.

All components are 100% commercial-allowed:
- Plane fitting: Open3D (MIT) + SciPy Delaunay (BSD-3-Clause) + OpenCV (Apache-2.0)
- Sky segmentation: openmmlab/upernet-convnext-small (MIT, ADE20K class 'sky')
- Monocular depth: prs-eth/marigold-depth-v1-1 (Apache-2.0 code + CreativeML Open RAIL++-M weights)
"""
from __future__ import annotations

import gc
import time
from pathlib import Path
from typing import Any, Callable

import numpy as np
from PIL import Image, ImageDraw

# Color tints (RGB 0..1) applied over studio clay lighting for visual distinction in triptych/quadtych
TAG_TINTS: dict[str, tuple[float, float, float]] = {
    "mvs_base": (0.94, 0.96, 1.00),       # neutral cool light grey
    "plane_wall": (0.44, 0.84, 0.96),     # soft cyan
    "plane_floor": (0.96, 0.80, 0.48),    # soft warm sand
    "plane_ceiling": (0.78, 0.70, 0.98),  # soft lavender
    "mono_fill": (0.96, 0.60, 0.54),      # soft coral / peach
}

TAG_GLB_RGBA: dict[str, tuple[int, int, int, int]] = {
    "plane_wall": (112, 214, 245, 255),
    "plane_floor": (245, 204, 122, 255),
    "plane_ceiling": (199, 178, 250, 255),
    "mono_fill": (245, 153, 138, 255),
}


def estimate_gravity_up_dir(c2w_list: list[np.ndarray]) -> np.ndarray:
    """Estimate world up-direction from OpenCV camera-to-world matrices (camera -Y points up)."""
    if not c2w_list:
        return np.array([0.0, -1.0, 0.0], dtype=np.float64)
    ups = np.stack([-np.asarray(m, dtype=np.float64)[:3, 1] for m in c2w_list], axis=0)
    norms = np.linalg.norm(ups, axis=-1, keepdims=True)
    ups = ups / np.maximum(norms, 1e-8)
    mean_up = np.mean(ups, axis=0)
    nrm = float(np.linalg.norm(mean_up))
    if nrm < 1e-6:
        return np.array([0.0, -1.0, 0.0], dtype=np.float64)
    return (mean_up / nrm).astype(np.float64)


def _orthonormal_basis(normal: np.ndarray) -> tuple[np.ndarray, np.ndarray]:
    n = normal / max(float(np.linalg.norm(normal)), 1e-8)
    ref = np.array([1.0, 0.0, 0.0], dtype=np.float64) if abs(n[0]) < 0.8 else np.array([0.0, 1.0, 0.0], dtype=np.float64)
    u = np.cross(n, ref)
    u /= max(float(np.linalg.norm(u)), 1e-8)
    v = np.cross(n, u)
    v /= max(float(np.linalg.norm(v)), 1e-8)
    return u, v


def _rasterize_alpha_shape_2d(
    pts_2d: np.ndarray,
    u_min: float,
    v_min: float,
    grid_w: int,
    grid_h: int,
    grid_step: float,
    alpha_edge: float,
) -> np.ndarray:
    """Build 2D alpha-shape occupancy mask using Delaunay max-edge filtering (no overhang outside footprint)."""
    import cv2
    from scipy.spatial import Delaunay

    mask = np.zeros((grid_h, grid_w), dtype=np.uint8)
    if len(pts_2d) < 4:
        return mask > 0

    sub = pts_2d
    if len(sub) > 8000:
        stride = max(1, len(sub) // 8000)
        sub = sub[::stride]
    # Add tiny jitter to avoid Qhull co-linear degeneracy on synthetic grids
    rng = np.random.default_rng(42)
    sub_j = sub + rng.normal(0.0, grid_step * 1e-4, size=sub.shape)
    try:
        tri = Delaunay(sub_j)
    except Exception:
        return mask > 0

    simplices = tri.simplices
    p0 = sub[simplices[:, 0]]
    p1 = sub[simplices[:, 1]]
    p2 = sub[simplices[:, 2]]
    e01 = np.linalg.norm(p1 - p0, axis=1)
    e12 = np.linalg.norm(p2 - p1, axis=1)
    e20 = np.linalg.norm(p0 - p2, axis=1)
    max_e = np.maximum(np.maximum(e01, e12), e20)
    keep = max_e <= alpha_edge
    if not np.any(keep):
        return mask > 0

    kept = simplices[keep]
    gx = np.clip(np.rint((sub[:, 0] - u_min) / grid_step).astype(np.int32), 0, grid_w - 1)
    gy = np.clip(np.rint((sub[:, 1] - v_min) / grid_step).astype(np.int32), 0, grid_h - 1)
    polys = np.stack([np.stack([gx[kept[:, 0]], gy[kept[:, 0]]], axis=-1),
                      np.stack([gx[kept[:, 1]], gy[kept[:, 1]]], axis=-1),
                      np.stack([gx[kept[:, 2]], gy[kept[:, 2]]], axis=-1)], axis=1)
    # cv2.fillPoly handles list of (3, 2) int32 arrays efficiently
    for start in range(0, len(polys), 4096):
        cv2.fillPoly(mask, list(polys[start : start + 4096]), 1)
    return mask > 0


def _grid_cells_to_mesh(
    hole_mask: np.ndarray,
    u_min: float,
    v_min: float,
    grid_step: float,
    p0: np.ndarray,
    u_axis: np.ndarray,
    v_axis: np.ndarray,
    normal: np.ndarray,
) -> tuple[np.ndarray, np.ndarray, np.ndarray]:
    """Emit shared-vertex planar quad mesh (2 triangles per contiguous row span) with analytic normal."""
    edges = np.diff(hole_mask.astype(np.int8), axis=1, prepend=0, append=0)
    ys, xs = np.nonzero(edges == 1)
    _, ends = np.nonzero(edges == -1)
    if ys.size == 0:
        return (
            np.zeros((0, 3), dtype=np.float32),
            np.zeros((0, 3), dtype=np.int32),
            np.zeros((0, 3), dtype=np.float32),
        )
    # Build unique grid corner vertices (ix, iy) -> vertex index
    corners: dict[tuple[int, int], int] = {}
    verts_list: list[np.ndarray] = []
    faces_list: list[tuple[int, int, int]] = []

    def _vid(cx: int, cy: int) -> int:
        key = (cx, cy)
        vid = corners.get(key)
        if vid is None:
            vid = len(verts_list)
            corners[key] = vid
            uu = u_min + (cx - 0.5) * grid_step
            vv = v_min + (cy - 0.5) * grid_step
            verts_list.append(p0 + uu * u_axis + vv * v_axis)
        return vid

    for cy, cx, end in zip(ys.tolist(), xs.tolist(), ends.tolist()):
        v00 = _vid(cx, cy)
        v10 = _vid(end, cy)
        v11 = _vid(end, cy + 1)
        v01 = _vid(cx, cy + 1)
        faces_list.append((v00, v10, v11))
        faces_list.append((v00, v11, v01))

    verts = np.asarray(verts_list, dtype=np.float32)
    faces = np.asarray(faces_list, dtype=np.int32)
    # Ensure face winding matches analytic plane normal
    if len(faces) > 0:
        e1 = verts[faces[0, 1]] - verts[faces[0, 0]]
        e2 = verts[faces[0, 2]] - verts[faces[0, 0]]
        if float(np.dot(np.cross(e1, e2), normal)) < 0.0:
            faces = faces[:, [0, 2, 1]]
    nrms = np.tile((normal / max(float(np.linalg.norm(normal)), 1e-8)).astype(np.float32), (len(verts), 1))
    return verts, faces, nrms


def extract_planes_and_fill_tsdf_holes(
    pts_norm: np.ndarray,
    nrms_norm: np.ndarray | None,
    mvs_mesh: Any,
    cam_c2ws: list[np.ndarray],
    mvs_views: list[dict[str, Any]],
    core_diag: float,
    voxel_length: float,
    *,
    max_planes: int = 12,
    min_inliers: int = 2500,
    min_area_frac: float = 0.015,
    distance_frac: float = 0.008,
    allow_ceiling: bool = True,
) -> tuple[dict[str, tuple[np.ndarray, np.ndarray, np.ndarray]], dict[str, Any]]:
    """Iteratively extract major architectural planes from MVS fused.ply via RANSAC and fill TSDF holes.

    Guards:
    - Gravity-aligned classification: floor / wall / indoor ceiling (rejects tilted clutter).
    - Normal coherence filter on fused.ply normals (rejects tree canopies & foliage).
    - Strict anti-sky guard: rejects high/far downward planes above cameras (never creates sky lids).
    - Per-cluster 2D alpha-shape (never extends outside real building silhouettes).
    - Distance-to-TSDF subtraction (zero overlap / z-fighting with pure-MVS mesh).
    - Free-space carving against MVS depth maps (keeps doorways, windows & archways open).
    - Camera clearance guard (never slices through camera trajectory).
    """
    import cv2
    import open3d as o3d
    import open3d.core as o3c

    t0 = time.perf_counter()
    up_dir = estimate_gravity_up_dir(cam_c2ws)
    cam_centers = (
        np.stack([np.asarray(m, dtype=np.float64)[:3, 3] for m in cam_c2ws], axis=0)
        if cam_c2ws
        else np.zeros((1, 3), dtype=np.float64)
    )
    cam_h = cam_centers @ up_dir
    cam_h_med = float(np.median(cam_h))
    cam_h_max = float(np.max(cam_h))

    dist_thr = float(np.clip(core_diag * distance_frac, 0.012, 0.045))
    grid_step = float(np.clip(max(voxel_length * 1.5, core_diag / 160.0), 0.018, 0.055))
    min_area_norm2 = float(min_area_frac * (core_diag ** 2))

    # Build BVH for exact distance-to-pure-MVS-TSDF queries
    scene_rc_mvs = o3d.t.geometry.RaycastingScene()
    mvs_has_tris = len(mvs_mesh.triangles) > 0
    if mvs_has_tris:
        scene_rc_mvs.add_triangles(o3d.t.geometry.TriangleMesh.from_legacy(mvs_mesh))

    # Subsample fused cloud spatially if huge so RANSAC is fast & spatially uniform
    pts_work = np.asarray(pts_norm, dtype=np.float64)
    nrms_work = np.asarray(nrms_norm, dtype=np.float64) if nrms_norm is not None and len(nrms_norm) == len(pts_norm) else None
    if len(pts_work) > 250000:
        pcd_ds = o3d.geometry.PointCloud()
        pcd_ds.points = o3d.utility.Vector3dVector(pts_work)
        if nrms_work is not None:
            pcd_ds.normals = o3d.utility.Vector3dVector(nrms_work)
        ds_vox = max(voxel_length * 0.5, core_diag / 400.0, 0.005)
        pcd_ds = pcd_ds.voxel_down_sample(ds_vox)
        pts_work = np.asarray(pcd_ds.points, dtype=np.float64)
        nrms_work = np.asarray(pcd_ds.normals, dtype=np.float64) if pcd_ds.has_normals() else None

    eff_min_inliers = int(min(min_inliers, max(600, len(pts_work) // 80)))

    # Sample up to 24 evenly spaced MVS depth views for free-space carving
    carve_views = mvs_views
    if len(carve_views) > 24:
        step_v = len(carve_views) / 24.0
        carve_views = [carve_views[int(k * step_v)] for k in range(24)]

    reject_counts: dict[str, int] = {
        "too_few_inliers": 0,
        "low_normal_coherence": 0,
        "tilted_non_architectural": 0,
        "sky_or_outdoor_ceiling": 0,
        "area_too_small": 0,
        "no_hole_cells_filled": 0,
    }
    planes_audit: list[dict[str, Any]] = []
    cat_chunks: dict[str, list[tuple[np.ndarray, np.ndarray, np.ndarray]]] = {
        "floor": [],
        "wall": [],
        "ceiling": [],
    }

    remaining_idx = np.arange(len(pts_work), dtype=np.int64)
    max_attempts = max_planes * 3

    for _attempt in range(max_attempts):
        if len(planes_audit) >= max_planes or len(remaining_idx) < eff_min_inliers:
            break
        pcd_cur = o3d.geometry.PointCloud()
        pcd_cur.points = o3d.utility.Vector3dVector(pts_work[remaining_idx])
        try:
            plane_model, local_inliers = pcd_cur.segment_plane(
                distance_threshold=dist_thr, ransac_n=3, num_iterations=1200
            )
        except Exception:
            break
        if len(local_inliers) < eff_min_inliers:
            reject_counts["too_few_inliers"] += 1
            break

        local_inliers_arr = np.asarray(local_inliers, dtype=np.int64)
        global_inliers = remaining_idx[local_inliers_arr]
        # Always remove these RANSAC inliers from remaining pool to advance iteration
        keep_mask = np.ones(len(remaining_idx), dtype=bool)
        keep_mask[local_inliers_arr] = False
        remaining_idx = remaining_idx[keep_mask]

        a, b, c, d = [float(x) for x in plane_model]
        n = np.array([a, b, c], dtype=np.float64)
        n_len = float(np.linalg.norm(n))
        if n_len < 1e-8:
            continue
        n /= n_len
        d /= n_len

        # Orient normal toward the visible (camera) side
        cam_sds = cam_centers @ n + d
        cam_sd_med = float(np.median(cam_sds))
        if cam_sd_med < 0.0:
            n = -n
            d = -d
            cam_sds = -cam_sds
            cam_sd_med = -cam_sd_med

        p_in = pts_work[global_inliers]
        normal_coh = 1.0
        if nrms_work is not None:
            n_in = nrms_work[global_inliers]
            dots = np.abs(n_in @ n)
            coh_mask = dots >= 0.70
            coh_ratio = float(np.mean(coh_mask))
            if coh_ratio < 0.35 or int(np.sum(coh_mask)) < eff_min_inliers:
                reject_counts["low_normal_coherence"] += 1
                continue
            p_in = p_in[coh_mask]
            normal_coh = float(np.median(dots[coh_mask]))

        # Gravity-based architectural classification
        up_cos = float(np.dot(n, up_dir))
        plane_h_med = float(np.median(p_in @ up_dir))
        if up_cos >= 0.85 and plane_h_med < cam_h_med - 0.03 * core_diag:
            category = "floor"
        elif up_cos <= -0.85 and plane_h_med > cam_h_med + 0.03 * core_diag:
            category = "ceiling"
        elif abs(up_cos) <= 0.30:
            category = "wall"
        else:
            reject_counts["tilted_non_architectural"] += 1
            continue

        # Strict anti-sky guard for downward-facing ceiling candidates
        if category == "ceiling":
            if not allow_ceiling:
                reject_counts["sky_or_outdoor_ceiling"] += 1
                continue
            # Reject high/far outdoor sky-direction planes above cameras
            if cam_sd_med > 0.32 * core_diag or (plane_h_med - cam_h_max) > 0.35 * core_diag:
                reject_counts["sky_or_outdoor_ceiling"] += 1
                continue

        # Project inliers to plane 2D basis
        p0 = np.median(p_in, axis=0)
        # Snap p0 strictly onto the fitted plane
        p0 = p0 - (float(np.dot(n, p0)) + d) * n
        u_axis, v_axis = _orthonormal_basis(n)
        rel = p_in - p0[None, :]
        pts_2d = np.stack([rel @ u_axis, rel @ v_axis], axis=-1)

        # For ceilings, require >= 40% of cameras directly underneath its 2D bounding box (proves indoor roof, not outdoor eave/sky)
        if category == "ceiling":
            cam_rel = cam_centers - p0[None, :]
            cu = cam_rel @ u_axis
            cv = cam_rel @ v_axis
            u_lo, u_hi = float(np.percentile(pts_2d[:, 0], 2)), float(np.percentile(pts_2d[:, 0], 98))
            v_lo, v_hi = float(np.percentile(pts_2d[:, 1], 2)), float(np.percentile(pts_2d[:, 1], 98))
            under_frac = float(np.mean((cu >= u_lo) & (cu <= u_hi) & (cv >= v_lo) & (cv <= v_hi)))
            if under_frac < 0.40:
                reject_counts["sky_or_outdoor_ceiling"] += 1
                continue

        u_min = float(np.min(pts_2d[:, 0]))
        u_max = float(np.max(pts_2d[:, 0]))
        v_min = float(np.min(pts_2d[:, 1]))
        v_max = float(np.max(pts_2d[:, 1]))
        grid_w = int(np.ceil((u_max - u_min) / grid_step)) + 3
        grid_h = int(np.ceil((v_max - v_min) / grid_step)) + 3
        # Guard against extreme outlier-stretched grids
        if grid_w > 600 or grid_h > 600:
            u_min, u_max = float(np.percentile(pts_2d[:, 0], 1)), float(np.percentile(pts_2d[:, 0], 99))
            v_min, v_max = float(np.percentile(pts_2d[:, 1], 1)), float(np.percentile(pts_2d[:, 1], 99))
            in_p = (
                (pts_2d[:, 0] >= u_min) & (pts_2d[:, 0] <= u_max)
                & (pts_2d[:, 1] >= v_min) & (pts_2d[:, 1] <= v_max)
            )
            pts_2d = pts_2d[in_p]
            if len(pts_2d) < eff_min_inliers:
                reject_counts["too_few_inliers"] += 1
                continue
            grid_w = min(600, int(np.ceil((u_max - u_min) / grid_step)) + 3)
            grid_h = min(600, int(np.ceil((v_max - v_min) / grid_step)) + 3)

        # Cluster 2D support points into coherent spatial wall/floor clusters (prevents bridging across rooms/buildings)
        gx_i = np.clip(np.rint((pts_2d[:, 0] - u_min) / grid_step).astype(np.int32), 0, grid_w - 1)
        gy_i = np.clip(np.rint((pts_2d[:, 1] - v_min) / grid_step).astype(np.int32), 0, grid_h - 1)
        occ_raw = np.zeros((grid_h, grid_w), dtype=np.uint8)
        occ_raw[gy_i, gx_i] = 1
        r_cl = max(2, min(10, int(round(0.08 * core_diag / grid_step))))
        ker_cl = cv2.getStructuringElement(cv2.MORPH_ELLIPSE, (2 * r_cl + 1, 2 * r_cl + 1))
        occ_dil = cv2.dilate(occ_raw, ker_cl, iterations=1)
        num_cc, labels_cc = cv2.connectedComponents(occ_dil, connectivity=8)

        in_hull = np.zeros((grid_h, grid_w), dtype=bool)
        pt_labels = labels_cc[gy_i, gx_i]
        min_cluster_pts = max(200, eff_min_inliers // 4)
        for cid in range(1, num_cc):
            c_pts = pts_2d[pt_labels == cid]
            if len(c_pts) < min_cluster_pts:
                continue
            cl_ext = np.max(c_pts, axis=0) - np.min(c_pts, axis=0)
            cl_diag = float(np.linalg.norm(cl_ext))
            alpha_edge = float(np.clip(0.38 * cl_diag, 4.0 * grid_step, 0.55 * core_diag))
            c_mask = _rasterize_alpha_shape_2d(c_pts, u_min, v_min, grid_w, grid_h, grid_step, alpha_edge)
            in_hull |= c_mask

        area_norm2 = float(np.sum(in_hull)) * (grid_step ** 2)
        if area_norm2 < min_area_norm2:
            reject_counts["area_too_small"] += 1
            continue

        # Identify candidate hole cells inside alpha-shape not already covered by pure-MVS TSDF
        hy, hx = np.nonzero(in_hull)
        if hy.size == 0:
            reject_counts["no_hole_cells_filled"] += 1
            continue
        uu_c = u_min + hx.astype(np.float64) * grid_step
        vv_c = v_min + hy.astype(np.float64) * grid_step
        cell_pts_3d = p0[None, :] + uu_c[:, None] * u_axis[None, :] + vv_c[:, None] * v_axis[None, :]

        # Guard 1: subtract existing TSDF mesh (zero overlap / z-fighting)
        if mvs_has_tris:
            dists_mvs = scene_rc_mvs.compute_distance(
                o3c.Tensor(np.ascontiguousarray(cell_pts_3d, dtype=np.float32), dtype=o3c.float32)
            ).numpy()
            keep_c = dists_mvs >= (0.75 * grid_step)
        else:
            keep_c = np.ones(len(cell_pts_3d), dtype=bool)

        # Guard 2: camera clearance (never place a plane directly across any camera center)
        min_cam_clear = max(0.18, 2.5 * dist_thr)
        if np.any(keep_c):
            pts_k = cell_pts_3d[keep_c]
            # Chunked min distance to camera centers
            min_d_cam = np.full(len(pts_k), np.inf, dtype=np.float64)
            for ci in range(0, len(cam_centers), 64):
                sub_c = cam_centers[ci : ci + 64]
                dmat = np.linalg.norm(pts_k[:, None, :] - sub_c[None, :, :], axis=-1)
                min_d_cam = np.minimum(min_d_cam, np.min(dmat, axis=1))
            keep_c[keep_c] = min_d_cam >= min_cam_clear

        # Guard 3: multi-camera visibility + free-space carving (keeps doorways, windows & archways open)
        if np.any(keep_c) and carve_views:
            idx_k = np.nonzero(keep_c)[0]
            pts_k = cell_pts_3d[idx_k]
            seen_cnt = np.zeros(len(pts_k), dtype=np.int32)
            behind_cnt = np.zeros(len(pts_k), dtype=np.int32)
            carve_margin = max(0.08, 3.0 * dist_thr)
            for mv in carve_views:
                cam_pos = mv["cam_center"]
                # Only test from cameras facing the visible front side of the plane
                if float(np.dot(cam_pos - p0, n)) <= 0.10:
                    continue
                w2c_v = mv["w2c"]
                K_v = mv["K"]
                d_v = mv["d_mvs"]
                vh, vw = d_v.shape
                p_cam = (pts_k @ w2c_v[:3, :3].T) + w2c_v[:3, 3][None, :]
                z_p = p_cam[:, 2]
                in_front = z_p > 0.12
                if not np.any(in_front):
                    continue
                u_p = np.rint(K_v[0, 0] * p_cam[:, 0] / np.maximum(z_p, 1e-6) + K_v[0, 2]).astype(np.int32)
                v_p = np.rint(K_v[1, 1] * p_cam[:, 1] / np.maximum(z_p, 1e-6) + K_v[1, 2]).astype(np.int32)
                in_img = in_front & (u_p >= 0) & (u_p < vw) & (v_p >= 0) & (v_p < vh)
                if not np.any(in_img):
                    continue
                ii = np.nonzero(in_img)[0]
                seen_cnt[ii] += 1
                dm = d_v[v_p[ii], u_p[ii]]
                # If camera sees real MVS geometry significantly BEHIND this plane cell, cell is an opening/doorway/window!
                is_opening = (dm > 0.05) & (dm > (z_p[ii] + carve_margin))
                behind_cnt[ii[is_opening]] += 1
            keep_c[idx_k] = (seen_cnt >= 1) & (behind_cnt == 0)

        hole_mask = np.zeros((grid_h, grid_w), dtype=bool)
        hole_mask[hy[keep_c], hx[keep_c]] = True

        # Remove tiny isolated hole crumbs (< 4 cells)
        if np.any(hole_mask):
            n_hc, lbl_hc, stats_hc, _ = cv2.connectedComponentsWithStats(hole_mask.astype(np.uint8), connectivity=4)
            for hcid in range(1, n_hc):
                if stats_hc[hcid, cv2.CC_STAT_AREA] < 4:
                    hole_mask[lbl_hc == hcid] = False

        filled_cells = int(np.sum(hole_mask))
        if filled_cells < 4:
            reject_counts["no_hole_cells_filled"] += 1
            continue

        pv, pf, pn = _grid_cells_to_mesh(hole_mask, u_min, v_min, grid_step, p0, u_axis, v_axis, n)
        cat_chunks[category].append((pv, pf, pn))
        planes_audit.append({
            "plane_id": f"plane_{len(planes_audit):02d}",
            "category": category,
            "normal": [round(float(x), 4) for x in n],
            "offset": round(float(d), 4),
            "inlier_count": int(len(p_in)),
            "area_norm2": round(area_norm2, 4),
            "normal_coherence": round(normal_coh, 4),
            "hole_cells_filled": filled_cells,
            "patch_triangles": int(len(pf)),
        })

    # Merge chunks per category
    plane_patches: dict[str, tuple[np.ndarray, np.ndarray, np.ndarray]] = {}
    tris_by_cat: dict[str, int] = {}
    for cat, chunks in cat_chunks.items():
        if not chunks:
            plane_patches[cat] = (
                np.zeros((0, 3), dtype=np.float32),
                np.zeros((0, 3), dtype=np.int32),
                np.zeros((0, 3), dtype=np.float32),
            )
            tris_by_cat[cat] = 0
            continue
        vs, fs, ns = [], [], []
        v_off = 0
        for cv_, cf_, cn_ in chunks:
            vs.append(cv_)
            fs.append(cf_ + v_off)
            ns.append(cn_)
            v_off += len(cv_)
        plane_patches[cat] = (np.concatenate(vs, axis=0), np.concatenate(fs, axis=0), np.concatenate(ns, axis=0))
        tris_by_cat[cat] = int(len(plane_patches[cat][1]))

    audit = {
        "enabled": True,
        "gravity_up_dir": [round(float(x), 4) for x in up_dir],
        "distance_threshold_norm": round(dist_thr, 5),
        "grid_step_norm": round(grid_step, 5),
        "min_inliers": eff_min_inliers,
        "min_area_norm2": round(min_area_norm2, 4),
        "planes_detected": len(planes_audit),
        "planes_rejected": reject_counts,
        "planes": planes_audit,
        "total_patch_triangles": int(sum(tris_by_cat.values())),
        "patch_triangles_by_category": tris_by_cat,
        "elapsed_sec": round(time.perf_counter() - t0, 2),
    }
    return plane_patches, audit


def segment_sky_masks(
    view_image_paths: dict[str, str],
    models_dir: Path,
    dilate_px: int = 11,
) -> tuple[dict[str, np.ndarray], float]:
    """Run offline MIT-licensed openmmlab/upernet-convnext-small (ADE20K sky=2) to mask sky pixels."""
    import cv2
    import torch
    from transformers import AutoImageProcessor, UperNetForSemanticSegmentation

    t0 = time.perf_counter()
    sky_dir = models_dir / "upernet-convnext-small"
    if not (sky_dir / "config.json").is_file():
        raise RuntimeError(f"OFFLINE_SKY_MODEL_MISSING: {sky_dir}")

    processor = AutoImageProcessor.from_pretrained(str(sky_dir), local_files_only=True)
    model = UperNetForSemanticSegmentation.from_pretrained(str(sky_dir), local_files_only=True)
    device = torch.device("cuda" if torch.cuda.is_available() else "cpu")
    model.eval().to(device)

    id2label = getattr(model.config, "id2label", {}) or {}
    sky_ids = [int(k) for k, v in id2label.items() if str(v).strip().lower() == "sky"]
    if not sky_ids:
        sky_ids = [2]  # ADE20K canonical sky class index

    ker = cv2.getStructuringElement(cv2.MORPH_ELLIPSE, (dilate_px, dilate_px)) if dilate_px > 1 else None
    sky_masks: dict[str, np.ndarray] = {}

    with torch.no_grad():
        for name, img_path in view_image_paths.items():
            pil_im = Image.open(img_path).convert("RGB")
            orig_w, orig_h = pil_im.size
            inputs = processor(images=pil_im, return_tensors="pt")
            pixel_values = inputs["pixel_values"].to(device)
            logits = model(pixel_values=pixel_values).logits
            up = torch.nn.functional.interpolate(
                logits, size=(orig_h, orig_w), mode="bilinear", align_corners=False
            )
            pred = up.argmax(dim=1)[0].byte().cpu().numpy()
            s_mask = np.isin(pred, sky_ids).astype(np.uint8)
            if ker is not None and np.any(s_mask):
                s_mask = cv2.dilate(s_mask, ker, iterations=1)
            sky_masks[name] = s_mask > 0

    del model, processor
    gc.collect()
    if torch.cuda.is_available():
        torch.cuda.empty_cache()
    return sky_masks, round(time.perf_counter() - t0, 2)


def predict_marigold_depths(
    view_image_paths: dict[str, str],
    models_dir: Path,
    denoising_steps: int = 4,
    processing_resolution: int = 768,
) -> tuple[dict[str, np.ndarray], float]:
    """Run offline prs-eth/marigold-depth-v1-1 (Apache-2.0 + Open RAIL++-M) on keyframes."""
    import torch
    from diffusers import MarigoldDepthPipeline

    t0 = time.perf_counter()
    md_dir = models_dir / "marigold-depth-v1-1"
    if not (md_dir / "model_index.json").is_file():
        raise RuntimeError(f"OFFLINE_MARIGOLD_DEPTH_MISSING: {md_dir}")

    pipe = MarigoldDepthPipeline.from_pretrained(
        str(md_dir),
        torch_dtype=torch.float16,
        variant="fp16",
        local_files_only=True,
    )
    pipe = pipe.to("cuda")
    pipe.set_progress_bar_config(disable=True)

    depths: dict[str, np.ndarray] = {}
    with torch.no_grad():
        for name, img_path in view_image_paths.items():
            pil_im = Image.open(img_path).convert("RGB")
            gen = torch.Generator(device="cuda").manual_seed(42)
            out = pipe(
                pil_im,
                num_inference_steps=denoising_steps,
                ensemble_size=1,
                processing_resolution=processing_resolution,
                generator=gen,
            )
            pred = np.asarray(out.prediction, dtype=np.float32).squeeze()
            if pred.ndim == 3:
                pred = pred[..., 0]
            depths[name] = pred.astype(np.float32)

    del pipe
    gc.collect()
    if torch.cuda.is_available():
        torch.cuda.empty_cache()
    return depths, round(time.perf_counter() - t0, 2)


def fit_affine_depth_ransac(
    d_mono: np.ndarray,
    d_mvs: np.ndarray,
    valid_mask: np.ndarray,
    *,
    num_trials: int = 200,
    inlier_rel_thr: float = 0.12,
    rng_seed: int = 42,
) -> dict[str, Any]:
    """Robust RANSAC + inlier OLS affine calibration: d_cal = a * d_mono + b (enforcing a > 0)."""
    x = d_mono[valid_mask].astype(np.float64)
    y = d_mvs[valid_mask].astype(np.float64)
    n = int(x.size)
    if n < 500:
        return {"ok": False, "reason": "insufficient_mvs_overlap", "overlap_pixels": n, "a": 0.0, "b": 0.0, "rel_residual": 1.0, "corr": 0.0}

    # Subsample to at most 8,000 points for blazing fast RANSAC
    if n > 8000:
        stride = max(1, n // 8000)
        xs, ys = x[::stride], y[::stride]
    else:
        xs, ys = x, y

    if float(np.std(xs)) < 1e-5 or float(np.std(ys)) < 1e-5:
        return {"ok": False, "reason": "degenerate_depth_variance", "overlap_pixels": n, "a": 0.0, "b": 0.0, "rel_residual": 1.0, "corr": 0.0}

    corr = float(np.corrcoef(xs, ys)[0, 1])
    if not np.isfinite(corr):
        corr = 0.0

    rng = np.random.default_rng(rng_seed)
    m = len(xs)
    best_inliers = -1
    best_a, best_b = 0.0, 0.0
    idx_pairs = rng.integers(0, m, size=(num_trials, 2))
    for i0, i1 in idx_pairs:
        dx = xs[i1] - xs[i0]
        if abs(dx) < 1e-4:
            continue
        a_try = (ys[i1] - ys[i0]) / dx
        if a_try <= 0.0:
            continue
        b_try = ys[i0] - a_try * xs[i0]
        pred = a_try * xs + b_try
        rel_e = np.abs(pred - ys) / np.maximum(ys, 1e-4)
        cnt = int(np.sum(rel_e <= inlier_rel_thr))
        if cnt > best_inliers:
            best_inliers = cnt
            best_a, best_b = a_try, b_try

    if best_inliers < max(50, int(0.25 * m)) or best_a <= 0.0:
        return {
            "ok": False,
            "reason": "ransac_no_positive_fit",
            "overlap_pixels": n,
            "a": round(best_a, 5),
            "b": round(best_b, 5),
            "rel_residual": 1.0,
            "corr": round(corr, 4),
        }

    # Refit OLS strictly on RANSAC inliers
    pred_init = best_a * xs + best_b
    in_mask = (np.abs(pred_init - ys) / np.maximum(ys, 1e-4)) <= inlier_rel_thr
    if int(np.sum(in_mask)) >= 20:
        A = np.stack([xs[in_mask], np.ones(int(np.sum(in_mask)), dtype=np.float64)], axis=-1)
        coef, _, _, _ = np.linalg.lstsq(A, ys[in_mask], rcond=None)
        if float(coef[0]) > 0.0:
            best_a, best_b = float(coef[0]), float(coef[1])

    pred_all = best_a * xs + best_b
    rel_all = np.abs(pred_all - ys) / np.maximum(ys, 1e-4)
    final_in = rel_all <= inlier_rel_thr
    rel_res = float(np.median(rel_all))
    inlier_ratio = float(np.mean(final_in))
    if int(np.sum(final_in)) >= 20 and float(np.std(xs[final_in])) > 1e-5 and float(np.std(ys[final_in])) > 1e-5:
        corr = float(np.corrcoef(xs[final_in], ys[final_in])[0, 1])
        if not np.isfinite(corr):
            corr = 0.0
    if inlier_ratio < 0.40:
        return {
            "ok": False,
            "reason": "low_ransac_inlier_ratio",
            "overlap_pixels": n,
            "a": round(best_a, 5),
            "b": round(best_b, 5),
            "rel_residual": round(rel_res, 4),
            "corr": round(corr, 4),
            "inlier_ratio": round(inlier_ratio, 4),
        }
    return {
        "ok": True,
        "reason": None,
        "overlap_pixels": n,
        "a": round(best_a, 5),
        "b": round(best_b, 5),
        "rel_residual": round(rel_res, 4),
        "corr": round(corr, 4),
        "inlier_ratio": round(inlier_ratio, 4),
    }


def build_combined_legacy_mesh(
    mvs_mesh: Any,
    plane_patches: dict[str, tuple[np.ndarray, np.ndarray, np.ndarray]],
    mono_mesh: Any | None = None,
) -> tuple[Any, np.ndarray]:
    """Merge pure-MVS mesh, plane patches, and optional mono mesh into one Open3D mesh + per-face tag IDs.

    Tag IDs: 0=mvs_base, 1=plane_wall, 2=plane_floor, 3=plane_ceiling, 4=mono_fill
    """
    import open3d as o3d

    vs_all, fs_all, ns_all, tags_all = [], [], [], []
    v_off = 0

    if mvs_mesh is not None and len(mvs_mesh.triangles) > 0:
        mv = np.asarray(mvs_mesh.vertices, dtype=np.float32)
        mf = np.asarray(mvs_mesh.triangles, dtype=np.int32)
        if not mvs_mesh.has_vertex_normals():
            mvs_mesh.compute_vertex_normals()
        mn = np.asarray(mvs_mesh.vertex_normals, dtype=np.float32)
        vs_all.append(mv)
        fs_all.append(mf + v_off)
        ns_all.append(mn)
        tags_all.append(np.full(len(mf), 0, dtype=np.uint8))
        v_off += len(mv)

    cat_to_id = {"wall": 1, "floor": 2, "ceiling": 3}
    for cat, tid in cat_to_id.items():
        pv, pf, pn = plane_patches.get(cat, (np.zeros((0, 3)), np.zeros((0, 3)), np.zeros((0, 3))))
        if len(pf) > 0:
            vs_all.append(pv.astype(np.float32))
            fs_all.append(pf.astype(np.int32) + v_off)
            ns_all.append(pn.astype(np.float32))
            tags_all.append(np.full(len(pf), tid, dtype=np.uint8))
            v_off += len(pv)

    if mono_mesh is not None and len(mono_mesh.triangles) > 0:
        uv = np.asarray(mono_mesh.vertices, dtype=np.float32)
        uf = np.asarray(mono_mesh.triangles, dtype=np.int32)
        if not mono_mesh.has_vertex_normals():
            mono_mesh.compute_vertex_normals()
        un = np.asarray(mono_mesh.vertex_normals, dtype=np.float32)
        vs_all.append(uv)
        fs_all.append(uf + v_off)
        ns_all.append(un)
        tags_all.append(np.full(len(uf), 4, dtype=np.uint8))
        v_off += len(uv)

    merged = o3d.geometry.TriangleMesh()
    if vs_all:
        merged.vertices = o3d.utility.Vector3dVector(np.concatenate(vs_all, axis=0).astype(np.float64))
        merged.triangles = o3d.utility.Vector3iVector(np.concatenate(fs_all, axis=0).astype(np.int32))
        merged.vertex_normals = o3d.utility.Vector3dVector(np.concatenate(ns_all, axis=0).astype(np.float64))
        face_tags = np.concatenate(tags_all, axis=0)
    else:
        face_tags = np.zeros(0, dtype=np.uint8)
    return merged, face_tags


def fuse_mono_depth_remaining_holes(
    mvs_views: list[dict[str, Any]],
    mono_depths: dict[str, np.ndarray],
    sky_masks: dict[str, np.ndarray],
    plus_plane_mesh: Any,
    fill_aabb_min: np.ndarray,
    fill_aabb_max: np.ndarray,
    depth_min: float,
    depth_max: float,
    voxel_length: float,
    trunc_mult: float,
    *,
    max_rel_residual: float = 0.12,
    min_corr: float = 0.70,
    max_rel_grad: float = 0.035,
    edge_dilate_px: int = 7,
    max_mono_triangles: int = 60000,
) -> tuple[Any, dict[str, Any]]:
    """Fill ONLY remaining non-MVS, non-plane, non-sky, non-edge holes using RANSAC-calibrated Marigold Depth."""
    import cv2
    import open3d as o3d
    import open3d.core as o3c

    t0 = time.perf_counter()
    scene_rc_pp = o3d.t.geometry.RaycastingScene()
    pp_has_tris = plus_plane_mesh is not None and len(plus_plane_mesh.triangles) > 0
    if pp_has_tris:
        scene_rc_pp.add_triangles(o3d.t.geometry.TriangleMesh.from_legacy(plus_plane_mesh))

    tsdf_dev = o3c.Device("CPU:0")
    vbg_mono = o3d.t.geometry.VoxelBlockGrid(
        attr_names=("tsdf", "weight", "color"),
        attr_dtypes=(o3c.float32, o3c.float32, o3c.float32),
        attr_channels=((1,), (1,), (3,)),
        voxel_size=voxel_length,
        block_resolution=16,
        block_count=50000,
        device=tsdf_dev,
    )

    edge_ker = cv2.getStructuringElement(cv2.MORPH_ELLIPSE, (edge_dilate_px, edge_dilate_px))

    # Pass A: calibrate each view's Marigold depth against MVS valid pixels (excluding sky & persons)
    cal_cache: list[dict[str, Any] | None] = [None] * len(mvs_views)
    per_view_audit: list[dict[str, Any]] = []
    view_reject_reasons: dict[str, int] = {}
    agg_rejects: dict[str, int] = {
        "sky_mask": 0,
        "person_mask": 0,
        "already_covered_by_plane": 0,
        "depth_edge": 0,
        "depth_bounds": 0,
        "outside_core_aabb": 0,
        "multiview_inconsistent": 0,
    }
    sky_ratios: list[float] = []

    for idx_v, mv in enumerate(mvs_views):
        nm = mv["frame_id"]
        d_mvs = mv["d_mvs"]
        dh, dw = d_mvs.shape
        static_mask = mv["static_mask"]
        mvs_valid = d_mvs > 0.02

        raw_sky = sky_masks.get(nm)
        if raw_sky is not None:
            sky_m = cv2.resize(raw_sky.astype(np.uint8), (dw, dh), interpolation=cv2.INTER_NEAREST) > 0
        else:
            sky_m = np.zeros((dh, dw), dtype=bool)
        sky_ratios.append(float(np.mean(sky_m)))

        raw_mono = mono_depths.get(nm)
        if raw_mono is None:
            view_reject_reasons["missing_mono_depth"] = view_reject_reasons.get("missing_mono_depth", 0) + 1
            continue
        d_mono = cv2.resize(raw_mono.astype(np.float32), (dw, dh), interpolation=cv2.INTER_LINEAR)

        ov = mvs_valid & (~sky_m) & static_mask & np.isfinite(d_mono)
        fit = fit_affine_depth_ransac(d_mono, d_mvs, ov, inlier_rel_thr=max_rel_residual)
        if not fit["ok"]:
            rr = str(fit["reason"])
            view_reject_reasons[rr] = view_reject_reasons.get(rr, 0) + 1
            per_view_audit.append({"frame_id": nm, "accepted": False, "rejected_reason": rr, **fit, "mono_filled_ratio": 0.0})
            continue
        if fit["rel_residual"] > max_rel_residual or fit["corr"] < min_corr:
            rr = "calibration_residual_too_high" if fit["rel_residual"] > max_rel_residual else "low_correlation"
            view_reject_reasons[rr] = view_reject_reasons.get(rr, 0) + 1
            per_view_audit.append({"frame_id": nm, "accepted": False, "rejected_reason": rr, **fit, "mono_filled_ratio": 0.0})
            continue

        d_cal = (float(fit["a"]) * d_mono + float(fit["b"])).astype(np.float32)
        cal_cache[idx_v] = {
            "d_cal": d_cal,
            "sky_m": sky_m,
            "K": mv["K"],
            "c2w": mv["c2w"],
            "w2c": mv["w2c"],
            "fit": fit,
        }

    # Pass B: fill ONLY remaining non-MVS, non-plane, non-sky, non-edge, MV-consistent pixels
    accepted_count = 0
    mono_integrated_views = 0
    mono_fill_ratios: list[float] = []
    fit_rels: list[float] = []
    fit_corrs: list[float] = []

    for idx_v, mv in enumerate(mvs_views):
        cur = cal_cache[idx_v]
        if cur is None:
            continue
        nm = mv["frame_id"]
        d_mvs = mv["d_mvs"]
        dh, dw = d_mvs.shape
        total_px = float(max(dh * dw, 1))
        mvs_valid = d_mvs > 0.02
        static_mask = mv["static_mask"]
        sky_m = cur["sky_m"]
        d_cal = cur["d_cal"]
        K = cur["K"]
        c2w = cur["c2w"]
        w2c = cur["w2c"]
        fit = cur["fit"]

        # Raycast plus_plane_mesh from this view so we NEVER touch pixels already covered by pure MVS or plane patches
        if pp_has_tris:
            rays = o3d.t.geometry.RaycastingScene.create_rays_pinhole(
                intrinsic_matrix=o3c.Tensor(K, dtype=o3c.float64),
                extrinsic_matrix=o3c.Tensor(w2c, dtype=o3c.float64),
                width_px=dw,
                height_px=dh,
            )
            t_hit = scene_rc_pp.cast_rays(rays)["t_hit"].numpy()
            pp_covered = np.isfinite(t_hit)
        else:
            pp_covered = np.zeros((dh, dw), dtype=bool)

        hole = ~mvs_valid
        # 1. Exclude sky
        cand = hole & (~sky_m)
        agg_rejects["sky_mask"] += int(np.sum(hole & sky_m))
        # 2. Exclude dynamic persons
        agg_rejects["person_mask"] += int(np.sum(cand & (~static_mask)))
        cand &= static_mask
        # 3. Exclude pixels already covered by Stage 2 planar patches
        agg_rejects["already_covered_by_plane"] += int(np.sum(cand & pp_covered))
        cand &= ~pp_covered

        # 4. Depth-edge consistency guard (dilated gradient mask rejects blurry mono edges)
        gx = np.abs(np.diff(d_cal, axis=1, prepend=d_cal[:, :1]))
        gy = np.abs(np.diff(d_cal, axis=0, prepend=d_cal[:1, :]))
        rel_grad = np.maximum(gx, gy) / np.maximum(d_cal, 1e-4)
        edge_bad = cv2.dilate((rel_grad > max_rel_grad).astype(np.uint8), edge_ker, iterations=1) > 0
        agg_rejects["depth_edge"] += int(np.sum(cand & edge_bad))
        cand &= ~edge_bad

        # 5. Bounded depth range (prevents near-camera planes & far sky/horizon)
        mvs_p02_v = float(np.percentile(d_mvs[mvs_valid], 2))
        mvs_p95_v = float(np.percentile(d_mvs[mvs_valid], 95))
        dmin_v = max(float(depth_min), mvs_p02_v * 0.80, 0.15)
        dmax_v = min(float(depth_max), mvs_p95_v * 1.10)
        bounds_ok = np.isfinite(d_cal) & (d_cal >= dmin_v) & (d_cal <= dmax_v)
        agg_rejects["depth_bounds"] += int(np.sum(cand & (~bounds_ok)))
        cand &= bounds_ok

        # 6. Core surface-anchored AABB & cross-view consistency against neighboring calibrated views
        fill_mask = np.zeros((dh, dw), dtype=bool)
        cys, cxs = np.nonzero(cand)
        if cys.size > 0:
            zv = d_cal[cys, cxs].astype(np.float64)
            xv = (cxs.astype(np.float64) - K[0, 2]) * zv / K[0, 0]
            yv = (cys.astype(np.float64) - K[1, 2]) * zv / K[1, 1]
            pts_w = (np.stack([xv, yv, zv], axis=-1) @ c2w[:3, :3].T) + c2w[:3, 3][None, :]
            in_aabb = np.all((pts_w >= fill_aabb_min[None, :]) & (pts_w <= fill_aabb_max[None, :]), axis=-1)
            agg_rejects["outside_core_aabb"] += int(np.sum(~in_aabb))
            k_ys, k_xs, k_pts = cys[in_aabb], cxs[in_aabb], pts_w[in_aabb]

            nbs = [
                cal_cache[j]
                for j in range(max(0, idx_v - 3), min(len(mvs_views), idx_v + 4))
                if j != idx_v and cal_cache[j] is not None
            ]
            if nbs and len(k_pts) > 0:
                mv_hits = np.zeros(len(k_pts), dtype=np.int32)
                for nb in nbs:
                    w2c_nb = nb["w2c"]
                    K_nb = nb["K"]
                    d_nb = nb["d_cal"]
                    s_nb = nb["sky_m"]
                    nh, nw = d_nb.shape
                    p_nb = (k_pts @ w2c_nb[:3, :3].T) + w2c_nb[:3, 3][None, :]
                    z_nb = p_nb[:, 2]
                    in_f = z_nb > 0.10
                    if not np.any(in_f):
                        continue
                    u_nb = np.rint(K_nb[0, 0] * p_nb[:, 0] / np.maximum(z_nb, 1e-6) + K_nb[0, 2]).astype(np.int32)
                    v_nb = np.rint(K_nb[1, 1] * p_nb[:, 1] / np.maximum(z_nb, 1e-6) + K_nb[1, 2]).astype(np.int32)
                    in_i = in_f & (u_nb >= 0) & (u_nb < nw) & (v_nb >= 0) & (v_nb < nh)
                    if not np.any(in_i):
                        continue
                    ii = np.nonzero(in_i)[0]
                    d_s = d_nb[v_nb[ii], u_nb[ii]]
                    is_sky_nb = s_nb[v_nb[ii], u_nb[ii]]
                    rel_e = np.abs(z_nb[ii] - d_s) / np.maximum(z_nb[ii], 1e-4)
                    ok_nb = (~is_sky_nb) & np.isfinite(d_s) & (d_s > 0.10) & (rel_e <= 0.10)
                    mv_hits[ii[ok_nb]] += 1
                mv_ok = mv_hits >= 1
                agg_rejects["multiview_inconsistent"] += int(np.sum(~mv_ok))
                k_ys, k_xs = k_ys[mv_ok], k_xs[mv_ok]

            if k_ys.size > 0:
                fill_mask[k_ys, k_xs] = True

        fill_cnt = int(np.sum(fill_mask))
        fill_ratio = round(fill_cnt / total_px, 4)
        mono_fill_ratios.append(fill_ratio)
        fit_rels.append(float(fit["rel_residual"]))
        fit_corrs.append(float(fit["corr"]))
        accepted_count += 1
        per_view_audit.append({
            "frame_id": nm,
            "accepted": True,
            "rejected_reason": None,
            **fit,
            "sky_ratio": round(float(np.mean(sky_m)), 4),
            "mono_filled_ratio": fill_ratio,
        })

        if fill_cnt >= 128:
            d_only_mono = np.where(fill_mask, d_cal, 0.0).astype(np.float32)
            rgb_im = mv["rgb_im"]
            depth_t = o3d.t.geometry.Image(o3c.Tensor(np.ascontiguousarray(d_only_mono[:, :, None]), dtype=o3c.float32, device=tsdf_dev))
            color_t = o3d.t.geometry.Image(o3c.Tensor(np.ascontiguousarray(rgb_im), dtype=o3c.float32, device=tsdf_dev))
            K_t = o3c.Tensor(np.ascontiguousarray(K, dtype=np.float64), dtype=o3c.float64, device=tsdf_dev)
            w2c_t = o3c.Tensor(np.ascontiguousarray(w2c, dtype=np.float64), dtype=o3c.float64, device=tsdf_dev)
            fb = vbg_mono.compute_unique_block_coordinates(depth_t, K_t, w2c_t, 1.0, float(dmax_v), trunc_mult)
            if len(fb) > 0:
                vbg_mono.integrate(fb, depth_t, color_t, K_t, K_t, w2c_t, 1.0, float(dmax_v), trunc_mult)
                mono_integrated_views += 1

    cal_cache.clear()
    mono_mesh = (
        vbg_mono.extract_triangle_mesh(weight_threshold=2.0).to_legacy()
        if mono_integrated_views > 0
        else o3d.geometry.TriangleMesh()
    )
    del vbg_mono
    gc.collect()
    if len(mono_mesh.triangles) > 0:
        mono_mesh.remove_degenerate_triangles()
        mono_mesh.remove_duplicated_triangles()
        mono_mesh.remove_duplicated_vertices()
        mono_mesh.remove_non_manifold_edges()
        # Drop triangles overlapping existing pure-MVS or plane patches (zero z-fighting)
        if pp_has_tris and len(mono_mesh.triangles) > 0:
            mv_v = np.asarray(mono_mesh.vertices, dtype=np.float32)
            mv_f = np.asarray(mono_mesh.triangles, dtype=np.int32)
            centroids = np.ascontiguousarray((mv_v[mv_f[:, 0]] + mv_v[mv_f[:, 1]] + mv_v[mv_f[:, 2]]) / 3.0, dtype=np.float32)
            d_pp = scene_rc_pp.compute_distance(o3c.Tensor(centroids, dtype=o3c.float32)).numpy()
            overlap_mask = d_pp < (voxel_length * 1.2)
            if np.any(overlap_mask) and not np.all(overlap_mask):
                mono_mesh.remove_triangles_by_mask(overlap_mask)
                mono_mesh.remove_unreferenced_vertices()
            elif np.all(overlap_mask):
                mono_mesh = o3d.geometry.TriangleMesh()
        # Drop tiny isolated floating mono clusters
        if len(mono_mesh.triangles) > 0:
            tc, cn, _ = mono_mesh.cluster_connected_triangles()
            tc_np, cn_np = np.asarray(tc), np.asarray(cn)
            if len(cn_np) > 0:
                rm = cn_np[tc_np] < 100
                if np.any(rm) and not np.all(rm):
                    mono_mesh.remove_triangles_by_mask(rm)
                    mono_mesh.remove_unreferenced_vertices()
                elif np.all(rm):
                    mono_mesh = o3d.geometry.TriangleMesh()
        if len(mono_mesh.triangles) > max_mono_triangles:
            mono_mesh = mono_mesh.simplify_quadric_decimation(max_mono_triangles)
        if len(mono_mesh.triangles) > 0:
            mono_mesh.compute_vertex_normals()

    audit = {
        "enabled": True,
        "model": "prs-eth/marigold-depth-v1-1",
        "license": "Apache-2.0 (code) + CreativeML Open RAIL++-M (weights)",
        "sky_model": "openmmlab/upernet-convnext-small",
        "sky_license": "MIT",
        "max_rel_residual": float(max_rel_residual),
        "min_corr": float(min_corr),
        "views_evaluated": len(mvs_views),
        "views_accepted": accepted_count,
        "views_rejected": len(mvs_views) - accepted_count,
        "view_reject_reasons": view_reject_reasons,
        "mean_sky_ratio": round(float(np.mean(sky_ratios)) if sky_ratios else 0.0, 4),
        "mean_mono_filled_ratio": round(float(np.mean(mono_fill_ratios)) if mono_fill_ratios else 0.0, 4),
        "median_fit_rel_residual": round(float(np.median(fit_rels)), 4) if fit_rels else None,
        "median_fit_corr": round(float(np.median(fit_corrs)), 4) if fit_corrs else None,
        "pixel_reject_totals": agg_rejects,
        "patch_triangles": int(len(mono_mesh.triangles)),
        "elapsed_sec": round(time.perf_counter() - t0, 2),
        "per_view": per_view_audit,
    }
    return mono_mesh, audit


MAX_SCENE_TRIANGLES = 250_000


def _reduce_mesh(mesh: Any, budget: int) -> Any:
    if len(mesh.triangles) <= budget:
        return mesh
    reduced = mesh.simplify_quadric_decimation(budget)
    # Open3D targets an approximate count. Never publish an oversized or empty node.
    if not 0 < len(reduced.triangles) <= budget:
        raise ValueError(f"Cannot meet triangle budget {budget} without losing a mesh tag")
    reduced.compute_vertex_normals()
    return reduced


def budget_scene(mvs: Any, patches: dict, mono: Any) -> tuple[Any, dict, Any]:
    """Preserve planar spans first and reserve at least half for measured geometry."""
    base = len(mvs.triangles)
    extra = len(mono.triangles) if mono is not None else 0
    planes = sum(len(f) for _, f, _ in patches.values())
    if base + planes + extra <= MAX_SCENE_TRIANGLES:
        return mvs, patches, mono

    remaining = MAX_SCENE_TRIANGLES
    plane_limit = max(remaining // 2, remaining - base - extra)
    result = patches.copy()
    for tag, (v, f, n) in patches.items():
        if not len(f):
            continue
        limit = max(1, len(f) * plane_limit // planes)
        if len(f) > limit:
            import open3d as o3d
            patch = o3d.geometry.TriangleMesh(
                o3d.utility.Vector3dVector(v), o3d.utility.Vector3iVector(f))
            patch = _reduce_mesh(patch, limit)
            result[tag] = (np.asarray(patch.vertices), np.asarray(patch.triangles),
                           np.asarray(patch.vertex_normals))
        remaining -= len(result[tag][1])
    if extra:
        mono = _reduce_mesh(mono, max(1, remaining * extra // (base + extra)))
        remaining -= len(mono.triangles)
    return _reduce_mesh(mvs, remaining), result, mono


def export_tagged_glb_scene(
    mvs_mesh: Any,
    plane_patches: dict[str, tuple[np.ndarray, np.ndarray, np.ndarray]],
    mono_mesh: Any | None,
    glb_path: Path,
) -> dict[str, int]:
    """Export multi-node Blender-distinguishable scene_raw.glb with explicit node names and glTF extras tags."""
    import trimesh

    scene = trimesh.Scene()
    counts: dict[str, int] = {
        "mvs_base": 0,
        "plane_floor": 0,
        "plane_wall": 0,
        "plane_ceiling": 0,
        "mono_depth_fill": 0,
    }

    if mvs_mesh is not None and len(mvs_mesh.triangles) > 0:
        mv = np.asarray(mvs_mesh.vertices, dtype=np.float32)
        mf = np.asarray(mvs_mesh.triangles, dtype=np.int32)
        vc = np.asarray(mvs_mesh.vertex_colors, dtype=np.float32) if mvs_mesh.has_vertex_colors() else None
        tm_base = trimesh.Trimesh(
            vertices=mv,
            faces=mf,
            vertex_colors=(np.clip(vc, 0.0, 1.0) * 255).astype(np.uint8) if vc is not None and len(vc) == len(mv) else None,
            metadata={"vf_tag": "mvs_base", "source": "colmap_mvs_tsdf"},
        )
        scene.add_geometry(tm_base, node_name="mvs_tsdf_base", geom_name="mvs_tsdf_base")
        counts["mvs_base"] = int(len(mf))

    for cat in ("floor", "wall", "ceiling"):
        pv, pf, _ = plane_patches.get(cat, (np.zeros((0, 3)), np.zeros((0, 3)), np.zeros((0, 3))))
        if len(pf) > 0:
            rgba = TAG_GLB_RGBA[f"plane_{cat}"]
            vc = np.tile(np.array(rgba, dtype=np.uint8), (len(pv), 1))
            tm_p = trimesh.Trimesh(
                vertices=pv.astype(np.float32),
                faces=pf.astype(np.int32),
                vertex_colors=vc,
                metadata={"vf_tag": "plane_fill", "plane_category": cat, "source": "ransac_fused_ply"},
            )
            node = f"plane_patch_{cat}"
            scene.add_geometry(tm_p, node_name=node, geom_name=node)
            counts[f"plane_{cat}"] = int(len(pf))

    if mono_mesh is not None and len(mono_mesh.triangles) > 0:
        uv = np.asarray(mono_mesh.vertices, dtype=np.float32)
        uf = np.asarray(mono_mesh.triangles, dtype=np.int32)
        rgba = TAG_GLB_RGBA["mono_fill"]
        vc = np.tile(np.array(rgba, dtype=np.uint8), (len(uv), 1))
        tm_m = trimesh.Trimesh(
            vertices=uv,
            faces=uf,
            vertex_colors=vc,
            metadata={"vf_tag": "mono_depth_fill", "source": "marigold-depth-v1-1"},
        )
        scene.add_geometry(tm_m, node_name="mono_depth_patch", geom_name="mono_depth_patch")
        counts["mono_depth_fill"] = int(len(uf))

    counts["total"] = int(sum(counts.values()))
    scene.export(str(glb_path))
    return counts


def render_staged_comparison_and_alignment(
    mvs_mesh: Any,
    plane_patches: dict[str, tuple[np.ndarray, np.ndarray, np.ndarray]],
    mono_mesh: Any | None,
    glb_path: Path,
    alignment_views: list[dict[str, Any]],
    gs_means_core: np.ndarray,
    out_dir: Path,
    *,
    include_mono_panel: bool,
    compute_bbox_fn: Callable[[np.ndarray, np.ndarray], dict[str, Any]],
    sha256_fn: Callable[[Path], str],
) -> tuple[dict[str, Any], list[dict[str, Any]]]:
    """Render 3-panel (GT | Pure MVS | +Plane) or 4-panel (GT | Pure MVS | +Plane | +Plane+Mono) color-coded clay comparisons."""
    import cv2
    import open3d as o3d
    import open3d.core as o3c

    mesh_pp, tags_pp = build_combined_legacy_mesh(mvs_mesh, plane_patches, None)
    if include_mono_panel:
        mesh_final, tags_final = build_combined_legacy_mesh(mvs_mesh, plane_patches, mono_mesh)
    else:
        mesh_final, tags_final = mesh_pp, tags_pp

    def _prep_rc(m: Any, tags: np.ndarray) -> dict[str, Any]:
        rc = o3d.t.geometry.RaycastingScene()
        v = np.asarray(m.vertices, dtype=np.float32) if len(m.vertices) > 0 else np.zeros((0, 3), dtype=np.float32)
        f = np.asarray(m.triangles, dtype=np.int32) if len(m.triangles) > 0 else np.zeros((0, 3), dtype=np.int32)
        if len(f) > 0:
            if not m.has_vertex_normals():
                m.compute_vertex_normals()
            vn = np.asarray(m.vertex_normals, dtype=np.float32)
            rc.add_triangles(o3d.t.geometry.TriangleMesh.from_legacy(m))
        else:
            vn = np.zeros((0, 3), dtype=np.float32)
        return {"rc": rc, "v": v, "f": f, "vn": vn, "tags": tags}

    mvs_tags = np.zeros(len(mvs_mesh.triangles), dtype=np.uint8)
    s_mvs = _prep_rc(mvs_mesh, mvs_tags)
    s_pp = _prep_rc(mesh_pp, tags_pp)
    s_fin = _prep_rc(mesh_final, tags_final) if include_mono_panel else s_pp

    tint_lut = np.array([
        TAG_TINTS["mvs_base"],
        TAG_TINTS["plane_wall"],
        TAG_TINTS["plane_floor"],
        TAG_TINTS["plane_ceiling"],
        TAG_TINTS["mono_fill"],
    ], dtype=np.float32)

    key_l = np.array([-0.32, -0.46, -0.83], dtype=np.float32)
    key_l /= np.linalg.norm(key_l)
    fill_l = np.array([0.48, -0.22, -0.85], dtype=np.float32)
    fill_l /= np.linalg.norm(fill_l)

    def _raycast_stage(st: dict[str, Any], rays_t: Any, c2w_m: np.ndarray, ray_n: np.ndarray, rw_i: int, rh_i: int, d_gs_r: np.ndarray, a_gs_r: np.ndarray) -> tuple[np.ndarray, float, float, float]:
        clay = np.full((rh_i, rw_i, 3), np.array([24, 28, 36], dtype=np.uint8), dtype=np.uint8)
        f_arr = st["f"]
        if len(f_arr) == 0:
            return clay, 0.0, 1.0, 1.0
        ans = st["rc"].cast_rays(rays_t)
        t_hit = ans["t_hit"].numpy()
        prim_ids = ans["primitive_ids"].numpy()
        prim_uvs = ans["primitive_uvs"].numpy()
        hit_mask = np.isfinite(t_hit) & (prim_ids < len(f_arr))
        hit_cov = float(hit_mask.mean())
        z_mesh = t_hit / ray_n
        if np.any(hit_mask):
            pids = prim_ids[hit_mask]
            uvs = prim_uvs[hit_mask]
            u, v = uvs[:, 0:1], uvs[:, 1:2]
            w0 = 1.0 - u - v
            f_hit = f_arr[pids]
            vn_arr = st["vn"]
            n_w = w0 * vn_arr[f_hit[:, 0]] + u * vn_arr[f_hit[:, 1]] + v * vn_arr[f_hit[:, 2]]
            n_w /= np.maximum(np.linalg.norm(n_w, axis=-1, keepdims=True), 1e-6)
            n_c = n_w @ c2w_m[:3, :3]
            n_c[n_c[:, 2] > 0.0] *= -1.0
            nd_key = np.clip(np.sum(n_c * key_l[None, :], axis=-1), 0.0, 1.0)
            nd_fill = np.clip(np.sum(n_c * fill_l[None, :], axis=-1), 0.0, 1.0)
            hemi = 0.5 + 0.5 * np.clip(-n_c[:, 1], -1.0, 1.0)
            lum = np.clip(0.16 + 0.14 * hemi + 0.56 * nd_key + 0.22 * nd_fill, 0.0, 1.0)
            tints = tint_lut[st["tags"][pids]]
            rgb_hit = lum[:, None] * tints
            clay[hit_mask] = np.clip(rgb_hit * 255.0, 0, 255).astype(np.uint8)
        valid_d = hit_mask & (a_gs_r > 0.85) & (d_gs_r > 0.05) & np.isfinite(d_gs_r) & np.isfinite(z_mesh)
        if np.any(valid_d):
            abs_err = np.abs(z_mesh[valid_d] - d_gs_r[valid_d])
            d_rel = float(np.median(abs_err / d_gs_r[valid_d]))
            d_abs = float(np.median(abs_err))
        else:
            d_rel, d_abs = 1.0, 1.0
        return clay, hit_cov, d_rel, d_abs

    shaded_dir = out_dir / "mesh_shaded_comparisons"
    shaded_dir.mkdir(parents=True, exist_ok=True)
    out_files: list[dict[str, Any]] = [{
        "path": "scene_raw.glb",
        "role": "mesh_draft",
        "mime": "model/gltf-binary",
        "size": glb_path.stat().st_size,
        "sha256": sha256_fn(glb_path),
    }]

    panel_w_cap = 480.0 if include_mono_panel else 640.0
    mvs_covs, pp_covs, fin_covs = [], [], []
    mvs_rels, pp_rels, fin_rels = [], [], []
    mvs_abss, pp_abss, fin_abss = [], [], []
    shaded_views_audit: list[dict[str, Any]] = []

    for vinfo in alignment_views:
        img_name = vinfo["frame_id"]
        gt_pil = Image.open(vinfo["image_path"]).convert("RGB")
        depth_gs = vinfo["depth_gs"]
        alpha_gs = vinfo["alpha_gs"]
        c2w = vinfo["c2w"]
        K = vinfo["K"]
        h, w = depth_gs.shape
        scale = min(1.0, panel_w_cap / max(w, h))
        rw, rh = max(64, int(round(w * scale))), max(64, int(round(h * scale)))
        Ks = K.copy()
        Ks[0, :] *= rw / float(w)
        Ks[1, :] *= rh / float(h)
        w2c = np.linalg.inv(c2w).astype(np.float32)
        rays = o3d.t.geometry.RaycastingScene.create_rays_pinhole(
            intrinsic_matrix=o3c.Tensor(Ks, dtype=o3c.float64),
            extrinsic_matrix=o3c.Tensor(w2c, dtype=o3c.float64),
            width_px=rw,
            height_px=rh,
        )
        yy, xx = np.mgrid[0:rh, 0:rw]
        ray_x = (xx.astype(np.float32) - Ks[0, 2]) / Ks[0, 0]
        ray_y = (yy.astype(np.float32) - Ks[1, 2]) / Ks[1, 1]
        ray_norm = np.sqrt(ray_x * ray_x + ray_y * ray_y + 1.0)
        d_gs_s = cv2.resize(depth_gs, (rw, rh), interpolation=cv2.INTER_LINEAR)
        a_gs_s = cv2.resize(alpha_gs, (rw, rh), interpolation=cv2.INTER_LINEAR)

        clay_mvs, c_mvs, r_mvs, a_mvs = _raycast_stage(s_mvs, rays, c2w, ray_norm, rw, rh, d_gs_s, a_gs_s)
        clay_pp, c_pp, r_pp, a_pp = _raycast_stage(s_pp, rays, c2w, ray_norm, rw, rh, d_gs_s, a_gs_s)
        if include_mono_panel:
            clay_fin, c_fin, r_fin, a_fin = _raycast_stage(s_fin, rays, c2w, ray_norm, rw, rh, d_gs_s, a_gs_s)
        else:
            clay_fin, c_fin, r_fin, a_fin = clay_pp, c_pp, r_pp, a_pp

        mvs_covs.append(c_mvs); mvs_rels.append(r_mvs); mvs_abss.append(a_mvs)
        pp_covs.append(c_pp); pp_rels.append(r_pp); pp_abss.append(a_pp)
        fin_covs.append(c_fin); fin_rels.append(r_fin); fin_abss.append(a_fin)

        gt_s = np.asarray(gt_pil.resize((rw, rh), Image.Resampling.LANCZOS), dtype=np.uint8)
        bar_h = 26
        if include_mono_panel:
            body = np.concatenate([gt_s, clay_mvs, clay_pp, clay_fin], axis=1)
            header = Image.new("RGB", (body.shape[1], bar_h), (18, 22, 30))
            draw = ImageDraw.Draw(header)
            draw.text((8, 6), f"GT ({Path(img_name).stem})", fill=(235, 240, 248))
            draw.text((rw + 8, 6), f"Pure MVS ({c_mvs*100:.1f}%)", fill=(210, 222, 238))
            draw.text((2 * rw + 8, 6), f"+Plane ({c_pp*100:.1f}%) W:cyan F:sand", fill=(120, 225, 248))
            draw.text((3 * rw + 8, 6), f"+Plane+Mono ({c_fin*100:.1f}%, d {r_fin*100:.1f}%) M:coral", fill=(250, 175, 160))
        else:
            body = np.concatenate([gt_s, clay_mvs, clay_pp], axis=1)
            header = Image.new("RGB", (body.shape[1], bar_h), (18, 22, 30))
            draw = ImageDraw.Draw(header)
            draw.text((8, 6), f"GT ({Path(img_name).stem})", fill=(235, 240, 248))
            draw.text((rw + 8, 6), f"Pure MVS Clay ({c_mvs*100:.1f}%)", fill=(210, 222, 238))
            draw.text((2 * rw + 8, 6), f"MVS+Plane Fill ({c_pp*100:.1f}%, d {r_pp*100:.1f}%) W:cyan F:sand", fill=(120, 225, 248))
        side = np.concatenate([np.asarray(header, dtype=np.uint8), body], axis=0)

        rel_cmp = f"mesh_shaded_comparisons/mesh_cmp_{Path(img_name).stem}.png"
        dst_cmp = out_dir / rel_cmp
        Image.fromarray(side).save(dst_cmp, optimize=True)
        out_files.append({
            "path": rel_cmp,
            "role": "mesh_shaded_comparison",
            "mime": "image/png",
            "size": dst_cmp.stat().st_size,
            "sha256": sha256_fn(dst_cmp),
        })
        shaded_views_audit.append({
            "frame_id": img_name,
            "comparison_path": rel_cmp,
            "mvs_only_hit_coverage_ratio": round(c_mvs, 4),
            "plus_plane_hit_coverage_ratio": round(c_pp, 4),
            "hit_coverage_ratio": round(c_fin, 4),
            "mvs_only_median_depth_rel_diff": round(r_mvs, 4),
            "plus_plane_median_depth_rel_diff": round(r_pp, 4),
            "median_depth_rel_diff": round(r_fin, 4),
            "median_depth_abs_diff": round(a_fin, 4),
        })

    eval_summary: dict[str, Any] = {
        "triangles": int(len(s_fin["f"])),
        "vertices": int(len(s_fin["v"])),
        "glb_bytes": int(glb_path.stat().st_size),
        "coverage_ratio": round(float(np.mean(fin_covs)) if fin_covs else 0.0, 4),
        "median_depth_rel_diff": round(float(np.median(fin_rels)) if fin_rels else 1.0, 4),
        "median_depth_abs_diff": round(float(np.median(fin_abss)) if fin_abss else 1.0, 4),
        "coverage_stages": {
            "pure_mvs": round(float(np.mean(mvs_covs)) if mvs_covs else 0.0, 4),
            "plus_plane": round(float(np.mean(pp_covs)) if pp_covs else 0.0, 4),
            "plus_plane_mono": round(float(np.mean(fin_covs)) if fin_covs else 0.0, 4),
        },
        "bbox_alignment": compute_bbox_fn(s_fin["v"], gs_means_core),
        "mvs_only_baseline": {
            "triangles": int(len(s_mvs["f"])),
            "vertices": int(len(s_mvs["v"])),
            "coverage_ratio": round(float(np.mean(mvs_covs)) if mvs_covs else 0.0, 4),
            "median_depth_rel_diff": round(float(np.median(mvs_rels)) if mvs_rels else 1.0, 4),
            "median_depth_abs_diff": round(float(np.median(mvs_abss)) if mvs_abss else 1.0, 4),
            "bbox_alignment": compute_bbox_fn(s_mvs["v"], gs_means_core),
        },
        "plus_plane_baseline": {
            "triangles": int(len(s_pp["f"])),
            "vertices": int(len(s_pp["v"])),
            "coverage_ratio": round(float(np.mean(pp_covs)) if pp_covs else 0.0, 4),
            "median_depth_rel_diff": round(float(np.median(pp_rels)) if pp_rels else 1.0, 4),
            "median_depth_abs_diff": round(float(np.median(pp_abss)) if pp_abss else 1.0, 4),
            "bbox_alignment": compute_bbox_fn(s_pp["v"], gs_means_core),
        },
        "shaded_views": shaded_views_audit,
    }
    return eval_summary, out_files
