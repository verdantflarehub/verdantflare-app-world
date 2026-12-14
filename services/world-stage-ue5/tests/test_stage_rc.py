import io
import json
import math
import sys
from pathlib import Path

import pytest

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))

from frame_bus_engine import FrameBusCoordinator  # noqa: E402
from stage_rc import (  # noqa: E402
    StageRCError, StageRemoteControl, horizontal_fov_deg, quat_to_rotator,
)

MAP = "/StagePkg_abc_0d127e0917e7/Stage"
LEVEL = MAP + ".Stage:PersistentLevel"


class FakeRC:
    """Minimal Remote Control server: tag lookup, player controller and batch."""

    def __init__(self, tags: dict[str, list[str]], fail_function: str | None = None) -> None:
        self.tags = tags
        self.fail_function = fail_function
        self.requests: list[tuple[str, dict]] = []

    def __call__(self, req, timeout):
        body = json.loads(req.data)
        path = req.full_url.split("30010", 1)[1]
        self.requests.append((path, body))
        if path == "/remote/object/call" and body["functionName"] == "GetAllActorsWithTag":
            assert body["parameters"]["WorldContextObject"] == LEVEL
            out = {"OutActors": self.tags.get(body["parameters"]["Tag"], [])}
        elif path == "/remote/object/call" and body["functionName"] == "GetPlayerController":
            out = {"ReturnValue": LEVEL + ".PlayerController_1"}
        elif path == "/remote/batch":
            raise AssertionError("batch crashes the packaged runtime and must not be used")
        elif path == "/remote/object/call":
            if body["functionName"] == self.fail_function:
                import urllib.error
                raise urllib.error.HTTPError(req.full_url, 400, "bad", {}, None)
            out = {}
        else:
            raise AssertionError(path)
        return io.BytesIO(json.dumps(out).encode())


LIGHT = {"LightId": "key_top", "LocationCm": [0, 0, 650], "RotationQuatXYZW": [0, 0.3826834, 0, 0.9238795],
         "Intensity": 2400.0, "IntensityUnits": "Lux", "TemperatureK": 3000.0, "bUseTemperature": True,
         "LinearColor": [1, 0.9, 0.8], "bVisible": False}
CAMERA = {"CameraId": "cam_wide_cut", "LocationCm": [-540, 220, 210], "RotationQuatXYZW": [0, 0, 0.1736482, 0.9848078],
          "SensorWidthMm": 36, "SensorHeightMm": 20.25, "FocalLengthMm": 24, "ClipNearCm": 10, "ClipFarCm": 100000,
          "Transition": "cut"}


def test_quat_to_rotator_matches_ue_conventions():
    assert quat_to_rotator([0, 0, 0, 1]) == pytest.approx({"Pitch": 0, "Yaw": 0, "Roll": 0})
    s = math.sin(math.radians(20) / 2)
    assert quat_to_rotator([0, 0, s, math.cos(math.radians(20) / 2)])["Yaw"] == pytest.approx(20)
    # 45 degree pitch about +Y (UE pitches nose-up for positive pitch about -Y in FQuat terms)
    r = quat_to_rotator([0, 0.3826834, 0, 0.9238795])
    assert abs(r["Pitch"]) == pytest.approx(45, abs=1e-4) and r["Yaw"] == pytest.approx(0, abs=1e-4)


def test_fov_from_sensor_and_focal():
    assert horizontal_fov_deg(36, 35) == pytest.approx(54.43, abs=0.01)
    with pytest.raises(StageRCError):
        horizontal_fov_deg(36, 0)


def test_level_path_and_bad_map():
    assert StageRemoteControl(MAP).level == LEVEL
    assert StageRemoteControl(MAP + ".Stage").level == LEVEL
    with pytest.raises(StageRCError):
        StageRemoteControl("/Game/Evil:PersistentLevel")


def test_build_and_run_light_and_camera_sequentially():
    fake = FakeRC({"key_top": [LEVEL + ".DirectionalLight_0"], "cam_wide_cut": [LEVEL + ".CameraActor_1"]})
    rc = StageRemoteControl(MAP, opener=fake)
    calls = rc.build({"Camera": CAMERA}, [LIGHT])
    fns = [(c["objectPath"].rsplit(".", 1)[-1], c["functionName"]) for c in calls]
    assert ("DirectionalLight_0", "K2_SetActorLocationAndRotation") in fns
    assert ("LightComponent0", "SetIntensity") in fns and ("LightComponent0", "SetVisibility") in fns
    assert not any(f == "SetIntensityUnits" for _, f in fns), "directional lights keep lux"
    assert fns[-1] == ("PlayerController_1", "SetViewTargetWithBlend")
    fov = next(c for c in calls if c["functionName"] == "SetFieldOfView")["parameters"]["InFieldOfView"]
    assert fov == pytest.approx(horizontal_fov_deg(36, 24))
    before = len(fake.requests)
    rc.run(calls)
    sent = [b for _, b in fake.requests[before:]]
    assert sent == calls
    # actor lookups are cached per tag
    rc.build({}, [LIGHT])
    assert sum(1 for p, b in fake.requests if b.get("functionName") == "GetAllActorsWithTag") == 2


def test_point_light_sets_units_and_unknown_tag_fails():
    fake = FakeRC({"globe": [LEVEL + ".PointLight_3"]})
    rc = StageRemoteControl(MAP, opener=fake)
    calls = rc.build({}, [dict(LIGHT, LightId="globe", IntensityUnits="Candelas")])
    assert any(c["functionName"] == "SetIntensityUnits" and c["parameters"]["NewIntensityUnits"] == "Candelas" for c in calls)
    with pytest.raises(StageRCError, match="resolved to 0 actors"):
        rc.build({}, [dict(LIGHT, LightId="missing")])


def test_call_failure_names_the_failed_step():
    fake = FakeRC({"key_top": [LEVEL + ".DirectionalLight_0"]}, fail_function="SetTemperature")
    rc = StageRemoteControl(MAP, opener=fake)
    with pytest.raises(StageRCError, match=r"call 3 of 5 \(SetTemperature\)"):
        rc.run(rc.build({}, [LIGHT]))


def test_engine_ring_telemetry_reports_interval_and_bus_wait(tmp_path):
    bus = FrameBusCoordinator(session_id="s", session_generation=1, enhancer_available=False, shm_dir=tmp_path,
                              allocate_full_shm=True)
    t = 1_000_000_000
    for i in range(1, 11):
        bus.record_engine_frame(i, t + i * 5_000_000, t + i * 5_000_000 + 300_000)
    snap = bus.metrics_snapshot()
    assert snap["ue_gpu_ms"] == pytest.approx(5.0)
    assert snap["bus_wait_ms"] == pytest.approx(0.3)
    assert snap["enhancer_gpu_ms"] == 0.0


def test_wait_frame_after_and_frame_scheduling(tmp_path):
    import threading
    from live_gpu_webrtc import LiveHardwareController
    hw = LiveHardwareController(ddc_root=tmp_path, ngx_root=tmp_path)
    with pytest.raises(TimeoutError):
        hw.wait_frame_after(10, timeout=0.05)

    def publish():
        import time as _t
        for fid in range(1, 6):
            with hw._lock:
                hw._latest_frame_id, hw._latest_timestamp_ns = fid, fid * 100
            _t.sleep(0.01)
    threading.Thread(target=publish).start()
    assert hw.wait_frame_after(250, timeout=1.0) == 3
    ran = []
    hw.schedule_at_frame(7, lambda: ran.append(7))
    assert hw._scheduled and hw._scheduled[0][0] == 7
    hw.stop_all()
    assert hw._scheduled == [] and ran == []


def test_images_copy_every_local_module_main_imports():
    import ast
    root = Path(__file__).resolve().parents[1]
    local = {p.stem for p in root.glob("*.py")}
    imported = set()
    for node in ast.walk(ast.parse((root / "main.py").read_text(encoding="utf-8"))):
        if isinstance(node, ast.ImportFrom) and node.module in local:
            imported.add(node.module)
        elif isinstance(node, ast.Import):
            imported |= {a.name for a in node.names if a.name in local}
    assert "stage_rc" in imported
    for dockerfile in ("Dockerfile", "Dockerfile.replay"):
        copied = " ".join(l for l in (root / dockerfile).read_text(encoding="utf-8").splitlines() if l.startswith("COPY"))
        missing = sorted(m for m in imported if f"{m}.py" not in copied)
        assert not missing, f"{dockerfile} does not copy {missing}"
