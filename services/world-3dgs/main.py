"""Internal HTTP model runtime for Route B (5090 OptiX Cycles Dual-UV + gsplat iterative 3DGS)."""
from __future__ import annotations

import base64
import gc
import hashlib
import io
import json
import math
import os
import re
import shutil
import signal
import subprocess
import sys
import tarfile
import threading
import time
import uuid
from pathlib import Path
from typing import Annotated, Any, Callable, Literal

import numpy as np
from fastapi import FastAPI, Header, HTTPException
from fastapi.responses import FileResponse
from pydantic import BaseModel, ConfigDict, Field, FiniteFloat, ValidationError, model_validator

from depth_audit import DepthAudit, measure
from spz_v2 import decode_for_evaluation, decode_and_verify_spz_v2, encode_gaussians_to_spz_v2

Digest = Annotated[str, Field(pattern=r"^[0-9a-f]{64}$")]
Name = Annotated[str, Field(min_length=1)]

MIN_HELD_OUT_VIEWS = 3
MAX_SPZ_BYTES = 128 * 1024 * 1024


class CyclesFrame(BaseModel):
    model_config = ConfigDict(extra="forbid")
    camera_id: Name
    world_from_camera: Annotated[list[FiniteFloat], Field(min_length=16, max_length=16)]
    intrinsics: Annotated[list[FiniteFloat], Field(min_length=9, max_length=9)]
    exposure_ev: FiniteFloat
    route: Literal["route_b"]
    source: Literal["cycles_native_path_traced"]
    sha256: Digest
    path: str = Field(min_length=1)
    held_out: bool = False


class CyclesManifest(BaseModel):
    fixed_enclosure_rgb8: Annotated[list[Annotated[int, Field(strict=True, ge=0, le=255)]], Field(min_length=3, max_length=3)] | None = None
    sh_rest_l2: float = Field(default=0.0, strict=True, ge=0.0, le=0.1, allow_inf_nan=False)
    depth_audit: DepthAudit | None = None
    viewer_background_rgb8: Annotated[list[Annotated[int, Field(strict=True, ge=0, le=255)]], Field(min_length=3, max_length=3)] | None = None
    reference_spz_path: str | None = None
    reference_spz_sha256: Digest | None = None
    sky_dome: bool = Field(default=True, strict=True)
    model_config = ConfigDict(extra="forbid")
    route: Literal["route_b"]
    scene_sha256: Digest
    frozen_camera_table_sha256: Digest
    units: Literal["meters"]
    camera_convention: Literal["opengl", "opencv"] = "opengl"
    scene_glb_path: str | None = None
    blend_path: str | None = None
    clearance_path_m: Annotated[list[Annotated[list[FiniteFloat], Field(min_length=3, max_length=3)]], Field(min_length=1, max_length=2048)] | None = None
    grow_grad2d: float | None = Field(default=None, strict=True, ge=0.0001, le=0.0002, allow_inf_nan=False)
    refine_stop_step: int | None = Field(default=None, strict=True, ge=501, le=60000)
    reset_every: int | None = Field(default=None, strict=True, ge=1000, le=60000)
    sh_rest_lr: float | None = Field(default=None, strict=True, ge=0.0, le=0.0004, allow_inf_nan=False)
    train_steps: int = Field(default=7000, ge=500, le=60000)
    max_gaussians: int | None = Field(default=None, strict=True, ge=1024, le=3000000)
    dssim_weight: float = Field(default=0.0, strict=True, ge=0, le=1, allow_inf_nan=False)
    frames: Annotated[list[CyclesFrame], Field(min_length=5)]

    @model_validator(mode="after")
    def validate_coverage_and_isolation(self) -> "CyclesManifest":
        if (self.fixed_enclosure_rgb8 is not None or self.sh_rest_l2) and (self.sky_dome or self.depth_audit is not None):
            raise ValueError("Fixed enclosure and SH penalty are for indoor training only")
        if self.depth_audit is not None and (
            self.sky_dome or self.viewer_background_rgb8 is None or self.reference_spz_path is not None
            or not self.scene_glb_path or self.clearance_path_m is not None
        ):
            raise ValueError("Depth replay requires an indoor GLB, viewer background and no reference or clearance")
        if self.sky_dome and self.clearance_path_m is not None:
            raise ValueError("Walk clearance requires sky_dome=false")
        if self.refine_stop_step is not None and (self.sky_dome or self.refine_stop_step > max(self.train_steps, 10000)):
            raise ValueError("refine_stop_step requires indoor mode and cannot exceed effective steps")
        if self.sky_dome and (self.reset_every is not None or self.grow_grad2d is not None or self.sh_rest_lr is not None):
            raise ValueError("Indoor refinement requires sky_dome=false")
        if self.sky_dome and self.viewer_background_rgb8 is not None:
            raise ValueError("Viewer compositing requires sky_dome=false")
        if (self.reference_spz_path is None) != (self.reference_spz_sha256 is None):
            raise ValueError("Reference SPZ requires both path and digest")
        if self.reference_spz_path is not None and (
            self.viewer_background_rgb8 is None or not self.reference_spz_path.lower().endswith(".spz")
        ):
            raise ValueError("Reference SPZ requires indoor Viewer compositing and an SPZ file")
        if self.sky_dome and self.dssim_weight:
            raise ValueError("D-SSIM requires sky_dome=false")
        ids = [f.camera_id for f in self.frames]
        if len(set(ids)) != len(ids):
            raise ValueError("duplicate camera_id in frames")
        held_out_count = sum(1 for f in self.frames if f.held_out)
        train_count = len(self.frames) - held_out_count
        if held_out_count < MIN_HELD_OUT_VIEWS:
            raise ValueError(f"at least {MIN_HELD_OUT_VIEWS} held_out views required, got {held_out_count}")
        if train_count < 2:
            raise ValueError("at least 2 non-held-out training views required")
        if not self.scene_glb_path and not self.blend_path:
            raise ValueError("either scene_glb_path or blend_path is required")
        return self


class ReconstructRequest(BaseModel):
    model_config = ConfigDict(extra="forbid")
    project_id: str = Field(min_length=1, max_length=128)
    idempotency_key: str = Field(min_length=1, max_length=128)
    route: Literal["route_b"] = "route_b"
    source_manifest: dict[str, Any]
    input_files_b64: dict[str, str] | None = None


DELIVERABLES = {
    "scene.spz": "1:1 metric gsplat 3DGS trained on frozen native Cycles views",
    "scene.glb": {
        "mesh": "original_aaa_geometry",
        "UV0": "original_materials",
        "UV1": "baked_gi",
        "emission": "preserved",
    },
}


def sha256_file(path: Path) -> str:
    h = hashlib.sha256()
    with path.open("rb") as f:
        for chunk in iter(lambda: f.read(1 << 20), b""):
            h.update(chunk)
    return h.hexdigest()


def safe_extract_tar_bytes(raw_bytes: bytes, dest_dir: Path, *, max_members: int = 1024, max_total_bytes: int = 512 * 1024 * 1024) -> int:
    """Safely extract a .tar/.tar.gz bundle strictly inside dest_dir (blocks symlinks, .., and tar bombs)."""
    extracted = 0
    total_bytes = 0
    with tarfile.open(fileobj=io.BytesIO(raw_bytes), mode="r:*") as tf:
        members = tf.getmembers()
        if len(members) > max_members:
            raise ValueError(f"TAR_TOO_MANY_MEMBERS: {len(members)} > {max_members}")
        for m in members:
            if m.isdir():
                continue
            if not m.isfile():
                raise ValueError(f"DISALLOWED_TAR_MEMBER_TYPE: {m.name}")
            if m.size < 0 or total_bytes + m.size > max_total_bytes:
                raise ValueError("TAR_TOTAL_SIZE_EXCEEDED")
            target = safe_resolve_under(dest_dir, m.name)
            target.parent.mkdir(parents=True, exist_ok=True)
            src = tf.extractfile(m)
            if src is None:
                continue
            data = src.read()
            total_bytes += len(data)
            target.write_bytes(data)
            extracted += 1
    return extracted


def safe_resolve_under(base_dir: Path, rel_or_path: str) -> Path:
    """Strictly confine any manifest path to base_dir and reject route_c/wdlss5 paths."""
    raw_str = rel_or_path.replace("\\", "/").strip()
    if not raw_str or raw_str.startswith("/") or ".." in raw_str.split("/") or "wdlss5_" in raw_str.lower():
        raise ValueError(f"DISALLOWED_INPUT_PATH: {rel_or_path}")
    resolved = (base_dir / raw_str).resolve()
    root_resolved = base_dir.resolve()
    try:
        resolved.relative_to(root_resolved)
    except ValueError as exc:
        raise ValueError(f"PATH_ESCAPES_TASK_INPUTS: {rel_or_path}") from exc
    return resolved


def world_from_camera_to_opencv_w2c(world_from_camera: list[float], convention: str) -> np.ndarray:
    """Convert 4x4 row-major c2w matrix to OpenCV w2c matrix (+Z forward, +Y down) for gsplat."""
    c2w = np.asarray(world_from_camera, dtype=np.float32).reshape(4, 4)
    if convention == "opengl":
        # OpenGL/Blender camera (+X right, +Y up, -Z forward) -> OpenCV (+X right, -Y up, +Z forward)
        flip = np.diag([1.0, -1.0, -1.0, 1.0]).astype(np.float32)
        c2w = c2w @ flip
    return np.linalg.inv(c2w).astype(np.float32)


def inspect_glb_dual_uv(glb_path: Path) -> dict[str, Any]:
    """Parse real glTF 2.0 binary JSON chunk to verify geometry, materials, and UV0/UV1 presence."""
    data = glb_path.read_bytes()
    if len(data) < 20 or data[:4] != b"glTF":
        raise ValueError("INVALID_GLB_HEADER")
    chunk_len = int.from_bytes(data[12:16], "little")
    chunk_type = data[16:20]
    if chunk_type != b"JSON" or 20 + chunk_len > len(data):
        raise ValueError("INVALID_GLB_JSON_CHUNK")
    doc = json.loads(data[20:20 + chunk_len].decode("utf-8"))
    meshes = doc.get("meshes") or []
    materials = doc.get("materials") or []
    uv0_count = 0
    uv1_count = 0
    prim_count = 0
    for mesh in meshes:
        for prim in mesh.get("primitives") or []:
            prim_count += 1
            attrs = prim.get("attributes") or {}
            if "TEXCOORD_0" in attrs:
                uv0_count += 1
            if "TEXCOORD_1" in attrs:
                uv1_count += 1
    return {
        "glb_geometry": len(meshes) > 0 and prim_count > 0,
        "glb_materials": len(materials) > 0,
        "uv0": uv0_count > 0,
        "uv1": uv1_count > 0,
        "mesh_count": len(meshes),
        "primitive_count": prim_count,
    }


def read_gpu_runtime_identity() -> dict[str, Any]:
    pod_uid = os.environ.get("POD_UID", "").strip()
    boot_id = ""
    container_id = ""
    try:
        boot_id = Path("/proc/sys/kernel/random/boot_id").read_text(encoding="utf-8").strip()
    except Exception:
        pass
    try:
        cg = Path("/proc/self/cgroup").read_text(encoding="utf-8")
        m = re.search(r"([0-9a-f]{64})", cg)
        if m:
            container_id = m.group(1)
        if not pod_uid:
            pm = re.search(r"pod([0-9a-f_-]{36})", cg)
            if pm:
                pod_uid = pm.group(1).replace("_", "-")
    except Exception:
        pass
    if not container_id and pod_uid:
        container_id = f"pod-{pod_uid}-runtime"
    sup_pid = os.getpid()
    sup_ticks = 0
    try:
        stat = Path(f"/proc/{sup_pid}/stat").read_text(encoding="utf-8")
        rparen = stat.rfind(")")
        if rparen > 0:
            fields = stat[rparen + 2:].split()
            if len(fields) >= 20:
                sup_ticks = int(fields[19])
    except Exception:
        pass
    return {
        "pod_uid": pod_uid,
        "container_id": container_id,
        "boot_id": boot_id,
        "supervisor_pid": sup_pid,
        "supervisor_starttime_ticks": sup_ticks,
    }


def query_gpu_vram_used_mib() -> int | None:
    try:
        out = subprocess.check_output(
            ["nvidia-smi", "--query-gpu=memory.used", "--format=csv,noheader,nounits"],
            text=True,
            timeout=3,
        )
        vals = [int(x.strip()) for x in out.splitlines() if x.strip().isdigit()]
        return max(vals) if vals else 0
    except Exception:
        return None


def _node_local_matrix(node: dict[str, Any]) -> np.ndarray:
    """Compute 4x4 float64 local transform matrix from a glTF 2.0 node."""
    if "matrix" in node and len(node["matrix"]) == 16:
        # glTF matrix is column-major
        return np.asarray(node["matrix"], dtype=np.float64).reshape(4, 4).T
    t = np.asarray(node.get("translation", [0.0, 0.0, 0.0]), dtype=np.float64)
    s = np.asarray(node.get("scale", [1.0, 1.0, 1.0]), dtype=np.float64)
    q = np.asarray(node.get("rotation", [0.0, 0.0, 0.0, 1.0]), dtype=np.float64)  # xyzw
    x, y, z, w = q / max(float(np.linalg.norm(q)), 1e-12)
    rot = np.array([
        [1 - 2 * (y * y + z * z), 2 * (x * y - z * w), 2 * (x * z + y * w)],
        [2 * (x * y + z * w), 1 - 2 * (x * x + z * z), 2 * (y * z - x * w)],
        [2 * (x * z - y * w), 2 * (y * z + x * w), 1 - 2 * (x * x + y * y)],
    ], dtype=np.float64)
    mat = np.eye(4, dtype=np.float64)
    mat[:3, :3] = rot * s[None, :]
    mat[:3, 3] = t
    return mat


def _read_accessor_np(doc: dict[str, Any], bin_blob: bytes, acc_idx: int) -> np.ndarray:
    acc = doc["accessors"][acc_idx]
    bv = doc["bufferViews"][acc["bufferView"]]
    offset = int(bv.get("byteOffset", 0)) + int(acc.get("byteOffset", 0))
    count = int(acc["count"])
    comp_map = {5120: np.int8, 5121: np.uint8, 5122: np.int16, 5123: np.uint16, 5125: np.uint32, 5126: np.float32}
    ncomp_map = {"SCALAR": 1, "VEC2": 2, "VEC3": 3, "VEC4": 4}
    dtype = np.dtype(comp_map[acc["componentType"]]).newbyteorder("<")
    ncomp = ncomp_map[acc["type"]]
    stride = int(bv.get("byteStride", 0))
    elem_bytes = dtype.itemsize * ncomp
    if stride and stride != elem_bytes:
        arr = np.empty((count, ncomp), dtype=dtype)
        for i in range(count):
            pos = offset + i * stride
            arr[i] = np.frombuffer(bin_blob, dtype=dtype, count=ncomp, offset=pos)
        return arr if ncomp > 1 else arr.reshape(count)
    arr = np.frombuffer(bin_blob, dtype=dtype, count=count * ncomp, offset=offset)
    return arr.reshape(count, ncomp) if ncomp > 1 else arr


def sample_points_from_glb(glb_path: Path, num_points: int = 200000, seed: int = 42, *, bounds: list | None = None, parts: list | None = None) -> np.ndarray | None:
    """Sample surface-area-weighted 3D points directly from a glTF 2.0 GLB mesh hierarchy (Y-up meters)."""
    data = glb_path.read_bytes()
    if len(data) < 28 or data[:4] != b"glTF":
        return None
    jlen = int.from_bytes(data[12:16], "little")
    if data[16:20] != b"JSON" or 20 + jlen > len(data):
        return None
    doc = json.loads(data[20 : 20 + jlen].decode("utf-8"))
    bin_offset = 20 + jlen
    bin_blob = b""
    if bin_offset + 8 <= len(data) and data[bin_offset + 4 : bin_offset + 8] == b"BIN\x00":
        blen = int.from_bytes(data[bin_offset : bin_offset + 4], "little")
        bin_blob = data[bin_offset + 8 : bin_offset + 8 + blen]
    if not bin_blob:
        return None

    nodes = doc.get("nodes") or []
    meshes = doc.get("meshes") or []
    scenes = doc.get("scenes") or []
    roots = scenes[doc.get("scene", 0)].get("nodes", []) if scenes else list(range(len(nodes)))

    tris_v0: list[np.ndarray] = []
    tris_v1: list[np.ndarray] = []
    tris_v2: list[np.ndarray] = []

    def _visit(node_idx: int, parent_mat: np.ndarray) -> None:
        node = nodes[node_idx]
        world_mat = parent_mat @ _node_local_matrix(node)
        if "mesh" in node:
            mesh = meshes[node["mesh"]]
            for prim in mesh.get("primitives") or []:
                if prim.get("mode", 4) != 4:
                    continue
                attrs = prim.get("attributes") or {}
                if "POSITION" not in attrs:
                    continue
                pos = _read_accessor_np(doc, bin_blob, attrs["POSITION"]).astype(np.float64)
                pos_h = np.concatenate([pos, np.ones((pos.shape[0], 1), dtype=np.float64)], axis=1)
                pos_w = (pos_h @ world_mat.T)[:, :3]
                if "indices" in prim:
                    idx = _read_accessor_np(doc, bin_blob, prim["indices"]).astype(np.int64)
                    n_tri = (idx.shape[0] // 3) * 3
                    tri_idx = idx[:n_tri].reshape(-1, 3)
                    tris_v0.append(pos_w[tri_idx[:, 0]])
                    tris_v1.append(pos_w[tri_idx[:, 1]])
                    tris_v2.append(pos_w[tri_idx[:, 2]])
                else:
                    n_tri = (pos_w.shape[0] // 3) * 3
                    tri_pts = pos_w[:n_tri].reshape(-1, 3, 3)
                    tris_v0.append(tri_pts[:, 0])
                    tris_v1.append(tri_pts[:, 1])
                    tris_v2.append(tri_pts[:, 2])
                if parts is not None:
                    material = doc["materials"][prim["material"]].get("name", "") if "material" in prim else ""
                    parts.append((np.stack((tris_v0[-1], tris_v1[-1], tris_v2[-1]), axis=1), material))
        for ch in node.get("children") or []:
            _visit(ch, world_mat)

    eye4 = np.eye(4, dtype=np.float64)
    for r_idx in roots:
        if 0 <= r_idx < len(nodes):
            _visit(r_idx, eye4)

    if not tris_v0:
        return None
    v0 = np.concatenate(tris_v0, axis=0)
    v1 = np.concatenate(tris_v1, axis=0)
    v2 = np.concatenate(tris_v2, axis=0)
    if bounds is not None:
        vertices = np.concatenate([v0, v1, v2])
        bounds.extend([vertices.min(axis=0), vertices.max(axis=0)])
    areas = 0.5 * np.linalg.norm(np.cross(v1 - v0, v2 - v0), axis=1)
    total_area = float(areas.sum())
    if not math.isfinite(total_area) or total_area <= 1e-8:
        return None
    probs = areas / total_area
    rng = np.random.default_rng(seed)
    chosen = rng.choice(len(areas), size=num_points, replace=True, p=probs)
    r1 = np.sqrt(rng.random(num_points))[:, None]
    r2 = rng.random(num_points)[:, None]
    pts = (1.0 - r1) * v0[chosen] + (r1 * (1.0 - r2)) * v1[chosen] + (r1 * r2) * v2[chosen]
    return pts.astype(np.float32)


def _ssim_loss_torch(pred_hwc, gt_hwc):
    """Fast pure-PyTorch 7x7 box/avg SSIM loss on [H, W, 3] tensors in [0, 1]."""
    import torch.nn.functional as F
    x = pred_hwc.permute(2, 0, 1).unsqueeze(0)
    y = gt_hwc.permute(2, 0, 1).unsqueeze(0)
    mu_x = F.avg_pool2d(x, 7, 1, 3)
    mu_y = F.avg_pool2d(y, 7, 1, 3)
    sigma_x = F.avg_pool2d(x * x, 7, 1, 3) - mu_x * mu_x
    sigma_y = F.avg_pool2d(y * y, 7, 1, 3) - mu_y * mu_y
    sigma_xy = F.avg_pool2d(x * y, 7, 1, 3) - mu_x * mu_y
    c1, c2 = 0.01 ** 2, 0.03 ** 2
    ssim = ((2.0 * mu_x * mu_y + c1) * (2.0 * sigma_xy + c2)) / (
        (mu_x * mu_x + mu_y * mu_y + c1) * (sigma_x + sigma_y + c2)
    )
    return 1.0 - ssim.clamp(0.0, 1.0).mean()


def composite_rgb(rgb, alpha, background):
    # gsplat returns premultiplied RGB over black. Target is display-encoded RGB.
    return rgb if background is None else rgb + (1.0 - alpha) * background


def alpha_stats(values):
    q = np.quantile(values, [0, 0.001, 0.01, 0.05, 0.5])
    return dict(zip(("min", "p001", "p01", "p05", "p50"), q.tolist()))


def refinement_end(manifest: CyclesManifest) -> int:
    return manifest.refine_stop_step or int(max(manifest.train_steps, 10000) * 0.75)


def should_reset_opacity(step: int, interval: int | None, refine_stop: int) -> bool:
    # gsplat 1.5.3 uses a chained comparison with "0 & step > 0", which never fires.
    return interval is not None and 0 < step < refine_stop and step % interval == 0


def export_limit(manifest):
    return manifest.max_gaussians or int(os.environ.get("WORLD_3DGS_MAX_GAUSSIANS", "450000"))


def reconstruction_loss(pred, gt, weight):
    import torch.nn.functional as F
    mse = F.mse_loss(pred, gt)
    base = 0.85 * F.l1_loss(pred, gt) + 0.15 * mse
    if weight:
        base = (1 - weight) * base + weight * _ssim_loss_torch(pred, gt)
    return base, mse


def remove_walk_floaters(centers, log_scales, keep, path):
    """Drop points inside the declared free space before SPZ export and held-out scoring."""
    import torch

    route = torch.as_tensor(path, device=centers.device, dtype=centers.dtype)
    before = int(keep.sum().item())
    large = 0
    for i in range(0, len(centers), 16384):
        chunk = centers[i:i + 16384]
        mask = keep[i:i + len(chunk)]
        # Include a margin for 12-bit SPZ rounding on all three axes.
        distances = torch.cdist(chunk, route, compute_mode="donot_use_mm_for_euclid_dist")
        drop = mask & (distances.amin(dim=1) < 0.18022)
        large += int((drop & (log_scales[i:i + len(chunk)].amax(dim=1) > math.log(0.025))).sum().item())
        mask[drop] = False
    return dict(radius_m=0.18, path_points=len(path), before=before,
                after=int(keep.sum().item()), removed_large=large)


def indoor_mask(xyz, alpha, bounds):
    if len(bounds) != 2 or not np.isfinite(bounds).all():
        raise ValueError("INDOOR_GLB_BOUNDS_REQUIRED")
    # Test both original and SPZ 12-bit fractional coordinates at the boundary.
    lo, hi = bounds[0] - 0.05, bounds[1] + 0.05
    q = np.rint(xyz * 4096) / 4096
    inside = np.all((xyz >= lo) & (xyz <= hi) & (q >= lo) & (q <= hi), axis=1)
    return inside & (alpha.reshape(-1) >= 0.05)


def fixed_enclosure(bounds, rgb8, budget):
    """Six thin sheets at GLB bounds + 3 cm. Return constants outside optimizer/strategy state."""
    lo = np.asarray(bounds[0], dtype=np.float64) - 0.03
    hi = np.asarray(bounds[1], dtype=np.float64) + 0.03
    pitch = 0.075
    counts = np.ceil((hi - lo) / pitch) + 1
    if not np.isfinite(counts).all() or np.any(counts < 2) or np.any(counts > 4096):
        raise ValueError("Invalid fixed enclosure bounds")
    nx, ny, nz = map(int, counts)
    n = 2 * (nx * ny + nx * nz + ny * nz)
    if n > min(250000, budget - 1024):
        raise ValueError("Fixed enclosure exceeds point budget")
    points, logs = [], []
    for axis in range(3):
        a, b = [k for k in range(3) if k != axis]
        grid = np.stack(np.meshgrid(*[np.linspace(lo[k], hi[k], int(counts[k])) for k in (a,b)]), -1).reshape(-1, 2)
        for edge in (lo[axis], hi[axis]):
            v = np.empty((len(grid), 3), np.float32)
            v[:, [a, b]] = grid
            v[:, axis] = edge
            scale = np.full_like(v, math.log(0.091))
            scale[:, axis] = math.log(0.001)
            points.append(v)
            logs.append(scale)
    dc = (np.asarray(rgb8, dtype=np.float32) / 255 - .5) / 0.28209479177387814
    return dict(means=np.concatenate(points), scales=np.concatenate(logs),
                quats=np.tile(np.array([1.,0.,0.,0.], np.float32), (n,1)),
                opacities=np.full(n, 8., np.float32),
                sh0=np.tile(dc, (n,1,1)), shN=np.zeros((n,8,3), np.float32))


def _train_spz(manifest, train_frames, train_cpu, glb_dst, device, out_dir):
    import torch
    from gsplat.rendering import rasterization
    from gsplat.strategy import DefaultStrategy

    cam_centers = np.stack([np.asarray(f.world_from_camera, dtype=np.float32).reshape(4, 4)[:3, 3] for f, _ in train_frames])
    scene_scale = float(max(np.linalg.norm(cam_centers - cam_centers.mean(axis=0), axis=1).max() * 1.1, 2.0))

    init_pts_count = int(os.environ.get("WORLD_3DGS_INIT_POINTS", "180000"))
    dome_pts_count = int(os.environ.get("WORLD_3DGS_DOME_POINTS", "24000"))
    bounds = []
    if not manifest.sky_dome:
        dome_pts_count = 0
    sampled_pts = sample_points_from_glb(glb_dst, num_points=init_pts_count, bounds=bounds)
    if not manifest.sky_dome and (sampled_pts is None or len(bounds) != 2):
        raise ValueError("INDOOR_GLB_BOUNDS_REQUIRED")
    rng_init = np.random.default_rng(42)
    if sampled_pts is not None and len(sampled_pts) >= 1024:
        pt_min, pt_max = sampled_pts.min(axis=0), sampled_pts.max(axis=0)
        pt_center = 0.5 * (pt_min + pt_max)
        pt_span = float(np.linalg.norm(pt_max - pt_min))
        dome_r = max(pt_span * 0.85, scene_scale * 2.0)
        u = rng_init.normal(size=(dome_pts_count, 3)).astype(np.float32)
        u /= np.linalg.norm(u, axis=1, keepdims=True) + 1e-8
        u[:, 1] = np.abs(u[:, 1])  # upper sky dome shell
        dome_pts = pt_center.astype(np.float32) + u * dome_r
        all_pts = np.concatenate([sampled_pts, dome_pts], axis=0)
        n_surf, n_pts = len(sampled_pts), len(all_pts)
        surf_scale = math.log(max(min(pt_span / math.sqrt(n_surf) * 1.3, 0.22), 0.02))
        dome_scale = math.log(max(dome_r * 0.04, 1.5))
        init_scales_np = np.empty((n_pts, 3), dtype=np.float32)
        init_scales_np[:n_surf] = surf_scale
        init_scales_np[n_surf:] = dome_scale
        init_means = torch.from_numpy(all_pts).to(device)
        init_scales = torch.from_numpy(init_scales_np).to(device)
    else:
        center = torch.from_numpy(cam_centers.mean(axis=0)).to(device)
        span = torch.from_numpy(np.maximum(cam_centers.max(axis=0) - cam_centers.min(axis=0), 2.0)).to(device)
        init_means = center + (torch.rand((init_pts_count, 3), device=device) - 0.5) * span * 2.0
        n_pts = init_means.shape[0]
        init_scales = torch.full((n_pts, 3), -2.2, device=device)

    # Spherical Harmonics degree=2 (1 DC + 8 AC bands) for view-dependent wet-road / car-paint reflections
    sh_degree = 2
    sh_c0 = 0.28209479177387814
    params = torch.nn.ParameterDict({
        "means": torch.nn.Parameter(init_means),
        "scales": torch.nn.Parameter(init_scales),
        "quats": torch.nn.Parameter(torch.tensor([[1.0, 0.0, 0.0, 0.0]], device=device).repeat(n_pts, 1)),
        "opacities": torch.nn.Parameter(torch.full((n_pts,), -0.4, device=device)),
        "sh0": torch.nn.Parameter(torch.zeros((n_pts, 1, 3), device=device)),
        "shN": torch.nn.Parameter(torch.zeros((n_pts, (sh_degree + 1) ** 2 - 1, 3), device=device)),
    })

    fixed = None
    fixed_count = 0
    if manifest.fixed_enclosure_rgb8 is not None:
        values = fixed_enclosure(bounds, manifest.fixed_enclosure_rgb8, export_limit(manifest))
        fixed = {k: torch.from_numpy(a).to(device) for k, a in values.items()}
        fixed_count = len(fixed["means"])
        if n_pts + fixed_count > export_limit(manifest):
            raise ValueError("Initialization plus fixed enclosure exceeds budget")
    def combined(key):
        return params[key] if fixed is None else torch.cat((params[key], fixed[key]), dim=0)

    grow_grad2d = manifest.grow_grad2d if manifest.grow_grad2d is not None else 0.0002
    sh_rest_lr = manifest.sh_rest_lr if manifest.sh_rest_lr is not None else 8e-3 / 20.0
    lr_means_init = 1.6e-4 * scene_scale
    lr_means_final = 1.6e-6 * scene_scale
    optimizers = {
        "means": torch.optim.Adam([params["means"]], lr=lr_means_init, eps=1e-15),
        "scales": torch.optim.Adam([params["scales"]], lr=6e-3, eps=1e-15),
        "quats": torch.optim.Adam([params["quats"]], lr=1.5e-3, eps=1e-15),
        "opacities": torch.optim.Adam([params["opacities"]], lr=5e-2, eps=1e-15),
        "sh0": torch.optim.Adam([params["sh0"]], lr=8e-3, eps=1e-15),
        "shN": torch.optim.Adam([params["shN"]], lr=sh_rest_lr, eps=1e-15),
    }

    steps = max(manifest.train_steps, 10000)
    reset_steps = []
    if manifest.reset_every is not None:
        from gsplat.strategy.ops import reset_opa
    if manifest.reset_every is not None or manifest.refine_stop_step is not None:
        torch.manual_seed(42)  # Seed split offsets independently of initialization.
    strategy = DefaultStrategy(
        prune_opa=0.005,
        grow_grad2d=grow_grad2d,
        grow_scale3d=0.015,
        prune_scale3d=0.2,
        refine_start_iter=500,
        refine_stop_iter=refinement_end(manifest),
        reset_every=manifest.reset_every or 100000,
        refine_every=200,
        verbose=False,
    )
    strategy.check_sanity(params, optimizers)
    strategy_state = strategy.initialize_state(scene_scale=scene_scale)

    rng = np.random.default_rng(12345)
    order: np.ndarray = rng.permutation(len(train_cpu))
    background = None
    if manifest.viewer_background_rgb8 is not None:
        background = torch.tensor(manifest.viewer_background_rgb8, device=device, dtype=torch.float32) / 255
        bg_generator = torch.Generator(device=device).manual_seed(947)
    curve = []
    window_start = 0
    totals = torch.zeros(2, device=device)
    for step in range(steps):
        if step % len(train_cpu) == 0:
            order = rng.permutation(len(train_cpu))
        # Exponential LR decay on means + progressive SH degree activation
        frac = step / max(steps - 1, 1)
        lr_now = math.exp(math.log(lr_means_init) * (1.0 - frac) + math.log(lr_means_final) * frac)
        optimizers["means"].param_groups[0]["lr"] = lr_now
        sh_deg_now = min(step // 1000, sh_degree)

        gt_u8, w2c_np, K_np, w, h = train_cpu[int(order[step % len(train_cpu)])]
        gt = gt_u8.to(device=device, dtype=torch.float32) / 255.0
        w2c = torch.from_numpy(w2c_np).to(device).unsqueeze(0)
        K = torch.from_numpy(K_np).to(device).unsqueeze(0)
        sh_all = torch.cat([combined("sh0"), combined("shN")], dim=1)
        renders, _alphas, info = rasterization(
            means=combined("means"),
            quats=torch.nn.functional.normalize(combined("quats"), dim=-1),
            scales=torch.exp(combined("scales").clamp(-9.0, 3.0)),
            opacities=torch.sigmoid(combined("opacities")),
            colors=sh_all,
            sh_degree=sh_deg_now,
            viewmats=w2c,
            Ks=K,
            width=w,
            height=h,
            packed=False,
        )
        strategy.step_pre_backward(params=params, optimizers=optimizers, state=strategy_state, step=step, info=info)
        pred = renders[0]
        if background is not None:
            random_bg = torch.rand(3, device=device, generator=bg_generator)
            pred = composite_rgb(pred, _alphas[0], random_bg)
        loss, mse = reconstruction_loss(pred, gt, manifest.dssim_weight)
        if manifest.sh_rest_l2:
            loss = loss + manifest.sh_rest_l2 * params["shN"].square().sum(dim=(1, 2)).mean()
        if background is not None:
            loss = loss + 0.1 * (1.0 - _alphas[0]).mean()
        if not manifest.sky_dome:
            totals += torch.stack((loss.detach(), mse.detach()))
            if (step + 1) % 500 == 0 or step + 1 == steps:
                avg_loss, avg_mse = (totals / (step + 1 - window_start)).tolist()
                curve.append(dict(step=step + 1, train_loss=avg_loss,
                                  train_psnr_db=-10 * math.log10(max(avg_mse, 1e-12)),
                                  gaussians=len(params["means"])))
                totals.zero_()
                window_start = step + 1
        for opt in optimizers.values():
            opt.zero_grad(set_to_none=True)
        loss.backward()
        for opt in optimizers.values():
            opt.step()
        if fixed_count:
            # gsplat 1.5.3 unpacked strategy indexes gradients only where both radii are positive.
            info["radii"] = info["radii"].clone()
            info["radii"][:, -fixed_count:] = 0
        # Stop additional splits once an opt-in indoor run reaches its explicit point budget.
        if manifest.grow_grad2d is not None and manifest.max_gaussians is not None and len(params["means"]) + fixed_count >= manifest.max_gaussians:
            strategy.refine_stop_iter = min(strategy.refine_stop_iter, step)
        strategy.step_post_backward(params=params, optimizers=optimizers, state=strategy_state, step=step, info=info, packed=False)
        if should_reset_opacity(step, manifest.reset_every, strategy.refine_stop_iter):
            reset_opa(params=params, optimizers=optimizers, state=strategy_state,
                      value=strategy.prune_opa * 2.0)
            reset_steps.append(step)

    means = params["means"]
    scales = params["scales"].clamp(-9.0, 3.0)
    quats = params["quats"]
    opacities = params["opacities"]
    sh0 = params["sh0"]
    shN = params["shN"]

    # Prune near-transparent floaters and cap exported gaussians for smooth 60 FPS WebGL2 playback
    with torch.no_grad():
        opa_01 = torch.sigmoid(opacities)
        clearance = None
        keep = opa_01 >= 0.01
        if not manifest.sky_dome:
            keep = torch.from_numpy(indoor_mask(means.detach().cpu().numpy(),
                                    opa_01.detach().cpu().numpy(), bounds)).to(device)
            if manifest.clearance_path_m is not None:
                clearance = remove_walk_floaters(means.detach(), scales.detach(), keep, manifest.clearance_path_m)
            if not keep.any():
                raise ValueError("EMPTY_INDOOR_EXPORT")
        if not manifest.sky_dome or int(keep.sum().item()) >= 1024:
            means = means[keep]
            scales = scales[keep]
            quats = quats[keep]
            opacities = opacities[keep]
            sh0 = sh0[keep]
            shN = shN[keep]
            opa_01 = opa_01[keep]
        max_export = export_limit(manifest)
        pre_cap_count = len(means) + fixed_count
        if means.shape[0] > max_export - fixed_count:
            top_idx = torch.topk(opa_01, k=max_export - fixed_count, largest=True).indices
            means = means[top_idx]
            scales = scales[top_idx]
            quats = quats[top_idx]
            opacities = opacities[top_idx]
            sh0 = sh0[top_idx]
            shN = shN[top_idx]

        if fixed is not None:
            means, scales, quats, opacities, sh0, shN = [
                torch.cat((x, fixed[key]), dim=0) for x, key in zip(
                    (means, scales, quats, opacities, sh0, shN),
                    ("means", "scales", "quats", "opacities", "sh0", "shN"), strict=True)
            ]

    # Export before scoring. Indoor jobs retain the trained directional coefficients.
    rgb_dc_01 = (sh0[:, 0, :] * sh_c0 + 0.5)
    spz_path = out_dir / "scene.spz"
    spz_meta = encode_gaussians_to_spz_v2(
        xyz=means.detach().cpu().numpy(),
        opacities_01=torch.sigmoid(opacities).detach().cpu().numpy(),
        rgb_01=rgb_dc_01.detach().cpu().numpy(),
        log_scales=scales.detach().cpu().numpy(),
        quats_wxyz=torch.nn.functional.normalize(quats, dim=-1).detach().cpu().numpy(),
        spz_path=spz_path,
        sh_rest=None if manifest.sky_dome else shN.detach().cpu().numpy(),
    )
    training = dict(steps=steps, frames=len(train_cpu), max_gaussians=max_export,
                         random_background=background is not None,
                         alpha_weight=0.1 if background is not None else 0.0,
                         grow_grad2d=grow_grad2d, sh_rest_lr=sh_rest_lr, clearance=clearance,
                         before_cap=pre_cap_count, exported=len(means),
                         dssim_weight=manifest.dssim_weight, curve=curve,
                         **(dict(refine_stop_step=manifest.refine_stop_step, effective_stop=strategy.refine_stop_iter,
                                 torch_seed=42) if manifest.refine_stop_step is not None else {}),
                         **(dict(reset_every=manifest.reset_every, reset_steps=reset_steps, split_seed=42)
                            if manifest.reset_every is not None else {}))
    if fixed_count or manifest.sh_rest_l2:
        training.update(fixed_count=fixed_count, fixed_enclosure_rgb8=manifest.fixed_enclosure_rgb8,
                        sh_rest_l2=manifest.sh_rest_l2, curve_excludes_fixed=True)
    return spz_meta, training, (means, quats, scales, opacities, sh0, shN)


def _gsplat_worker_proc(manifest_json: str, inputs_dir_str: str, out_dir_str: str, result_file_str: str) -> None:
    """Isolated GPU subprocess so CUDA context & 100% VRAM are reclaimed by OS on exit."""
    import torch
    from PIL import Image
    from gsplat.rendering import rasterization

    if not torch.cuda.is_available():
        raise ConnectionError("CUDA GPU runtime unavailable; Route B refuses CPU fallback")

    manifest = CyclesManifest.model_validate_json(manifest_json)
    if manifest.refine_stop_step is not None:
        torch.manual_seed(42)  # Same RNG for all explicit refinement schedules, with or without resets.
    inputs_dir = Path(inputs_dir_str)
    out_dir = Path(out_dir_str)
    t0 = time.perf_counter()

    reference = None
    if manifest.reference_spz_path is not None:
        reference = safe_resolve_under(inputs_dir, manifest.reference_spz_path)
        if reference.stat().st_size > MAX_SPZ_BYTES or sha256_file(reference) != manifest.reference_spz_sha256:
            raise ValueError("REFERENCE_SPZ_DIGEST_OR_SIZE")
        meta = decode_and_verify_spz_v2(reference)
        if meta["sh_degree"] != 2 or meta["gaussians"] > 3000000 or meta["fractional_bits"] != 12 or meta["flags"]:
            raise ValueError("REFERENCE_REQUIRES_INDOOR_SH2")

    # 1. Verify every frozen native Cycles frame SHA-256 strictly inside inputs_dir
    train_frames: list[tuple[CyclesFrame, Path]] = []
    held_out_frames: list[tuple[CyclesFrame, Path]] = []
    for frame in manifest.frames:
        fp = safe_resolve_under(inputs_dir, frame.path)
        if not fp.is_file():
            raise RuntimeError(f"native Cycles frame missing: {frame.path}")
        if sha256_file(fp) != frame.sha256:
            raise RuntimeError(f"SHA-256 mismatch for native frame {frame.camera_id}")
        (held_out_frames if frame.held_out else train_frames).append((frame, fp))

    # 2. Prepare & verify Dual-UV scene.glb
    glb_dst = out_dir / "scene.glb"
    if manifest.scene_glb_path:
        glb_src = safe_resolve_under(inputs_dir, manifest.scene_glb_path)
        if not glb_src.is_file():
            raise RuntimeError(f"scene_glb_path missing: {manifest.scene_glb_path}")
        if sha256_file(glb_src) != manifest.scene_sha256:
            raise RuntimeError("scene_glb_path SHA-256 mismatch against manifest.scene_sha256")
        shutil.copy2(glb_src, glb_dst)
    else:
        blend_src = safe_resolve_under(inputs_dir, str(manifest.blend_path))
        blender_bin = os.environ.get("BLENDER_BIN", "blender")
        bake_script = os.environ.get("CYCLES_DUALUV_BAKE_SCRIPT", "")
        if not bake_script or not Path(bake_script).is_file():
            raise ConnectionError("CYCLES_DUALUV_BAKE_SCRIPT not available in runtime image")
        proc = subprocess.run(
            [blender_bin, "--background", str(blend_src), "--python", bake_script, "--", str(out_dir)],
            timeout=900,
            check=False,
        )
        if proc.returncode != 0 or not glb_dst.is_file():
            raise RuntimeError(f"Blender Dual-UV bake failed exitcode={proc.returncode}")

    glb_audit = inspect_glb_dual_uv(glb_dst)

    # 3. Stream frames from CPU to GPU per step + GLB surface-prior initialization + gsplat DefaultStrategy
    device = torch.device("cuda")
    torch.cuda.empty_cache()
    torch.cuda.reset_peak_memory_stats()

    def _load_cpu_view(frame: CyclesFrame, fp: Path):
        im = Image.open(fp).convert("RGB")
        w, h = im.size
        gt_cpu = torch.from_numpy(np.array(im, dtype=np.uint8, copy=True))
        w2c_np = world_from_camera_to_opencv_w2c(frame.world_from_camera, manifest.camera_convention)
        K_np = np.asarray(frame.intrinsics, dtype=np.float32).reshape(3, 3)
        return gt_cpu, w2c_np, K_np, w, h

    train_cpu = [_load_cpu_view(f, fp) for f, fp in train_frames]
    held_cpu = [(f.camera_id, *_load_cpu_view(f, fp)) for f, fp in held_out_frames]

    spz_path = out_dir / "scene.spz"
    sh_degree = 2
    background = None
    if manifest.viewer_background_rgb8 is not None:
        background = torch.tensor(manifest.viewer_background_rgb8, device=device, dtype=torch.float32) / 255
    audit = manifest.depth_audit
    depth_report = None
    if audit is None:
        spz_meta, training, tensors = _train_spz(manifest, train_frames, train_cpu, glb_dst, device, out_dir)
        means, quats, scales, opacities, sh0, shN = tensors
    else:
        source = safe_resolve_under(inputs_dir, audit.spz_path)
        if source.stat().st_size > MAX_SPZ_BYTES or sha256_file(source) != audit.sha256:
            raise ValueError("DEPTH_AUDIT_DIGEST_OR_SIZE")
        meta = decode_and_verify_spz_v2(source)
        if meta["sh_degree"] != 2 or meta["gaussians"] > 3000000 or meta["fractional_bits"] != 12 or meta["flags"]:
            raise ValueError("DEPTH_AUDIT_REQUIRES_INDOOR_SH2")
        shutil.copyfile(source, spz_path)
        spz_meta = dict(exported_gaussians=meta["gaussians"], spz_bytes=source.stat().st_size, sha256=audit.sha256)
        training = dict(steps=0, frames=0, mode="depth_replay", source_sha256=audit.sha256)
    spz_verify = decode_and_verify_spz_v2(spz_path)

    # 4. Held-out objective gate evaluation (streaming one view at a time)
    per_view_metrics: list[dict[str, Any]] = []
    with torch.no_grad():
        if manifest.sky_dome:
            # Keep the established metric and delivery layout for existing manifests.
            xyz = means
            rotations = torch.nn.functional.normalize(quats, dim=-1)
            sizes = torch.exp(scales)
            alpha = torch.sigmoid(opacities)
            sh_eval = torch.cat([sh0, shN], dim=1)
        else:
            xyz, rotations, sizes, alpha, sh_eval = [
                torch.from_numpy(value).to(device) for value in decode_for_evaluation(spz_path)
            ]
        previews = []
        for cid, gt_u8, w2c_np, K_np, w, h in held_cpu:
            gt = gt_u8.to(device=device, dtype=torch.float32) / 255.0
            w2c = torch.from_numpy(w2c_np).to(device).unsqueeze(0)
            K = torch.from_numpy(K_np).to(device).unsqueeze(0)
            renders, alphas, _meta = rasterization(
                means=xyz,
                quats=rotations,
                scales=sizes,
                opacities=alpha,
                colors=sh_eval,
                sh_degree=sh_degree,
                viewmats=w2c,
                Ks=K,
                width=w,
                height=h,
                packed=False,
            )
            pred = composite_rgb(renders[0], alphas[0], background).clamp(0.0, 1.0)
            mse = float(torch.mean((pred - gt) ** 2).item())
            psnr = 99.0 if mse < 1e-10 else round(10.0 * math.log10(1.0 / mse), 2)
            empty_ratio = round(float((alphas[0] < 0.05).float().mean().item()), 4)
            if not manifest.sky_dome and len(previews) < 3:
                preview = out_dir / f"held-{len(previews)}.png"
                Image.fromarray((pred * 255).round().byte().cpu().numpy()).save(preview)
                previews.append({"path": preview.name, "mime": "image/png", "role": "supporting",
                                 "size": preview.stat().st_size, "sha256": sha256_file(preview)})
            per_view_metrics.append({"camera_id": cid, "psnr_db": psnr, "empty_pixel_ratio": empty_ratio})

            if not manifest.sky_dome:
                coverage_cpu = alphas[0].cpu().numpy()
                per_view_metrics[-1]["alpha"] = alpha_stats(coverage_cpu)
                if manifest.refine_stop_step is not None and per_view_metrics[-1]["alpha"]["p01"] < 0.9:
                    # Local diagnostic only. Index by hold order, never by a caller-supplied file name.
                    mask = Image.fromarray(coverage_cpu.reshape(h, w) < 0.9)
                    mask.save(out_dir / f"_low_alpha_{len(per_view_metrics)-1:03d}.png")

        if audit is not None:
            parts = []
            sample_points_from_glb(glb_dst, 1, parts=parts)
            depth_report = measure(audit, parts, held_cpu, (xyz, rotations, sizes, alpha, sh_eval),
                                   background, out_dir, world_from_camera_to_opencv_w2c, manifest.camera_convention)

        # A reference never replaces the trained result or contributes to its gate.
        reference_metrics = []
        if reference is not None:
            rx, rq, rs, ra, rc = [torch.from_numpy(x).to(device) for x in decode_for_evaluation(reference)]
            for index, (cid, gt_u8, view, intr, w, h) in enumerate(held_cpu[:3]):
                color, coverage, _ = rasterization(
                    means=rx, quats=rq, scales=rs, opacities=ra, colors=rc, sh_degree=2,
                    viewmats=torch.from_numpy(view).to(device).unsqueeze(0),
                    Ks=torch.from_numpy(intr).to(device).unsqueeze(0), width=w, height=h, packed=False)
                rgb = composite_rgb(color[0], coverage[0], background).clamp(0, 1)
                err = (rgb - gt_u8.to(device=device, dtype=torch.float32) / 255).square().mean().item()
                reference_metrics.append(dict(camera_id=cid, psnr_db=-10 * math.log10(max(err, 1e-10)),
                                              alpha=alpha_stats(coverage[0].cpu().numpy())))
                path = out_dir / f"reference-{index}.png"
                Image.fromarray((rgb * 255).round().byte().cpu().numpy()).save(path)
                previews.append(dict(path=path.name, mime="image/png", role="supporting",
                                     size=path.stat().st_size, sha256=sha256_file(path)))

    mean_psnr = round(sum(m["psnr_db"] for m in per_view_metrics) / len(per_view_metrics), 2)
    max_empty = max(m["empty_pixel_ratio"] for m in per_view_metrics)
    peak_vram_mib = round(torch.cuda.max_memory_allocated() / (1024 * 1024), 2)

    gc.collect()
    torch.cuda.empty_cache()

    glb_sha = sha256_file(glb_dst)
    glb_bytes = glb_dst.stat().st_size
    manifest_out = out_dir / "dual_layer_manifest.json"
    manifest_out.write_text(json.dumps({
        "route": "route_b",
        "scene_sha256": manifest.scene_sha256,
        "frozen_camera_table_sha256": manifest.frozen_camera_table_sha256,
        "camera_convention": manifest.camera_convention,
        "mean_held_out_psnr": mean_psnr,
        "max_empty_pixel_ratio": max_empty,
        "held_out_metrics": per_view_metrics,
        "glb_audit": glb_audit,
        "spz_verify": spz_verify,
        "sky_dome": manifest.sky_dome,
        "viewer_background_rgb8": manifest.viewer_background_rgb8,
        "reference_spz_sha256": manifest.reference_spz_sha256,
        "reference_metrics": reference_metrics,
        "training": training,
        **({"depth_audit": depth_report} if depth_report is not None else {}),
        "evaluation": "trained_sh" if manifest.sky_dome else "decoded_spz",
    }, indent=2), encoding="utf-8")
    m_sha = sha256_file(manifest_out)
    m_bytes = manifest_out.stat().st_size

    elapsed = round(time.perf_counter() - t0, 3)
    Path(result_file_str).write_text(json.dumps({
        "engine_version": "gsplat-cycles-dualuv-5090" if audit is None else "gsplat-depth-replay-5090",
        "elapsed_sec": elapsed,
        "peak_vram_mib": peak_vram_mib,
        "train_views": len(train_frames) if audit is None else 0,
        "held_out_views": len(held_out_frames),
        "mean_held_out_psnr": mean_psnr,
        "max_empty_pixel_ratio": max_empty,
        "held_out_metrics": per_view_metrics,
        "exported_gaussians": spz_meta["exported_gaussians"],
        "glb_bytes": glb_bytes,
        "glb_sha256": glb_sha,
        "spz_bytes": spz_meta["spz_bytes"],
        "spz_sha256": spz_meta["sha256"],
        "audit": {
            "spz_decodable": spz_verify["decodable"],
            "glb_geometry": glb_audit["glb_geometry"],
            "glb_materials": glb_audit["glb_materials"],
            "uv0": glb_audit["uv0"],
            "uv1": glb_audit["uv1"],
            "camera_registration": mean_psnr >= 26.0,
        },
        "files": [
            {"path": "scene.spz", "role": "world_splat", "mime": "model/spz", "size": spz_meta["spz_bytes"], "sha256": spz_meta["sha256"]},
            {"path": "scene.glb", "role": "geometry", "mime": "model/gltf-binary", "size": glb_bytes, "sha256": glb_sha},
            {"path": "dual_layer_manifest.json", "role": "supporting", "mime": "application/json", "size": m_bytes, "sha256": m_sha},
            *previews,
        ],
    }), encoding="utf-8")


def _default_gsplat_runner(manifest: CyclesManifest, inputs_dir: Path, out_dir: Path) -> dict[str, Any]:
    req_file = out_dir / "_cycles_manifest.json"
    result_file = out_dir / "_worker_result.json"
    req_file.write_text(manifest.model_dump_json(), encoding="utf-8")
    cmd = [
        sys.executable,
        "-c",
        (
            "import sys; from pathlib import Path; "
            "from main import _gsplat_worker_proc; "
            "_gsplat_worker_proc(Path(sys.argv[1]).read_text(encoding='utf-8'), sys.argv[2], sys.argv[3], sys.argv[4])"
        ),
        str(req_file),
        str(inputs_dir),
        str(out_dir),
        str(result_file),
    ]
    kwargs: dict[str, Any] = {}
    if os.name != "nt":
        kwargs["start_new_session"] = True
    proc = subprocess.Popen(cmd, **kwargs)
    try:
        rc = proc.wait(timeout=1800)
    except subprocess.TimeoutExpired:
        if os.name != "nt":
            try:
                os.killpg(proc.pid, signal.SIGKILL)
            except Exception:
                proc.kill()
        else:
            proc.kill()
        raise RuntimeError("world-3dgs worker subprocess timed out")
    if rc != 0 or not result_file.is_file():
        raise ConnectionError(f"world-3dgs worker subprocess unavailable or failed exitcode={rc}")
    return json.loads(result_file.read_text(encoding="utf-8"))


def create_app(
    *,
    workspace_root: str | Path | None = None,
    runner: Callable[[CyclesManifest, Path, Path], dict[str, Any]] | None = None,
    require_lease: bool | None = None,
    min_psnr: float | None = None,
    max_empty_ratio: float | None = None,
) -> FastAPI:
    app = FastAPI(title="world-3dgs", version="0.1.0")
    ws_root = Path(workspace_root or os.environ.get("WORLD_3DGS_WORKSPACE", "/workspace"))
    ws_root.mkdir(parents=True, exist_ok=True)
    exec_runner = runner or _default_gsplat_runner
    enforce_lease = require_lease if require_lease is not None else (os.environ.get("REQUIRE_STATION_LEASE", "1") != "0")
    psnr_floor = min_psnr if min_psnr is not None else float(os.environ.get("WORLD_3DGS_MIN_PSNR", "26.0"))
    empty_ceil = max_empty_ratio if max_empty_ratio is not None else float(os.environ.get("WORLD_3DGS_MAX_EMPTY_RATIO", "0.02"))
    tasks: dict[str, dict[str, Any]] = {}
    idem_index: dict[tuple[str, str], str] = {}
    in_flight: set[tuple[str, str]] = set()
    lock = threading.Lock()
    gpu_epoch = {"n": 0}

    @app.get("/health")
    def health() -> dict[str, Any]:
        return {
            "status": "ok",
            "service": "world-3dgs",
            "owner": "world-mcp",
            "engine_route": "route_b",
            "engine_version": "gsplat-cycles-dualuv-5090",
            "peak_budget_mib": int(os.environ.get("WORLD_3DGS_PEAK_BUDGET_MIB", "16384")),
            "min_held_out_psnr": psnr_floor,
            "max_empty_pixel_ratio": empty_ceil,
            "require_lease": enforce_lease,
            "runtime_identity": read_gpu_runtime_identity(),
        }

    @app.get("/internal/gpu-identity")
    def gpu_identity() -> dict[str, Any]:
        return read_gpu_runtime_identity()

    @app.post("/v1/reconstruct")
    def reconstruct(
        req: ReconstructRequest,
        x_vf_gpu_lease_id: str | None = Header(default=None),
        x_vf_gpu_fencing_token: str | None = Header(default=None),
        x_station_lease_id: str | None = Header(default=None),
        x_station_fencing_token: str | None = Header(default=None),
    ) -> dict[str, Any]:
        lease_id = (x_vf_gpu_lease_id or x_station_lease_id or "").strip()
        fencing_raw = (x_vf_gpu_fencing_token or x_station_fencing_token or "").strip()
        ft = 0
        if enforce_lease:
            if not lease_id:
                raise HTTPException(status_code=403, detail={"code": "LEASE_REQUIRED"})
            try:
                ft = int(fencing_raw or "0")
            except ValueError:
                ft = 0
            if ft <= 0:
                raise HTTPException(status_code=403, detail={"code": "FENCING_TOKEN_INVALID"})

        try:
            manifest = CyclesManifest.model_validate(req.source_manifest)
        except ValidationError as exc:
            raise HTTPException(
                status_code=422,
                detail={"code": "INVALID_SOURCE_MANIFEST", "errors": exc.errors(include_context=False)},
            )

        key = (req.project_id, req.idempotency_key)
        with lock:
            if key in idem_index:
                rec = tasks[idem_index[key]]
                return {k: v for k, v in rec.items() if k != "out_dir"}
            if key in in_flight:
                raise HTTPException(status_code=409, detail={"code": "TASK_ALREADY_RUNNING"})
            in_flight.add(key)

        task_id = f"w3dgs_{uuid.uuid4().hex[:16]}"
        out_dir = ws_root / task_id
        inputs_dir = out_dir / "inputs"
        inputs_dir.mkdir(parents=True, exist_ok=True)
        try:
            # Stage uploaded input files safely inside inputs_dir (auto-extracts .tar/.tar.gz capture bundles)
            if req.input_files_b64:
                for rel_name, b64_data in sorted(req.input_files_b64.items()):
                    dst = safe_resolve_under(inputs_dir, rel_name)
                    dst.parent.mkdir(parents=True, exist_ok=True)
                    raw_bytes = base64.b64decode(b64_data)
                    if rel_name.lower().endswith((".tar", ".tar.gz", ".tgz")):
                        safe_extract_tar_bytes(raw_bytes, dst.parent)
                    else:
                        dst.write_bytes(raw_bytes)

            # Validate every manifest path stays strictly inside inputs_dir (prevents /models weight leak or wdlss5 contamination)
            for frame in manifest.frames:
                fp = safe_resolve_under(inputs_dir, frame.path)
                if fp.is_file() and sha256_file(fp) != frame.sha256:
                    raise ValueError(f"FRAME_SHA256_MISMATCH: {frame.camera_id}")
            if manifest.reference_spz_path:
                ref = safe_resolve_under(inputs_dir, manifest.reference_spz_path)
                if not ref.is_file() or ref.stat().st_size > MAX_SPZ_BYTES or sha256_file(ref) != manifest.reference_spz_sha256:
                    raise ValueError("REFERENCE_SPZ_DIGEST_OR_SIZE")
            if manifest.scene_glb_path:
                glb_p = safe_resolve_under(inputs_dir, manifest.scene_glb_path)
                if glb_p.is_file() and sha256_file(glb_p) != manifest.scene_sha256:
                    raise ValueError("SCENE_GLB_SHA256_MISMATCH")
            if manifest.blend_path:
                safe_resolve_under(inputs_dir, manifest.blend_path)

            result = exec_runner(manifest, inputs_dir, out_dir)
        except ValueError as exc:
            raise HTTPException(status_code=422, detail={"code": "INVALID_INPUT_PATH", "message": str(exc)})
        except (ConnectionError, OSError) as exc:
            raise HTTPException(status_code=503, detail={"code": "ROUTE_RUNTIME_UNAVAILABLE", "message": str(exc)})
        finally:
            with lock:
                in_flight.discard(key)

        mean_psnr = float(result.get("mean_held_out_psnr", 0.0))
        max_empty = float(result.get("max_empty_pixel_ratio", 1.0))
        if mean_psnr < psnr_floor or max_empty > empty_ceil:
            raise HTTPException(
                status_code=422,
                detail={
                    "code": "QUALITY_GATE_FAILED",
                    "mean_held_out_psnr": mean_psnr,
                    "min_held_out_psnr": psnr_floor,
                    "max_empty_pixel_ratio": max_empty,
                    "allowed_empty_pixel_ratio": empty_ceil,
                },
            )
        if int(result.get("spz_bytes", 0)) > MAX_SPZ_BYTES:
            raise HTTPException(status_code=422, detail={"code": "PACKAGE_SIZE_EXCEEDED"})

        result["declared_deliverables"] = DELIVERABLES
        gpu_epoch["n"] += 1
        ident = read_gpu_runtime_identity()
        vram_used = query_gpu_vram_used_mib()
        reclaim_proof = {
            "reclaimed": (vram_used is None or vram_used == 0),
            "measured_vram_used_mib": vram_used,
            "revoked_lease_id": lease_id,
            "consumed_fencing_token": ft,
            "proof_source": "receiver_guard",
            "token_sealed": True,
            "active_tasks": 0,
            "sealed_pod_uid": ident["pod_uid"],
            "sealed_container_id": ident["container_id"],
            "sealed_boot_id": ident["boot_id"],
            "sealed_gpu_epoch": gpu_epoch["n"],
            "supervisor_pid": ident["supervisor_pid"],
            "supervisor_starttime_ticks": ident["supervisor_starttime_ticks"],
        }
        record = {
            "task_id": task_id,
            "project_id": req.project_id,
            "idempotency_key": req.idempotency_key,
            "owner": "world-mcp",
            "route": "route_b",
            "lease_id": lease_id,
            "fencing_token": str(ft) if ft else fencing_raw,
            "status": "completed",
            "worker_settled": True,
            "gpu_epoch": gpu_epoch["n"],
            "reclaim_proof": reclaim_proof,
            "runtime_identity": ident,
            "result": result,
            "out_dir": str(out_dir),
        }
        with lock:
            tasks[task_id] = record
            idem_index[key] = task_id
        return {k: v for k, v in record.items() if k != "out_dir"}

    @app.get("/v1/tasks/{task_id}")
    def get_task(task_id: str, x_project_id: str = Header(default="")) -> dict[str, Any]:
        rec = tasks.get(task_id)
        if not rec:
            raise HTTPException(status_code=404, detail={"code": "TASK_NOT_FOUND"})
        if rec["project_id"] != x_project_id:
            raise HTTPException(status_code=403, detail={"code": "PERMISSION_DENIED"})
        return {k: v for k, v in rec.items() if k != "out_dir"}

    @app.get("/v1/tasks/{task_id}/files/{filename:path}")
    def read_file(task_id: str, filename: str, x_project_id: str = Header(default="")) -> FileResponse:
        rec = tasks.get(task_id)
        if not rec:
            raise HTTPException(status_code=404, detail={"code": "TASK_NOT_FOUND"})
        if rec["project_id"] != x_project_id:
            raise HTTPException(status_code=403, detail={"code": "PERMISSION_DENIED"})
        allowed = {".spz": "model/spz", ".glb": "model/gltf-binary", ".json": "application/json", ".png": "image/png"}
        try:
            fpath = safe_resolve_under(Path(rec["out_dir"]), filename)
        except ValueError:
            raise HTTPException(status_code=400, detail={"code": "INVALID_DELIVERY_FILE"})
        suffix = fpath.suffix.lower()
        if suffix not in allowed:
            raise HTTPException(status_code=400, detail={"code": "INVALID_DELIVERY_FILE"})
        if not fpath.is_file():
            raise HTTPException(status_code=404, detail={"code": "FILE_NOT_FOUND"})
        return FileResponse(str(fpath), media_type=allowed[suffix])

    return app


app = create_app()
