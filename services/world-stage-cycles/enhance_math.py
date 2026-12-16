"""Pure numpy helpers for the L2 plus branch (no bpy, no sockets): unit-tested offline.

Conventions match the L1 E1 inputs of dlss5_stream_daemon (V3):
- depth: R32F reverse-Z device depth (DLSSNR.DepthInverted=1), d = near / planar_z, 0 for sky;
- motion: UE5 GBufferVelocity RG16 UNORM with VELOCITY_ENCODE_GAMMA, packed x | y << 16. The daemon
  decodes V = cur_ndc - prev_ndc (y up) and uses prev_px - cur_px = (-V.x * W/2, +V.y * H/2);
  a zero x code means "unwritten" and decodes to zero motion.
Pixel coordinates here are y-down with the origin at the top-left, like the frames themselves.
"""
from __future__ import annotations

import numpy as np

W, H = 1920, 1080
INV_DIV = 1.0 / (0.499 * 0.5)
SKY_Z_M = 1.0e8  # Cycles writes ~1e10 into the Z pass where a camera ray hits nothing


def decode_ue_velocity_component(e: np.ndarray) -> np.ndarray:
    """Mirror of decodeUEVelocityComponent in the daemon (float32, same constants)."""
    inv = np.float32(INV_DIV)
    v = e.astype(np.float32) / np.float32(65535.0) * inv - np.float32(32767.0 / 65535.0) * inv
    return v * np.abs(v) * np.float32(0.5)


def encode_ue_velocity(mv_px: np.ndarray, width: int = W, height: int = H) -> np.ndarray:
    """Pixel motion (prev - cur, y down, shape HxWx2) -> packed UE velocity codes (HxW uint32)."""
    vx = -2.0 * mv_px[..., 0].astype(np.float64) / width
    vy = 2.0 * mv_px[..., 1].astype(np.float64) / height

    def enc(vel: np.ndarray) -> np.ndarray:
        v = np.sign(vel) * np.sqrt(2.0 * np.abs(vel))
        e = np.rint((v / INV_DIV + 32767.0 / 65535.0) * 65535.0)
        return np.clip(e, 1, 65535).astype(np.uint32)  # 0 would read as "unwritten"

    return enc(vx) | (enc(vy) << np.uint32(16))


def decode_ue_velocity(packed: np.ndarray, width: int = W, height: int = H) -> np.ndarray:
    """Inverse of encode_ue_velocity as the daemon applies it (for tests and receipts)."""
    ex = (packed & 0xFFFF).astype(np.uint16)
    ey = (packed >> 16).astype(np.uint16)
    out = np.stack([-decode_ue_velocity_component(ex) * 0.5 * width, decode_ue_velocity_component(ey) * 0.5 * height], -1)
    out[ex == 0] = 0.0
    return out


class Camera:
    """Blender camera at one frame: world matrix (4x4, Z-up), horizontal sensor fit, no shift."""

    def __init__(self, state: dict, width: int = W, height: int = H):
        m = np.asarray(state["matrix_world"], dtype=np.float64)
        if m.shape != (4, 4):
            raise ValueError("matrix_world must be 4x4")
        if str(state.get("sensor_fit", "HORIZONTAL")).upper() not in ("HORIZONTAL", "AUTO"):
            raise ValueError("only horizontal sensor fit is supported")
        if abs(float(state.get("shift_x", 0.0))) > 1e-9 or abs(float(state.get("shift_y", 0.0))) > 1e-9:
            raise ValueError("lens shift is not supported")
        rot = m[:3, :3]
        scale = np.linalg.norm(rot, axis=0)
        self.rot = rot / scale  # columns: camera x (right), y (up), z (backwards) in world space
        self.origin = m[:3, 3]
        self.focal_px = float(state["lens_mm"]) / float(state["sensor_width_mm"]) * width
        self.width, self.height = width, height

    def to_camera(self, p_world: np.ndarray) -> np.ndarray:
        return (p_world - self.origin) @ self.rot  # == R^T (p - c) per pixel

    def planar_depth(self, p_world: np.ndarray) -> np.ndarray:
        return -self.to_camera(p_world)[..., 2]

    def project(self, p_world: np.ndarray) -> np.ndarray:
        pc = self.to_camera(p_world)
        z = -pc[..., 2]
        with np.errstate(divide="ignore", invalid="ignore"):
            x = self.width * 0.5 + self.focal_px * pc[..., 0] / z
            y = self.height * 0.5 - self.focal_px * pc[..., 1] / z
        return np.stack([x, y], -1)


def device_depth(planar_z: np.ndarray, sky: np.ndarray, near_m: float) -> np.ndarray:
    """Reverse-Z device depth near/z in [0, 1]; sky and anything behind the camera -> 0."""
    with np.errstate(divide="ignore", invalid="ignore"):
        d = np.where((planar_z > 0) & ~sky, near_m / planar_z, 0.0)
    return np.clip(d, 0.0, 1.0).astype(np.float32)


def reprojected_motion(position: np.ndarray, sky: np.ndarray, cur: Camera, prev: Camera) -> tuple[np.ndarray, np.ndarray]:
    """Static-scene motion prev_px - cur_px from world positions; returns (mv, valid mask)."""
    pc, pp = cur.project(position), prev.project(position)
    mv = pp - pc
    valid = ~sky & np.isfinite(mv).all(-1) & (cur.planar_depth(position) > 0) & (prev.planar_depth(position) > 0)
    return np.where(valid[..., None], mv, 0.0), valid


# Candidate readings of Blender's 4-channel Vector pass (XYZW, pixels, y up) as prev - cur in y-down pixels.
VECTOR_CONVENTIONS = {
    "xy_prev_minus_cur": lambda v: np.stack([v[..., 0], -v[..., 1]], -1),
    "xy_cur_minus_prev": lambda v: np.stack([-v[..., 0], v[..., 1]], -1),
    "zw_prev_minus_cur": lambda v: np.stack([v[..., 2], -v[..., 3]], -1),
    "zw_cur_minus_prev": lambda v: np.stack([-v[..., 2], v[..., 3]], -1),
}


def motion_error(candidate: np.ndarray, reference: np.ndarray, valid: np.ndarray) -> dict:
    if not valid.any():
        return {"pixels": 0, "median_px": 0.0, "p95_px": 0.0}
    err = np.linalg.norm(candidate[valid] - reference[valid], axis=-1)
    return {"pixels": int(valid.sum()), "median_px": float(np.median(err)), "p95_px": float(np.percentile(err, 95))}


def calibrate_vector_convention(vector: np.ndarray, reference: np.ndarray, valid: np.ndarray) -> tuple[str, dict]:
    """Pick the Vector-pass reading that matches the reprojected motion (median error)."""
    scores = {name: motion_error(fn(vector), reference, valid) for name, fn in VECTOR_CONVENTIONS.items()}
    best = min(scores, key=lambda k: scores[k]["median_px"])
    return best, scores
