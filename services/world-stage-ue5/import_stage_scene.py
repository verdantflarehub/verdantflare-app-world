"""Executed inside the UE editor after mounting the scene's content plugin."""
import hashlib
import json
import math
import os
import shutil
import struct
from pathlib import Path

import unreal


def import_source(source_path, work_dir, overrides, clearcoat_master):
    # Interchange derives object names from texture labels. glTF references
    # textures by index, so unique labels preserve all bindings and samplers.
    with source_path.open("rb") as stream:
        magic, version, size = struct.unpack("<4sII", stream.read(12))
        length, kind = struct.unpack("<I4s", stream.read(8))
        if (magic, version, kind) != (b"glTF", 2, b"JSON"):
            raise ValueError("Expected a glTF 2 binary scene")
        document = json.loads(stream.read(length))
        explicit = {item["slot_name"] for item in overrides}
        for material in document.get("materials", []):
            name = material.get("name")
            coat = material.get("extensions", {}).get("KHR_materials_clearcoat", {})
            if name and name not in explicit and coat.get("clearcoatFactor", 0) > 0:
                overrides.append({"slot_name": name, "material_role": "wet_clearcoat_normal",
                                  "ue5_master_material": clearcoat_master})
                explicit.add(name)
        textures = document.get("textures", [])
        if not textures:
            return source_path
        if any("uri" in entry and not entry["uri"].startswith("data:") for group in
               ("images", "buffers") for entry in document.get(group, [])):
            return source_path
        for index, texture in enumerate(textures):
            texture["name"] = f"VFTexture_{index:06d}"
        for index, image in enumerate(document.get("images", [])):
            image["name"] = f"VFImage_{index:06d}"
        header = json.dumps(document, separators=(",", ":")).encode("utf-8")
        header += b" " * (-len(header) % 4)
        dest = work_dir / "interchange_input.glb"
        with dest.open("wb") as out:
            out.write(struct.pack("<4sIII4s", magic, version, size - length + len(header), len(header), kind))
            out.write(header)
            shutil.copyfileobj(stream, out)
    return dest


def bind_material_roles(meshes, overrides, mount):
    bindings = {}
    by_name = {item["slot_name"]: item for item in overrides}
    for mesh in meshes.values():
        slots = mesh.get_editor_property("static_materials")
        for index, slot in enumerate(slots):
            name = str(slot.get_editor_property("imported_material_slot_name"))
            if name not in by_name:
                name = str(slot.get_editor_property("material_slot_name"))
            if name not in by_name:
                continue
            spec = by_name[name]
            source = slot.get_editor_property("material_interface")
            if not isinstance(source, unreal.MaterialInstanceConstant):
                raise RuntimeError(f"Expected imported material instance for {name}")
            parent = unreal.EditorAssetLibrary.load_asset(spec["ue5_master_material"])
            if not parent:
                raise RuntimeError(f"Missing stage master material for {name}")
            asset_id = hashlib.sha256((name + source.get_path_name()).encode()).hexdigest()[:20]
            target = f"{mount}/Roles/MI_{asset_id}"
            instance = unreal.EditorAssetLibrary.load_asset(target) if unreal.EditorAssetLibrary.does_asset_exist(target) else None
            if not instance:
                instance = unreal.EditorAssetLibrary.duplicate_asset(source.get_path_name(), target)
                if not instance:
                    raise RuntimeError(f"Unable to duplicate imported material for {name}")
                unreal.MaterialEditingLibrary.set_material_instance_parent(instance, parent)
                unreal.MaterialEditingLibrary.update_material_instance(instance)
            mesh.set_material(index, instance)
            if instance.get_editor_property("parent") != parent or mesh.get_material(index) != instance:
                raise RuntimeError(f"Failed to bind stage master material for {name}")
            bindings[name] = spec["ue5_master_material"]
    missing = sorted(by_name.keys() - bindings.keys())
    if missing:
        raise RuntimeError(f"Imported scene has no matching slots for {missing}")
    return bindings


def spawn_stage_rig(plan):
    actors = unreal.get_editor_subsystem(unreal.EditorActorSubsystem)
    def spawn(cls, spec, name):
        rot = unreal.Quat(*spec["ue_rotation_xyzw"]).rotator()
        actor = actors.spawn_actor_from_class(cls, unreal.Vector(*spec["ue_position_cm"]), rot)
        actor.set_actor_label(name)
        actor.set_editor_property("tags", [name])
        return actor

    lights = {}
    classes = {"directional": unreal.DirectionalLight, "point": unreal.PointLight, "spot": unreal.SpotLight}
    for spec in plan["converted_lights"]:
        kind = spec["kind"]
        actor = spawn(classes[kind], spec, spec["light_id"])
        light = actor.get_component_by_class(unreal.LightComponent)
        light.set_mobility(unreal.ComponentMobility.MOVABLE)
        if kind != "directional":
            light.set_editor_property("intensity_units", unreal.LightUnits.CANDELAS)
        intensity = spec["illuminance_lux"] if kind == "directional" else spec["luminous_intensity_cd"]
        light.set_intensity(intensity)
        light.set_editor_property("use_temperature", True)
        light.set_temperature(spec["kelvin"])
        light.set_light_color(unreal.LinearColor(*spec.get("tint_rgb", [1, 1, 1]), 1))
        light.set_cast_shadows(spec.get("cast_shadows", True))
        light.set_visibility(spec.get("enabled", True))
        lights[spec["light_id"]] = light.get_editor_property("intensity")

    cameras = []
    for index, spec in enumerate(plan["converted_cameras"]):
        actor = spawn(unreal.CameraActor, spec, spec["camera_id"])
        camera = actor.get_component_by_class(unreal.CameraComponent)
        width, height = spec["sensor_width_mm"], spec["sensor_height_mm"]
        camera.set_aspect_ratio(width / height)
        camera.set_field_of_view(math.degrees(2 * math.atan(width / (2 * spec["focal_length_mm"]))))
        exposure = camera.get_editor_property("post_process_settings")
        # EV100 = log2(N² / t) at ISO 100. UE camera_shutter_speed is 1/t.
        aperture = 4.0
        for field, value in {
            "auto_exposure_method": unreal.AutoExposureMethod.AEM_MANUAL,
            "auto_exposure_apply_physical_camera_exposure": True,
            "auto_exposure_bias": 0.0,
            "camera_iso": 100.0,
            "depth_of_field_fstop": aperture,
            "camera_shutter_speed": 2 ** plan["manual_ev100"] / aperture ** 2,
        }.items():
            exposure.set_editor_property("override_" + field, True)
            exposure.set_editor_property(field, value)
        camera.set_editor_property("post_process_settings", exposure)
        camera.set_editor_property("post_process_blend_weight", 1.0)
        if index == 0:
            actor.set_editor_property("auto_activate_for_player", unreal.AutoReceiveInput.PLAYER0)
        settings = camera.get_editor_property("post_process_settings")
        ev100 = math.log2(settings.camera_shutter_speed * settings.depth_of_field_fstop ** 2
                          * 100.0 / settings.camera_iso)
        cameras.append({"camera_id": spec["camera_id"], "ev100": ev100})
    return {"lights": lights, "cameras": cameras}


def import_scene():
    plan = json.loads(Path(os.environ["VF_IMPORT_PLAN"]).read_text(encoding="utf-8"))
    mount = "/" + os.environ["VF_IMPORT_PLUGIN"]
    level = unreal.get_editor_subsystem(unreal.LevelEditorSubsystem)
    if not level.new_level(mount + "/Stage"):
        raise RuntimeError("Unable to create the scene level")
    overrides = list(plan["mapped_overrides"])
    path = import_source(Path(plan["scene_glb_path"]), Path(os.environ["VF_IMPORT_PLAN"]).parent,
                         overrides, plan["clearcoat_master"])
    source = unreal.InterchangeManager.create_source_data(str(path))
    options = unreal.ImportAssetParameters()
    options.is_automated = True
    manager = unreal.InterchangeManager.get_interchange_manager_scripted()
    actor_system = unreal.get_editor_subsystem(unreal.EditorActorSubsystem)
    existing = set(actor_system.get_all_level_actors())
    if not manager.import_scene(mount + "/Assets", source, options):
        raise RuntimeError("Interchange scene import failed")
    actors = set(actor_system.get_all_level_actors()) - existing
    # Interchange imports glTF (x, y, z) as UE (x, z, y). The Stage Rig
    # uses (-z, x, y). Rotate imported roots once about the stage origin.
    basis = unreal.Rotator(yaw=90.0).quaternion()
    for actor in actors:
        if actor.get_attach_parent_actor() not in actors:
            location = basis.rotate_vector(actor.get_actor_location())
            rotation = (basis * actor.get_actor_rotation().quaternion()).rotator()
            actor.set_actor_location_and_rotation(location, rotation, False, True)
    meshes = {}
    for actor in actors:
        for component in actor.get_components_by_class(unreal.StaticMeshComponent):
            mesh = component.static_mesh
            if mesh and mesh.get_path_name().startswith(mount + "/"):
                meshes[mesh.get_path_name()] = mesh
    if not meshes:
        raise RuntimeError("Interchange imported no static meshes into the scene plugin")
    bindings = bind_material_roles(meshes, overrides, mount)
    rig = spawn_stage_rig(plan)
    if not level.save_current_level() or not unreal.EditorAssetLibrary.save_directory(mount):
        raise RuntimeError("Unable to save imported scene assets")
    Path(os.environ["VF_IMPORT_RECEIPT"]).write_text(
        json.dumps({"level": mount + "/Stage", "meshes": sorted(meshes), "material_bindings": bindings,
                    "stage_rig": rig}), encoding="utf-8"
    )


import_scene()
