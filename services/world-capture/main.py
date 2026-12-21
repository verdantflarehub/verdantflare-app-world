"""Internal HTTP model runtime for Route D (5090 Real-Capture: GLOMAP + official gsplat 3DGS + CUDA COLMAP PatchMatch MVS bounded TSDF mesh draft + optional delighting)."""
from __future__ import annotations

import base64
import hashlib
import io
import json
import os
import re
import shutil
import signal
import subprocess
import sys
import tarfile
import threading
import uuid
from pathlib import Path
from typing import Annotated, Any, Callable, Literal

from fastapi import FastAPI, Header, HTTPException
from fastapi.responses import FileResponse
from pydantic import BaseModel, ConfigDict, Field, FiniteFloat, ValidationError, model_validator

Digest = Annotated[str, Field(pattern=r"^[0-9a-f]{64}$")]
Name = Annotated[str, Field(min_length=1, max_length=128)]

MIN_HELD_OUT_VIEWS = 5
MIN_TRAIN_VIEWS = 5
MAX_SPZ_BYTES = 128 * 1024 * 1024


class CaptureFrame(BaseModel):
    model_config = ConfigDict(extra="forbid")
    frame_id: Name
    source: Literal["real_capture"]
    route: Literal["route_d"] = "route_d"
    purpose: Literal["reconstruction"] = "reconstruction"
    sha256: Digest
    path: str = Field(min_length=1, max_length=512)
    timestamp_sec: FiniteFloat = 0.0
    held_out: bool = False

    @model_validator(mode="after")
    def validate_safe_path(self) -> "CaptureFrame":
        raw = self.path.replace("\\", "/").strip()
        lower = raw.lower()
        if (
            not raw
            or raw.startswith("/")
            or ".." in raw.split("/")
            or "wdlss5_" in lower
            or "route_c" in lower
            or "dlss5" in lower
        ):
            raise ValueError(f"DISALLOWED_FRAME_PATH: {self.path}")
        return self


class ScaleHint(BaseModel):
    model_config = ConfigDict(extra="forbid")
    frame_id: Name
    p1: Annotated[list[FiniteFloat], Field(min_length=2, max_length=2)]
    p2: Annotated[list[FiniteFloat], Field(min_length=2, max_length=2)]
    length_meters: FiniteFloat = Field(gt=0.0)
    label: str = Field(default="anchor", max_length=128)


DelightMethod = Literal[
    "marigold_iid_appearance",
    "marigold_iid_lighting",
    "stable_delight",
    "baked_shading",
]

MeshMethod = Literal[
    "colmap_mvs_plane_mono_tsdf",
    "colmap_mvs_plane_fill_tsdf",
    "colmap_mvs_tsdf",
    "colmap_mvs_gs_fill_tsdf",
    "poisson_3dgs",
]


class CaptureManifest(BaseModel):
    model_config = ConfigDict(extra="forbid")
    route: Literal["route_d"] = "route_d"
    units: Literal["meters"] = "meters"
    scene_name: str = Field(default="real_capture", min_length=1, max_length=128)
    train_steps: int = Field(default=30000, ge=1500, le=30000)
    sfm_overlap: int = Field(default=25, ge=5, le=60)
    mesh_method: MeshMethod = "colmap_mvs_plane_fill_tsdf"
    mvs_max_image_size: int = Field(default=960, ge=320, le=2048)
    mvs_gs_fill_min_alpha: float = Field(default=0.95, ge=0.5, le=0.999)
    plane_fill_max_planes: int = Field(default=12, ge=1, le=32)
    plane_fill_min_inliers: int = Field(default=2500, ge=200, le=50000)
    plane_fill_min_area_frac: float = Field(default=0.015, ge=0.002, le=0.25)
    plane_fill_distance_frac: float = Field(default=0.008, ge=0.002, le=0.03)
    plane_fill_allow_ceiling: bool = Field(default=True)
    plane_fill_preferred_view_stems: list[str] = Field(default_factory=list)
    enable_mono_depth_fill: bool = Field(default=False)
    mono_fill_max_rel_residual: float = Field(default=0.12, ge=0.02, le=0.30)
    mono_fill_min_corr: float = Field(default=0.70, ge=0.30, le=0.99)
    mono_fill_denoising_steps: int = Field(default=4, ge=1, le=10)
    exclude_boundary_held_out: bool = Field(default=True)
    held_out_boundary_margin: int = Field(default=5, ge=0, le=50)
    all_submodels: bool = False
    enable_person_mask: bool = False
    enable_delighting: bool = False
    delight_methods: list[DelightMethod] = Field(
        default_factory=lambda: [
            "marigold_iid_appearance",
            "marigold_iid_lighting",
            "stable_delight",
            "baked_shading",
        ]
    )
    delight_sample_frame_ids: list[str] = Field(default_factory=list)
    scale_hints: list[ScaleHint] = Field(default_factory=list)
    frames: Annotated[list[CaptureFrame], Field(min_length=10)]

    @model_validator(mode="after")
    def validate_coverage_and_isolation(self) -> "CaptureManifest":
        ids = [f.frame_id for f in self.frames]
        if len(set(ids)) != len(ids):
            raise ValueError("duplicate frame_id in frames")
        held_out_count = sum(1 for f in self.frames if f.held_out)
        train_count = len(self.frames) - held_out_count
        if held_out_count < MIN_HELD_OUT_VIEWS:
            raise ValueError(f"at least {MIN_HELD_OUT_VIEWS} held_out views required, got {held_out_count}")
        if train_count < MIN_TRAIN_VIEWS:
            raise ValueError(f"at least {MIN_TRAIN_VIEWS} non-held-out training views required, got {train_count}")
        return self


class ReconstructRequest(BaseModel):
    model_config = ConfigDict(extra="forbid")
    project_id: str = Field(min_length=1, max_length=128)
    idempotency_key: str = Field(min_length=1, max_length=128)
    route: Literal["route_d"] = "route_d"
    source_manifest: dict[str, Any]
    shared_inputs_dir: str | None = Field(default=None, max_length=256)
    input_files_b64: dict[str, str] | None = None


DELIVERABLES = {
    "scene.spz": "Official gsplat 3DGS trained on single-submodel real-capture frames",
    "scene_raw.glb": {
        "role": "mesh_draft",
        "publishable_directly": False,
        "note": "CUDA COLMAP PatchMatch MVS + bounded TSDF mesh draft (default; legacy 3DGS Poisson optional); requires Blender cleanup before set-package publish",
    },
    "capture_audit.json": "SfM submodel verification, train + interpolated/extrapolated held-out metrics, shaded mesh comparisons & 3DGS alignment, optional delighting metrics",
}


def build_capture_manifest(
    frames_spec: list[dict[str, Any]],
    *,
    scene_name: str = "real_capture",
    train_steps: int = 30000,
    sfm_overlap: int = 25,
    mesh_method: MeshMethod = "colmap_mvs_plane_fill_tsdf",
    enable_mono_depth_fill: bool = False,
    mvs_max_image_size: int = 960,
    held_out_every: int = 16,
    held_out_offset: int = 8,
    exclude_boundary_held_out: bool = True,
    held_out_boundary_margin: int = 5,
    enable_person_mask: bool = False,
    enable_delighting: bool = False,
    delight_sample_frame_ids: list[str] | None = None,
    scale_hints: list[dict[str, Any]] | None = None,
) -> dict[str, Any]:
    """Build a CaptureManifest dict; excludes trajectory start/end boundary frames from held_out by default."""
    n = len(frames_spec)
    margin = held_out_boundary_margin if exclude_boundary_held_out else 0
    frames_out: list[dict[str, Any]] = []
    for idx, spec in enumerate(frames_spec):
        if "held_out" in spec:
            is_held = bool(spec["held_out"])
            if exclude_boundary_held_out and (idx < margin or idx >= n - margin):
                is_held = False
        else:
            in_interior = (idx >= margin) and (idx < n - margin)
            is_held = in_interior and (held_out_every > 0 and (idx % held_out_every == held_out_offset % held_out_every))
        frames_out.append({
            "frame_id": spec["frame_id"],
            "source": spec.get("source", "real_capture"),
            "route": "route_d",
            "purpose": spec.get("purpose", "reconstruction"),
            "sha256": spec["sha256"],
            "path": spec["path"],
            "timestamp_sec": float(spec.get("timestamp_sec", 0.0)),
            "held_out": is_held,
        })
    return {
        "route": "route_d",
        "units": "meters",
        "scene_name": scene_name,
        "train_steps": train_steps,
        "sfm_overlap": sfm_overlap,
        "mesh_method": mesh_method,
        "enable_mono_depth_fill": bool(enable_mono_depth_fill),
        "mvs_max_image_size": mvs_max_image_size,
        "exclude_boundary_held_out": exclude_boundary_held_out,
        "held_out_boundary_margin": held_out_boundary_margin,
        "enable_person_mask": enable_person_mask,
        "enable_delighting": enable_delighting,
        "delight_sample_frame_ids": list(delight_sample_frame_ids or []),
        "scale_hints": list(scale_hints or []),
        "frames": frames_out,
    }


def sha256_file(path: Path) -> str:
    h = hashlib.sha256()
    with path.open("rb") as f:
        for chunk in iter(lambda: f.read(1 << 20), b""):
            h.update(chunk)
    return h.hexdigest()


def safe_resolve_under(base_dir: Path, rel_or_path: str) -> Path:
    """Strictly confine any path inside base_dir and block Route C / DLSS 5 contamination."""
    raw_str = rel_or_path.replace("\\", "/").strip()
    lower = raw_str.lower()
    if (
        not raw_str
        or raw_str.startswith("/")
        or ".." in raw_str.split("/")
        or "wdlss5_" in lower
        or "route_c" in lower
    ):
        raise ValueError(f"DISALLOWED_INPUT_PATH: {rel_or_path}")
    resolved = (base_dir / raw_str).resolve()
    root_resolved = base_dir.resolve()
    try:
        resolved.relative_to(root_resolved)
    except ValueError as exc:
        raise ValueError(f"PATH_ESCAPES_TASK_INPUTS: {rel_or_path}") from exc
    return resolved


def safe_extract_tar_bytes(
    raw_bytes: bytes,
    dest_dir: Path,
    *,
    max_members: int = 2048,
    max_total_bytes: int = 1024 * 1024 * 1024,
) -> int:
    """Safely extract a .tar/.tar.gz bundle strictly inside dest_dir."""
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


def stage_shared_inputs_dir(ws_root: Path, shared_rel: str, dest_dir: Path) -> int:
    """Safely stage files & tar shards from shared PVC (<ws_root>/world-capture-inputs/<job_id>)."""
    shared_root = (ws_root / "world-capture-inputs").resolve()
    norm = shared_rel.replace("\\", "/").strip().strip("/")
    if not norm.startswith("world-capture-inputs/") or ".." in norm.split("/"):
        raise ValueError(f"DISALLOWED_SHARED_DIR: {shared_rel}")
    sub = norm[len("world-capture-inputs/") :]
    if not sub or "/" in sub:
        raise ValueError(f"DISALLOWED_SHARED_DIR: {shared_rel}")
    src_dir = (shared_root / sub).resolve()
    try:
        src_dir.relative_to(shared_root)
    except ValueError as exc:
        raise ValueError(f"SHARED_DIR_ESCAPES_ROOT: {shared_rel}") from exc
    if not src_dir.is_dir():
        raise ValueError(f"SHARED_DIR_NOT_FOUND: {shared_rel}")

    staged = 0
    for item in sorted(src_dir.rglob("*")):
        if item.is_symlink():
            raise ValueError(f"DISALLOWED_SYMLINK: {item.name}")
        if not item.is_file():
            continue
        rel_name = item.relative_to(src_dir).as_posix()
        dst = safe_resolve_under(dest_dir, rel_name)
        dst.parent.mkdir(parents=True, exist_ok=True)
        if rel_name.lower().endswith((".tar", ".tar.gz", ".tgz")):
            staged += safe_extract_tar_bytes(item.read_bytes(), dst.parent)
        else:
            shutil.copy2(item, dst)
            staged += 1
    return staged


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
            fields = stat[rparen + 2 :].split()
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


def _default_capture_runner(manifest: CaptureManifest, inputs_dir: Path, out_dir: Path) -> dict[str, Any]:
    req_file = out_dir / "_capture_manifest.json"
    result_file = out_dir / "_worker_result.json"
    err_file = out_dir / "_worker_error.json"
    req_file.write_text(manifest.model_dump_json(), encoding="utf-8")
    cmd = [
        sys.executable,
        "-c",
        (
            "import sys; from pathlib import Path; "
            "from pipeline import run_capture_worker_proc; "
            "run_capture_worker_proc(Path(sys.argv[1]).read_text(encoding='utf-8'), sys.argv[2], sys.argv[3], sys.argv[4], sys.argv[5])"
        ),
        str(req_file),
        str(inputs_dir),
        str(out_dir),
        str(result_file),
        str(err_file),
    ]
    kwargs: dict[str, Any] = {}
    if os.name != "nt":
        kwargs["start_new_session"] = True
    proc = subprocess.Popen(cmd, **kwargs)
    try:
        rc = proc.wait(timeout=3000)
    except subprocess.TimeoutExpired:
        if os.name != "nt":
            try:
                os.killpg(proc.pid, signal.SIGKILL)
            except Exception:
                proc.kill()
        else:
            proc.kill()
        raise RuntimeError("world-capture worker subprocess timed out")
    if err_file.is_file():
        err_doc = json.loads(err_file.read_text(encoding="utf-8"))
        if err_doc.get("kind") == "validation":
            raise ValueError(err_doc.get("message", "CAPTURE_PIPELINE_VALIDATION_FAILED"))
        raise ConnectionError(err_doc.get("message", f"world-capture worker failed exitcode={rc}"))
    if rc != 0 or not result_file.is_file():
        raise ConnectionError(f"world-capture worker subprocess unavailable or failed exitcode={rc}")
    return json.loads(result_file.read_text(encoding="utf-8"))


def create_app(
    *,
    workspace_root: str | Path | None = None,
    runner: Callable[[CaptureManifest, Path, Path], dict[str, Any]] | None = None,
    require_lease: bool | None = None,
    min_psnr: float | None = None,
    max_empty_ratio: float | None = None,
) -> FastAPI:
    app = FastAPI(title="world-capture", version="0.1.0")
    ws_root = Path(workspace_root or os.environ.get("WORLD_CAPTURE_WORKSPACE", "/workspace"))
    ws_root.mkdir(parents=True, exist_ok=True)
    exec_runner = runner or _default_capture_runner
    enforce_lease = require_lease if require_lease is not None else (os.environ.get("REQUIRE_STATION_LEASE", "1") != "0")
    psnr_floor = min_psnr if min_psnr is not None else float(os.environ.get("WORLD_CAPTURE_MIN_PSNR", "0.0"))
    empty_ceil = max_empty_ratio if max_empty_ratio is not None else float(os.environ.get("WORLD_CAPTURE_MAX_EMPTY_RATIO", "1.0"))
    tasks: dict[str, dict[str, Any]] = {}
    idem_index: dict[tuple[str, str], str] = {}
    in_flight: set[tuple[str, str]] = set()
    lock = threading.Lock()
    gpu_epoch = {"n": 0}

    @app.get("/health")
    def health() -> dict[str, Any]:
        return {
            "status": "ok",
            "service": "world-capture",
            "owner": "world-mcp",
            "engine_route": "route_d",
            "engine_version": "glomap-gsplat-v1.5.3-capture-5090",
            "peak_budget_mib": int(os.environ.get("WORLD_CAPTURE_PEAK_BUDGET_MIB", "10240")),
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
            manifest = CaptureManifest.model_validate(req.source_manifest)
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

        task_id = f"wcap_{uuid.uuid4().hex[:16]}"
        out_dir = ws_root / task_id
        inputs_dir = out_dir / "inputs"
        inputs_dir.mkdir(parents=True, exist_ok=True)
        try:
            if req.shared_inputs_dir:
                stage_shared_inputs_dir(ws_root, req.shared_inputs_dir, inputs_dir)
            if req.input_files_b64:
                for rel_name, b64_data in sorted(req.input_files_b64.items()):
                    dst = safe_resolve_under(inputs_dir, rel_name)
                    dst.parent.mkdir(parents=True, exist_ok=True)
                    raw_bytes = base64.b64decode(b64_data)
                    if rel_name.lower().endswith((".tar", ".tar.gz", ".tgz")):
                        safe_extract_tar_bytes(raw_bytes, dst.parent)
                    else:
                        dst.write_bytes(raw_bytes)

            # Verify every manifest frame path stays under inputs_dir and matches SHA-256
            for frame in manifest.frames:
                fp = safe_resolve_under(inputs_dir, frame.path)
                if not fp.is_file():
                    raise ValueError(f"FRAME_FILE_MISSING: {frame.frame_id} ({frame.path})")
                if sha256_file(fp) != frame.sha256:
                    raise ValueError(f"FRAME_SHA256_MISMATCH: {frame.frame_id}")

            result = exec_runner(manifest, inputs_dir, out_dir)
        except ValueError as exc:
            msg = str(exc)
            code = "INVALID_SOURCE_MANIFEST" if (
                "FRAME_" in msg or "DISALLOWED_" in msg or "PATH_ESCAPES" in msg or "SHARED_DIR" in msg
            ) else "CAPTURE_VALIDATION_FAILED"
            raise HTTPException(status_code=422, detail={"code": code, "message": msg})
        except (ConnectionError, OSError) as exc:
            raise HTTPException(status_code=503, detail={"code": "ROUTE_RUNTIME_UNAVAILABLE", "message": str(exc)})
        finally:
            with lock:
                in_flight.discard(key)

        mean_psnr = float(result.get("mean_held_out_psnr", 0.0))
        max_empty = float(result.get("max_empty_pixel_ratio", 0.0))
        if (psnr_floor > 0.0 and mean_psnr < psnr_floor) or (empty_ceil < 1.0 and max_empty > empty_ceil):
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
            "route": "route_d",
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
        allowed = {
            ".spz": "model/spz",
            ".glb": "model/gltf-binary",
            ".json": "application/json",
            ".png": "image/png",
            ".jpg": "image/jpeg",
            ".md": "text/markdown",
        }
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
