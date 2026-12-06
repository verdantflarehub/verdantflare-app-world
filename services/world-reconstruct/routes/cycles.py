from __future__ import annotations

import hashlib
import json
import os
import shutil
import subprocess
import time
from pathlib import Path
from typing import Annotated, Any, Literal

from pydantic import BaseModel, ConfigDict, Field, FiniteFloat, model_validator

Digest = Annotated[str, Field(pattern=r"^[0-9a-f]{64}$")]
Name = Annotated[str, Field(min_length=1)]


class Camera(BaseModel):
    model_config = ConfigDict(extra="forbid")
    camera_id: Name
    world_from_camera: Annotated[list[FiniteFloat], Field(min_length=16, max_length=16)]
    intrinsics: Annotated[list[FiniteFloat], Field(min_length=9, max_length=9)]
    exposure_ev: FiniteFloat


class NativeFrame(Camera):
    route: Literal["route_b"]
    source: Literal["cycles_native_path_traced"]
    sha256: Digest
    path: str | None = None


class CyclesManifest(BaseModel):
    model_config = ConfigDict(extra="forbid")
    route: Literal["route_b"]
    scene_sha256: Digest
    frozen_camera_table_sha256: Digest
    units: Literal["meters"]
    frames: Annotated[list[NativeFrame], Field(min_length=2)]
    scene_glb_path: str | None = None
    blend_path: str | None = None

    @model_validator(mode="after")
    def unique_views(self):
        if len({f.camera_id for f in self.frames}) != len(self.frames):
            raise ValueError("duplicate camera")
        return self


DELIVERABLES = {
    "scene.spz": "3DGS trained on frozen native Cycles views",
    "scene.glb": {"mesh": "original", "UV0": "original_materials",
                  "UV1": "baked_gi", "emission": "preserved"},
}


def _sha256_file(path: Path) -> str:
    h = hashlib.sha256()
    with path.open("rb") as f:
        for chunk in iter(lambda: f.read(1 << 20), b""):
            h.update(chunk)
    return h.hexdigest()


def run_cycles_dual_layer(manifest: CyclesManifest, out_dir: Path) -> dict[str, Any]:
    """Execute Route B: verify frozen native Cycles views, build Dual-UV scene.glb and 3DGS scene.spz."""
    t0 = time.perf_counter()
    frames_dir = out_dir / "cycles_native_frames"
    frames_dir.mkdir(parents=True, exist_ok=True)

    verified_frames: list[dict[str, Any]] = []
    for idx, frame in enumerate(manifest.frames):
        if not frame.path:
            raise RuntimeError(f"cycles native frame path missing for camera {frame.camera_id}")
        src = Path(frame.path)
        if not src.is_file():
            raise RuntimeError(f"cycles native frame not found: {src}")
        actual = _sha256_file(src)
        if actual != frame.sha256:
            raise RuntimeError(f"cycles frame sha256 mismatch for {frame.camera_id}: expected={frame.sha256} actual={actual}")
        dst = frames_dir / f"{idx:03d}_{frame.camera_id}{src.suffix or '.png'}"
        shutil.copy2(src, dst)
        verified_frames.append({
            "camera_id": frame.camera_id,
            "path": str(dst),
            "sha256": actual,
            "size": dst.stat().st_size,
        })

    glb_dst = out_dir / "scene.glb"
    if manifest.scene_glb_path:
        glb_src = Path(manifest.scene_glb_path)
        if not glb_src.is_file():
            raise RuntimeError(f"scene_glb_path not found: {glb_src}")
        shutil.copy2(glb_src, glb_dst)
    elif manifest.blend_path:
        blender_bin = os.environ.get("BLENDER_BIN", "blender")
        bake_script = os.environ.get("CYCLES_DUALUV_BAKE_SCRIPT", "")
        if not bake_script or not Path(bake_script).is_file():
            raise RuntimeError("CYCLES_DUALUV_BAKE_SCRIPT not configured for blend_path bake")
        proc = subprocess.run(
            [blender_bin, "--background", manifest.blend_path, "--python", bake_script, "--", str(out_dir)],
            timeout=600,
            check=False,
        )
        if proc.returncode != 0 or not glb_dst.is_file():
            raise RuntimeError(f"cycles dual-uv bake failed with exitcode={proc.returncode}")
    else:
        raise RuntimeError("either scene_glb_path or blend_path is required for Route B dual-layer delivery")

    spz_dst = out_dir / "scene.spz"
    trainer_cmd = os.environ.get("CYCLES_3DGS_TRAINER_CMD", "").strip()
    if trainer_cmd:
        proc = subprocess.run(
            [*trainer_cmd.split(), "--input-dir", str(frames_dir), "--output-spz", str(spz_dst)],
            timeout=600,
            check=False,
        )
        if proc.returncode != 0 or not spz_dst.is_file():
            raise RuntimeError(f"cycles 3dgs trainer failed with exitcode={proc.returncode}")
        spz_sha = _sha256_file(spz_dst)
        spz_bytes = spz_dst.stat().st_size
        exported_gaussians = 0
        output_preview = ""
        engine_version = "Cycles-DualUV+3DGS-5090"
    else:
        from main import ReconstructRequest, _default_worldmirror_runner
        wm_req = ReconstructRequest(
            project_id="route_b_cycles",
            idempotency_key=manifest.scene_sha256[:32],
            input_dir=str(frames_dir),
            route="route_a_worldmirror2",
        )
        wm_res = _default_worldmirror_runner(wm_req, out_dir)
        spz_sha = wm_res["spz_sha256"]
        spz_bytes = wm_res["spz_bytes"]
        exported_gaussians = wm_res.get("exported_gaussians", 0)
        output_preview = wm_res.get("output_preview", "")
        engine_version = f"Cycles-DualUV+{wm_res.get('engine_version', 'HY-WorldMirror-2.0')}"

    glb_sha = _sha256_file(glb_dst)
    glb_bytes = glb_dst.stat().st_size
    elapsed = round(time.perf_counter() - t0, 3)

    manifest_out = out_dir / "dual_layer_manifest.json"
    manifest_out.write_text(json.dumps({
        "route": "route_b",
        "scene_sha256": manifest.scene_sha256,
        "frozen_camera_table_sha256": manifest.frozen_camera_table_sha256,
        "frames": verified_frames,
        "deliverables": {
            "scene.glb": {"size": glb_bytes, "sha256": glb_sha},
            "scene.spz": {"size": spz_bytes, "sha256": spz_sha},
        },
    }, indent=2), encoding="utf-8")

    return {
        "engine_version": engine_version,
        "elapsed_sec": elapsed,
        "frame_count": len(verified_frames),
        "glb_path": str(glb_dst),
        "glb_bytes": glb_bytes,
        "glb_sha256": glb_sha,
        "spz_path": str(spz_dst),
        "spz_bytes": spz_bytes,
        "spz_sha256": spz_sha,
        "exported_gaussians": exported_gaussians,
        "output_preview": output_preview,
    }
