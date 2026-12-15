"""Render a sealed Take Log with Blender Cycles (run inside Blender: blender -b -P render_take.py -- job.json).

Inputs (job.json): take_log (dict), rig_path, scene_glb_path, out_dir, samples, look, write_exr.
Outputs in out_dir: frames/frame_NNNN.png (AgX Base sRGB), exr/frame_NNNN.exr (multilayer linear
beauty + Depth + Vector, plus branch only), master.mp4 (H.264), progress.json, receipt.json.
Never starts UE5 and never reads Cook .pak files: only scene.glb, stage_rig.json and the Take Log.
"""
from __future__ import annotations

import hashlib
import json
import math
import os
import sys
import time
from pathlib import Path

import bpy  # type: ignore

sys.path.insert(0, str(Path(__file__).resolve().parent))
import take_math as tm  # noqa: E402

WIDTH, HEIGHT = 1920, 1080


def _args() -> dict:
    argv = sys.argv[sys.argv.index("--") + 1:] if "--" in sys.argv else []
    if len(argv) != 1:
        raise SystemExit("usage: blender -b -P render_take.py -- job.json")
    return json.loads(Path(argv[0]).read_text(encoding="utf-8"))


def _write_json(path: Path, doc: dict) -> None:
    tmp = path.with_suffix(".tmp")
    tmp.write_text(json.dumps(doc, indent=1), encoding="utf-8")
    os.replace(tmp, path)


def _sha256(path: Path) -> str:
    h = hashlib.sha256()
    with path.open("rb") as f:
        for chunk in iter(lambda: f.read(1 << 20), b""):
            h.update(chunk)
    return h.hexdigest()


def _setup_device() -> dict:
    prefs = bpy.context.preferences.addons["cycles"].preferences
    chosen = ""
    for backend in ("OPTIX", "CUDA"):
        try:
            prefs.compute_device_type = backend
            prefs.get_devices()
        except Exception:
            continue
        devs = [d for d in prefs.devices if d.type == backend]
        if devs:
            for d in prefs.devices:
                d.use = d.type == backend
            chosen = backend
            break
    if not chosen:
        raise RuntimeError("no OptiX/CUDA device: refusing CPU fallback for an L2 master")
    names = [d.name for d in prefs.devices if d.use]
    return {"backend": chosen, "devices": names}


def _clear_scene() -> None:
    bpy.ops.wm.read_factory_settings(use_empty=True)


def _import_backdrop(glb: Path) -> dict:
    before = set(bpy.data.objects)
    bpy.ops.import_scene.gltf(filepath=str(glb))
    imported = [o for o in bpy.data.objects if o not in before]
    dropped = 0
    for o in list(imported):
        # The rig is the single source of lights and cameras; drop any baked into the glb.
        if o.type in ("LIGHT", "CAMERA"):
            bpy.data.objects.remove(o, do_unlink=True)
            dropped += 1
    meshes = sum(1 for o in bpy.data.objects if o.type == "MESH")
    return {"meshes": meshes, "dropped_lights_cameras": dropped, "materials": len(bpy.data.materials)}


def _principled(mat):
    if not mat or not mat.use_nodes:
        return None
    return next((n for n in mat.node_tree.nodes if n.type == "BSDF_PRINCIPLED"), None)


def _apply_material_roles(overrides: list[dict]) -> list[dict]:
    applied = []
    for ov in overrides or []:
        name, role = ov.get("material_name"), ov.get("material_role")
        mat = bpy.data.materials.get(name)
        bsdf = _principled(mat)
        if bsdf is None:
            applied.append({"material": name, "role": role, "applied": False, "reason": "material_or_bsdf_missing"})
            continue
        tree = mat.node_tree
        if role == "wet_clearcoat_normal":
            bsdf.inputs["Coat Weight"].default_value = max(bsdf.inputs["Coat Weight"].default_value, 1.0)
            normal_link = next((l for l in tree.links if l.to_socket == bsdf.inputs["Normal"]), None)
            if normal_link is not None and not bsdf.inputs["Coat Normal"].is_linked:
                tree.links.new(normal_link.from_socket, bsdf.inputs["Coat Normal"])
        elif role == "subsurface_opal_lamp":
            bsdf.inputs["Subsurface Weight"].default_value = 1.0
            bsdf.inputs["Subsurface Scale"].default_value = 0.05
        elif role == "architectural_thin_glass":
            bsdf.inputs["Transmission Weight"].default_value = 1.0
            bsdf.inputs["Roughness"].default_value = 0.0
            bsdf.inputs["IOR"].default_value = 1.5
            out = next(n for n in tree.nodes if n.type == "OUTPUT_MATERIAL")
            lp = tree.nodes.new("ShaderNodeLightPath")
            tr = tree.nodes.new("ShaderNodeBsdfTransparent")
            mix = tree.nodes.new("ShaderNodeMixShader")
            tree.links.new(lp.outputs["Is Shadow Ray"], mix.inputs["Fac"])
            tree.links.new(bsdf.outputs["BSDF"], mix.inputs[1])
            tree.links.new(tr.outputs["BSDF"], mix.inputs[2])
            tree.links.new(mix.outputs["Shader"], out.inputs["Surface"])
        # standard_pbr and dithered_decal_blend: the glTF importer's Principled setup already
        # carries base PBR, KHR extensions and alpha, which Cycles renders as authored.
        applied.append({"material": name, "role": role, "applied": True})
    return applied


_BL_TYPE = {"directional": "SUN", "point": "POINT", "spot": "SPOT", "rect": "AREA"}


def _build_lights(rig_lights: list[dict], states: list[dict[str, dict]]) -> list[str]:
    ids = []
    for l in rig_lights:
        lid = l["light_id"]
        data = bpy.data.lights.new(name=lid, type=_BL_TYPE[l["kind"]])
        obj = bpy.data.objects.new(lid, data)
        bpy.context.scene.collection.objects.link(obj)
        obj.rotation_mode = "QUATERNION"
        data.use_shadow = l.get("cast_shadows", True) is not False
        if data.type == "AREA":
            data.shape, data.size = "SQUARE", 0.5
        elif data.type in ("POINT", "SPOT"):
            data.shadow_soft_size = 0.05
        for idx, frame_state in enumerate(states):
            st = frame_state[lid]
            obj.location = tm.gltf_to_blender_position(st["position_m"])
            obj.rotation_quaternion = tm.gltf_xyzw_to_blender_wxyz(st["rotation_xyzw"])
            data.energy = tm.light_power(st["kind"], st["unit"], st["value"]) if st["enabled"] else 0.0
            data.color = tm.light_color(st["kelvin"], st["rgb"])
            obj.keyframe_insert("location", frame=idx)
            obj.keyframe_insert("rotation_quaternion", frame=idx)
            data.keyframe_insert("energy", frame=idx)
            data.keyframe_insert("color", frame=idx)
        ids.append(lid)
    return ids


def _build_camera(track: list[dict]) -> dict:
    cam = bpy.data.cameras.new("take_camera")
    obj = bpy.data.objects.new("take_camera", cam)
    bpy.context.scene.collection.objects.link(obj)
    bpy.context.scene.camera = obj
    obj.rotation_mode = "QUATERNION"
    fov_err = 0.0
    for idx, f in enumerate(track):
        cam.sensor_fit = "HORIZONTAL" if str(f.get("sensor_fit", "HORIZONTAL")).upper() == "HORIZONTAL" else "VERTICAL"
        cam.sensor_width = float(f["sensor_width_mm"])
        cam.sensor_height = float(f["sensor_height_mm"])
        cam.lens = float(f["focal_length_mm"])
        cam.clip_start = float(f.get("clip_near_m", 0.05))
        cam.clip_end = float(f.get("clip_far_m", 2000.0))
        if f.get("horizontal_fov_rad"):
            fov_err = max(fov_err, abs(tm.horizontal_fov_rad(cam.sensor_width, cam.lens) - float(f["horizontal_fov_rad"])))
        obj.location = tm.gltf_to_blender_position(f["position_m"])
        obj.rotation_quaternion = tm.gltf_xyzw_to_blender_wxyz(f["rotation_xyzw"])
        obj.keyframe_insert("location", frame=idx)
        obj.keyframe_insert("rotation_quaternion", frame=idx)
        for attr in ("lens", "sensor_width", "sensor_height", "clip_start", "clip_end"):
            cam.keyframe_insert(attr, frame=idx)
    if fov_err > 1e-6:
        raise RuntimeError(f"horizontal_fov_rad disagrees with sensor/focal by {fov_err:.3e} rad")
    return {"frames": len(track), "max_fov_error_rad": fov_err}


def _setup_render(samples: int, ev100: float, write_exr: bool, exr_dir: Path) -> None:
    sc = bpy.context.scene
    sc.render.engine = "CYCLES"
    sc.cycles.device = "GPU"
    sc.cycles.samples = int(samples)
    sc.cycles.use_adaptive_sampling = True
    sc.cycles.adaptive_threshold = 0.005
    sc.cycles.use_denoising = False
    sc.render.resolution_x, sc.render.resolution_y, sc.render.resolution_percentage = WIDTH, HEIGHT, 100
    sc.render.use_motion_blur = False
    sc.render.film_transparent = False
    sc.display_settings.display_device = "sRGB"
    sc.view_settings.view_transform = "AgX"
    sc.view_settings.look = "None"
    sc.view_settings.exposure = tm.ev100_to_blender_exposure(ev100)
    sc.view_settings.gamma = 1.0
    sc.render.image_settings.file_format = "PNG"
    sc.render.image_settings.color_mode = "RGB"
    sc.render.image_settings.color_depth = "8"
    if sc.world is None:
        sc.world = bpy.data.worlds.new("take_world")
    sc.world.use_nodes = True
    bg = next(n for n in sc.world.node_tree.nodes if n.type == "BACKGROUND")
    bg.inputs["Color"].default_value = (0.0, 0.0, 0.0, 1.0)
    bg.inputs["Strength"].default_value = 0.0
    vl = sc.view_layers[0]
    vl.use_pass_z = write_exr
    vl.use_pass_vector = write_exr
    if write_exr:
        sc.use_nodes = True
        tree = sc.node_tree
        for n in list(tree.nodes):
            tree.nodes.remove(n)
        rl = tree.nodes.new("CompositorNodeRLayers")
        comp = tree.nodes.new("CompositorNodeComposite")
        tree.links.new(rl.outputs["Image"], comp.inputs["Image"])
        fo = tree.nodes.new("CompositorNodeOutputFile")
        # Multilayer output names files <base_path><frame>.exr, i.e. frame_0000.exr for frame 0.
        fo.base_path = str(exr_dir / "frame_")
        fo.format.file_format = "OPEN_EXR_MULTILAYER"
        fo.format.color_depth = "32"
        fo.format.exr_codec = "ZIP"
        fo.layer_slots.clear()
        for sock in ("Image", "Depth", "Vector"):
            fo.layer_slots.new(sock)
            tree.links.new(rl.outputs[sock], fo.inputs[sock])


def _encode_mp4(frames_dir: Path, n: int, fps: int, out: Path) -> dict:
    sc = bpy.data.scenes.new("encode")
    sc.render.resolution_x, sc.render.resolution_y, sc.render.resolution_percentage = WIDTH, HEIGHT, 100
    sc.render.fps = int(fps)
    sc.frame_start, sc.frame_end = 1, n
    # Frames are already display-referred AgX sRGB: do not tone-map them twice.
    sc.view_settings.view_transform = "Standard"
    sc.view_settings.look = "None"
    sc.sequence_editor_create()
    strips = getattr(sc.sequence_editor, "strips", None) or sc.sequence_editor.sequences
    first = frames_dir / "frame_0000.png"
    strip = strips.new_image(name="take", filepath=str(first), channel=1, frame_start=1)
    for i in range(1, n):
        strip.elements.append(f"frame_{i:04d}.png")
    strip.colorspace_settings.name = "sRGB"
    sc.render.image_settings.file_format = "FFMPEG"
    sc.render.ffmpeg.format = "MPEG4"
    sc.render.ffmpeg.codec = "H264"
    sc.render.ffmpeg.constant_rate_factor = "HIGH"
    sc.render.ffmpeg.ffmpeg_preset = "GOOD"
    sc.render.ffmpeg.audio_codec = "NONE"
    sc.render.filepath = str(out)
    sc.render.use_file_extension = False
    with bpy.context.temp_override(scene=sc):
        bpy.ops.render.render(animation=True, scene=sc.name)
    return {"path": out.name, "bytes": out.stat().st_size, "sha256": _sha256(out)}


def main() -> None:
    job = _args()
    t0 = time.time()
    out_dir = Path(job["out_dir"])
    frames_dir, exr_dir = out_dir / "frames", out_dir / "exr"
    frames_dir.mkdir(parents=True, exist_ok=True)
    take = job["take_log"]
    rig = json.loads(Path(job["rig_path"]).read_text(encoding="utf-8"))
    n = int(take["frame_count"])
    track = take["camera_track"]
    if len(track) != n:
        raise RuntimeError(f"camera_track has {len(track)} samples for frame_count {n}")
    write_exr = job.get("look") == "l2_cycles_plus_dlss5"
    if write_exr:
        exr_dir.mkdir(parents=True, exist_ok=True)
    progress = {"state": "preparing", "frames_done": 0, "frame_count": n, "started_at": t0}
    _write_json(out_dir / "progress.json", progress)

    _clear_scene()
    bpy.context.preferences.edit.keyframe_new_interpolation_type = "CONSTANT"
    device = _setup_device()
    backdrop = _import_backdrop(Path(job["scene_glb_path"]))
    roles = _apply_material_roles(rig.get("material_overrides") or [])
    states = tm.light_states_per_frame(rig.get("lights") or [], take.get("light_track") or [], [int(f["frame_id"]) for f in track])
    lights = _build_lights(rig.get("lights") or [], states)
    camera = _build_camera(track)
    ev100 = float((take.get("color") or {}).get("manual_ev100", (rig.get("color_pipeline") or {}).get("manual_ev100", 0.0)))
    _setup_render(int(job.get("samples", 4096)), ev100, write_exr, exr_dir)
    sc = bpy.context.scene
    sc.frame_start, sc.frame_end = 0, n - 1

    frames = []
    for idx in range(n):
        f0 = time.time()
        sc.frame_set(idx)
        path = frames_dir / f"frame_{idx:04d}.png"
        sc.render.filepath = str(path)
        bpy.ops.render.render(write_still=True)
        frames.append({"index": idx, "frame_id": int(track[idx]["frame_id"]), "png": path.name, "sha256": _sha256(path),
                       "render_s": round(time.time() - f0, 3)})
        if write_exr:
            src = next(exr_dir.glob(f"frame_{idx:04d}*.exr"), None) or next(exr_dir.glob(f"*{idx:04d}.exr"), None)
            if src is None:
                raise RuntimeError(f"EXR for frame {idx} missing")
            dst = exr_dir / f"frame_{idx:04d}.exr"
            if src != dst:
                os.replace(src, dst)
            frames[-1]["exr"] = dst.name
            frames[-1]["exr_sha256"] = _sha256(dst)
        progress.update(state="rendering", frames_done=idx + 1, last_frame_s=frames[-1]["render_s"])
        _write_json(out_dir / "progress.json", progress)

    progress.update(state="encoding")
    _write_json(out_dir / "progress.json", progress)
    video = _encode_mp4(frames_dir, n, int(take.get("fps", 24)), out_dir / "master.mp4")
    receipt = {
        "renderer": "blender-cycles", "blender_version": bpy.app.version_string, "device": device,
        "samples": int(job.get("samples", 4096)), "adaptive_threshold": 0.005, "denoise": False,
        "view_transform": "AgX", "look": "None", "manual_ev100": ev100,
        "exposure_stops": tm.ev100_to_blender_exposure(ev100), "resolution": [WIDTH, HEIGHT],
        "take_id": take.get("take_id"), "frame_count": n, "fps": int(take.get("fps", 24)),
        "backdrop": backdrop, "material_roles": roles, "lights": lights, "camera": camera,
        "ue5_started": False, "pak_read": False, "frames": frames, "video": video,
        "elapsed_s": round(time.time() - t0, 3),
    }
    _write_json(out_dir / "receipt.json", receipt)
    progress.update(state="done")
    _write_json(out_dir / "progress.json", progress)


if __name__ == "__main__":
    try:
        main()
    except Exception as exc:  # surface the failure to the server through progress.json
        try:
            job = _args()
            _write_json(Path(job["out_dir"]) / "progress.json", {"state": "failed", "error": f"{type(exc).__name__}: {exc}"})
        finally:
            raise
