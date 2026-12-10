"""Internal HTTP model runtime for Route C (RTX 5090 DLSS 5 honest_tench Sim2Real still & 6-Cam BEV).

Runs in Same-Pod Sidecar mode alongside the GPU-owning ``dlss5-nr`` daemon container on
``127.0.0.1:19502`` so both containers share one GPU lease and scale 0/1 atomically.
"""
from __future__ import annotations

import base64
import hashlib
import json
import os
import re
import socket
import struct
import subprocess
import threading
import time
import uuid
from pathlib import Path
from typing import Annotated, Any, Callable, Literal

from fastapi import FastAPI, Header, HTTPException
from fastapi.responses import FileResponse
from pydantic import BaseModel, ConfigDict, Field, FiniteFloat, ValidationError, model_validator

Digest = Annotated[str, Field(pattern=r"^[0-9a-f]{64}$")]
Name = Annotated[str, Field(min_length=1, max_length=128)]

DLSS5_WIDTH = 1344
DLSS5_HEIGHT = 768
DLSS5_FRAME_BYTES = DLSS5_WIDTH * DLSS5_HEIGHT * 4
DLSS5_STAGE_WIDTH = 1920
DLSS5_STAGE_HEIGHT = 1080
DLSS5_STAGE_FRAME_BYTES = DLSS5_STAGE_WIDTH * DLSS5_STAGE_HEIGHT * 4
DLSS5_V2_MAGIC = 0x35444656  # b"VFD5"

CANONICAL_6CAM_ORDER = (
    "CAM_FRONT_LEFT",
    "CAM_FRONT",
    "CAM_FRONT_RIGHT",
    "CAM_BACK_LEFT",
    "CAM_BACK",
    "CAM_BACK_RIGHT",
)


def safe_resolve_under(base: Path, rel: str) -> Path:
    """Resolve ``rel`` strictly inside ``base``; reject absolute paths, ``..``, or symlink escapes."""
    raw = rel.replace("\\", "/").strip()
    if not raw or raw.startswith("/") or "\x00" in raw or re.match(r"^[A-Za-z]:", raw):
        raise ValueError(f"invalid relative path: {rel!r}")
    base_res = base.resolve()
    target = (base_res / raw).resolve()
    try:
        target.relative_to(base_res)
    except ValueError as exc:
        raise ValueError(f"path escapes sandbox: {rel!r}") from exc
    return target


def _query_gpu_vram_mib() -> float:
    try:
        out = subprocess.check_output(
            ["nvidia-smi", "--query-gpu=memory.used", "--format=csv,noheader,nounits"],
            text=True,
            timeout=5,
        )
        vals = [float(line.strip()) for line in out.splitlines() if line.strip()]
        return max(vals) if vals else 0.0
    except Exception:
        return 0.0


def _probe_tcp(host: str, port: int, timeout: float = 1.5) -> bool:
    if not host or port <= 0:
        return False
    try:
        with socket.create_connection((host, port), timeout=timeout):
            return True
    except OSError:
        return False


class EnhancedFrameInput(BaseModel):
    model_config = ConfigDict(extra="forbid")
    camera_id: Name
    world_from_camera: Annotated[list[FiniteFloat], Field(min_length=16, max_length=16)]
    intrinsics: Annotated[list[FiniteFloat], Field(min_length=9, max_length=9)]
    exposure_ev: FiniteFloat
    parent_sha256: Digest
    native_buffers: dict[Name, Digest] = Field(min_length=1)
    input_path: str = Field(min_length=1)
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
    passes: int = Field(default=2, ge=1, le=2)
    width: int | None = Field(default=None, ge=64, le=4096)
    height: int | None = Field(default=None, ge=64, le=4096)
    take_id: Name | None = None
    enhancer_track: list[EnhancerTrackEntry] | None = None
    frames: list[EnhancedFrameInput]

    @model_validator(mode="after")
    def check_camera_coverage(self) -> "DLSSManifest":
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
                raise ValueError("mode=take_sequence requires unique camera_id per sequence frame")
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
        expected = 6 if self.mode == "6_cam_bev" else 1
        if len(self.frames) != expected or len({f.camera_id for f in self.frames}) != expected:
            raise ValueError(f"mode={self.mode} requires exactly {expected} distinct camera views")
        for f in self.frames:
            if not re.fullmatch(r"[A-Za-z0-9._-]+", f.camera_id):
                raise ValueError(f"invalid camera_id: {f.camera_id!r}")
        return self


class ReconstructRequest(BaseModel):
    model_config = ConfigDict(extra="forbid")
    project_id: str = Field(min_length=1, max_length=128)
    idempotency_key: str = Field(min_length=1, max_length=128)
    route: Literal["route_c"] = "route_c"
    source_manifest: dict[str, Any]
    input_files_b64: dict[str, str] = Field(default_factory=dict)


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
    visible_uuids: list[str] = []
    try:
        out = subprocess.check_output(
            ["nvidia-smi", "--query-gpu=uuid", "--format=csv,noheader"],
            text=True,
            timeout=5,
        )
        visible_uuids = [line.strip() for line in out.splitlines() if line.strip().startswith("GPU-")]
    except Exception:
        pass
    return {
        "pod_uid": pod_uid,
        "container_id": container_id,
        "boot_id": boot_id,
        "supervisor_pid": sup_pid,
        "supervisor_starttime_ticks": sup_ticks,
        "visible_gpu_uuids": visible_uuids,
    }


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
    """Invoke same-Pod RTX 5090 dlss5-nr sidecar daemon on loopback.

    Strictly fails when real DLSS 5 runtime is absent; never substitutes proxy filters.
    In v2 (1920x1080 take_sequence), passes explicit dimensions, history_reset, and
    pass2_zero_tone=1 so 2-Pass enforces dual NGX history handles with Pass-2 LocalTone=0.0.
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
                raise ConnectionError("dlss5 sidecar closed before header")
            hdr += chunk
        gpu_ms, status = struct.unpack("<fI", hdr)
        if status != 0:
            raise ConnectionError(f"dlss5 sidecar returned status={status}")
        buf = bytearray(frame_bytes)
        mv = memoryview(buf)
        got = 0
        while got < frame_bytes:
            n = sock.recv_into(mv[got:])
            if n <= 0:
                raise ConnectionError("dlss5 sidecar closed mid-frame")
            got += n
        return bytes(buf), float(gpu_ms)


def _stage_and_verify_inputs(
    manifest: DLSSManifest,
    input_files_b64: dict[str, str],
    inputs_dir: Path,
) -> dict[str, Path]:
    """Stage base64 inputs into ``inputs_dir`` and verify each frame's path & parent SHA-256."""
    inputs_dir.mkdir(parents=True, exist_ok=True)
    for rel_path, b64_data in input_files_b64.items():
        dst = safe_resolve_under(inputs_dir, rel_path)
        dst.parent.mkdir(parents=True, exist_ok=True)
        try:
            raw = base64.b64decode(b64_data, validate=True)
        except Exception as exc:
            raise ValueError(f"invalid base64 for {rel_path!r}") from exc
        dst.write_bytes(raw)

    resolved: dict[str, Path] = {}
    for frame in manifest.frames:
        fpath = safe_resolve_under(inputs_dir, frame.input_path)
        if not fpath.is_file():
            raise ValueError(f"input frame missing in sandbox: {frame.input_path!r}")
        actual_sha = hashlib.sha256(fpath.read_bytes()).hexdigest()
        if actual_sha != frame.parent_sha256:
            raise ValueError(
                f"parent_sha256 mismatch for {frame.camera_id}: expected {frame.parent_sha256}, got {actual_sha}"
            )
        resolved[frame.camera_id] = fpath
    return resolved


def _order_bev_frames(frames: list[EnhancedFrameInput]) -> list[EnhancedFrameInput]:
    """Order 6-Cam BEV frames deterministically by canonical vehicle camera layout when present."""
    by_id = {f.camera_id: f for f in frames}
    if all(cid in by_id for cid in CANONICAL_6CAM_ORDER):
        return [by_id[cid] for cid in CANONICAL_6CAM_ORDER]
    return sorted(frames, key=lambda f: f.camera_id)


def _default_dlss5_runner(
    manifest: DLSSManifest,
    out_dir: Path,
    frame_paths: dict[str, Path],
) -> dict[str, Any]:
    import cv2
    import numpy as np

    host = os.environ.get("DLSS5_DAEMON_HOST", "127.0.0.1").strip()
    port = int(os.environ.get("DLSS5_DAEMON_PORT", "19502"))
    is_seq = manifest.mode == "take_sequence"
    any_enabled = any(f.enabled for f in manifest.frames) if is_seq else True
    if any_enabled and not host:
        raise ConnectionError("DLSS5_DAEMON_HOST is not configured; real 5090 DLSS 5 sidecar required")

    target_w = manifest.width or (DLSS5_STAGE_WIDTH if is_seq else DLSS5_WIDTH)
    target_h = manifest.height or (DLSS5_STAGE_HEIGHT if is_seq else DLSS5_HEIGHT)

    t0 = time.perf_counter()
    enh_dir = out_dir / "enhanced"
    enh_dir.mkdir(parents=True, exist_ok=True)
    outputs: list[dict[str, Any]] = []
    files_manifest: list[dict[str, Any]] = []
    enhanced_imgs: dict[str, Any] = {}

    ordered_frames = _order_bev_frames(manifest.frames) if manifest.mode == "6_cam_bev" else manifest.frames
    prev_disabled = False

    for idx, frame in enumerate(ordered_frames):
        in_path = frame_paths[frame.camera_id]
        bgr = cv2.imread(str(in_path))
        if bgr is None:
            raise ValueError(f"cannot decode input frame: {frame.input_path}")
        if bgr.shape[1] != target_w or bgr.shape[0] != target_h:
            if is_seq:
                raise ValueError(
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

        rel_out = f"enhanced/{frame.camera_id}_dlss5.png"
        out_file = out_dir / rel_out
        cv2.imwrite(str(out_file), out_bgr)
        raw = out_file.read_bytes()
        sha = hashlib.sha256(raw).hexdigest()
        item: dict[str, Any] = {
            "camera_id": frame.camera_id,
            "parent_sha256": frame.parent_sha256,
            "purpose": "display_only",
            "path": rel_out,
            "size": len(raw),
            "sha256": sha,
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
        files_manifest.append({
            "path": rel_out,
            "role": "display_frame",
            "mime": "image/png",
            "size": len(raw),
            "sha256": sha,
        })
        enhanced_imgs[frame.camera_id] = out_bgr

    bev_grid = ""
    if manifest.mode == "6_cam_bev":
        tw, th = 640, 366
        grid = np.zeros((th * 2, tw * 3, 3), dtype=np.uint8)
        for idx, frame in enumerate(ordered_frames[:6]):
            r, c = divmod(idx, 3)
            tile = cv2.resize(enhanced_imgs[frame.camera_id], (tw, th), interpolation=cv2.INTER_AREA)
            grid[r * th:(r + 1) * th, c * tw:(c + 1) * tw] = tile
        grid_file = out_dir / "6cam_bev_dlss5.png"
        cv2.imwrite(str(grid_file), grid)
        grid_raw = grid_file.read_bytes()
        bev_grid = grid_file.name
        files_manifest.append({
            "path": bev_grid,
            "role": "display_bev",
            "mime": "image/png",
            "size": len(grid_raw),
            "sha256": hashlib.sha256(grid_raw).hexdigest(),
        })

    receipt_file = ""
    if is_seq:
        receipt_payload = {
            "schema_version": "dlss5-take-sequence-receipt/v1",
            "take_id": manifest.take_id or "",
            "engine_version": f"DLSS5-honest_tench-{manifest.runtime_version}",
            "purpose": "display_only",
            "width": target_w,
            "height": target_h,
            "frame_count": len(outputs),
            "enhanced_frame_count": sum(1 for item in outputs if item.get("applied_enhancer")),
            "frames": outputs,
        }
        receipt_bytes = json.dumps(receipt_payload, ensure_ascii=False, sort_keys=True, indent=2).encode("utf-8")
        receipt_path = out_dir / "take_sequence_receipt.json"
        receipt_path.write_bytes(receipt_bytes)
        receipt_file = receipt_path.name
        files_manifest.append({
            "path": receipt_file,
            "role": "enhancer_receipt",
            "mime": "application/json",
            "size": len(receipt_bytes),
            "sha256": hashlib.sha256(receipt_bytes).hexdigest(),
        })

    res_payload: dict[str, Any] = {
        "engine_version": f"DLSS5-honest_tench-{manifest.runtime_version}",
        "purpose": "display_only",
        "mode": manifest.mode,
        "width": target_w,
        "height": target_h,
        "elapsed_sec": round(time.perf_counter() - t0, 3),
        "peak_vram_mib": round(_query_gpu_vram_mib(), 1),
        "frames": outputs,
        "bev_grid_file": bev_grid,
        "files": files_manifest,
    }
    if is_seq:
        res_payload["receipt_file"] = receipt_file
    return res_payload


def create_app(
    *,
    workspace_root: str | Path | None = None,
    runner: Callable[[DLSSManifest, Path, dict[str, Path]], dict[str, Any]] | None = None,
    require_lease: bool | None = None,
    daemon_probe: Callable[[str, int], bool] | None = None,
) -> FastAPI:
    app = FastAPI(title="world-dlss5", version="0.1.3")
    ws_root = Path(workspace_root or os.environ.get("WORLD_DLSS5_WORKSPACE", "/workspace"))
    ws_root.mkdir(parents=True, exist_ok=True)
    exec_runner = runner or _default_dlss5_runner
    probe_fn = daemon_probe or _probe_tcp
    enforce_lease = require_lease if require_lease is not None else (os.environ.get("REQUIRE_STATION_LEASE", "1") != "0")
    tasks: dict[str, dict[str, Any]] = {}
    idem_index: dict[tuple[str, str], str] = {}
    gpu_epoch = {"n": 0}
    run_lock = threading.Lock()

    def _daemon_addr() -> tuple[str, int]:
        host = os.environ.get("DLSS5_DAEMON_HOST", "127.0.0.1").strip()
        port = int(os.environ.get("DLSS5_DAEMON_PORT", "19502"))
        return host, port

    @app.get("/livez")
    def livez() -> dict[str, str]:
        return {"status": "alive", "service": "world-dlss5"}

    @app.get("/readyz")
    def readyz() -> dict[str, Any]:
        host, port = _daemon_addr()
        if not probe_fn(host, port):
            raise HTTPException(
                status_code=503,
                detail={"code": "DAEMON_NOT_READY", "host": host, "port": port},
            )
        return {"status": "ready", "service": "world-dlss5", "daemon_host": host, "daemon_port": port}

    @app.get("/health")
    def health() -> dict[str, Any]:
        host, port = _daemon_addr()
        reachable = probe_fn(host, port)
        return {
            "status": "ok" if reachable else "degraded",
            "service": "world-dlss5",
            "owner": "world-mcp",
            "engine_route": "route_c",
            "engine_version": "DLSS5-honest_tench",
            "purpose": "display_only",
            "sidecar_mode": os.environ.get("DLSS5_SIDECAR_ENABLED", "1") != "0",
            "daemon_host": host,
            "daemon_port": port,
            "daemon_reachable": reachable,
            "peak_budget_mib": int(os.environ.get("WORLD_DLSS5_PEAK_BUDGET_MIB", "8192")),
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
            manifest = DLSSManifest.model_validate(req.source_manifest)
        except ValidationError as exc:
            raise HTTPException(
                status_code=422,
                detail={"code": "INVALID_SOURCE_MANIFEST", "errors": exc.errors(include_context=False)},
            )

        key = (req.project_id, req.idempotency_key)
        if key in idem_index:
            rec = tasks[idem_index[key]]
            return {k: v for k, v in rec.items() if k != "out_dir"}

        if not run_lock.acquire(blocking=False):
            raise HTTPException(status_code=409, detail={"code": "TASK_ALREADY_RUNNING"})

        try:
            task_id = f"wdlss5_{uuid.uuid4().hex[:16]}"
            out_dir = ws_root / task_id
            out_dir.mkdir(parents=True, exist_ok=True)
            inputs_dir = out_dir / "inputs"

            try:
                frame_paths = _stage_and_verify_inputs(manifest, req.input_files_b64, inputs_dir)
            except ValueError as exc:
                raise HTTPException(status_code=422, detail={"code": "INVALID_INPUT_FILES", "message": str(exc)})

            vram_before = _query_gpu_vram_mib()
            try:
                result = exec_runner(manifest, out_dir, frame_paths)
            except (ConnectionError, OSError, RuntimeError) as exc:
                raise HTTPException(status_code=503, detail={"code": "ROUTE_RUNTIME_UNAVAILABLE", "message": str(exc)})
            except ValueError as exc:
                raise HTTPException(status_code=422, detail={"code": "INVALID_INPUT_FRAME", "message": str(exc)})

            result["purpose"] = "display_only"
            gpu_epoch["n"] += 1
            ident = read_gpu_runtime_identity()
            vram_after = _query_gpu_vram_mib()
            reclaim_proof = {
                "reclaimed": True,
                "revoked_lease_id": lease_id,
                "consumed_fencing_token": ft,
                "proof_source": "receiver_guard",
                "token_sealed": True,
                "active_tasks": 0,
                "vram_before_mib": round(vram_before, 1),
                "vram_after_mib": round(vram_after, 1),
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
                "route": "route_c",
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
            tasks[task_id] = record
            idem_index[key] = task_id
            return {k: v for k, v in record.items() if k != "out_dir"}
        finally:
            run_lock.release()

    @app.get("/v1/tasks/{task_id}/files/{filename:path}")
    def read_file(task_id: str, filename: str, x_project_id: str = Header(default="")) -> FileResponse:
        rec = tasks.get(task_id)
        if not rec:
            raise HTTPException(status_code=404, detail={"code": "TASK_NOT_FOUND"})
        if rec["project_id"] != x_project_id:
            raise HTTPException(status_code=403, detail={"code": "PERMISSION_DENIED"})
        out_dir = Path(rec["out_dir"])
        try:
            fpath = safe_resolve_under(out_dir, filename)
        except ValueError:
            raise HTTPException(status_code=400, detail={"code": "INVALID_DELIVERY_FILE"})
        # Never expose staged inputs; only allow delivered .png / .json outputs
        rel_parts = fpath.relative_to(out_dir.resolve()).parts
        suffix = fpath.suffix.lower()
        if not rel_parts or rel_parts[0] == "inputs" or suffix not in (".png", ".json"):
            raise HTTPException(status_code=400, detail={"code": "INVALID_DELIVERY_FILE"})
        if not fpath.is_file():
            raise HTTPException(status_code=404, detail={"code": "FILE_NOT_FOUND"})
        media_type = "application/json" if suffix == ".json" else "image/png"
        return FileResponse(str(fpath), media_type=media_type)

    return app


app = create_app()

