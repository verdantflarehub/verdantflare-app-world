from __future__ import annotations

import hashlib
import os
import socket
import struct
import time
from pathlib import Path
from typing import Any, Literal

from pydantic import BaseModel, ConfigDict, Field, model_validator

from .cycles import Camera, CyclesManifest, Digest, Name

DLSS5_WIDTH = 1344
DLSS5_HEIGHT = 768
DLSS5_FRAME_BYTES = DLSS5_WIDTH * DLSS5_HEIGHT * 4


class EnhancedFrame(Camera):
    parent_sha256: Digest
    sha256: Digest
    native_buffers: dict[Name, Digest] = Field(min_length=1)
    input_path: str | None = None


class DLSSManifest(BaseModel):
    model_config = ConfigDict(extra="forbid")
    route: Literal["route_c"]
    runtime_version: Name
    capability: Literal["dlss5_sim2real"]
    mode: Literal["still", "6_cam_bev"]
    purpose: Literal["display_only"]
    frames: list[EnhancedFrame]
    passes: int = Field(default=2, ge=1, le=2)

    @model_validator(mode="after")
    def check_views(self):
        count = 6 if self.mode == "6_cam_bev" else 1
        if len(self.frames) != count or len({f.camera_id for f in self.frames}) != count:
            raise ValueError("incorrect camera coverage")
        return self


def validate_training_manifest(manifest: object) -> CyclesManifest:
    """Validate every training view before handing its manifest to the trainer."""
    return CyclesManifest.model_validate(manifest)


def _eval_dlss5_daemon(
    host: str,
    port: int,
    rgba_bytes: bytes,
    *,
    passes: int = 2,
    intensity: float = 2.0,
    tone: float = 2.0,
    structure: float = 2.0,
    timeout: float = 30.0,
) -> tuple[bytes, float]:
    """Call persistent RTX 5090 dlss5_stream_daemon (nvngx_dlssnr.dll honest_tench).

    Raises ConnectionError/RuntimeError when real DLSS 5 runtime is unavailable;
    never substitutes proxy filters.
    """
    if len(rgba_bytes) != DLSS5_FRAME_BYTES:
        raise ValueError(f"expected {DLSS5_FRAME_BYTES} RGBA bytes, got {len(rgba_bytes)}")
    with socket.create_connection((host, port), timeout=timeout) as sock:
        sock.setsockopt(socket.IPPROTO_TCP, socket.TCP_NODELAY, 1)
        req = struct.pack("<IIfff", passes, 1, intensity, tone, structure)
        sock.sendall(req)
        sock.sendall(rgba_bytes)
        hdr = b""
        while len(hdr) < 8:
            chunk = sock.recv(8 - len(hdr))
            if not chunk:
                raise RuntimeError("dlss5 daemon closed before header")
            hdr += chunk
        gpu_ms, status = struct.unpack("<fI", hdr)
        if status != 0:
            raise RuntimeError(f"dlss5 daemon returned non-zero status={status}")
        buf = bytearray(DLSS5_FRAME_BYTES)
        mv = memoryview(buf)
        got = 0
        while got < DLSS5_FRAME_BYTES:
            n = sock.recv_into(mv[got:])
            if n <= 0:
                raise RuntimeError("dlss5 daemon closed mid-frame")
            got += n
        return bytes(buf), float(gpu_ms)


def run_dlss5_sim2real(manifest: DLSSManifest, out_dir: Path) -> dict[str, Any]:
    """Execute Route C via real RTX 5090 DLSS 5 daemon (display_only, never fed to 3DGS)."""
    import cv2
    import numpy as np

    host = os.environ.get("DLSS5_DAEMON_HOST", "").strip()
    port = int(os.environ.get("DLSS5_DAEMON_PORT", "19502"))
    if not host:
        raise RuntimeError("DLSS5_DAEMON_HOST is not configured; real 5090 DLSS 5 runtime required")

    t0 = time.perf_counter()
    enh_dir = out_dir / "dlss5_enhanced"
    enh_dir.mkdir(parents=True, exist_ok=True)
    outputs: list[dict[str, Any]] = []
    enhanced_imgs: dict[str, Any] = {}

    for frame in manifest.frames:
        if not frame.input_path:
            raise RuntimeError(f"input_path missing for DLSS 5 camera {frame.camera_id}")
        in_path = Path(frame.input_path)
        bgr = cv2.imread(str(in_path))
        if bgr is None:
            raise RuntimeError(f"failed to read input frame: {in_path}")
        if bgr.shape[1] != DLSS5_WIDTH or bgr.shape[0] != DLSS5_HEIGHT:
            bgr = cv2.resize(bgr, (DLSS5_WIDTH, DLSS5_HEIGHT), interpolation=cv2.INTER_LINEAR)
        rgba = np.ascontiguousarray(cv2.cvtColor(bgr, cv2.COLOR_BGR2RGBA))
        out_rgba_bytes, gpu_ms = _eval_dlss5_daemon(host, port, rgba.tobytes(), passes=manifest.passes)
        out_rgba = np.frombuffer(out_rgba_bytes, dtype=np.uint8).reshape((DLSS5_HEIGHT, DLSS5_WIDTH, 4))
        out_bgr = cv2.cvtColor(out_rgba, cv2.COLOR_RGBA2BGR)
        delta_px = float(np.mean(np.abs(out_bgr.astype(np.int16) - bgr.astype(np.int16))))
        out_file = enh_dir / f"{frame.camera_id}_dlss5.png"
        cv2.imwrite(str(out_file), out_bgr)
        raw_bytes = out_file.read_bytes()
        outputs.append({
            "camera_id": frame.camera_id,
            "parent_sha256": frame.parent_sha256,
            "path": str(out_file),
            "size": len(raw_bytes),
            "sha256": hashlib.sha256(raw_bytes).hexdigest(),
            "gpu_ms": round(gpu_ms, 2),
            "delta_pixel": round(delta_px, 2),
        })
        enhanced_imgs[frame.camera_id] = out_bgr

    bev_grid_path = ""
    if manifest.mode == "6_cam_bev":
        tw, th = 640, 366
        grid = np.zeros((th * 2, tw * 3, 3), dtype=np.uint8)
        for idx, frame in enumerate(manifest.frames[:6]):
            r, c = divmod(idx, 3)
            tile = cv2.resize(enhanced_imgs[frame.camera_id], (tw, th), interpolation=cv2.INTER_AREA)
            grid[r * th:(r + 1) * th, c * tw:(c + 1) * tw] = tile
        grid_file = out_dir / "6cam_bev_dlss5.png"
        cv2.imwrite(str(grid_file), grid)
        bev_grid_path = str(grid_file)

    return {
        "engine_version": f"DLSS5-honest_tench-{manifest.runtime_version}",
        "purpose": "display_only",
        "mode": manifest.mode,
        "elapsed_sec": round(time.perf_counter() - t0, 3),
        "frames": outputs,
        "bev_grid_path": bev_grid_path,
    }
