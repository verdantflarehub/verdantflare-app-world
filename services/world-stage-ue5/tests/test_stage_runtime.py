from __future__ import annotations

import hashlib
import json
import math
import sys
from pathlib import Path

import pytest
from fastapi.testclient import TestClient

SERVICE_DIR = Path(__file__).resolve().parents[1]
if str(SERVICE_DIR) not in sys.path:
    sys.path.insert(0, str(SERVICE_DIR))

from cook_runner import (
    StageRigCookError,
    compute_composite_cook_cache_key,
    gltf_quat_xyzw_to_ue_quat_xyzw,
    gltf_yup_m_to_ue_zup_cm,
    run_incremental_dlc_cook,
)
from frame_bus_engine import EnhancerSpec, FrameBusCoordinator, SlotState
from main import create_stage_runtime_app, scan_residual_stage_processes


def _make_valid_package(tmp_path: Path) -> tuple[Path, dict]:
    pkg_dir = tmp_path / "pkg_bistro"
    backdrop_dir = pkg_dir / "backdrop"
    backdrop_dir.mkdir(parents=True)
    glb_bytes = b"glTF\x02\x00\x00\x00MOCK_BISTRO_PBR_MESH"
    glb_path = backdrop_dir / "scene.glb"
    glb_path.write_bytes(glb_bytes)
    sha = hashlib.sha256(glb_bytes).hexdigest()
    rig = {
        "schema_version": "stage-rig/v1",
        "backdrop": {
            "scene_glb_path": "backdrop/scene.glb",
            "scene_glb_sha256": sha,
        },
        "color_pipeline": {
            "working_space": "Rec.709",
            "view_transform": "AgX_Base_sRGB",
            "manual_ev100": 1.25,
        },
        "material_overrides": [
            {"slot_name": "CobblestoneWet", "material_role": "wet_clearcoat_normal"},
            {"slot_name": "AwningGlobeLamp", "material_role": "subsurface_opal_lamp"},
            {"slot_name": "PuddleDecal", "material_role": "dithered_decal_blend"},
        ],
        "lights": [
            {
                "light_id": "awning_globe_01",
                "kind": "point",
                "position_m": [1.5, 2.4, -3.2],
                "rotation_xyzw": [0.0, 0.0, 0.0, 1.0],
                "luminous_intensity_cd": 30.0,
                "kelvin": 2850.0,
            }
        ],
    }
    return pkg_dir, rig


def test_stage_rig_fail_closed_and_incremental_dlc_cook(tmp_path: Path) -> None:
    pkg_dir, rig = _make_valid_package(tmp_path)

    # 1. Unknown material_role must fail closed (never silently fallback to default material)
    bad_role = {**rig, "material_overrides": [{"slot_name": "Wall", "material_role": "unknown_magic_shader"}]}
    with pytest.raises(StageRigCookError) as exc_info:
        run_incremental_dlc_cook(
            package_id="pkg-01",
            package_dir=pkg_dir,
            stage_rig=bad_role,
            cook_cache_root=tmp_path / "cache",
            ddc_dir=tmp_path / "ddc",
        )
    assert exc_info.value.code == "INVALID_STAGE_RIG"
    assert "material_overrides[0].material_role" in exc_info.value.field_path

    # 2. Path traversal & SHA-256 mismatch must fail closed
    bad_path = {**rig, "backdrop": {**rig["backdrop"], "scene_glb_path": "../escape.glb"}}
    with pytest.raises(StageRigCookError):
        run_incremental_dlc_cook(
            package_id="pkg-01",
            package_dir=pkg_dir,
            stage_rig=bad_path,
            cook_cache_root=tmp_path / "cache",
            ddc_dir=tmp_path / "ddc",
        )

    bad_sha = {**rig, "backdrop": {**rig["backdrop"], "scene_glb_sha256": "0" * 64}}
    with pytest.raises(StageRigCookError):
        run_incremental_dlc_cook(
            package_id="pkg-01",
            package_dir=pkg_dir,
            stage_rig=bad_sha,
            cook_cache_root=tmp_path / "cache",
            ddc_dir=tmp_path / "ddc",
        )

    # 3. Valid Stage Rig produces .pak/.utoc/.ucas + hot-DDC cache hit + invalidation on input change
    res1 = run_incremental_dlc_cook(
        package_id="pkg-01",
        package_dir=pkg_dir,
        stage_rig=rig,
        cook_cache_root=tmp_path / "cache",
        ddc_dir=tmp_path / "ddc",
    )
    assert res1.cache_hit is False
    assert len(res1.artifacts) == 3
    assert any(k.endswith(".pak") for k in res1.artifacts)

    res2 = run_incremental_dlc_cook(
        package_id="pkg-01",
        package_dir=pkg_dir,
        stage_rig=rig,
        cook_cache_root=tmp_path / "cache",
        ddc_dir=tmp_path / "ddc",
    )
    assert res2.cache_hit is True
    assert res2.cache_key == res1.cache_key

    modified_rig = {**rig, "color_pipeline": {**rig["color_pipeline"], "manual_ev100": 2.0}}
    assert compute_composite_cook_cache_key(rig["backdrop"]["scene_glb_sha256"], modified_rig) != res1.cache_key


def test_coordinate_and_quaternion_conversion() -> None:
    x_cm, y_cm, z_cm = gltf_yup_m_to_ue_zup_cm([1.5, 2.0, -4.0])
    assert (x_cm, y_cm, z_cm) == (400.0, 150.0, 200.0)
    qx, qy, qz, qw = gltf_quat_xyzw_to_ue_quat_xyzw([0.0, 0.70710678, 0.0, 0.70710678])
    assert math.isclose(qx * qx + qy * qy + qz * qz + qw * qw, 1.0, rel_tol=1e-6)
    with pytest.raises(StageRigCookError):
        gltf_yup_m_to_ue_zup_cm([float("nan"), 0.0, 0.0])


def test_frame_bus_slots_hysteresis_fallback_and_2pass_isolation(tmp_path: Path) -> None:
    fake_now = [100.0]
    fallbacks: list[dict] = []
    bus = FrameBusCoordinator(
        session_id="sess-01",
        session_generation=3,
        enhancer_available=True,
        shm_dir=tmp_path / "shm",
        clock=lambda: fake_now[0],
        on_fallback=fallbacks.append,
    )

    # Enable 2-Pass split mode: verify dual NGX handles and Pass-2 LocalTone=0.0 rule
    upd = bus.update_enhancer(
        EnhancerSpec(mode="split", passes=2, intensity=0.85, local_tone=0.25, local_structure=0.65, split_x=0.42)
    )
    assert len(upd["ngx_handles"]) == 2
    assert upd["ngx_handles"][0] != upd["ngx_handles"][1]
    assert upd["pass_configs"][0]["local_tone"] == 0.25
    assert upd["pass_configs"][1]["local_tone"] == 0.0
    assert upd["renegotiations"] == 0

    # First frame after mode switch carries history_reset=1 and binds left/right to identical frame_id
    f1 = bus.process_frame(ue_gpu_ms=9.9, simulated_enhancer_gpu_ms=6.12, bus_dma_ms=1.26, encode_ms=1.95)
    assert f1["output_mode"] == "e1_split"
    assert f1["history_reset"] == 1
    assert f1["left_frame_id"] == f1["right_frame_id"] == 1

    # Single slow frame (>22 ms budget) falls back immediately to E0 for that frame WITHOUT locking degraded_bypass
    f2 = bus.process_frame(ue_gpu_ms=9.9, simulated_enhancer_gpu_ms=25.0, bus_dma_ms=1.26)
    assert f2["output_mode"] == "e0"
    assert f2["degraded_bypass"] is False
    assert bus.slots[f2["slot_index"]].state == SlotState.QUARANTINED
    bus.quarantine_release_settled_slots(bus.worker_generation)

    # 3 consecutive timeouts lock degraded_bypass and emit enhancer.fallback(FRAME_TIMEOUT)
    for _ in range(3):
        res = bus.process_frame(ue_gpu_ms=9.9, simulated_enhancer_gpu_ms=25.0, bus_dma_ms=1.26)
        bus.quarantine_release_settled_slots(bus.worker_generation)
    assert res["degraded_bypass"] is True
    assert fallbacks[-1]["reason"] == "FRAME_TIMEOUT"
    assert bus.peer_renegotiations == 0

    # Recovery during 10s hysteresis cooldown must be rejected
    fake_now[0] += 4.0
    with pytest.raises(RuntimeError, match="ENHANCER_COOLDOWN_ACTIVE"):
        bus.update_enhancer(EnhancerSpec(mode="on", passes=1))

    # After 10s cooldown: recovery bumps worker_generation, recreates NGX handles, and sets history_reset=1
    fake_now[0] += 7.0
    rec = bus.update_enhancer(EnhancerSpec(mode="on", passes=1))
    assert rec["worker_generation"] == 2
    f_rec = bus.process_frame()
    assert f_rec["output_mode"] == "e1_on"
    assert f_rec["history_reset"] == 1

    # Sidecar SIGKILL triggers immediate single-event fallback with zero PeerConnection renegotiation
    crash_evt = bus.inject_sidecar_crash("SIDECAR_EXITED")
    assert crash_evt["reason"] == "SIDECAR_EXITED"
    assert bus.degraded_bypass is True
    assert bus.peer_renegotiations == 0


def test_http_runtime_gpu_fence_seat_revocation_and_drain(tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> None:
    monkeypatch.setenv("VF_MOCK_PHYSICAL_GPU_UUID", "GPU-29a56c24-484e-d51d-fac9-b141be9e24c5")
    monkeypatch.delenv("NVIDIA_VISIBLE_DEVICES", raising=False)

    ngx_dir = tmp_path / "ngx_host"
    ngx_dir.mkdir()
    (ngx_dir / "nvngx_dlssnr.dll").write_bytes(b"MZ_MOCK_NGX_310_9_16_0")

    app = create_stage_runtime_app(
        workspace_dir=tmp_path / "ws",
        ddc_dir=tmp_path / "ddc",
        shm_dir=tmp_path / "shm",
        ngx_mount_dir=ngx_dir,
    )
    client = TestClient(app)

    # 1. Wrong GPU_UUID fails closed with 409 & exit_code=77 before session starts
    bad_gpu = client.post(
        "/internal/v1/stage/start",
        json={
            "session_id": "s-wrong",
            "leased_gpu_uuid": "GPU-798fb508-0000-0000-0000-000000000000",
            "lease_id": "lease-1",
            "fencing_token": 100,
        },
    )
    assert bad_gpu.status_code == 409
    assert bad_gpu.json()["detail"]["exit_code"] == 77

    # 2. Matching GPU_UUID starts cleanly and reports supported_transports=["e0","e1"] & e2 reserved
    ok_start = client.post(
        "/internal/v1/stage/start",
        json={
            "session_id": "s-live-1",
            "session_generation": 1,
            "leased_gpu_uuid": "GPU-29a56c24-484e-d51d-fac9-b141be9e24c5",
            "lease_id": "lease-1",
            "fencing_token": 101,
            "director_user_id": "user-director-1",
        },
    )
    assert ok_start.status_code == 200
    caps = ok_start.json()["capabilities"]["enhancer"]
    assert caps["available"] is True
    assert caps["supported_transports"] == ["e0", "e1"]
    assert caps["e2_status"] == "reserved_pending_wine_upgrade"

    # 3. Requesting transport="e2" returns 422 TRANSPORT_E2_RESERVED
    e2_resp = client.post(
        "/internal/v1/stage/enhancer",
        json={"session_id": "s-live-1", "mode": "on", "transport": "e2"},
    )
    assert e2_resp.status_code == 422
    assert e2_resp.json()["detail"]["code"] == "TRANSPORT_E2_RESERVED"

    # 4. Observer rejected on DataChannel split_x; director succeeds; seat transfer revokes old generation
    obs_resp = client.post(
        "/internal/v1/stage/datachannel/split_x",
        json={
            "session_id": "s-live-1",
            "caller_user_id": "user-observer-2",
            "seat_role": "observer",
            "seat_generation": 1,
            "seq": 1,
            "x": 0.35,
        },
    )
    assert obs_resp.status_code == 403
    assert obs_resp.json()["detail"]["code"] == "DIRECTOR_SEAT_REQUIRED"

    dir_resp = client.post(
        "/internal/v1/stage/datachannel/split_x",
        json={
            "session_id": "s-live-1",
            "caller_user_id": "user-director-1",
            "seat_role": "director",
            "seat_generation": 1,
            "seq": 1,
            "x": 0.35,
        },
    )
    assert dir_resp.status_code == 200
    assert dir_resp.json()["split_x"] == 0.35

    xfer = client.post(
        "/internal/v1/stage/seat/transfer",
        json={"session_id": "s-live-1", "new_director_user_id": "user-director-2"},
    )
    assert xfer.status_code == 200
    assert xfer.json()["seat_generation"] == 2

    stale_dir = client.post(
        "/internal/v1/stage/datachannel/split_x",
        json={
            "session_id": "s-live-1",
            "caller_user_id": "user-director-1",
            "seat_role": "director",
            "seat_generation": 1,
            "seq": 2,
            "x": 0.60,
        },
    )
    assert stale_dir.status_code == 403

    # 5. Camera cut command triggers history_reset=1 and returns applied_frame_id
    cam_cut = client.post(
        "/internal/v1/stage/command",
        json={
            "session_id": "s-live-1",
            "session_generation": 1,
            "command_seq": 1,
            "action": "set_camera",
            "payload": {"camera_id": "cam_02", "transition": "cut"},
        },
    )
    assert cam_cut.status_code == 200
    assert cam_cut.json()["history_reset"] == 1
    assert cam_cut.json()["applied_frame_id"] >= 1

    # 6. Drain verifies WINEPREFIX-scoped cleanup and zero residual processes
    drain = client.post(
        "/internal/v1/stage/drain",
        json={"session_id": "s-live-1", "lease_id": "lease-1", "fencing_token": 101},
    )
    assert drain.status_code == 200
    assert drain.json()["reclaim_mode"] == "container_exited"
    assert drain.json()["residual_process_count"] == 0
    assert drain.json()["wine_drain"]["wineprefix"] == "/tmp/vf-wine-s-live-1"


def test_missing_ngx_starts_smoothly_in_e0_and_proc_scanner(tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> None:
    monkeypatch.setenv("VF_MOCK_PHYSICAL_GPU_UUID", "GPU-29a56c24-484e-d51d-fac9-b141be9e24c5")
    app = create_stage_runtime_app(
        workspace_dir=tmp_path / "ws",
        ddc_dir=tmp_path / "ddc",
        shm_dir=tmp_path / "shm",
        ngx_mount_dir=tmp_path / "empty_ngx",
    )
    client = TestClient(app)
    resp = client.post(
        "/internal/v1/stage/start",
        json={
            "session_id": "s-e0-only",
            "leased_gpu_uuid": "GPU-29a56c24-484e-d51d-fac9-b141be9e24c5",
            "lease_id": "lease-e0",
            "fencing_token": 202,
            "initial_enhancer": {"mode": "on"},
        },
    )
    assert resp.status_code == 200
    caps = resp.json()["capabilities"]["enhancer"]
    assert caps["available"] is False
    assert caps["active_transport"] == "e0"
    assert caps["supported_transports"] == ["e0"]

    # Fake /proc tree test for WINEPREFIX-isolated wineserver detection
    fake_proc = tmp_path / "fake_proc"
    p_other = fake_proc / "99991"
    p_other.mkdir(parents=True)
    (p_other / "cmdline").write_bytes(b"/opt/proton_files/bin/wineserver\x00")
    (p_other / "environ").write_bytes(b"WINEPREFIX=/tmp/vf-wine-other\x00")
    assert scan_residual_stage_processes(fake_proc, session_wineprefix="/tmp/vf-wine-s-e0-only") == []

    p_same = fake_proc / "99992"
    p_same.mkdir(parents=True)
    (p_same / "cmdline").write_bytes(b"/opt/proton_files/bin/wineserver\x00")
    (p_same / "environ").write_bytes(b"WINEPREFIX=/tmp/vf-wine-s-e0-only\x00")
    found = scan_residual_stage_processes(fake_proc, session_wineprefix="/tmp/vf-wine-s-e0-only")
    assert len(found) == 1 and found[0]["pid"] == 99992


def test_go_control_plane_rc_gateway_and_supervisor_endpoints(tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> None:
    monkeypatch.setenv("VF_MOCK_PHYSICAL_GPU_UUID", "GPU-29a56c24-484e-d51d-fac9-b141be9e24c5")
    ngx_dir = tmp_path / "ngx_host"
    ngx_dir.mkdir()
    (ngx_dir / "nvngx_dlssnr.dll").write_bytes(b"MZ_MOCK_NGX_310_9_16_0")

    client = TestClient(
        create_stage_runtime_app(
            workspace_dir=tmp_path / "ws",
            ddc_dir=tmp_path / "ddc",
            shm_dir=tmp_path / "shm",
            ngx_mount_dir=ngx_dir,
        )
    )
    ident = client.get("/internal/v1/stage/identity")
    assert ident.status_code == 200
    assert ident.json()["protocol_version"] == "stage-runtime/v1"
    assert ident.json()["gpu_uuids"] == ["GPU-29a56c24-484e-d51d-fac9-b141be9e24c5"]
    assert ident.json()["enhancer"]["supported_transports"] == ["e0", "e1"]

    rc_cmd = {
        "AxisContract": "vf-ue-axis/v1",
        "SessionGeneration": 1,
        "CommandSeq": 7,
        "Kind": "set_camera",
        "bHistoryReset": True,
        "Camera": {
            "CameraId": "C2",
            "LocationCm": [120.0, -40.0, 165.0],
            "RotationQuatXYZW": [0.0, 0.0, 0.0, 1.0],
            "SensorWidthMm": 36.0,
            "SensorHeightMm": 20.25,
            "FocalLengthMm": 35.0,
            "ClipNearCm": 10.0,
            "ClipFarCm": 100000.0,
            "Transition": "cut",
        },
        "Enhancer": {
            "Mode": "split",
            "Passes": 2,
            "Intensity": 0.85,
            "LocalTone": 0.2,
            "LocalStructure": 0.65,
            "SplitX": 0.48,
            "Transport": "e1",
            "WorkerGeneration": 1,
            "bRecover": False,
        },
    }
    rc_resp = client.put(
        "/remote/object/call",
        json={
            "objectPath": "/Script/VFFrameBusExporter.Default__VFStageRemoteControl",
            "functionName": "ApplyStageCommand",
            "parameters": {"PayloadJson": json.dumps(rc_cmd)},
            "generateTransaction": False,
        },
    )
    assert rc_resp.status_code == 200
    receipt = json.loads(rc_resp.json()["ReturnValue"])
    assert receipt["command_seq"] == 7
    assert receipt["applied_frame_id"] >= 1
    assert receipt["duplicate"] is False

    # Replay of same CommandSeq returns duplicate=True idempotently
    rc_dup = client.put(
        "/remote/object/call",
        json={
            "objectPath": "/Script/VFFrameBusExporter.Default__VFStageRemoteControl",
            "functionName": "ApplyStageCommand",
            "parameters": {"PayloadJson": json.dumps(rc_cmd)},
            "generateTransaction": False,
        },
    )
    assert json.loads(rc_dup.json()["ReturnValue"])["duplicate"] is True

    assert client.post("/internal/v1/stage/split-x", json={"session_generation": 1, "seat_generation": 1, "seq": 3, "x": 0.62}).status_code == 200
    telem = client.get("/internal/v1/stage/telemetry")
    assert telem.status_code == 200
    assert telem.json()["last_frame_id"] >= 1
    samples = client.get("/internal/v1/stage/camera-samples?generation=1&from=0&to=3")
    assert samples.status_code == 200
    assert len(samples.json()["samples"]) == 4
    assert samples.json()["samples"][0]["location_cm"] == [120.0, -40.0, 165.0]


def test_l2_stage_replay_coordinator_raw_and_plus_dlss5_fail_closed(tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> None:
    monkeypatch.setenv("WORLD_STAGE_REPLAY_TOKEN", "replay-secret-token-0123456789")
    monkeypatch.delenv("WORLD_DLSS5_URL", raising=False)
    client = TestClient(
        create_stage_runtime_app(
            workspace_dir=tmp_path / "ws",
            ddc_dir=tmp_path / "ddc",
            shm_dir=tmp_path / "shm",
            ngx_mount_dir=tmp_path / "empty_ngx",
        )
    )
    base_plan = {
        "replay_job_id": "rpl_test_raw_01",
        "organization_id": "org-1",
        "project_id": "proj-1",
        "requested_by": "user-1",
        "take_id": "take-1",
        "take_sha256": "a" * 64,
        "take_artifact": {"store_id": "s1", "artifact_id": "a1", "version_id": "v1"},
        "idempotency_key": "idem-raw-1",
        "request_digest": "b" * 64,
        "look_reproducibility": "l2_raw_cycles",
        "quality_profile": "master",
        "runtime_slot": "slot-0",
        "await_l1_release": False,
        "cycles": {"samples": 4096, "width": 1920, "height": 1080},
        "set_revision_id": "rev-1",
        "scene_glb_sha256": "c" * 64,
        "stage_rig_sha256": "d" * 64,
        "frame_count": 4,
        "fps": 24,
        "manual_ev100": 9.5,
        "forbid_ue5_assets": True,
    }
    headers = {"Authorization": "Bearer replay-secret-token-0123456789", "Idempotency-Key": "idem-raw-1"}
    r_ok = client.post("/internal/v1/world/stage-replay/jobs", json=base_plan, headers=headers)
    assert r_ok.status_code == 200
    assert r_ok.json() == {"replay_job_id": "rpl_test_raw_01", "status": "queued"}

    # Different digest on same idempotency_key -> 409
    conflict_plan = dict(base_plan, request_digest="e" * 64)
    assert client.post("/internal/v1/world/stage-replay/jobs", json=conflict_plan, headers=headers).status_code == 409

    # l2_cycles_plus_dlss5 without WORLD_DLSS5_URL fails closed with 503 ROUTE_RUNTIME_UNAVAILABLE
    plus_plan = dict(
        base_plan,
        replay_job_id="rpl_test_plus_01",
        idempotency_key="idem-plus-1",
        look_reproducibility="l2_cycles_plus_dlss5",
        dlss5_manifest={
            "route": "route_c",
            "runtime_version": "310.9.16.0",
            "capability": "dlss5_sim2real",
            "mode": "take_sequence",
            "purpose": "display_only",
            "passes": 1,
            "width": 1920,
            "height": 1080,
            "take_id": "take-1",
            "enhancer_track": [{"frame_id": i, "enabled": True, "passes": 1, "intensity": 0.85} for i in range(4)],
        },
    )
    r_503 = client.post(
        "/internal/v1/world/stage-replay/jobs",
        json=plus_plan,
        headers={"Authorization": "Bearer replay-secret-token-0123456789", "Idempotency-Key": "idem-plus-1"},
    )
    assert r_503.status_code == 503
    assert r_503.json()["detail"]["code"] == "ROUTE_RUNTIME_UNAVAILABLE"

