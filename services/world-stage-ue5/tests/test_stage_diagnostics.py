import importlib.util
import json
from pathlib import Path
import struct
import sys
from unittest.mock import Mock

import numpy as np
import pytest

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0,str(ROOT))
from cook_runner import validate_stage_options, StageRigCookError
from partition_scene import partition_scene, read_glb


def test_debug_presets_closed():
    rig = {"color_pipeline":{}, "cameras":[{"camera_id":"a"}]}
    for opt in ({"debug_views":{"a":"hit"}}, {"debug_session":True,"debug_views":{"a":"exec"}},
                {"debug_session":True,"debug_views":{"b":"surface"}}, {"room_rects_xz":[[0,1,1,0]]},
                {"compensate_background":True},{"agx_mhc":1},{"lights":[{"visible_glossy":1}]}):
        with pytest.raises(StageRigCookError):
            validate_stage_options(dict(rig,**opt))
    assert validate_stage_options(rig)=={}
    for mode in ("scene","surface","white_off","agx","film","hit"):
        valid = dict(rig,debug_session=True,debug_views={"a":mode})
        assert validate_stage_options(valid)["debug_views"]=={"a":mode}


def test_camera_profiles(monkeypatch):
    monkeypatch.delenv("VF_IMPORT_PLAN",raising=False)
    monkeypatch.setitem(sys.modules,"unreal",Mock())
    spec = importlib.util.spec_from_file_location("ue_import",ROOT/"import_stage_scene.py")
    m = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(m)
    assert m.camera_options({}, "plain", None)=={}
    plan = {"debug_views":{"a":"white_off","b":"agx","c":"hit"},"white_temp_k":5000}
    assert m.camera_options(plan,"a",None)["white_temp"]==6500
    assert m.camera_options(plan,"b",123)["color_grading_lut"]==123
    assert "lumen_ray_lighting_mode" in m.camera_options(plan,"c",None)
    assert m.source_white(6500)==[1,1,1]
    r,g,b=m.source_white(5000)
    assert r>g>b>0
    assert len(bytes.fromhex((ROOT/"agx_mhc.hex").read_text()))==16**3*3


def test_exact_partition(tmp_path):
    pos=np.array([[0,0,0],[0,0,1],[1,0,0],[3,0,0],[4,0,0],[4,0,1]],"<f4")
    raw=pos.tobytes()+np.arange(6,dtype="<u2").tobytes()
    doc={"nodes":[{"mesh":0}],"meshes":[{"primitives":[{"material":0,"indices":1,
         "attributes":{"POSITION":0,"NORMAL":0,"TEXCOORD_1":0}}]}],"buffers":[{"byteLength":len(raw)}],
         "bufferViews":[{"buffer":0,"byteLength":72},{"buffer":0,"byteOffset":72,"byteLength":12}],
         "accessors":[{"componentType":5126,"count":6,"type":"VEC3","bufferView":0},
                      {"componentType":5123,"count":6,"type":"SCALAR","bufferView":1}]}
    h=json.dumps(doc).encode()
    h+=b" "*(-len(h)%4)
    src=tmp_path/"scene.glb"
    dest=tmp_path/"interchange_input.glb"
    data=struct.pack("<4sIII4s",b"glTF",2,28+len(h)+len(raw),len(h),b"JSON")+h+struct.pack("<I4s",len(raw),b"BIN\0")+raw
    src.write_bytes(data)
    report=partition_scene(src,dest,[[0,0,2,2],[2,0,5,2]])
    assert src.read_bytes()==data
    assert report["triangles"]==2 and report["groups"]==2
    assert len(read_glb(dest)[0]["meshes"])==2
