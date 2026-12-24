import importlib.util
import sys
from pathlib import Path
from unittest.mock import Mock

import pytest

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT))
from cook_runner import StageRigCookError, validate_stage_options


def test_complete_mesh_or_fail(monkeypatch):
    monkeypatch.delenv("VF_IMPORT_PLAN", raising=False)
    monkeypatch.setitem(sys.modules, "unreal", Mock())
    spec = importlib.util.spec_from_file_location("stage_import", ROOT / "import_stage_scene.py")
    mod = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(mod)
    doc = {"meshes": [{"primitives": [{"indices": 0}, {"attributes": {"POSITION": 1}}]}],
           "accessors": [{"count": 585294}, {"count": 3}]}
    assert mod.glb_triangle_count(doc) == 195099
    mesh = Mock()
    editor = mod.unreal.get_editor_subsystem.return_value
    settings = editor.get_nanite_settings.return_value
    settings.enabled = True
    mesh.get_num_triangles.side_effect = [5867, 195099]
    result = mod.configure_meshes({"mesh": mesh}, 195099)
    assert not settings.enabled and result["source"] == 195099
    editor.set_nanite_settings.assert_called_once_with(mesh, settings, True)
    mesh.get_num_triangles.side_effect = [5867, 5867]
    with pytest.raises(ValueError, match="LOD0=5867"):
        mod.configure_meshes({"mesh": mesh}, 195099)


def test_optional_indoor_lighting():
    rig = {"color_pipeline": {}, "lights": [{"kind": "point"}, {"kind": "spot"}]}
    assert validate_stage_options(rig) == {}
    rig["environment"] = {"intensity": .32, "color": [1, 1, 1], "background_srgb8": [154]*3}
    rig["color_pipeline"]["white_temp_k"] = 5000
    rig["lights"] = [{"kind": "rect", "width_m": 1, "height_m": 2},
                     {"kind": "point", "source_radius_m": .3}]
    assert validate_stage_options(rig)["white_temp_k"] == 5000
    for bad in ({"kind": "rect", "width_m": 1}, {"kind": "rect", "source_radius_m": .5},
                {"kind": "point", "source_radius_m": -1}):
        with pytest.raises(StageRigCookError):
            validate_stage_options(dict(rig, lights=[bad]))
    rig["environment"]["background_srgb8"][0] = 256
    with pytest.raises(StageRigCookError):
        validate_stage_options(rig)
