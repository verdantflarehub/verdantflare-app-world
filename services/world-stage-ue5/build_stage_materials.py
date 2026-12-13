"""Generate the stage base project's five role materials inside Unreal Editor."""
import unreal


ROOT = "/Game/VFStageBase"
assets = unreal.EditorAssetLibrary
graph = unreal.MaterialEditingLibrary


def connect_parameter(material, expression_class, name, default, prop):
    node = graph.create_material_expression(material, expression_class)
    node.set_editor_property("parameter_name", name)
    node.set_editor_property("default_value", default)
    if not graph.connect_material_property(node, "", prop):
        raise RuntimeError(f"Failed to connect {name}")
    return node


def create_surface(name, glass):
    path = f"{ROOT}/{name}"
    if assets.does_asset_exist(path):
        return
    material = unreal.AssetToolsHelpers.get_asset_tools().create_asset(
        name, ROOT, unreal.Material, unreal.MaterialFactoryNew()
    )
    if not material:
        raise RuntimeError(f"Failed to create {path}")
    prop = unreal.MaterialProperty
    vector = unreal.MaterialExpressionVectorParameter
    scalar = unreal.MaterialExpressionScalarParameter
    if glass:
        material.set_editor_property("blend_mode", unreal.BlendMode.BLEND_TRANSLUCENT)
        material.set_editor_property("shading_model", unreal.MaterialShadingModel.MSM_THIN_TRANSLUCENT)
        material.set_editor_property("translucency_lighting_mode", unreal.TranslucencyLightingMode.TLM_SURFACE_PER_PIXEL_LIGHTING)
        tint = graph.create_material_expression(material, vector)
        tint.set_editor_property("parameter_name", "TransmittanceColor")
        tint.set_editor_property("default_value", unreal.LinearColor(1, 1, 1, 1))
        output = graph.create_material_expression(material, unreal.MaterialExpressionThinTranslucentMaterialOutput)
        if not graph.connect_material_expressions(tint, "", output, ""):
            raise RuntimeError("Failed to connect thin transmittance")
        connect_parameter(material, scalar, "Opacity", 0.1, prop.MP_OPACITY)
    else:
        connect_parameter(material, scalar, "Metallic", 0.0, prop.MP_METALLIC)
    connect_parameter(material, vector, "BaseColor", unreal.LinearColor(1, 1, 1, 1), prop.MP_BASE_COLOR)
    connect_parameter(material, scalar, "Roughness", 0.08 if glass else 0.5, prop.MP_ROUGHNESS)
    graph.recompile_material(material)
    if not assets.save_loaded_asset(material, only_if_is_dirty=False):
        raise RuntimeError(f"Failed to save {path}")


def configure_clearcoat_normals(material):
    path = material.get_path_name()
    existing = [node for node in unreal.ObjectIterator(unreal.MaterialExpressionClearCoatNormalCustomOutput)
                if node.get_path_name().startswith(path + ":")]
    if existing:
        if len(existing) != 1 or not graph.get_inputs_for_material_expression(material, existing[0]):
            raise RuntimeError(f"Invalid clearcoat bottom normal in {path}")
        return
    normal = graph.get_material_property_input_node(material, unreal.MaterialProperty.MP_NORMAL)
    if not normal:
        raise RuntimeError(f"Missing substrate normal in {path}")
    bottom = graph.create_material_expression(material, unreal.MaterialExpressionClearCoatNormalCustomOutput)
    if not graph.connect_material_expressions(normal, "", bottom, ""):
        raise RuntimeError(f"Failed to connect clearcoat bottom normal in {path}")
    coat = graph.create_material_expression(material, unreal.MaterialExpressionTextureSampleParameter2D)
    coat.set_editor_property("parameter_name", "ClearCoatNormalTexture")
    flat = unreal.load_object(None, "/Engine/EngineMaterials/DefaultNormal.DefaultNormal")
    if not isinstance(flat, unreal.Texture2D):
        raise RuntimeError("Cannot load the default tangent-space normal texture")
    coat.set_editor_property("texture", flat)
    coat.set_editor_property("sampler_type", unreal.MaterialSamplerType.SAMPLERTYPE_NORMAL)
    if not graph.connect_material_property(coat, "RGB", unreal.MaterialProperty.MP_NORMAL):
        raise RuntimeError(f"Failed to connect clearcoat surface normal in {path}")
    graph.recompile_material(material)
    if not assets.save_loaded_asset(material, only_if_is_dirty=False):
        raise RuntimeError(f"Failed to save {path}")


assets.make_directory(ROOT)
for source, target in (
    ("M_BistroWetCobblestoneV2", "M_VFWetClearcoatV2"),
    ("M_BistroDitheredDecalV1", "M_VFDitheredDecalV1"),
    ("M_BistroAwningGlobeV1", "M_VFOpalLampV1"),
):
    path = f"{ROOT}/{target}"
    if not assets.does_asset_exist(path):
        material = assets.duplicate_asset(f"/Game/BistroStage/{source}", path)
        if not material or not assets.save_loaded_asset(material, only_if_is_dirty=False):
            raise RuntimeError(f"Failed to install {path}")
    if target == "M_VFWetClearcoatV2":
        configure_clearcoat_normals(assets.load_asset(path))
create_surface("M_VFStandardPBRV1", glass=False)
create_surface("M_VFArchThinGlassV1", glass=True)
