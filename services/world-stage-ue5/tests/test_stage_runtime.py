from __future__ import annotations

import hashlib
import json
import math
import subprocess
import sys
import threading
import time
from pathlib import Path
from types import SimpleNamespace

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
    verify_session_dlc,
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


def test_stage_rig_fail_closed_and_incremental_dlc_cook(tmp_path: Path, monkeypatch) -> None:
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
    editor = tmp_path / "UnrealEditor-Cmd"
    project = tmp_path / "Stage.uproject"
    monkeypatch.setenv("UE5_EDITOR_CMD", str(editor))
    monkeypatch.setenv("VF_STAGE_BASE_UPROJECT", str(project))
    with pytest.raises(FileNotFoundError, match="UE Cook requires"):
        run_incremental_dlc_cook(
            package_id="pkg-01", package_dir=pkg_dir, stage_rig=rig,
            cook_cache_root=tmp_path / "cache", ddc_dir=tmp_path / "ddc",
        )
    assert not list((tmp_path / "cache").rglob("cook_manifest.json"))
    editor.touch()
    project.touch()
    uat = tmp_path / "RunUAT.sh"
    uat.touch()
    monkeypatch.setenv("UE5_RUN_UAT", str(uat))
    spc = tmp_path / "release.rec.upipelinecache"
    spc.write_bytes(b"stable input")
    monkeypatch.setenv("VF_STAGE_PSO_RECORDINGS", str(tmp_path))
    pak_index = b""
    omit_index = False

    def commandlet_fixture(command, **kwargs):
        nonlocal pak_index
        if command[0] == "prlimit":
            command = command[command.index("--") + 1:]
        if any(arg.startswith("-ExecutePythonScript=") for arg in command):
            env = kwargs["env"]
            Path(env["VF_IMPORT_RECEIPT"]).write_text("{}", encoding="utf-8")
            plugin = Path(command[1]).parent / "Plugins" / env["VF_IMPORT_PLUGIN"]
            (plugin / "Content" / "Stage.umap").touch()
            return subprocess.CompletedProcess(command, 0)
        if Path(command[0]).name == "UnrealPak":
            return subprocess.CompletedProcess(command, 0, stdout=b"" if omit_index else pak_index)
        if "expand" in command:
            assert Path(command[4]).read_bytes() == spc.read_bytes()
            assert Path(command[5]).is_file()
            Path(command[6]).write_bytes(b"expanded")
            return subprocess.CompletedProcess(command, 0)
        assert command[:2] == [str(uat), "BuildCookRun"]
        project = Path(next(arg.removeprefix("-project=") for arg in command if arg.startswith("-project="))).parent
        assert "NeedsShaderStableKeys=true" in (project / "Config" / "DefaultEngine.ini").read_text()
        dlc = next(arg.removeprefix("-DLCName=") for arg in command if arg.startswith("-DLCName="))
        if "-stage" not in command:
            keys = project / "Saved/Shaders/SF_VULKAN_SM6"
            keys.mkdir(parents=True)
            (keys / f"ShaderStableInfo-{dlc}-SF_VULKAN_SM6.shk").write_bytes(b"fixture shader keys")
            return subprocess.CompletedProcess(command, 0)
        assert {"-cook", "-stage", "-pak", "-iostore"} <= set(command)
        assert (project / "Build/Linux/PipelineCaches" / f"{dlc}_SF_VULKAN_SM6.spc").read_bytes() == b"expanded"
        internal = f"Content/PipelineCaches/Linux/{dlc}_SF_VULKAN_SM6.stable.upipelinecache"
        cooked = project / "Plugins" / dlc / "Saved/Cooked/Linux/Stage" / internal
        cooked.parent.mkdir(parents=True)
        cooked.write_bytes(b"cache")
        kwargs["stdout"].write(f"Wrote 1 binary PSOs (graphics: 1) to {cooked.as_posix()}\n".encode())
        pak_index = f'"{internal}" offset: 0, size: 5 bytes, sha1: {hashlib.sha1(b"cache").hexdigest()},'.encode()
        keys = project / "Saved" / "Shaders" / "SF_VULKAN_SM6"
        keys.mkdir(parents=True, exist_ok=True)
        (keys / f"ShaderStableInfo-{dlc}-SF_VULKAN_SM6.shk").write_bytes(b"fixture shader keys")
        output = Path(next(arg.removeprefix("-stagingdirectory=") for arg in command if arg.startswith("-stagingdirectory=")))
        output.mkdir()
        for suffix in (".pak", ".ucas", ".utoc"):
            header = b"-==--==--==--==-" if suffix == ".utoc" else b""
            (output / ("fixture" + suffix)).write_bytes(header + b"unit-test fixture")
        return subprocess.CompletedProcess(command, 0)

    monkeypatch.setattr("cook_runner.subprocess.run", commandlet_fixture)
    res1 = run_incremental_dlc_cook(
        package_id="pkg-01",
        package_dir=pkg_dir,
        stage_rig=rig,
        cook_cache_root=tmp_path / "cache",
        ddc_dir=tmp_path / "ddc",
    )
    assert res1.cache_hit is False
    assert len(res1.artifacts) == 3
    manifest = json.loads(Path(res1.manifest_path).read_text(encoding="utf-8"))
    assert manifest["clearcoat_bottom_normal_sample"] is None
    assert manifest["lavapipe_fallback"] is None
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
    keys = Path(res1.manifest_path).parent / manifest["stable_shader_keys"]["path"]
    keys.write_bytes(b"changed stable keys")
    res1 = run_incremental_dlc_cook(
        package_id="pkg-01", package_dir=pkg_dir, stage_rig=rig,
        cook_cache_root=tmp_path / "cache", ddc_dir=tmp_path / "ddc",
    )
    assert res1.cache_hit is False
    assert hashlib.sha256(keys.read_bytes()).hexdigest() == manifest["stable_shader_keys"]["sha256"]
    manifest = json.loads(Path(res1.manifest_path).read_bytes())
    cache = tmp_path / "cache"
    map_path, files = verify_session_dlc(cache, res1.cache_key, res1.manifest_sha256)
    assert map_path == f"/{res1.dlc_name}/Stage"
    with pytest.raises(ValueError, match="manifest digest"):
        verify_session_dlc(cache, res1.cache_key, "0" * 64)
    toc = next(path for path in files if path.suffix == ".utoc")
    previous = toc.read_bytes()
    toc.write_bytes(b"VFTOC1" + bytes(502))
    manifest_file = Path(res1.manifest_path)
    original_manifest = manifest_file.read_bytes()
    manifest["artifacts"][toc.relative_to(manifest_file.parent).as_posix()] = hashlib.sha256(toc.read_bytes()).hexdigest()
    manifest_file.write_text(json.dumps(manifest), encoding="utf-8")
    with pytest.raises(ValueError, match="IoStore header"):
        verify_session_dlc(cache, res1.cache_key, hashlib.sha256(manifest_file.read_bytes()).hexdigest())
    toc.write_bytes(previous)
    manifest_file.write_bytes(original_manifest)
    next(iter(files)).write_bytes(b"changed after cooking")
    with pytest.raises(ValueError, match="artifact digest"):
        verify_session_dlc(cache, res1.cache_key, res1.manifest_sha256)

    modified_rig = {**rig, "color_pipeline": {**rig["color_pipeline"], "manual_ev100": 2.0}}
    assert compute_composite_cook_cache_key(rig["backdrop"]["scene_glb_sha256"], modified_rig, "pkg-01",
                                            manifest["stable_pso"]["input_sha256"]) != res1.cache_key
    other = run_incremental_dlc_cook(
        package_id="pkg-02", package_dir=pkg_dir, stage_rig=rig,
        cook_cache_root=cache, ddc_dir=tmp_path / "ddc",
    )
    assert not other.cache_hit and other.cache_key != res1.cache_key
    assert other.dlc_name.startswith("StagePkg_pkg_02_")
    spc.write_bytes(b"changed release stable input")
    omit_index = True
    with pytest.raises(RuntimeError, match="pak index"):
        run_incremental_dlc_cook(package_id="pkg-02", package_dir=pkg_dir, stage_rig=rig,
                                 cook_cache_root=cache, ddc_dir=tmp_path / "ddc")


def test_live_probe_and_invalid_start_leave_runtime_idle(tmp_path: Path, monkeypatch) -> None:
    monkeypatch.setenv("VF_ENABLE_LIVE_GPU", "1")
    monkeypatch.setattr("main.probe_physical_gpu_identity", lambda: {"gpu_uuid": "GPU-1", "device_name": "RTX 5090"})
    app = create_stage_runtime_app(workspace_dir=tmp_path, ddc_dir=tmp_path / "ddc",
                                   shm_dir=tmp_path / "shm", ngx_mount_dir=tmp_path / "ngx")
    with TestClient(app) as client:
        assert client.get("/internal/v1/stage/identity").status_code == 200
        response = client.post("/internal/v1/stage/start", json={
            "session_id": "s1", "lease_id": "lease1", "fencing_token": 1, "leased_gpu_uuid": "GPU-1",
        })
        assert response.status_code == 409
        assert response.json()["detail"]["code"] == "DLC_RECEIPT_INVALID"
        assert client.get("/internal/metrics").json()["active"] is False


def test_ensure_rejects_legacy_receipt_without_revision_inputs(tmp_path: Path, monkeypatch) -> None:
    monkeypatch.setenv("WORLD_STAGE_REPLAY_TOKEN", "cook-test-token")
    workspace = tmp_path / "workspace"
    pkg_id = "a" * 32
    legacy = workspace / "dlc-cache" / pkg_id
    legacy.mkdir(parents=True)
    (legacy / "cook_manifest.json").write_text("{}", encoding="utf-8")
    app = create_stage_runtime_app(workspace_dir=workspace, ddc_dir=tmp_path / "ddc",
                                   shm_dir=tmp_path / "shm", ngx_mount_dir=tmp_path / "ngx")
    response = TestClient(app).post(
        "/internal/v1/stage/cook/ensure",
        headers={"Authorization": "Bearer cook-test-token"},
        json={"pkg_id": pkg_id, "set_revision_id": "rev-1", "rig_sha256": "1" * 64,
              "scene_glb_sha256": "2" * 64},
    )
    assert response.status_code == 200
    assert response.json()["state"] == "failed"
    assert not list(legacy.glob("*.pak"))


def test_ensure_polls_same_active_cook(tmp_path: Path, monkeypatch) -> None:
    pkg = "c" * 32
    scene_sha = "1" * 64
    raw = json.dumps({"backdrop": {"scene_glb": {"sha256": scene_sha}}}).encode()
    rig_dir = tmp_path / "stage-cook-inputs" / pkg / "rig"
    rig_dir.mkdir(parents=True)
    (rig_dir / "stage_rig.json").write_bytes(raw)
    request = {"pkg_id": pkg, "set_revision_id": "revision", "rig_sha256": hashlib.sha256(raw).hexdigest(),
               "scene_glb_sha256": scene_sha}
    release = threading.Event()
    calls = []

    def cook(**kwargs):
        calls.append(kwargs["package_id"])
        assert release.wait(5)
        return SimpleNamespace(dlc_name="StagePkg_test", cache_key="c" * 64, manifest_sha256="d" * 64)

    monkeypatch.setattr("main.run_incremental_dlc_cook", cook)
    monkeypatch.setenv("WORLD_STAGE_REPLAY_TOKEN", "unit-test-cook-access")
    app = create_stage_runtime_app(workspace_dir=tmp_path, ddc_dir=tmp_path / "ddc",
                                   shm_dir=tmp_path / "shm", ngx_mount_dir=tmp_path / "ngx")
    with TestClient(app, headers={"Authorization": "Bearer unit-test-cook-access"}) as client:
        def poll():
            return client.post("/internal/v1/stage/cook/ensure", json=request).json()
        try:
            assert poll() == poll() == {"state": "running", "job": pkg}
        finally:
            release.set()
        end = time.monotonic() + 5
        status = poll()
        while status["state"] == "running" and time.monotonic() < end:
            time.sleep(0.01)
            status = poll()
        assert status == {"state": "ready", "job": "StagePkg_test", "cache_key": "c" * 64,
                          "manifest_sha256": "d" * 64}
        assert calls == [pkg]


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

    # A23: the control plane pins the generation; an older one is refused, the new director's
    # first message with the new generation is accepted (seq restarts with the seat).
    pinned = client.post("/internal/v1/stage/seat/transfer",
                         json={"session_id": "s-live-1", "new_director_user_id": "user-director-3", "seat_generation": 5})
    assert pinned.status_code == 200 and pinned.json()["seat_generation"] == 5 and pinned.json()["viewers_notified"] == 0
    older = client.post("/internal/v1/stage/seat/transfer",
                        json={"session_id": "s-live-1", "new_director_user_id": "user-director-2", "seat_generation": 4})
    assert older.status_code == 409 and older.json()["detail"]["code"] == "STALE_SEAT_GENERATION"
    new_dir = client.post("/internal/v1/stage/datachannel/split_x",
                          json={"session_id": "s-live-1", "caller_user_id": "user-director-3", "seat_role": "director",
                                "seat_generation": 5, "seq": 1, "x": 0.5})
    assert new_dir.status_code == 200
    old_gen = client.post("/internal/v1/stage/datachannel/split_x",
                          json={"session_id": "s-live-1", "caller_user_id": "user-director-3", "seat_role": "director",
                                "seat_generation": 4, "seq": 2, "x": 0.5})
    assert old_gen.status_code == 403 and old_gen.json()["detail"]["code"] == "STALE_SEAT_GENERATION"
    assert client.get("/internal/v1/stage/compose-log").json()["frames"] == []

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
    # Without recorded engine frames the window cannot be sampled (no synthetic timestamps).
    assert client.get("/internal/v1/stage/camera-samples?generation=1&from=0&to=3").status_code == 409
    log = client.app.state.live_hw._frame_log
    for fid in range(4):
        log[fid] = (1_000_000_000 + fid * 16_666_667, 7 if fid >= 2 else 6, 1 if fid == 2 else 0, 40.0 + fid)
    client.app.state.live_hw.light_applied = [{"command_seq": 6, "light_id": "awning_globe_01", "frame_id": 3},
                                              {"command_seq": 5, "light_id": "key_top", "frame_id": 9}]
    samples = client.get("/internal/v1/stage/camera-samples?generation=1&from=0&to=3")
    assert samples.status_code == 200
    got = samples.json()["samples"]
    assert len(got) == 4
    # Real engine-frame timestamps, not a 24 fps grid.
    assert [s["timestamp_us"] for s in got] == [(1_000_000_000 + f * 16_666_667) // 1000 for f in range(4)]
    # The set_camera (seq 7) pose applies from the first frame whose header carries seq 7.
    assert got[2]["location_cm"] == [120.0, -40.0, 165.0]
    assert got[2]["history_reset"] is True and got[3]["history_reset"] is False
    # Luma probe per frame, and only the light cues that showed up inside the window.
    assert [s["luma"] for s in got] == [40.0, 41.0, 42.0, 43.0]
    assert samples.json()["light_applied"] == [{"command_seq": 6, "light_id": "awning_globe_01", "frame_id": 3}]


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



def test_replay_coordinator_serves_only_cycles_outputs_with_the_token(tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> None:
    monkeypatch.setenv("WORLD_STAGE_REPLAY_TOKEN", "replay-secret-token-0123456789")
    client = TestClient(create_stage_runtime_app(workspace_dir=tmp_path / "ws", ddc_dir=tmp_path / "ddc", shm_dir=tmp_path / "shm", ngx_mount_dir=tmp_path))
    job = "rpl_" + "a" * 32
    out = tmp_path / "ws" / "stage_replays" / job / "cycles"
    (out / "frames").mkdir(parents=True)
    (out / "master.mp4").write_bytes(b"mp4")
    (out / "frames" / "frame_0000.png").write_bytes(b"png")
    auth = {"Authorization": "Bearer replay-secret-token-0123456789"}
    assert client.get(f"/internal/v1/world/stage-replay/jobs/{job}/files?path=cycles/master.mp4").status_code == 403
    r = client.get(f"/internal/v1/world/stage-replay/jobs/{job}/files?path=cycles/master.mp4", headers=auth)
    assert r.status_code == 200 and r.content == b"mp4"
    assert client.get(f"/internal/v1/world/stage-replay/jobs/{job}/files?path=cycles/frames/frame_0000.png", headers=auth).content == b"png"
    # Plus branch (A19): enhanced frames and master next to the raw Cycles outputs.
    (out / "plus_frames").mkdir()
    (out / "plus_frames" / "frame_0000.png").write_bytes(b"plus")
    (out / "master_plus.mp4").write_bytes(b"mp4+")
    assert client.get(f"/internal/v1/world/stage-replay/jobs/{job}/files?path=cycles/plus_frames/frame_0000.png", headers=auth).content == b"plus"
    assert client.get(f"/internal/v1/world/stage-replay/jobs/{job}/files?path=cycles/master_plus.mp4", headers=auth).content == b"mp4+"
    for bad in ("cycles/../../x", "cycles/job.json", "replay_plan.json", "cycles/frames/x.png", "cycles/plus_frames/../job.json",
                "cycles/dlss5-daemon.log"):
        assert client.get(f"/internal/v1/world/stage-replay/jobs/{job}/files", params={"path": bad}, headers=auth).status_code == 400
    # The synthetic in-process renderer is gone.
    assert client.post(f"/internal/v1/world/stage-replay/jobs/{job}/execute", headers=auth).status_code == 410


def test_runtime_event_seq_is_stable_and_sidecar_crash_is_one_event(tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> None:
    """A23: fallbacks and recoveries share one append-only log, so a seq never moves once handed out,
    and a sidecar crash reported twice (injector + dead socket) is a single fallback event."""
    monkeypatch.setenv("VF_MOCK_PHYSICAL_GPU_UUID", "GPU-29a56c24-484e-d51d-fac9-b141be9e24c5")
    monkeypatch.delenv("NVIDIA_VISIBLE_DEVICES", raising=False)
    ngx_dir = tmp_path / "ngx_host"
    ngx_dir.mkdir()
    (ngx_dir / "nvngx_dlssnr.dll").write_bytes(b"MZ_MOCK_NGX_310_9_16_0")
    client = TestClient(create_stage_runtime_app(workspace_dir=tmp_path / "ws", ddc_dir=tmp_path / "ddc", shm_dir=tmp_path / "shm", ngx_mount_dir=ngx_dir))
    assert client.post("/internal/v1/stage/start", json={"session_id": "s-ev", "session_generation": 1, "leased_gpu_uuid": "GPU-29a56c24-484e-d51d-fac9-b141be9e24c5",
                                                          "lease_id": "lease-1", "fencing_token": 101, "director_user_id": "u1"}).status_code == 200
    sess = client.app.state.active_session
    assert client.post("/internal/v1/stage/fault-inject", json={"kind": "kill_wine_sidecar"}).status_code == 200
    first = client.get("/internal/v1/stage/events").json()["events"]
    assert [e["type"] for e in first] == ["enhancer.fallback"] and first[0]["seq"] == 1
    # The E1 thread then hits the dead socket: same fallback, no second event.
    again = client.post("/internal/v1/stage/fault-inject", json={"kind": "kill_wine_sidecar"}).json()
    assert again["event"].get("already_degraded") is True
    assert len(client.get("/internal/v1/stage/events").json()["events"]) == 1
    # A recovery lands, then a new fallback: seqs already handed out never move.
    sess["runtime_events"].append({"type": "enhancer.recovered", "frame_id": 50, "worker_generation": 2})
    sess["bus"].degraded_bypass = False
    assert client.post("/internal/v1/stage/fault-inject", json={"kind": "kill_wine_sidecar"}).status_code == 200
    events = client.get("/internal/v1/stage/events").json()["events"]
    assert [(e["seq"], e["type"]) for e in events] == [(1, "enhancer.fallback"), (2, "enhancer.recovered"), (3, "enhancer.fallback")]
    assert [e["seq"] for e in client.get("/internal/v1/stage/events?after=2").json()["events"]] == [3]


def test_director_reconnect_restarts_split_seq(tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> None:
    """A23: the client numbers split_x from 1 on every new connection; a director who reloads the page
    must not be locked out by the previous connection's seq."""
    monkeypatch.setenv("VF_MOCK_PHYSICAL_GPU_UUID", "GPU-29a56c24-484e-d51d-fac9-b141be9e24c5")
    monkeypatch.delenv("NVIDIA_VISIBLE_DEVICES", raising=False)
    ngx_dir = tmp_path / "ngx_host"
    ngx_dir.mkdir()
    (ngx_dir / "nvngx_dlssnr.dll").write_bytes(b"MZ_MOCK_NGX_310_9_16_0")
    client = TestClient(create_stage_runtime_app(workspace_dir=tmp_path / "ws", ddc_dir=tmp_path / "ddc", shm_dir=tmp_path / "shm", ngx_mount_dir=ngx_dir))
    assert client.post("/internal/v1/stage/start", json={"session_id": "s-rc", "session_generation": 1, "leased_gpu_uuid": "GPU-29a56c24-484e-d51d-fac9-b141be9e24c5",
                                                          "lease_id": "lease-1", "fencing_token": 101, "director_user_id": "dir"}).status_code == 200
    split = lambda seq: client.post("/internal/v1/stage/datachannel/split_x", json={"session_id": "s-rc", "caller_user_id": "dir", "seat_role": "director",
                                                                                   "seat_generation": 1, "seq": seq, "x": 0.4})
    assert split(500).status_code == 200
    assert split(1).status_code == 422, "same connection: an older seq is a replay"
    assert client.post("/internal/v1/stage/webrtc/session", json={"session_id": "s-rc", "caller_user_id": "dir", "seat_role": "director", "sdp_offer": ""}).status_code == 200
    assert split(1).status_code == 200, "new connection numbers from 1 again"
    # An observer opening a connection does not reset the director's sequence.
    assert split(2).status_code == 200
    assert client.post("/internal/v1/stage/webrtc/session", json={"session_id": "s-rc", "caller_user_id": "viewer", "seat_role": "observer", "sdp_offer": ""}).status_code == 200
    assert split(2).status_code == 422
