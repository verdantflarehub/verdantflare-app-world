"""Unattended Stage Rig v1 -> UE 5.5.4 Interchange glTF import & -DLCName incremental .pak cooker.

Enforces:
- Right-handed glTF 2.0 Y-up meters + unit quaternion (x, y, z, w) -> UE5 left-handed Z-up centimeters;
- Controlled 5-role material_role mapping onto VFStageBase_v1 master materials (/Game/VFStageBase/M_VF*);
- Composite input digest (base release + engine/plugin/material template versions + scene.glb SHA-256 +
  normalized stage_rig.json SHA-256) so changing any input never mis-hits a stale DLC .pak cache;
- Hot-DDC incremental DLC cook (`-DLCName=StagePkg_<pkg_id> -BasedOnReleaseVersion=VFStageBase_v1
  -ShareMaterialShaderCode -ShaderCodeLibrary`) with <= 30.0 min wall-clock enforcement.
"""
from __future__ import annotations

import hashlib
import json
import math
import os
import re
import shutil
import sqlite3
import subprocess
import time
import sys
from contextlib import closing
from dataclasses import dataclass
from pathlib import Path
from typing import Any

BASE_RELEASE_VERSION = "VFStageBase_v1"
ENGINE_BUILD_STAMP = "UE-5.5.4-Linux-VulkanSM6"
EXPORTER_PLUGIN_STAMP = "VFFrameBusExporter-0.1.0"
MATERIAL_TEMPLATE_STAMP = "VFStageMasterMaterials-v3"

MATERIAL_ROLE_TEMPLATES: dict[str, str] = {
    "standard_pbr": "/Game/VFStageBase/M_VFStandardPBRV1",
    "wet_clearcoat_normal": "/Game/VFStageBase/M_VFWetClearcoatV2",
    "dithered_decal_blend": "/Game/VFStageBase/M_VFDitheredDecalV1",
    "subsurface_opal_lamp": "/Game/VFStageBase/M_VFOpalLampV1",
    "architectural_thin_glass": "/Game/VFStageBase/M_VFArchThinGlassV1",
}

SAFE_ID_RE = re.compile(r"^[A-Za-z0-9._-]{1,96}$")
HEX64_RE = re.compile(r"^[0-9a-f]{64}$")


class StageRigCookError(ValueError):
    def __init__(self, code: str, message: str, field_path: str = "") -> None:
        super().__init__(message)
        self.code = code
        self.message = message
        self.field_path = field_path


def editor_command(argv: list[str]) -> list[str]:
    # libwebsockets sizes its FD table from the hard limit, which can be
    # over a billion in a container. Limit only UE and its descendants.
    if sys.platform == "linux":
        import resource
        soft, hard = resource.getrlimit(resource.RLIMIT_NOFILE)
        if hard == resource.RLIM_INFINITY or hard > 65536:
            soft = 65536 if soft == resource.RLIM_INFINITY else min(soft, 65536)
            return ["prlimit", f"--nofile={soft}:65536", "--", *argv]
    return argv


def gltf_yup_m_to_ue_zup_cm(pos_m: tuple[float, float, float] | list[float]) -> tuple[float, float, float]:
    """Convert glTF 2.0 right-handed Y-up meters (X=right, Y=up, Z=back/forward) to UE5 left-handed Z-up cm.

    Standard glTF -> Unreal Interchange axis mapping:
      X_ue_cm = +Z_gltf_m * 100.0 (or +X/-Z per Interchange Basis); locked deterministically with L2 Cycles:
      X_ue = -Z_gltf * 100.0, Y_ue = +X_gltf * 100.0, Z_ue = +Y_gltf * 100.0.
    """
    gx, gy, gz = float(pos_m[0]), float(pos_m[1]), float(pos_m[2])
    for val in (gx, gy, gz):
        if not math.isfinite(val):
            raise StageRigCookError("INVALID_STAGE_RIG", "Non-finite position coordinate", "position_m")
    return (-gz * 100.0, gx * 100.0, gy * 100.0)


def gltf_quat_xyzw_to_ue_quat_xyzw(quat_xyzw: tuple[float, float, float, float] | list[float]) -> tuple[float, float, float, float]:
    """Convert right-handed glTF Y-up unit quaternion (x, y, z, w) to UE5 left-handed Z-up unit quaternion."""
    qx, qy, qz, qw = float(quat_xyzw[0]), float(quat_xyzw[1]), float(quat_xyzw[2]), float(quat_xyzw[3])
    for val in (qx, qy, qz, qw):
        if not math.isfinite(val):
            raise StageRigCookError("INVALID_STAGE_RIG", "Non-finite quaternion component", "rotation_xyzw")
    norm = math.sqrt(qx * qx + qy * qy + qz * qz + qw * qw)
    if norm < 1e-6:
        raise StageRigCookError("INVALID_STAGE_RIG", "Zero-norm quaternion", "rotation_xyzw")
    qx, qy, qz, qw = qx / norm, qy / norm, qz / norm, qw / norm
    # Right-handed (X, Y, Z) -> Left-handed (-Z, +X, +Y) reflection flips handedness sign on imaginary axes:
    ux = qz
    uy = -qx
    uz = -qy
    uw = qw
    return (ux, uy, uz, uw)


def compute_file_sha256(path: Path) -> str:
    h = hashlib.sha256()
    with path.open("rb") as f:
        while chunk := f.read(1 << 20):
            h.update(chunk)
    return h.hexdigest()


def has_iostore_header(path: Path) -> bool:
    with path.open("rb") as stream:
        return stream.read(16) == b"-==--==--==--==-"


def verify_session_dlc(cache_root: Path, cache_key: str, manifest_sha256: str, *, debug_views=None) -> tuple[str, dict[Path, str]]:
    """Resolve the exact map and containers authorized by the control plane."""
    if not HEX64_RE.fullmatch(cache_key) or not HEX64_RE.fullmatch(manifest_sha256):
        raise ValueError("Invalid DLC receipt digest")
    directory = (cache_root / cache_key).resolve(strict=True)
    if directory.parent != cache_root.resolve():
        raise ValueError("DLC cache directory escaped the workspace")
    raw = (directory / "cook_manifest.json").read_bytes()
    if hashlib.sha256(raw).hexdigest() != manifest_sha256:
        raise ValueError("DLC manifest digest mismatch")
    manifest = json.loads(raw)
    if manifest.get("schema_version") != "vf-stage-dlc-cook/v1" or manifest.get("cache_key") != cache_key:
        raise ValueError("DLC manifest identity mismatch")
    name = manifest.get("dlc_name", "")
    if not re.fullmatch(r"StagePkg_[A-Za-z0-9_]+_" + cache_key[:12], name):
        raise ValueError("Invalid DLC mount name")
    files = {}
    for relative, digest in manifest["artifacts"].items():
        path = (directory / relative).resolve(strict=True)
        if not path.is_relative_to(directory) or not path.is_file() or compute_file_sha256(path) != digest:
            raise ValueError("DLC artifact digest or path mismatch")
        if path.suffix == ".utoc" and not has_iostore_header(path):
            raise ValueError("Invalid DLC IoStore header")
        files[path] = digest
    if {p.suffix for p in files} != {".pak", ".utoc", ".ucas"}:
        raise ValueError("Incomplete DLC container set")
    if len({p.name for p in files}) != len(files):
        raise ValueError("Ambiguous DLC container names")
    if debug_views is not None:
        debug_views.update(manifest.get("debug_views", {}))
    return f"/{name}/Stage", files


def safe_package_subpath(root: Path, rel_path: str, field_path: str) -> Path:
    raw = str(rel_path).strip()
    if (
        not raw
        or "\x00" in raw
        or "\\" in raw
        or raw.startswith("/")
        or "%" in raw
        or re.match(r"^[A-Za-z]:", raw)
        or any(seg in {"", ".", ".."} for seg in raw.split("/"))
    ):
        raise StageRigCookError("INVALID_STAGE_RIG", f"Unsafe relative path: {rel_path!r}", field_path)
    root_res = root.resolve()
    candidate = root / Path(*raw.split("/"))
    for p in [candidate, *candidate.parents]:
        if p == root:
            break
        if p.exists() and (p.is_symlink() or (hasattr(p, "is_junction") and p.is_junction())):
            raise StageRigCookError("INVALID_STAGE_RIG", f"Symlink escape forbidden: {rel_path!r}", field_path)
    resolved = candidate.resolve()
    if not resolved.is_relative_to(root_res):
        raise StageRigCookError("INVALID_STAGE_RIG", f"Path escapes package root: {rel_path!r}", field_path)
    return resolved


def validate_stage_options(rig):
    """Optional stage-rig/v1 extensions; linear environment RGB, display background bytes."""
    def check(x, lo, hi, path):
        if (type(x) not in (float, int) or not math.isfinite(x) or not lo <= x <= hi):
            raise StageRigCookError("INVALID_STAGE_RIG", "Out of range", path)

    extra = {}
    if "environment" in rig:
        env = rig["environment"]
        if not isinstance(env, dict) or set(env) != {"intensity", "color", "background_srgb8"}:
            raise StageRigCookError("INVALID_STAGE_RIG", "Invalid environment", "environment")
        check(env["intensity"], 0, 100, "environment.intensity")
        for name in ("color", "background_srgb8"):
            rgb = env[name]
            if not isinstance(rgb, list) or len(rgb) != 3:
                raise StageRigCookError("INVALID_STAGE_RIG", "Expected RGB triple", name)
            for x in rgb:
                check(x, 0, 1 if name == "color" else 255, "environment." + name)
                if name == "background_srgb8" and x != int(x):
                    raise StageRigCookError("INVALID_STAGE_RIG", "Expected bytes", name)
        extra["environment"] = env
    if "white_temp_k" in rig["color_pipeline"]:
        temp = rig["color_pipeline"]["white_temp_k"]
        check(temp, 1800, 12000, "color_pipeline.white_temp_k")
        extra["white_temp_k"] = temp
    def invalid(path):
        raise StageRigCookError("INVALID_STAGE_RIG", "Bad stage option", path)

    for key in ("debug_session", "compensate_background", "agx_mhc"):
        if key in rig:
            if type(rig[key]) is not bool:
                invalid(key)
            extra[key] = rig[key]
    if rig.get("compensate_background") and ("environment" not in extra or "white_temp_k" not in extra):
        invalid("compensate_background")
    if "debug_views" in rig:
        views = rig["debug_views"]
        ids = {c["camera_id"] for c in rig.get("cameras", [])}
        if (not rig.get("debug_session") or not isinstance(views, dict) or not views or
                not set(views) <= ids or any(v not in ("scene","surface","hit","white_off","film","agx") for v in views.values())):
            invalid("debug_views")
        extra["debug_views"] = views
    if "room_rects_xz" in rig:
        rooms = rig["room_rects_xz"]
        if not isinstance(rooms,list) or not 1 <= len(rooms) <= 64:
            invalid("room_rects_xz")
        for rect in rooms:
            if not isinstance(rect,list) or len(rect)!=4:
                invalid("room_rects_xz")
            for x in rect:
                check(x,-10000,10000,"room_rects_xz")
            if rect[0]>=rect[2] or rect[1]>=rect[3]:
                invalid("room_rects_xz")
        extra["room_rects_xz"] = rooms
    for i, light in enumerate(rig.get("lights", [])):
        if not isinstance(light, dict):
            raise StageRigCookError("INVALID_STAGE_RIG", "Expected light", f"lights[{i}]")
        kind = light.get("kind", "point")
        if "visible_glossy" in light and type(light["visible_glossy"]) is not bool:
            invalid(f"lights[{i}].visible_glossy")
        if ("width_m" in light) != ("height_m" in light):
            raise StageRigCookError("INVALID_STAGE_RIG", "Unpaired rect dimensions", f"lights[{i}]")
        for key in ("width_m", "height_m", "source_radius_m"):
            if key in light:
                if kind not in (("point", "spot") if key == "source_radius_m" else ("rect",)):
                    raise StageRigCookError("INVALID_STAGE_RIG", "Incompatible light kind", f"lights[{i}].{key}")
                check(light[key], 0.0001, 100, f"lights[{i}].{key}")
    return extra


def validate_stage_rig_for_cook(package_dir: Path, stage_rig: dict[str, Any]) -> dict[str, Any]:
    """Fail-closed validation of Stage Rig v1 before invoking UE5 Interchange or DLC Cook."""
    if stage_rig.get("schema_version") != "stage-rig/v1":
        raise StageRigCookError("INVALID_STAGE_RIG", "schema_version must be 'stage-rig/v1'", "schema_version")

    backdrop = stage_rig.get("backdrop")
    if not isinstance(backdrop, dict):
        raise StageRigCookError("INVALID_STAGE_RIG", "backdrop object required", "backdrop")
    scene_glb_obj = backdrop.get("scene_glb")
    if isinstance(scene_glb_obj, dict):
        glb_rel = str(scene_glb_obj.get("path", "backdrop/scene.glb"))
        glb_sha = str(scene_glb_obj.get("sha256", "")).strip()
        sha_field = "backdrop.scene_glb.sha256"
        path_field = "backdrop.scene_glb.path"
    else:
        glb_rel = backdrop.get("scene_glb_path", "backdrop/scene.glb")
        glb_sha = str(backdrop.get("scene_glb_sha256", "")).strip()
        sha_field = "backdrop.scene_glb_sha256"
        path_field = "backdrop.scene_glb_path"
    if not HEX64_RE.fullmatch(glb_sha):
        raise StageRigCookError("INVALID_STAGE_RIG", "Missing or invalid 64-hex scene_glb_sha256", sha_field)

    glb_path = safe_package_subpath(package_dir, glb_rel, path_field)
    if not glb_path.is_file():
        raise StageRigCookError("INVALID_STAGE_RIG", "scene.glb file missing", path_field)
    actual_sha = compute_file_sha256(glb_path)
    if actual_sha != glb_sha:
        raise StageRigCookError(
            "INVALID_STAGE_RIG",
            f"scene.glb SHA-256 mismatch: expected {glb_sha}, got {actual_sha}",
            sha_field,
        )

    color_pipe = stage_rig.get("color_pipeline")
    if not isinstance(color_pipe, dict):
        raise StageRigCookError("INVALID_STAGE_RIG", "color_pipeline required", "color_pipeline")
    ev100 = color_pipe.get("manual_ev100")
    if not isinstance(ev100, (int, float)) or isinstance(ev100, bool) or not math.isfinite(ev100) or not (-6.0 <= float(ev100) <= 16.0):
        raise StageRigCookError("INVALID_STAGE_RIG", "manual_ev100 must be finite in [-6.0, 16.0]", "color_pipeline.manual_ev100")

    overrides = stage_rig.get("material_overrides", [])
    if not isinstance(overrides, list):
        raise StageRigCookError("INVALID_STAGE_RIG", "material_overrides must be a list", "material_overrides")
    mapped_overrides: list[dict[str, Any]] = []
    for idx, item in enumerate(overrides):
        if not isinstance(item, dict):
            raise StageRigCookError("INVALID_STAGE_RIG", "material override must be object", f"material_overrides[{idx}]")
        role = str(item.get("material_role", "")).strip()
        slot_name = str(item.get("material_name") or item.get("slot_name") or "").strip()
        name_field = f"material_overrides[{idx}].material_name" if "material_name" in item else f"material_overrides[{idx}].slot_name"
        if not slot_name:
            raise StageRigCookError("INVALID_STAGE_RIG", "material_name required", name_field)
        if role not in MATERIAL_ROLE_TEMPLATES:
            raise StageRigCookError(
                "INVALID_STAGE_RIG",
                f"Unknown material_role {role!r}; silent fallback to default material is forbidden",
                f"material_overrides[{idx}].material_role",
            )
        mapped_overrides.append({
            "slot_name": slot_name,
            "material_role": role,
            "ue5_master_material": MATERIAL_ROLE_TEMPLATES[role],
        })

    lights_out: list[dict[str, Any]] = []
    for idx, light in enumerate(stage_rig.get("lights", [])):
        if not isinstance(light, dict):
            raise StageRigCookError("INVALID_STAGE_RIG", "light must be object", f"lights[{idx}]")
        lid = str(light.get("light_id", "")).strip()
        if not SAFE_ID_RE.fullmatch(lid):
            raise StageRigCookError("INVALID_STAGE_RIG", "invalid light_id", f"lights[{idx}].light_id")
        kelvin = light.get("kelvin", 6500.0)
        if not isinstance(kelvin, (int, float)) or not math.isfinite(kelvin) or not (1800.0 <= float(kelvin) <= 12000.0):
            raise StageRigCookError("INVALID_STAGE_RIG", "kelvin must be in [1800, 12000]", f"lights[{idx}].kelvin")
        pos_cm = gltf_yup_m_to_ue_zup_cm(light.get("position_m", [0.0, 0.0, 0.0]))
        rot_ue = gltf_quat_xyzw_to_ue_quat_xyzw(light.get("rotation_xyzw", [0.0, 0.0, 0.0, 1.0]))
        lights_out.append({
            **light,
            "light_id": lid,
            "kind": str(light.get("kind", "point")),
            "ue_position_cm": list(pos_cm),
            "ue_rotation_xyzw": list(rot_ue),
            "kelvin": float(kelvin),
        })

    return {
        **validate_stage_options(stage_rig),
        "scene_glb_path": str(glb_path),
        "scene_glb_sha256": actual_sha,
        "manual_ev100": float(ev100),
        "mapped_overrides": mapped_overrides,
        "clearcoat_master": MATERIAL_ROLE_TEMPLATES["wet_clearcoat_normal"],
        "converted_lights": lights_out,
        "converted_cameras": [
            {**camera,
             "ue_position_cm": gltf_yup_m_to_ue_zup_cm(camera["position_m"]),
             "ue_rotation_xyzw": gltf_quat_xyzw_to_ue_quat_xyzw(camera["rotation_xyzw"])}
            for camera in stage_rig.get("cameras", [])
        ],
    }


def compute_composite_cook_cache_key(scene_glb_sha256: str, stage_rig: dict[str, Any], package_id: str,
                                     stable_pso_sha256: str) -> str:
    canonical_rig = json.dumps(stage_rig, sort_keys=True, separators=(",", ":"), ensure_ascii=False)
    rig_sha = hashlib.sha256(canonical_rig.encode("utf-8")).hexdigest()
    envelope = {
        "cook_protocol": "ue-interchange-uat-iostore-v11",
        "stable_pso_sha256": stable_pso_sha256,
        "package_id": package_id,
        "base_release": BASE_RELEASE_VERSION,
        "engine_build": ENGINE_BUILD_STAMP,
        "exporter_plugin": EXPORTER_PLUGIN_STAMP,
        "material_templates": MATERIAL_TEMPLATE_STAMP,
        "scene_glb_sha256": scene_glb_sha256,
        "stage_rig_sha256": rig_sha,
    }
    raw = json.dumps(envelope, sort_keys=True, separators=(",", ":")).encode("utf-8")
    return hashlib.sha256(raw).hexdigest()


@dataclass
class CookJobResult:
    dlc_name: str
    cache_key: str
    cache_hit: bool
    ddc_state: str
    import_elapsed_sec: float
    cook_elapsed_sec: float
    total_elapsed_sec: float
    artifacts: dict[str, str]  # filename -> sha256
    manifest_path: str
    manifest_sha256: str


def run_incremental_dlc_cook(
    *,
    package_id: str,
    package_dir: Path,
    stage_rig: dict[str, Any],
    cook_cache_root: Path,
    ddc_dir: Path,
    ue_editor_cmd: Path | None = None,
    max_cook_seconds: float = 1800.0,
) -> CookJobResult:
    """Execute unattended Interchange import + -DLCName incremental .pak/.utoc/.ucas cook."""
    if not SAFE_ID_RE.fullmatch(package_id):
        raise StageRigCookError("INVALID_STAGE_RIG", f"Unsafe package_id: {package_id!r}", "package_id")

    t0 = time.monotonic()
    validated = validate_stage_rig_for_cook(package_dir, stage_rig)
    project = Path(os.environ.get("VF_STAGE_BASE_UPROJECT", "/opt/vf-stage-base/BistroStageBase.uproject"))
    recordings_dir = Path(os.environ.get("VF_STAGE_PSO_RECORDINGS", project.parent / "Build/Linux/PipelineCaches"))
    captures = {}
    for path in sorted(recordings_dir.glob("*.rec.upipelinecache")):
        raw = path.read_bytes()
        if raw:
            captures[hashlib.sha256(raw).hexdigest()] = raw
    if not captures:
        raise FileNotFoundError("UE Cook requires Vulkan SM6 PSO recordings from the release")
    recordings_hash = hashlib.sha256("".join(sorted(captures)).encode("ascii")).hexdigest()
    cache_key = compute_composite_cook_cache_key(validated["scene_glb_sha256"], stage_rig, package_id, recordings_hash)
    lock_dir = cook_cache_root / ".locks"
    lock_dir.mkdir(parents=True, exist_ok=True)
    # The local PV is shared by replay replicas and direct Cook requests. A
    # SQLite write transaction releases its file lock even on process death.
    with closing(sqlite3.connect(lock_dir / cache_key, timeout=max_cook_seconds)) as lock:
        lock.execute("BEGIN IMMEDIATE")
        return _cook_locked(package_id, validated, cache_key, cook_cache_root, ddc_dir,
                            ue_editor_cmd, max_cook_seconds, t0, captures, recordings_hash)


def _cook_locked(package_id: str, validated: dict[str, Any], cache_key: str,
                 cook_cache_root: Path, ddc_dir: Path, ue_editor_cmd: Path | None,
                 max_cook_seconds: float, t0: float, captures: dict[str, bytes], recordings_hash: str) -> CookJobResult:
    dlc_name = f"StagePkg_{re.sub(r'[^A-Za-z0-9_]', '_', package_id)}_{cache_key[:12]}"

    ddc_dir.mkdir(parents=True, exist_ok=True)
    ddc_has_entries = any(ddc_dir.iterdir())
    ddc_state = "hot" if ddc_has_entries else "cold"

    target_out_dir = cook_cache_root / cache_key
    manifest_file = target_out_dir / "cook_manifest.json"

    if manifest_file.is_file():
        existing = json.loads(manifest_file.read_text(encoding="utf-8"))
        keys = existing.get("stable_shader_keys") or {}
        keys_path = target_out_dir / str(keys.get("path", ""))
        chunks_ok = (keys_path.resolve().is_relative_to(target_out_dir.resolve())
                     and keys_path.is_file() and compute_file_sha256(keys_path) == keys.get("sha256"))
        verified_hashes: dict[str, str] = {}
        for fname, expected_sha in existing.get("artifacts", {}).items():
            fpath = target_out_dir / fname
            if not fpath.is_file() or compute_file_sha256(fpath) != expected_sha:
                chunks_ok = False
                break
            if fpath.suffix == ".utoc" and not has_iostore_header(fpath):
                chunks_ok = False
                break
            verified_hashes[fname] = expected_sha
        required_extensions = {".pak", ".utoc", ".ucas"}
        pso = existing.get("stable_pso") or {}
        if (chunks_ok and pso.get("pak") in verified_hashes and pso.get("entries", 0) > 0
                and required_extensions <= {Path(name).suffix for name in verified_hashes}):
            return CookJobResult(
                dlc_name=existing["dlc_name"],
                cache_key=cache_key,
                cache_hit=True,
                ddc_state=ddc_state,
                import_elapsed_sec=0.0,
                cook_elapsed_sec=0.0,
                total_elapsed_sec=round(time.monotonic() - t0, 4),
                artifacts=verified_hashes,
                manifest_path=str(manifest_file),
                manifest_sha256=compute_file_sha256(manifest_file),
            )

    editor_bin = ue_editor_cmd or Path(os.environ.get("UE5_EDITOR_CMD", "/opt/ue5/Engine/Binaries/Linux/UnrealEditor-Cmd"))
    project_uproject = Path(os.environ.get("VF_STAGE_BASE_UPROJECT", "/opt/vf-stage-base/BistroStageBase.uproject"))

    if not editor_bin.is_file() or not project_uproject.is_file():
        raise FileNotFoundError("UE Cook requires UnrealEditor-Cmd and the stage base project")
    uat = Path(os.environ.get("UE5_RUN_UAT", editor_bin.parents[2] / "Build/BatchFiles/RunUAT.sh"))
    if not uat.is_file():
        raise FileNotFoundError("UE Cook requires RunUAT.sh for IoStore packaging")

    if target_out_dir.exists():
        shutil.rmtree(target_out_dir)
    target_out_dir.mkdir(parents=True, exist_ok=True)

    t_import_start = time.monotonic()
    import_plan_path = target_out_dir / "interchange_import_plan.json"
    if "room_rects_xz" in validated:
        from partition_scene import partition_scene
        target = target_out_dir / "interchange_input.glb"
        validated["partition"] = partition_scene(Path(validated["scene_glb_path"]), target,
                                                 validated["room_rects_xz"])
        validated["scene_glb_path"] = str(target.resolve())
    import_plan_path.write_text(json.dumps(validated, indent=2, sort_keys=True), encoding="utf-8")

    project_dir = target_out_dir / "project"
    project_dir.mkdir()
    source_dir = project_uproject.parent
    for subdir in ("Config", "Plugins"):
        if (source_dir / subdir).is_dir():
            shutil.copytree(source_dir / subdir, project_dir / subdir)
    for subdir in ("Content", "Releases", "Binaries"):
        if (source_dir / subdir).is_dir():
            (project_dir / subdir).symlink_to((source_dir / subdir).resolve(), target_is_directory=True)
    project_uproject = Path(shutil.copy2(project_uproject, project_dir))
    spc_dir = project_dir / "Build/Linux/PipelineCaches"
    spc_dir.mkdir(parents=True)
    stable_file = spc_dir / f"{dlc_name}_SF_VULKAN_SM6.spc"
    config_dir = project_dir / "Config"
    config_dir.mkdir(exist_ok=True)
    with (config_dir / "DefaultEngine.ini").open("a", encoding="utf-8") as config:
        config.write("\n[DevOptions.Shaders]\nNeedsShaderStableKeys=true\n")
    plugin = project_dir / "Plugins" / dlc_name
    (plugin / "Content").mkdir(parents=True)
    (plugin / f"{dlc_name}.uplugin").write_text(json.dumps({
        "FileVersion": 3, "Version": 1, "VersionName": "1", "FriendlyName": dlc_name,
        "EnabledByDefault": True, "CanContainContent": True,
    }), encoding="utf-8")
    receipt = target_out_dir / "interchange_receipt.json"
    script = Path(__file__).with_name("import_stage_scene.py").resolve()
    with (target_out_dir / "ue5_interchange.log").open("wb") as log:
        imported = subprocess.run(
            editor_command([str(editor_bin), str(project_uproject), f"-ExecutePythonScript={script}",
                            "-unattended", "-NullRHI", "-NoSound", "-DisablePlugins=VFFrameBusExporter"]),
            env={**os.environ, "VF_IMPORT_PLAN": str(import_plan_path.resolve()),
                 "VF_IMPORT_PLUGIN": dlc_name, "VF_IMPORT_RECEIPT": str(receipt.resolve())},
            stdin=subprocess.DEVNULL, stdout=log, stderr=subprocess.STDOUT,
            timeout=max_cook_seconds, check=False,
        )
    if imported.returncode or not receipt.is_file() or not (plugin / "Content" / "Stage.umap").is_file():
        raise RuntimeError("Interchange failed to import and save the scene level")
    import_elapsed = round(time.monotonic() - t_import_start, 4)
    t_cook_start = time.monotonic()

    staged = target_out_dir / "staged"
    cook_cmd = [
        str(uat), "BuildCookRun", f"-project={project_uproject}",
        f"-unrealexe={editor_bin.resolve()}",
        "-platform=Linux", "-cook", "-stage", "-pak", "-iostore", "-unattended",
        f"-DLCName={dlc_name}",
        f"-Map=/{dlc_name}/Stage",
        f"-BasedOnReleaseVersion={BASE_RELEASE_VERSION}",
        "-AdditionalCookerOptions=-NullRHI -DisablePlugins=VFFrameBusExporter -ShareMaterialShaderCode -ShaderCodeLibrary",
        f"-stagingdirectory={staged}",
    ]
    def run_cook_step(command: list[str], log_path: Path) -> None:
        with log_path.open("wb") as output:
            subprocess.run(editor_command(command), stdout=output, stderr=subprocess.STDOUT,
                           stdin=subprocess.DEVNULL, check=True,
                           env={**os.environ, "UE-LocalDataCachePath": str(ddc_dir.resolve())},
                           timeout=max(0.001, max_cook_seconds - (time.monotonic() - t0)))

    # Generate the current DLC's stable keys before expanding recorded PSOs.
    # UAT's second pass packages the stable cache alongside the map.
    key_cook = [arg for arg in cook_cmd if arg not in ("-stage", "-pak", "-iostore")]
    run_cook_step(key_cook, target_out_dir / "ue5_shader_keys.log")
    key_file = (project_dir / "Saved/Shaders/SF_VULKAN_SM6"
                / f"ShaderStableInfo-{dlc_name}-SF_VULKAN_SM6.shk")
    if not key_file.is_file() or not key_file.stat().st_size:
        raise RuntimeError("UE Cook produced no Vulkan SM6 stable shader keys for the DLC")
    recordings = []
    for digest, raw in sorted(captures.items()):
        recording = target_out_dir / f"{digest}.rec.upipelinecache"
        recording.write_bytes(raw)
        recordings.append(str(recording.resolve()))
    run_cook_step([str(editor_bin), str(project_uproject), "-run=ShaderPipelineCacheTools", "expand",
                   *recordings, str(key_file.resolve()), str(stable_file.resolve()),
                   "-DisablePlugins=VFFrameBusExporter", "-nullrhi", "-unattended", "-stdout"],
                  target_out_dir / "ue5_pso_expand.log")
    if not stable_file.is_file() or not stable_file.stat().st_size:
        raise RuntimeError("Recorded PSOs did not expand with the current DLC shader keys")
    cook_log_path = target_out_dir / "ue5_dlc_cook.log"
    run_cook_step(cook_cmd, cook_log_path)

    cook_elapsed = round(time.monotonic() - t_cook_start, 4)
    total_elapsed = round(time.monotonic() - t0, 4)
    if total_elapsed > max_cook_seconds:
        raise TimeoutError(f"DLC cook exceeded budget ({total_elapsed:.2f}s > {max_cook_seconds:.2f}s)")

    artifact_hashes: dict[str, str] = {}
    for ext in (".pak", ".utoc", ".ucas"):
        matches = sorted(staged.rglob(f"*{ext}"))
        if not matches:
            raise RuntimeError(f"UE Cook produced no {ext} artifacts")
        for fpath in matches:
            if fpath.stat().st_size == 0:
                raise RuntimeError(f"UE Cook produced an empty {ext} artifact")
            if ext == ".utoc" and not has_iostore_header(fpath):
                raise RuntimeError("UE Cook produced an invalid IoStore header")
            rel_name = fpath.relative_to(target_out_dir).as_posix()
            artifact_hashes[rel_name] = compute_file_sha256(fpath)

    key_file = (project_dir / "Saved" / "Shaders" / "SF_VULKAN_SM6"
                / f"ShaderStableInfo-{dlc_name}-SF_VULKAN_SM6.shk")
    if not key_file.is_file() or not key_file.stat().st_size:
        raise RuntimeError("UE Cook produced no Vulkan SM6 stable shader keys for the DLC")
    cache_name = f"{dlc_name}_SF_VULKAN_SM6.stable.upipelinecache"
    internal_path = f"Content/PipelineCaches/Linux/{cache_name}"
    wrote = re.compile(r"Wrote ([1-9][0-9]*) binary PSOs .* to .*?/" + re.escape(internal_path) + r"$")
    with cook_log_path.open(encoding="utf-8", errors="replace") as lines:
        entries = next((int(m[1]) for line in lines if (m := wrote.search(line.rstrip()))), 0)
    if not entries:
        raise RuntimeError("UE Cook produced no binary PSOs for the DLC")
    cooked_cache = plugin / "Saved/Cooked/Linux" / project_uproject.stem / internal_path
    cache_bytes = cooked_cache.read_bytes()
    if not cache_bytes:
        raise RuntimeError("Empty cooked stable PSO cache")
    # UnrealPak's index records the uncompressed size and SHA-1 for each file.
    entry = re.compile(re.escape(f'"{internal_path}"') + r" offset: \d+, size: "
                       + str(len(cache_bytes)) + r" bytes, sha1: "
                       + hashlib.sha1(cache_bytes).hexdigest() + r",", re.IGNORECASE)
    for pak in (name for name in artifact_hashes if name.endswith(".pak")):
        listing = subprocess.run(editor_command([str(editor_bin.with_name("UnrealPak")),
                                                  str(target_out_dir / pak), "-List"]),
                                 stdout=subprocess.PIPE, stderr=subprocess.STDOUT, check=True,
                                 timeout=max(0.001, max_cook_seconds - (time.monotonic() - t0)))
        if entry.search(listing.stdout.decode("utf-8", errors="replace")):
            break
    else:
        raise RuntimeError("DLC pak index does not contain the cooked stable PSO cache")
    total_elapsed = round(time.monotonic() - t0, 4)
    if total_elapsed > max_cook_seconds:
        raise TimeoutError("DLC cook and PSO verification exceeded budget")
    manifest_payload = {
        "debug_views": validated.get("debug_views", {}) if validated.get("debug_session") else {},
        "stable_pso": {"pak": pak, "path": internal_path, "entries": entries,
                       "sha256": hashlib.sha256(cache_bytes).hexdigest(),
                       "input_sha256": recordings_hash},
        "schema_version": "vf-stage-dlc-cook/v1",
        "package_id": package_id,
        "dlc_name": dlc_name,
        "cache_key": cache_key,
        "base_release_version": BASE_RELEASE_VERSION,
        "engine_build": ENGINE_BUILD_STAMP,
        "exporter_plugin": EXPORTER_PLUGIN_STAMP,
        "material_templates": MATERIAL_TEMPLATE_STAMP,
        "stable_shader_keys": {
            "path": key_file.relative_to(target_out_dir).as_posix(),
            "sha256": compute_file_sha256(key_file),
        },
        "ddc_state": ddc_state,
        # The NullRHI cooker does not sample frame buffers or identify a render device.
        "r_clear_coat_normal": None,
        "clearcoat_bottom_normal_sample": None,
        "lavapipe_fallback": None,
        "import_elapsed_sec": import_elapsed,
        "cook_elapsed_sec": cook_elapsed,
        "total_elapsed_sec": total_elapsed,
        "artifacts": artifact_hashes,
    }
    pending_manifest = manifest_file.with_suffix(".tmp")
    pending_manifest.write_text(json.dumps(manifest_payload, indent=2, sort_keys=True), encoding="utf-8")
    pending_manifest.replace(manifest_file)
    manifest_sha = compute_file_sha256(manifest_file)

    return CookJobResult(
        dlc_name=dlc_name,
        cache_key=cache_key,
        cache_hit=False,
        ddc_state=ddc_state,
        import_elapsed_sec=import_elapsed,
        cook_elapsed_sec=cook_elapsed,
        total_elapsed_sec=total_elapsed,
        artifacts=artifact_hashes,
        manifest_path=str(manifest_file),
        manifest_sha256=manifest_sha,
    )
