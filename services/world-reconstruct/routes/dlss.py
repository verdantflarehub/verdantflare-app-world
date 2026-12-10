from __future__ import annotations

import hashlib
import json
import os
import re
import socket
import struct
import time
from pathlib import Path
from typing import Any, Literal

from pydantic import BaseModel, ConfigDict, Field, FiniteFloat, model_validator

from .cycles import Camera, CyclesManifest, Digest, Name

DLSS5_WIDTH = 1344
DLSS5_HEIGHT = 768
DLSS5_FRAME_BYTES = DLSS5_WIDTH * DLSS5_HEIGHT * 4
DLSS5_STAGE_WIDTH = 1920
DLSS5_STAGE_HEIGHT = 1080
DLSS5_STAGE_FRAME_BYTES = DLSS5_STAGE_WIDTH * DLSS5_STAGE_HEIGHT * 4
DLSS5_V2_MAGIC = 0x35444656  # b"VFD5"


class EnhancedFrame(Camera):
    parent_sha256: Digest
    sha256: Digest
    native_buffers: dict[Name, Digest] = Field(min_length=1)
    input_path: str | None = None
    frame_id: int | None = Field(default=None, ge=0)
    enabled: bool = True
    preset: Literal["honest_tench"] = "honest_tench"
    passes: int | None = Field(default=None, ge=1, le=2)
    intensity: FiniteFloat = Field(default=2.0, ge=0.0, le=4.0)
    local_tone: FiniteFloat = Field(default=2.0, ge=0.0, le=4.0)
    local_structure: FiniteFloat = Field(default=2.0, ge=0.0, le=4.0)
    history_reset: int = Field(default=0, ge=0, le=1)


class EnhancerTrackEntry(BaseModel):
    model_config = ConfigDict(extra="forbid")
    frame_id: int = Field(ge=0)
    enabled: bool = True
    preset: Literal["honest_tench"] = "honest_tench"
    passes: int = Field(default=1, ge=1, le=2)
    intensity: FiniteFloat = Field(default=1.0, ge=0.0, le=4.0)
    local_tone: FiniteFloat = Field(default=0.0, ge=0.0, le=4.0)
    local_structure: FiniteFloat = Field(default=0.0, ge=0.0, le=4.0)
    history_reset: int = Field(default=0, ge=0, le=1)


class DLSSManifest(BaseModel):
    model_config = ConfigDict(extra="forbid")
    route: Literal["route_c"]
    runtime_version: Name
    capability: Literal["dlss5_sim2real"]
    mode: Literal["still", "6_cam_bev", "take_sequence"]
    purpose: Literal["display_only"]
    frames: list[EnhancedFrame]
    passes: int = Field(default=2, ge=1, le=2)
    width: int | None = Field(default=None, ge=64, le=4096)
    height: int | None = Field(default=None, ge=64, le=4096)
    take_id: Name | None = None
    enhancer_track: list[EnhancerTrackEntry] | None = None

    @model_validator(mode="after")
    def check_views(self):
        if self.mode == "take_sequence":
            resolved_w = DLSS5_STAGE_WIDTH if self.width is None else self.width
            resolved_h = DLSS5_STAGE_HEIGHT if self.height is None else self.height
            if (resolved_w, resolved_h) != (DLSS5_STAGE_WIDTH, DLSS5_STAGE_HEIGHT):
                raise ValueError("mode=take_sequence requires locked 1920x1080 native resolution")
            self.width = resolved_w
            self.height = resolved_h
            if not self.frames:
                raise ValueError("mode=take_sequence requires at least 1 frame")
            if len({f.camera_id for f in self.frames}) != len(self.frames):
                raise ValueError("incorrect camera coverage: duplicate camera_id in take_sequence")
            for idx, f in enumerate(self.frames):
                if not re.fullmatch(r"[A-Za-z0-9._-]+", f.camera_id):
                    raise ValueError(f"invalid camera_id: {f.camera_id!r}")
                if f.frame_id is None:
                    f.frame_id = idx
                elif f.frame_id != idx:
                    raise ValueError(f"mode=take_sequence requires contiguous frame_id 0..N-1 (got {f.frame_id} at {idx})")
            if self.enhancer_track is not None:
                if len(self.enhancer_track) != len(self.frames):
                    raise ValueError("enhancer_track length must match frames length")
                for idx, entry in enumerate(self.enhancer_track):
                    if entry.frame_id != idx:
                        raise ValueError(f"enhancer_track frame_id mismatch at {idx}: got {entry.frame_id}")
                    target = self.frames[idx]
                    target.enabled = entry.enabled
                    target.preset = entry.preset
                    target.passes = entry.passes
                    target.intensity = entry.intensity
                    target.local_tone = entry.local_tone
                    target.local_structure = entry.local_structure
                    target.history_reset = entry.history_reset
            return self

        resolved_w = DLSS5_WIDTH if self.width is None else self.width
        resolved_h = DLSS5_HEIGHT if self.height is None else self.height
        if (resolved_w, resolved_h) != (DLSS5_WIDTH, DLSS5_HEIGHT):
            raise ValueError(f"mode={self.mode} requires {DLSS5_WIDTH}x{DLSS5_HEIGHT} resolution")
        self.width = resolved_w
        self.height = resolved_h
        if self.enhancer_track is not None:
            raise ValueError(f"enhancer_track is only supported for mode=take_sequence (got {self.mode})")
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
    width: int = DLSS5_WIDTH,
    height: int = DLSS5_HEIGHT,
    passes: int = 2,
    intensity: float = 2.0,
    tone: float = 2.0,
    structure: float = 2.0,
    history_reset: int = 0,
    protocol: Literal["v1", "v2"] = "v1",
    timeout: float = 30.0,
) -> tuple[bytes, float]:
    """Call persistent RTX 5090 dlss5_stream_daemon (nvngx_dlssnr.dll honest_tench).

    Raises ConnectionError/RuntimeError when real DLSS 5 runtime is unavailable;
    never substitutes proxy filters.
    """
    frame_bytes = width * height * 4
    if len(rgba_bytes) != frame_bytes:
        raise ValueError(f"expected {frame_bytes} RGBA bytes ({width}x{height}), got {len(rgba_bytes)}")
    with socket.create_connection((host, port), timeout=timeout) as sock:
        sock.setsockopt(socket.IPPROTO_TCP, socket.TCP_NODELAY, 1)
        if protocol == "v2":
            req = struct.pack(
                "<IIIIIfffII",
                DLSS5_V2_MAGIC,
                width,
                height,
                passes,
                1,
                float(intensity),
                float(tone),
                float(structure),
                int(history_reset),
                1 if passes == 2 else 0,
            )
        else:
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
        buf = bytearray(frame_bytes)
        mv = memoryview(buf)
        got = 0
        while got < frame_bytes:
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
    is_seq = manifest.mode == "take_sequence"
    any_enabled = any(f.enabled for f in manifest.frames) if is_seq else True
    if any_enabled and not host:
        raise RuntimeError("DLSS5_DAEMON_HOST is not configured; real 5090 DLSS 5 runtime required")

    target_w = manifest.width or (DLSS5_STAGE_WIDTH if is_seq else DLSS5_WIDTH)
    target_h = manifest.height or (DLSS5_STAGE_HEIGHT if is_seq else DLSS5_HEIGHT)

    t0 = time.perf_counter()
    enh_dir = out_dir / "dlss5_enhanced"
    enh_dir.mkdir(parents=True, exist_ok=True)
    outputs: list[dict[str, Any]] = []
    enhanced_imgs: dict[str, Any] = {}
    prev_disabled = False

    for idx, frame in enumerate(manifest.frames):
        if not frame.input_path:
            raise RuntimeError(f"input_path missing for DLSS 5 camera {frame.camera_id}")
        in_path = Path(frame.input_path)
        bgr = cv2.imread(str(in_path))
        if bgr is None:
            raise RuntimeError(f"failed to read input frame: {in_path}")
        if bgr.shape[1] != target_w or bgr.shape[0] != target_h:
            if is_seq:
                raise RuntimeError(
                    f"take_sequence requires native {target_w}x{target_h} input frame, got {bgr.shape[1]}x{bgr.shape[0]}"
                )
            bgr = cv2.resize(bgr, (target_w, target_h), interpolation=cv2.INTER_LINEAR)

        frame_enabled = frame.enabled if is_seq else True
        frame_passes = int(frame.passes or manifest.passes)
        eff_reset = int(frame.history_reset or (1 if prev_disabled else 0)) if is_seq else 0

        if frame_enabled:
            rgba = np.ascontiguousarray(cv2.cvtColor(bgr, cv2.COLOR_BGR2RGBA))
            out_rgba_bytes, gpu_ms = _eval_dlss5_daemon(
                host,
                port,
                rgba.tobytes(),
                width=target_w,
                height=target_h,
                passes=frame_passes,
                intensity=float(frame.intensity),
                tone=float(frame.local_tone),
                structure=float(frame.local_structure),
                history_reset=eff_reset,
                protocol="v2" if is_seq else "v1",
            )
            out_rgba = np.frombuffer(out_rgba_bytes, dtype=np.uint8).reshape((target_h, target_w, 4))
            out_bgr = cv2.cvtColor(out_rgba, cv2.COLOR_RGBA2BGR)
            delta_px = float(np.mean(np.abs(out_bgr.astype(np.int16) - bgr.astype(np.int16))))
            prev_disabled = False
        else:
            out_bgr = bgr.copy()
            gpu_ms = 0.0
            delta_px = 0.0
            prev_disabled = True

        out_file = enh_dir / f"{frame.camera_id}_dlss5.png"
        cv2.imwrite(str(out_file), out_bgr)
        raw_bytes = out_file.read_bytes()
        item: dict[str, Any] = {
            "camera_id": frame.camera_id,
            "parent_sha256": frame.parent_sha256,
            "path": str(out_file),
            "size": len(raw_bytes),
            "sha256": hashlib.sha256(raw_bytes).hexdigest(),
            "gpu_ms": round(gpu_ms, 2),
            "delta_pixel": round(delta_px, 2),
        }
        if is_seq:
            item.update({
                "frame_id": frame.frame_id if frame.frame_id is not None else idx,
                "width": target_w,
                "height": target_h,
                "applied_enhancer": frame_enabled,
                "applied_passes": frame_passes if frame_enabled else 0,
                "intensity": float(frame.intensity) if frame_enabled else 0.0,
                "local_tone": float(frame.local_tone) if frame_enabled else 0.0,
                "pass2_local_tone": 0.0 if (frame_enabled and frame_passes == 2) else None,
                "local_structure": float(frame.local_structure) if frame_enabled else 0.0,
                "history_reset": eff_reset if frame_enabled else 0,
            })
        outputs.append(item)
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

    receipt_path = ""
    if is_seq:
        receipt_file = out_dir / "take_sequence_receipt.json"
        receipt_file.write_bytes(
            json.dumps(
                {
                    "schema_version": "dlss5-take-sequence-receipt/v1",
                    "take_id": manifest.take_id or "",
                    "engine_version": f"DLSS5-honest_tench-{manifest.runtime_version}",
                    "purpose": "display_only",
                    "width": target_w,
                    "height": target_h,
                    "frame_count": len(outputs),
                    "enhanced_frame_count": sum(1 for item in outputs if item.get("applied_enhancer")),
                    "frames": outputs,
                },
                ensure_ascii=False,
                sort_keys=True,
                indent=2,
            ).encode("utf-8")
        )
        receipt_path = str(receipt_file)

    res: dict[str, Any] = {
        "engine_version": f"DLSS5-honest_tench-{manifest.runtime_version}",
        "purpose": "display_only",
        "mode": manifest.mode,
        "width": target_w,
        "height": target_h,
        "elapsed_sec": round(time.perf_counter() - t0, 3),
        "frames": outputs,
        "bev_grid_path": bev_grid_path,
    }
    if is_seq:
        res["receipt_path"] = receipt_path
    return res
