"""Standard Niantic SPZ v2 encoder and strict byte-level decoder/verifier (16 + 19*N for sh_degree=0)."""
from __future__ import annotations

import gzip
import hashlib
import struct
from pathlib import Path
from typing import Any

import numpy as np

SPZ_MAGIC = 0x5053474E
SPZ_VERSION = 2
V12_MAX_SPZ_BYTES = 128 * 1024 * 1024


def encode_gaussians_to_spz_v2(
    xyz: np.ndarray,
    opacities_01: np.ndarray,
    rgb_01: np.ndarray,
    log_scales: np.ndarray,
    quats_wxyz: np.ndarray,
    spz_path: Path,
    *,
    fractional_bits: int = 12,
) -> dict[str, Any]:
    """Encode metric glTF Y-Up Gaussians into complete Niantic SPZ v2 (header 16B + 19B/point)."""
    xyz = np.asarray(xyz, dtype=np.float32).reshape(-1, 3)
    n = len(xyz)
    if n <= 0:
        raise ValueError("cannot encode empty Gaussian set")

    alphas_u8 = np.clip(np.round(np.clip(opacities_01, 0.0, 1.0) * 255.0), 0, 255).astype(np.uint8).reshape(n)
    colors_u8 = np.clip(np.round(np.clip(rgb_01, 0.0, 1.0) * 255.0), 0, 255).astype(np.uint8).reshape(n, 3)
    scales_u8 = np.clip(np.round((np.asarray(log_scales, dtype=np.float32).reshape(n, 3) + 10.0) * 16.0), 0, 255).astype(np.uint8)

    q = np.asarray(quats_wxyz, dtype=np.float32).reshape(n, 4).copy()
    qn = np.linalg.norm(q, axis=-1, keepdims=True)
    q = np.where(qn > 1e-8, q / np.maximum(qn, 1e-8), np.array([1.0, 0.0, 0.0, 0.0], dtype=np.float32))
    q[q[:, 0] < 0] *= -1.0
    rot_u8 = np.clip(np.round(q[:, 1:4] * 127.5 + 127.5), 0, 255).astype(np.uint8)

    scale_fp = float(1 << fractional_bits)
    pos_q = np.clip(np.round(xyz * scale_fp), -(1 << 23), (1 << 23) - 1).astype(np.int32).astype(np.uint32)
    pos_bytes = np.stack(
        [(pos_q & 0xFF).astype(np.uint8), ((pos_q >> 8) & 0xFF).astype(np.uint8), ((pos_q >> 16) & 0xFF).astype(np.uint8)],
        axis=-1,
    ).reshape(-1).tobytes()

    header = struct.pack("<IIIBBBB", SPZ_MAGIC, SPZ_VERSION, n, 0, fractional_bits, 0, 0)
    raw = (
        header
        + pos_bytes
        + alphas_u8.tobytes()
        + colors_u8.reshape(-1).tobytes()
        + scales_u8.reshape(-1).tobytes()
        + rot_u8.reshape(-1).tobytes()
    )
    compressed = gzip.compress(raw, compresslevel=6)
    if len(compressed) > V12_MAX_SPZ_BYTES:
        raise ValueError(f"PACKAGE_SIZE_EXCEEDED: {len(compressed)}")

    spz_path.parent.mkdir(parents=True, exist_ok=True)
    spz_path.write_bytes(compressed)
    return {
        "exported_gaussians": n,
        "spz_bytes": len(compressed),
        "raw_bytes": len(raw),
        "sha256": hashlib.sha256(compressed).hexdigest(),
    }


def decode_and_verify_spz_v2(spz_path: Path) -> dict[str, Any]:
    """Strictly verify SPZ v2 gzip payload and decode header + attribute byte lengths."""
    compressed = spz_path.read_bytes()
    if len(compressed) > V12_MAX_SPZ_BYTES:
        raise ValueError(f"PACKAGE_SIZE_EXCEEDED: {len(compressed)}")
    raw = gzip.decompress(compressed)
    if len(raw) < 16:
        raise ValueError("SPZ_TRUNCATED_HEADER")
    magic, version, n, sh_degree, frac_bits, flags, _reserved = struct.unpack_from("<IIIBBBB", raw, 0)
    if magic != SPZ_MAGIC or version != SPZ_VERSION:
        raise ValueError(f"SPZ_INVALID_HEADER: magic={hex(magic)} version={version}")
    if n <= 0:
        raise ValueError("SPZ_ZERO_GAUSSIANS")
    sh_dim = {0: 0, 1: 9, 2: 24, 3: 45}.get(sh_degree)
    if sh_dim is None:
        raise ValueError(f"SPZ_UNSUPPORTED_SH_DEGREE: {sh_degree}")
    expected_len = 16 + n * (9 + 1 + 3 + 3 + 3 + sh_dim)
    if len(raw) != expected_len:
        raise ValueError(f"SPZ_TRUNCATED_BODY: expected={expected_len} actual={len(raw)}")
    return {
        "decodable": True,
        "version": version,
        "gaussians": n,
        "sh_degree": sh_degree,
        "fractional_bits": frac_bits,
        "flags": flags,
        "compressed_bytes": len(compressed),
        "raw_bytes": len(raw),
    }
