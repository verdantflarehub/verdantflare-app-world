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
        self.applied: list[dict] = []  # engine calls actually run, batched or not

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
        elif path == "/remote/object/call" and body["functionName"] == "ApplyCalls":
            assert body["objectPath"] == "/Script/VFFrameBusExporter.Default__VFStageBatchLibrary"
            out = {"ReturnValue": ""}
            for index, call in enumerate(json.loads(body["parameters"]["CallsJson"])):
                if call["functionName"] == self.fail_function:
                    out = {"ReturnValue": f"{index}:{call['functionName']}: parameters do not match the function"}
                    break
                self.applied.append(call)
        elif path == "/remote/object/call":
            if body["functionName"] == self.fail_function:
                import urllib.error
                raise urllib.error.HTTPError(req.full_url, 400, "bad", {}, None)
            self.applied.append(body)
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
    assert len(fake.requests) == before + 1, "one Remote Control request per command"
    assert fake.applied == calls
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
    with pytest.raises(StageRCError, match=r"call 4 of 5 \(SetTemperature\)"):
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
                hw._latest_engine_frame_id, hw._latest_engine_ready_ns = fid, fid * 100
                hw._seq_first_frame.setdefault(fid // 2, fid)
            _t.sleep(0.01)
    threading.Thread(target=publish).start()
    assert hw.wait_frame_after(250, timeout=1.0) == 3
    assert hw.wait_command_seq(2, timeout=1.0) == 4
    assert hw.wait_command_seq(99, timeout=0.05) is None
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


def test_live_enhancement_fallback_rules(tmp_path):
    bus = FrameBusCoordinator(session_id="s", session_generation=1, enhancer_available=True, shm_dir=tmp_path,
                              allocate_full_shm=True)
    from frame_bus_engine import EnhancerSpec
    bus.update_enhancer(EnhancerSpec(mode="on", passes=1, intensity=0.85, local_tone=0.0, local_structure=0.5,
                                     split_x=0.5, transport="e1"))
    assert bus.record_live_enhancement(1, ok=True, wall_ms=8.0, gpu_ms=3.1) == "e1"
    # two overruns are shown as E0 but do not lock bypass; the third does
    assert bus.record_live_enhancement(2, ok=True, wall_ms=40.0) == "e0"
    assert bus.record_live_enhancement(3, ok=True, wall_ms=40.0) == "e0"
    assert not bus.degraded_bypass
    assert bus.record_live_enhancement(4, ok=True, wall_ms=40.0) == "e0"
    assert bus.degraded_bypass and bus.fallback_reason == "FRAME_TIMEOUT"
    assert bus.record_live_enhancement(5, ok=True, wall_ms=5.0) == "e0", "locked bypass stays E0"
    bus2 = FrameBusCoordinator(session_id="t", session_generation=1, enhancer_available=True, shm_dir=tmp_path,
                               allocate_full_shm=True)
    bus2.update_enhancer(EnhancerSpec(mode="split", passes=2, intensity=0.85, local_tone=0.0, local_structure=0.5,
                                      split_x=0.5, transport="e1"))
    assert bus2.record_live_enhancement(1, ok=False, wall_ms=0.0, error="NGX_EVAL_ERROR") == "e0"
    assert bus2.degraded_bypass and bus2.fallback_reason == "NGX_EVAL_ERROR"


def test_console_stamps_are_restricted():
    rc = StageRemoteControl(MAP, opener=FakeRC({}))
    call = rc.console_call("vf.Stage.AppliedCommandSeq 12")
    assert call["functionName"] == "ExecuteConsoleCommand" and call["parameters"]["WorldContextObject"] == LEVEL
    for bad in ("quit", "vf.Stage.AppliedCommandSeq 1; quit", "r.ScreenPercentage 50"):
        with pytest.raises(StageRCError):
            rc.console_call(bad)


def test_dlss5_v4_client_protocol():
    import socket
    import struct
    import threading
    import live_gpu_webrtc as lgw
    srv = socket.socket()
    srv.bind(("127.0.0.1", 0))
    srv.listen(1)
    port = srv.getsockname()[1]
    seen = {}

    def daemon():
        conn, _ = srv.accept()
        magic, kind, n = struct.unpack("<III", lgw._recv_exact(conn, 12))
        seen["attach"] = (magic, kind, lgw._recv_exact(conn, n).decode())
        conn.sendall(struct.pack("<I", 1))
        for status in (0, 0xBAD00005):
            magic, kind = struct.unpack("<II", lgw._recv_exact(conn, 8))
            body = struct.unpack("<IIIIIfffIIIII", lgw._recv_exact(conn, 52))
            seen.setdefault("frames", []).append((magic, kind, body))
            conn.sendall(struct.pack("<fIfffff", 3.5, status, 9.0, 1, 2, 3, 4))
        conn.close()
    threading.Thread(target=daemon, daemon=True).start()
    sock = lgw.dlss5_v4_attach(Path("/dev/shm/vf_frame_bus_s1"), port=port)
    assert seen["attach"] == (0x34444656, 1, "Z:\\dev\\shm\\vf_frame_bus_s1")
    assert lgw.dlss5_v4_enhance(sock, 2, passes=2, intensity=0.85, local_tone=0.0, local_structure=0.5,
                                history_reset=1, has_depth=True, has_mv=True, mv_encoding=1) == (3.5, 9.0)
    magic, kind, body = seen["frames"][0]
    assert (magic, kind) == (0x34444656, 2)
    assert body[0] == 2 and body[1:5] == (1920, 1080, 2, 1) and body[8:] == (1, 1, 1, 1, 1)
    with pytest.raises(RuntimeError, match="NGX_EVAL_ERROR"):
        lgw.dlss5_v4_enhance(sock, 0, passes=1, intensity=0.85, local_tone=0.0, local_structure=0.5,
                             history_reset=0, has_depth=True, has_mv=True, mv_encoding=1)
    sock.close()
    srv.close()


def test_bus_frame_codes_treat_slot_zero_as_a_claim():
    from live_gpu_webrtc import bus_frame_code
    assert bus_frame_code(True, 0) == (True, False, 0), "slot 0 is a claimed frame, not 'no frame'"
    assert bus_frame_code(True, 2) == (True, False, 2)
    assert bus_frame_code(True, -2) == (False, False, -1)
    assert bus_frame_code(True, -1) == (False, True, -1)
    assert bus_frame_code(False, 1) == (True, False, -1)
    assert bus_frame_code(False, 0) == (False, False, -1)
    assert bus_frame_code(False, -1) == (False, True, -1)


def test_camera_commands_send_only_changed_calls_with_the_view_change_last():
    fake = FakeRC({"cam_wide_cut": [LEVEL + ".CameraActor_1"], "cam_dolly_main": [LEVEL + ".CameraActor_0"]})
    rc = StageRemoteControl(MAP, opener=fake)
    fns = lambda calls: [c["functionName"] for c in calls]
    # First cut to a camera: optics, pose, then the view-target switch.
    assert fns(rc.build({"Camera": CAMERA}, [])) == ["SetFieldOfView", "SetAspectRatio", "K2_SetActorLocationAndRotation", "SetViewTargetWithBlend"]
    # A move of the viewed camera with unchanged optics is a single call.
    moved = dict(CAMERA, LocationCm=[-500, 220, 210])
    assert fns(rc.build({"Camera": moved}, [])) == ["K2_SetActorLocationAndRotation"]
    # Changed focal length on the same camera: optics first, the move (view change) last.
    zoom = dict(moved, FocalLengthMm=50)
    assert fns(rc.build({"Camera": zoom}, [])) == ["SetFieldOfView", "K2_SetActorLocationAndRotation"]
    # Cutting to another camera places it and switches the view last.
    other = dict(CAMERA, CameraId="cam_dolly_main")
    assert fns(rc.build({"Camera": other}, []))[-2:] == ["K2_SetActorLocationAndRotation", "SetViewTargetWithBlend"]


def test_cut_is_derived_from_the_first_frame_stamped_with_the_cut_seq(tmp_path):
    from live_gpu_webrtc import LiveHardwareController
    hw = LiveHardwareController(ddc_root=tmp_path, ngx_root=tmp_path)
    hw.register_cut(7)
    # Session start: the exporter flags the first frame itself.
    assert hw.history_reset_for(0, 1) == 1
    assert hw.history_reset_for(6, 0) == 0
    assert hw.history_reset_for(7, 0) == 1  # first frame carrying the cut's seq
    assert hw.history_reset_for(7, 0) == 0
    assert hw.history_reset_for(9, 0) == 0  # later non-cut commands
    hw.register_cut(11)
    assert hw.history_reset_for(12, 0) == 1  # a skipped-over cut seq still resets once


def test_light_delta_calls_switch_on_and_off_in_one_visible_tick():
    fake = FakeRC({"key_top": [LEVEL + ".DirectionalLight_0"]})
    rc = StageRemoteControl(MAP, opener=fake)
    actor = rc.actor("key_top")
    on = dict(LIGHT, bVisible=True)
    calls, eff = rc.light_delta_calls(actor, on)
    # First send: every property while hidden-or-unknown, then the visibility call that shows it.
    assert calls[-1]["functionName"] == "SetVisibility" and eff == len(calls) - 1
    calls, eff = rc.light_delta_calls(actor, on)
    assert calls == [] and eff == -1, "nothing changed, nothing sent"
    calls, eff = rc.light_delta_calls(actor, dict(on, Intensity=on["Intensity"] * 2))
    assert [c["functionName"] for c in calls] == ["SetIntensity"] and eff == 0
    off = dict(on, bVisible=False, Intensity=0.0)
    calls, eff = rc.light_delta_calls(actor, off)
    # Switching off hides first: the rest of the update is invisible.
    assert [c["functionName"] for c in calls] == ["SetVisibility", "SetIntensity"] and eff == 0
    back = dict(off, bVisible=True, Intensity=400.0)
    calls, eff = rc.light_delta_calls(actor, back)
    assert [c["functionName"] for c in calls] == ["SetIntensity", "SetVisibility"] and eff == 1


def test_failed_light_update_resends_everything():
    fake = FakeRC({"key_top": [LEVEL + ".DirectionalLight_0"]}, fail_function="SetTemperature")
    rc = StageRemoteControl(MAP, opener=fake)
    with pytest.raises(StageRCError):
        rc.run(rc.build({}, [LIGHT]))
    calls, _ = rc.light_delta_calls(rc.actor("key_top"), LIGHT)
    assert len(calls) == 5, "state is forgotten after a failure"


def test_unbatched_runtime_sends_calls_one_by_one(monkeypatch):
    monkeypatch.setenv("VF_STAGE_RC_BATCH", "0")
    fake = FakeRC({"key_top": [LEVEL + ".DirectionalLight_0"]}, fail_function="SetTemperature")
    rc = StageRemoteControl(MAP, opener=fake)
    assert rc.batch is False
    calls = rc.build({}, [LIGHT])
    before = len(fake.requests)
    with pytest.raises(StageRCError, match=r"call 4 of 5 \(SetTemperature\)"):
        rc.run(calls)
    assert [b["functionName"] for _, b in fake.requests[before:]] == [c["functionName"] for c in calls[:4]]


def test_batch_transport_failure_forgets_light_state():
    rc = StageRemoteControl(MAP, opener=FakeRC({"key_top": [LEVEL + ".DirectionalLight_0"]}), batch=True)
    rc.actor("key_top")

    def broken(req, timeout):
        import urllib.error
        raise urllib.error.HTTPError(req.full_url, 500, "boom", {}, None)

    rc._open = broken
    with pytest.raises(StageRCError, match="batch of 5 calls failed"):
        rc.run(rc.build({}, [LIGHT]))
    calls, _ = rc.light_delta_calls(rc.actor("key_top"), LIGHT)
    assert len(calls) == 5


def test_light_phases_keep_one_color_setter_per_tick():
    rc = StageRemoteControl(MAP, opener=FakeRC({"key_top": [LEVEL + ".DirectionalLight_0"]}), batch=True)
    actor = rc.actor("key_top")
    a = dict(LIGHT, bVisible=True)
    rc.light_phases(actor, a)
    b = dict(a, RotationQuatXYZW=[0, 0, 0, 1], Intensity=20000.0, TemperatureK=8000.0)
    phases, eff = rc.light_phases(actor, b)
    # S3 key command: the move and the brightness step together, the temperature one tick later.
    assert [[c["functionName"] for c in p] for p in phases] == [["K2_SetActorLocationAndRotation", "SetIntensity"], ["SetTemperature"]]
    assert eff == 0
    assert rc.light_phases(actor, b) == ([], -1)
    phases, eff = rc.light_phases(actor, dict(b, bVisible=False))
    assert [[c["functionName"] for c in p] for p in phases] == [["SetVisibility"]] and eff == 0


def test_light_cues_go_out_in_phases_with_the_stamp_last(monkeypatch):
    import itertools
    import main

    ticks = itertools.count(100)
    monkeypatch.setattr(main, "_monotonic_raw_ns", lambda: next(ticks))
    fake = FakeRC({"key_top": [LEVEL + ".DirectionalLight_0"], "fill": [LEVEL + ".PointLight_2"]})
    rc = StageRemoteControl(MAP, opener=fake, batch=True)
    rc.actor("key_top"), rc.actor("fill")
    stamp = rc.console_call("vf.Stage.AppliedCommandSeq 7")
    # key_top is switched on (shown in its own last phase); fill starts hidden (hidden in the first).
    lights = [dict(LIGHT, bVisible=True), dict(LIGHT, LightId="fill", IntensityUnits="Candelas")]
    before = len(fake.requests)
    effects = main.run_light_cues(rc, None, lights, [stamp])
    sent = fake.requests[before:]
    assert len(sent) == 4, "phases: move+brightness, temperature, color, show key_top with the stamp"
    assert fake.applied[-2]["functionName"] == "SetVisibility" and fake.applied[-1] == stamp
    first = [c["functionName"] for c in json.loads(sent[0][1]["parameters"]["CallsJson"])]
    assert first == ["K2_SetActorLocationAndRotation", "SetIntensity", "SetVisibility", "K2_SetActorLocationAndRotation",
                     "SetIntensityUnits", "SetIntensity"]
    assert effects == [("key_top", 103), ("fill", 100)]
    before = len(fake.requests)
    assert main.run_light_cues(rc, None, lights, []) == [], "unchanged lights send nothing"
    assert len(fake.requests) == before


def test_debug_camera_whitelist_and_reset():
    rc = StageRemoteControl(MAP, opener=FakeRC({}))
    assert rc.debug_camera_calls({}, "scene") == []
    views = {"a":"scene", "b":"surface", "c":"hit", "d":"r.ScreenPercentage 50"}
    for key, mode in (("a",3),("b",5),("c",0),("d",0),("missing",0)):
        call, = rc.debug_camera_calls(views, key)
        assert call["functionName"] == "ExecuteConsoleCommand"
        assert call["parameters"] == {"WorldContextObject": LEVEL, "Command": f"r.Lumen.Visualize {mode}"}
    with pytest.raises(StageRCError):
        rc.console_call("r.Lumen.Visualize 5")
