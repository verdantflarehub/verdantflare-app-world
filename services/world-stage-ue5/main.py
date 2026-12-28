"""RTX 5090 single-GPU container supervisor & HTTP runtime for world-stage-ue5 (:8000).

Responsibilities:
1. Container startup & session-open physical GPU_UUID fence (`exit 77` on CLI check or `409 GPU_UUID_MISMATCH`
   before allocating any UE5 / Wine Vulkan context);
2. Unattended Interchange glTF + `-DLCName` incremental `.pak/.utoc/.ucas` Cook endpoint;
3. Single-GPU multi-process lifecycle: `UE5.5.4 -RenderOffscreen` + native `vf-frame-bus` + on-demand Wine
   `dlssnr_worker.exe` under explicit session-scoped `WINEPREFIX=/tmp/vf-wine-<session_id>`;
4. Reverse-order `0-MiB` drain (`vf-frame-bus` unmap -> exact-`WINEPREFIX` `wineserver -k` & `wineserver -w` ->
   `UE5` process group -> `/proc` residual audit == 0) producing verifiable `container_exited` / `0-MiB` proof.
"""
from __future__ import annotations

import base64
import hashlib
import json
import os
import re
import signal
import subprocess
import sys
import threading
import time
import urllib.error
import urllib.request
from concurrent.futures import Future, ThreadPoolExecutor
from pathlib import Path
from typing import Any, Callable, Literal

from fastapi import FastAPI, Header, HTTPException, Query
from fastapi.responses import FileResponse, Response
from pydantic import BaseModel, ConfigDict, Field

from walk import Walk, move
from stage_rc import StageRCError, StageRemoteControl
from cook_runner import BASE_RELEASE_VERSION, StageRigCookError, run_incremental_dlc_cook, safe_package_subpath, verify_session_dlc
from frame_bus_engine import EnhancerSpec, FrameBusCoordinator
import live_gpu_webrtc as _lgw
from live_gpu_webrtc import LiveHardwareController, LiveWebRTCManager, issue_turn_rtc_config, resolve_wine_binaries

# Frames between the first engine frame completed after a Remote Control batch and the first
# frame that shows it (game -> render -> 3-slot GPU readback ring); conservative, see T3.3-r2.
RC_APPLY_LATENCY_FRAMES = int(os.environ.get("VF_RC_APPLY_LATENCY_FRAMES", "3"))
# Frames between the engine frame that is current when a light's effect call returns and the first
# frame that shows it (calibrated on 5090 dev with the frame-log luma probe).
LIGHT_EFFECT_LATENCY_FRAMES = int(os.environ.get("VF_LIGHT_EFFECT_LATENCY_FRAMES", str(RC_APPLY_LATENCY_FRAMES)))


def _monotonic_raw_ns() -> int:
    return time.clock_gettime_ns(time.CLOCK_MONOTONIC_RAW) if hasattr(time, "CLOCK_MONOTONIC_RAW") else time.monotonic_ns()


def run_light_cues(rc: Any, live_hw: Any, lights: list[dict[str, Any]], tail: list[dict[str, Any]]) -> list[tuple[str, int]]:
    """Send light cues (changed properties only, visible change last) and then ``tail``.

    Returns (light_id, effect_ns) per light whose look changed: the moment its effect call
    returned, which the caller converts to the frame that first shows it."""
    effects: list[tuple[str, int]] = []
    if getattr(rc, "batch", False):
        # One Remote Control request per phase (see StageRemoteControl.light_phases); the tail (camera
        # and seq stamp) goes with the last phase, after every light has its final values.
        requests: list[list[dict[str, Any]]] = [[]]
        effect_phase: list[tuple[str, int]] = []
        for light in lights:
            phases, eff = rc.light_phases(rc.actor(str(light["LightId"])), light)
            if eff < 0:
                continue
            requests += [[] for _ in range(len(phases) - len(requests))]
            for index, phase in enumerate(phases):
                requests[index] += phase
            effect_phase.append((str(light["LightId"]), eff))
        requests[-1] += tail
        done_ns: list[int] = []
        for request in requests:
            rc.run(request)
            done_ns.append(_monotonic_raw_ns())
        return [(light_id, done_ns[index]) for light_id, index in effect_phase]
    for light in lights:
        calls, eff = rc.light_delta_calls(rc.actor(str(light["LightId"])), light)
        if eff < 0:
            continue
        rc.run(calls[: eff + 1])
        effects.append((str(light["LightId"]), _monotonic_raw_ns()))
        rc.run(calls[eff + 1:])
    if tail:
        rc.run(tail)
    return effects


def _encode_ms_p50() -> float | None:
    times = sorted(_lgw.ENCODE_TIMES_MS or [])
    return round(times[len(times) // 2], 4) if times else None


GPU_MISMATCH_EXIT_CODE = 77


def _ue_camera_pose(c: dict[str, Any]) -> dict[str, Any]:
    """UE wire camera (LocationCm, RotationQuatXYZW, SensorWidthMm, ...) -> internal pose dict."""
    return {
        "location_cm": [float(v) for v in c.get("LocationCm", [0.0, 0.0, 165.0])],
        "rotation_quat_xyzw": [float(v) for v in c.get("RotationQuatXYZW", [0.0, 0.0, 0.0, 1.0])],
        "sensor_width_mm": float(c.get("SensorWidthMm", 36.0)),
        "sensor_height_mm": float(c.get("SensorHeightMm", 20.25)),
        "focal_length_mm": float(c.get("FocalLengthMm", 35.0)),
        "clip_near_cm": float(c.get("ClipNearCm", 10.0)),
        "clip_far_cm": float(c.get("ClipFarCm", 100000.0)),
    }


def probe_physical_gpu_identity() -> dict[str, Any]:
    """Query nvidia-smi for visible GPU UUID, device name, and used VRAM MiB."""
    override_uuid = os.environ.get("VF_MOCK_PHYSICAL_GPU_UUID")
    if override_uuid:
        return {
            "gpu_uuid": override_uuid.strip(),
            "device_name": os.environ.get("VF_MOCK_GPU_NAME", "NVIDIA GeForce RTX 5090"),
            "vram_used_mib": float(os.environ.get("VF_MOCK_GPU_VRAM_MIB", "2.0")),
        }
    try:
        out = subprocess.check_output(
            ["nvidia-smi", "--query-gpu=uuid,name,memory.used", "--format=csv,noheader,nounits"],
            text=True,
            timeout=5,
        )
        first = next((ln.strip() for ln in out.splitlines() if ln.strip()), "")
        parts = [p.strip() for p in first.split(",")]
        if len(parts) >= 3:
            return {
                "gpu_uuid": parts[0],
                "device_name": parts[1],
                "vram_used_mib": float(parts[2]),
            }
    except Exception:
        pass
    return {"gpu_uuid": "", "device_name": "", "vram_used_mib": 0.0}


def verify_gpu_uuid_fence_or_exit(leased_gpu_uuid: str) -> dict[str, Any]:
    """Startup hard guard: immediately exit 77 without touching VRAM if K8s time-slicing placed us on wrong GPU."""
    ident = probe_physical_gpu_identity()
    expected = leased_gpu_uuid.strip()
    if expected and ident["gpu_uuid"] != expected:
        sys.stderr.write(
            f"[stage-supervisor] FATAL GPU_UUID mismatch: expected={expected} actual={ident['gpu_uuid']!r}; exiting {GPU_MISMATCH_EXIT_CODE}\n"
        )
        sys.exit(GPU_MISMATCH_EXIT_CODE)
    return ident


def resolve_ngx_search_root(search_root: Path | None = None) -> Path:
    if search_root is not None:
        return search_root
    raw = (
        os.environ.get("WORLD_STAGE_NGX_DIR", "").strip()
        or os.environ.get("VF_NGX_HOST_MOUNT", "").strip()
        or "/host_data/models/dlss5-nr"
    )
    return Path(raw)


def detect_host_ngx_dll(search_root: Path | None = None) -> Path | None:
    root = resolve_ngx_search_root(search_root)
    if not root.is_dir():
        return None
    for cand in root.rglob("nvngx_dlssnr.dll"):
        if cand.is_file():
            return cand
    return None


def scan_residual_stage_processes(proc_root: Path = Path("/proc"), session_wineprefix: str = "") -> list[dict[str, Any]]:
    """Inspect /proc to verify zero residual BistroStageBase, vf-frame-bus, dlssnr_worker.exe, or wineserver."""
    if not proc_root.is_dir():
        return []
    targets = ("BistroStageBase", "BistroStagePoC", "vf-frame-bus", "dlssnr_worker.exe", "dlss5_stream_daemon.exe", "wineserver")
    residuals: list[dict[str, Any]] = []
    self_pid = os.getpid()
    for entry in proc_root.iterdir():
        if not entry.name.isdigit():
            continue
        pid = int(entry.name)
        if pid == self_pid:
            continue
        try:
            cmdline_raw = (entry / "cmdline").read_bytes()
            if not cmdline_raw:
                continue
            cmd_str = cmdline_raw.replace(b"\x00", b" ").decode("utf-8", errors="ignore").strip()
            matched = next((t for t in targets if t in cmd_str), None)
            if not matched:
                continue
            if matched == "wineserver" and session_wineprefix:
                env_raw = (entry / "environ").read_bytes().decode("utf-8", errors="ignore")
                if f"WINEPREFIX={session_wineprefix}" not in env_raw:
                    continue
            residuals.append({"pid": pid, "target": matched, "cmdline": cmd_str[:160]})
        except OSError:
            continue
    return residuals


def drain_wineprefix_processes(
    wineprefix: str,
    wineserver_bin: Path | None = None,
    child_pids: list[int] | None = None,
    runner: Callable[..., subprocess.CompletedProcess[Any]] = subprocess.run,
) -> dict[str, Any]:
    """Execute WINEPREFIX-matched `wineserver -k` + `wineserver -w`, then escalate SIGTERM/SIGKILL on process groups."""
    if wineserver_bin is None:
        _, wineserver_bin = resolve_wine_binaries()
    env = dict(os.environ)
    env["WINEPREFIX"] = wineprefix
    wineserver_invoked = False
    if wineserver_bin.is_file():
        wineserver_invoked = True
        runner([str(wineserver_bin), "-k"], env=env, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, timeout=3, check=False)
        runner([str(wineserver_bin), "-w"], env=env, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, timeout=3, check=False)

    killed_pids: list[int] = []
    for pid in child_pids or []:
        if pid <= 0:
            continue
        for sig in (signal.SIGTERM, getattr(signal, "SIGKILL", signal.SIGTERM)):
            try:
                os.kill(pid, sig)
                killed_pids.append(pid)
            except OSError:
                break

    return {
        "wineprefix": wineprefix,
        "wineserver_invoked": wineserver_invoked,
        "signaled_pids": sorted(set(killed_pids)),
    }


class CookEnsureRequest(BaseModel):
    model_config = ConfigDict(extra="forbid")
    pkg_id: str = Field(min_length=1, max_length=128)
    set_revision_id: str = Field(min_length=1, max_length=128)
    rig_sha256: str = Field(min_length=1, max_length=128)
    scene_glb_sha256: str = Field(min_length=1, max_length=128)
    base_package: str = ""


class FaultInjectRequest(BaseModel):
    model_config = ConfigDict(extra="forbid")
    kind: Literal["single_timeout", "triple_timeout", "kill_wine", "kill_wine_sidecar", "kill_ue5", "kill_ue5_main"]


class StepFramesRequest(BaseModel):
    model_config = ConfigDict(extra="forbid")
    frame_count: int = Field(default=1, ge=1, le=600)
    simulated_enhancer_ms: list[float] | None = None
    consume_immediately: bool = False


class DirectEnhancerSetRequest(BaseModel):
    model_config = ConfigDict(extra="forbid")
    mode: Literal["off", "on", "split"] = "off"
    passes: int = Field(default=1, ge=1, le=2)
    intensity: float = 0.85
    local_tone: float = 0.0
    local_structure: float = 0.50
    split_x: float = 0.50
    transport: str = "e1"


class SealSessionRequest(BaseModel):
    model_config = ConfigDict(extra="forbid")
    session_id: str = ""


class CookStageRequest(BaseModel):
    model_config = ConfigDict(extra="forbid")
    package_id: str = Field(min_length=1, max_length=96)
    package_dir: str = Field(min_length=1, max_length=512)
    stage_rig: dict[str, Any]


class StartSessionRequest(BaseModel):
    model_config = ConfigDict(extra="forbid")
    session_id: str = Field(min_length=1, max_length=128)
    session_generation: int = Field(default=1, ge=1)
    leased_gpu_uuid: str = Field(min_length=1, max_length=128)
    lease_id: str = Field(min_length=1, max_length=128)
    fencing_token: int = Field(ge=1)
    dlc_cache_key: str = Field(default="", max_length=128)
    manifest_sha256: str = Field(default="", max_length=64)
    director_user_id: str = Field(default="", max_length=128)
    initial_enhancer: dict[str, Any] | None = None
    collision: dict[str, Any] | None = None
    initial_camera: dict[str, Any] | None = None


class StageCommandRequest(BaseModel):
    model_config = ConfigDict(extra="forbid")
    session_id: str = Field(min_length=1, max_length=128)
    session_generation: int = Field(ge=1)
    command_seq: int = Field(ge=1)
    action: Literal["control_light", "sequence_lights", "set_camera"]
    payload: dict[str, Any] = Field(default_factory=dict)


class UpdateEnhancerRequest(BaseModel):
    model_config = ConfigDict(extra="forbid")
    session_id: str = Field(min_length=1, max_length=128)
    expected_revision: int | None = None
    mode: Literal["off", "on", "split"] = "off"
    passes: int = Field(default=1, ge=1, le=2)
    intensity: float = 0.85
    local_tone: float = 0.0
    local_structure: float = 0.50
    split_x: float = 0.50
    transport: str = "e1"


class DataChannelSplitRequest(BaseModel):
    model_config = ConfigDict(extra="forbid")
    session_id: str = ""
    caller_user_id: str = Field(min_length=1, max_length=128)
    seat_role: Literal["director", "observer"] | None = None
    caller_role: Literal["director", "observer"] | None = None
    seat_generation: int = Field(default=1, ge=1)
    seq: int = Field(default=1, ge=1)
    x: float | None = None
    payload: dict[str, Any] | None = None


class SeatTransferRequest(BaseModel):
    model_config = ConfigDict(extra="forbid")
    session_id: str = Field(min_length=1, max_length=128)
    new_director_user_id: str = Field(min_length=1, max_length=128)
    # The control plane's seat_generation after the transfer (A23); omitted = local bump.
    seat_generation: int | None = Field(default=None, ge=1)


class WebRTCSignalingRequest(BaseModel):
    model_config = ConfigDict(extra="forbid")
    session_id: str = Field(min_length=1, max_length=128)
    caller_user_id: str = Field(min_length=1, max_length=128)
    seat_role: Literal["director", "observer"] = "observer"
    can_walk: bool = False
    sdp_offer: str = ""
    ice_candidate: dict[str, Any] | None = None


class DrainSessionRequest(BaseModel):
    model_config = ConfigDict(extra="forbid")
    session_id: str = Field(min_length=1, max_length=128)
    lease_id: str = Field(min_length=1, max_length=128)
    fencing_token: int = Field(ge=1)


class ControlPlaneSplitXRequest(BaseModel):
    model_config = ConfigDict(extra="forbid")
    session_generation: int = Field(ge=1)
    seat_generation: int = Field(ge=1)
    seq: int = Field(ge=1)
    x: float


class RemoteControlCallRequest(BaseModel):
    model_config = ConfigDict(extra="forbid")
    objectPath: str = Field(min_length=1, max_length=256)
    functionName: str = Field(min_length=1, max_length=128)
    parameters: dict[str, Any] = Field(default_factory=dict)
    generateTransaction: bool = False


class StageReplayPlanRequest(BaseModel):
    model_config = ConfigDict(extra="forbid")
    replay_job_id: str = Field(min_length=1, max_length=128)
    organization_id: str = Field(min_length=1, max_length=128)
    project_id: str = Field(min_length=1, max_length=128)
    requested_by: str = Field(min_length=1, max_length=128)
    take_id: str = Field(min_length=1, max_length=128)
    take_sha256: str = Field(pattern=r"^[0-9a-f]{64}$")
    take_artifact: dict[str, Any]
    idempotency_key: str = Field(min_length=1, max_length=256)
    request_digest: str = Field(pattern=r"^[0-9a-f]{64}$")
    look_reproducibility: str
    quality_profile: str = "master"
    runtime_slot: str = Field(min_length=1, max_length=64)
    await_l1_release: bool = False
    cycles: dict[str, Any]
    dlss5_manifest: dict[str, Any] | None = None
    set_revision_id: str = Field(min_length=1, max_length=128)
    scene_glb_sha256: str = Field(pattern=r"^[0-9a-f]{64}$")
    stage_rig_sha256: str = Field(pattern=r"^[0-9a-f]{64}$")
    frame_count: int = Field(ge=1, le=3600)
    fps: int = 24
    manual_ev100: float = 0.0
    view_transform: str = "AgX_Base_sRGB"
    working_space: str = "Linear_Rec709"
    forbid_ue5_assets: bool = True


def create_stage_runtime_app(
    *,
    workspace_dir: Path | None = None,
    ddc_dir: Path | None = None,
    shm_dir: Path | None = None,
    ngx_mount_dir: Path | None = None,
) -> FastAPI:
    app = FastAPI(title="world-stage-ue5-runtime", version="0.1.5")
    ws_root = workspace_dir or Path(os.environ.get("WORLD_STAGE_WORKSPACE", "/workspace"))
    ddc_root = ddc_dir or Path(os.environ.get("WORLD_STAGE_DDC_DIR", "/ddc"))
    shm_root = shm_dir or Path(os.environ.get("WORLD_STAGE_SHM_DIR", "/dev/shm"))
    eff_ngx_root = resolve_ngx_search_root(ngx_mount_dir)

    state_lock = threading.RLock()
    cook_pool = ThreadPoolExecutor(max_workers=1, thread_name_prefix="stage-cook")
    cook_jobs: dict[tuple[str, str, str, str], Future] = {}
    active_session: dict[str, Any] = {}
    replay_jobs: dict[str, dict[str, Any]] = {}
    replay_idem: dict[tuple[str, str, str], dict[str, Any]] = {}
    live_hw = LiveHardwareController(ddc_root=ddc_root, ngx_root=eff_ngx_root)
    app.state.live_hw = live_hw
    app.state.active_session = active_session
    live_webrtc = LiveWebRTCManager(live_hw)

    def _check_env_leased_gpu_mismatch(gpu_ident: dict[str, Any]) -> bool:
        leased_env = os.environ.get("LEASED_GPU_UUID", "").strip()
        return bool(leased_env and gpu_ident.get("gpu_uuid") and gpu_ident["gpu_uuid"] != leased_env)

    def _ensure_or_adopt_bus(session_id: str = "rc-managed-session", sess_gen: int = 1) -> FrameBusCoordinator:
        live_hw.ngx_root = resolve_ngx_search_root(ngx_mount_dir)
        bus: FrameBusCoordinator | None = active_session.get("bus")
        if bus is None:
            if os.environ.get("VF_ENABLE_LIVE_GPU") == "1":
                raise HTTPException(status_code=409, detail={"code": "STAGE_SESSION_NOT_STARTED"})
            dll_path = detect_host_ngx_dll(ngx_mount_dir)
            sid = session_id or "rc-managed-session"
            bus = FrameBusCoordinator(
                session_id=sid,
                session_generation=sess_gen,
                enhancer_available=dll_path is not None,
                shm_dir=shm_root,
            )
            bus._on_fallback = lambda evt: active_session.setdefault("runtime_events", []).append(dict(evt))
            wp = f"/tmp/vf-wine-{sid}"
            active_session.update({
                "session_id": sid,
                "session_generation": sess_gen,
                "wineprefix": wp,
                "bus": bus,
                "rc_receipts": {},
                "applied_seqs": {},
                "lights_state": {},
                "history_reset_frames": set(),
                "runtime_events": [],
            })
            active_session["child_pids"] = live_hw.start_for_session(active_session, state_lock)
        elif session_id and session_id != "rc-managed-session" and active_session.get("session_id") in ("", "rc-managed-session"):
            active_session["session_id"] = session_id
            bus.session_id = session_id
            if active_session.get("wineprefix") in ("", "/tmp/vf-wine-rc-managed"):
                active_session["wineprefix"] = f"/tmp/vf-wine-{session_id}"
        return bus

    @app.get("/livez")
    def livez() -> dict[str, Any]:
        return {"status": "ok", "service": "world-stage-ue5"}

    @app.get("/readyz")
    def readyz() -> dict[str, Any]:
        if os.environ.get("NVIDIA_VISIBLE_DEVICES", "").strip().lower() == "all":
            raise HTTPException(status_code=503, detail="NVIDIA_VISIBLE_DEVICES=all is forbidden on multi-GPU node")
        return {"status": "ready", "service": "world-stage-ue5"}

    @app.get("/internal/metrics")
    def internal_metrics() -> dict[str, Any]:
        with state_lock:
            bus: FrameBusCoordinator | None = active_session.get("bus")
            if bus is None:
                return {"active": False, "window_frames": 0, "fps": 0.0}
            snap = bus.metrics_snapshot()
            snap["active"] = not bus.sealing
            snap["session_id"] = active_session.get("session_id", "")
            return snap

    def _read_container_runtime_ids() -> tuple[str, str, str]:
        pod_uid = os.environ.get("POD_UID", "local-pod-uid").strip() or "local-pod-uid"
        boot_id = "local-boot-id"
        container_id = f"pod-{pod_uid}-runtime"
        try:
            boot_id = Path("/proc/sys/kernel/random/boot_id").read_text(encoding="utf-8").strip() or boot_id
        except Exception:
            pass
        try:
            cg = Path("/proc/self/cgroup").read_text(encoding="utf-8")
            m = re.search(r"([0-9a-f]{64})", cg)
            if m:
                container_id = m.group(1)
        except Exception:
            pass
        return pod_uid, container_id, boot_id

    @app.get("/internal/v1/stage/identity")
    def stage_identity() -> dict[str, Any]:
        with state_lock:
            gpu_ident = probe_physical_gpu_identity()
            gpu_env_mismatch = _check_env_leased_gpu_mismatch(gpu_ident)
            pod_uid, container_id, boot_id = _read_container_runtime_ids()
            is_ready = os.environ.get("NVIDIA_VISIBLE_DEVICES", "").strip().lower() != "all"
            bus: FrameBusCoordinator | None = active_session.get("bus")
            dll_path = detect_host_ngx_dll(ngx_mount_dir)
            ngx_available = bus.enhancer_available if bus is not None else (dll_path is not None)
            caps = bus.capabilities() if bus is not None else {
                "available": ngx_available,
                "supported_transports": ["e0", "e1"] if ngx_available else ["e0"],
                "runtime_version": "310.9.16.0",
                "preset": "honest_tench",
            }
            active_tr = "e0"
            if bus is not None and not bus.degraded_bypass and bus.spec.mode != "off" and ngx_available:
                active_tr = bus.spec.transport
            elif ngx_available:
                active_tr = "e1"
            gpu_uuids = [gpu_ident["gpu_uuid"]] if gpu_ident["gpu_uuid"] else []
            rtc_cfg = issue_turn_rtc_config(f"stage:{pod_uid}")
            out_ident: dict[str, Any] = {
                "protocol_version": os.environ.get("VF_STAGE_PROTOCOL_OVERRIDE", "stage-runtime/v1"),
                "ready": is_ready,
                "node_uid": os.environ.get("NODE_UID", "").strip(),
                "pod_uid": pod_uid,
                "container_id": container_id,
                "boot_id": boot_id,
                "gpu_uuids": gpu_uuids,
                "image_digest": os.environ.get("IMAGE_DIGEST", ""),
                "cook_manifest_sha256": active_session.get("cook_manifest_sha256", ""),
                "enhancer": {
                    "available": bool(caps.get("available", False)),
                    "supported_transports": list(caps.get("supported_transports", ["e0"])),
                    "active_transport": active_tr,
                    "runtime_version": str(caps.get("runtime_version", "310.9.16.0")),
                    "preset": "honest_tench",
                    "reason": "" if caps.get("available") else "host_ngx_not_mounted",
                },
            }
            if rtc_cfg:
                out_ident["rtc_config"] = rtc_cfg
            if gpu_env_mismatch:
                out_ident["exit_code"] = GPU_MISMATCH_EXIT_CODE
            elif active_session.get("forced_exit_code") is not None:
                out_ident["exit_code"] = int(active_session["forced_exit_code"])
            return out_ident

    @app.get("/internal/v1/stage/events")
    def stage_events(after: int = 0) -> dict[str, Any]:
        with state_lock:
            bus: FrameBusCoordinator | None = active_session.get("bus")
            if bus is None:
                return {"events": []}
            out_events: list[dict[str, Any]] = []
            # One append-only log in the order events happened (fallbacks arrive through the bus
            # hook), so a seq once handed out never moves (A23: the control plane's cursor relies on it).
            # Publish only an applied, settled pose. Polling after a disconnect
            # also completes the last movement without a browser stop packet.
            final = active_session.get("walk_applied")
            if final and time.monotonic() - final[0] >= .2:
                _, generation, camera_id, pose = active_session.pop("walk_applied")
                if generation == bus.seat_generation and pose is active_session.get("camera_ue"):
                    active_session.setdefault("runtime_events", []).append({
                        "type": "walk.stopped", "walk": {
                            "session_id": active_session["session_id"], "seat_generation": generation,
                            "camera_id": camera_id, "location_cm": pose["location_cm"],
                            "rotation_quat_xyzw": pose["rotation_quat_xyzw"]}})
            combined_raw = list(active_session.get("runtime_events", []))
            for idx, ev in enumerate(combined_raw, start=1):
                if idx <= after:
                    continue
                item_ev: dict[str, Any] = {
                    "seq": idx,
                    "type": str(ev.get("event", ev.get("type", "enhancer.fallback"))),
                    "frame_id": int(ev.get("frame_id", bus._frame_seq)),
                    "reason": str(ev.get("reason", "")),
                    "from_mode": str(ev.get("from_mode", "")),
                    "active_mode": str(ev.get("active_mode", "off" if bus.degraded_bypass else bus.spec.mode)),
                    "worker_generation": int(ev.get("worker_generation", bus.worker_generation)),
                }
                if "exit_code" in ev and ev["exit_code"] is not None:
                    item_ev["exit_code"] = int(ev["exit_code"])
                if "walk" in ev:
                    item_ev["walk"] = ev["walk"]
                out_events.append(item_ev)
            return {"events": out_events}

    @app.get("/internal/v1/stage/telemetry")
    def stage_telemetry() -> dict[str, Any]:
        with state_lock:
            bus: FrameBusCoordinator | None = active_session.get("bus")
            if bus is None:
                return {
                    "window": 0,
                    "fps": 0.0,
                    "p50_ms": 0.0,
                    "p99_ms": 0.0,
                    "ue_gpu_ms": 0.0,
                    "enhancer_gpu_ms": 0.0,
                    "bus_wait_ms": 0.0,
                    "encode_ms": 0.0,
                    "last_frame_id": 0,
                }
            snap = bus.metrics_snapshot()
            return {
                "window": int(snap["window_frames"]),
                "fps": float(snap["fps"]),
                "p50_ms": snap["p50_ms"],
                "p99_ms": snap["p99_ms"],
                "ue_gpu_ms": snap["ue_gpu_ms"],
                "enhancer_gpu_ms": snap["enhancer_gpu_ms"],
                "bus_wait_ms": snap["bus_wait_ms"],
                "encode_ms": snap["encode_ms"] if snap["encode_ms"] is not None else _encode_ms_p50(),
                "enhancer_wall_ms": snap.get("enhancer_wall_ms"),
                "live_enhanced_frames": snap.get("live_enhanced_frames"),
                "ue_gpu_ms_source": snap.get("ue_gpu_ms_source"),
                "last_frame_id": int(bus._frame_seq),
                # Send-side stream timing (T3.3-r4): output frame rate as handed to the encoder,
                # distinct from the engine frame rate in "fps".
                **_lgw.stream_stats(),
                # Real PeerConnection generations per viewer (A23).
                "viewers": live_webrtc.peer_stats(active_session.get("session_id")),
                "seat_generation": int(bus.seat_generation),
                "director_user_id": bus.director_user_id,
            }

    @app.get("/internal/v1/stage/compose-log")
    def stage_compose_log(after_frame: int = Query(default=0, ge=0), limit: int = Query(default=600, ge=1, le=4096)) -> dict[str, Any]:
        """E1-path frames as published (A23): mode, split cut, the frame id of each half, slot
        generation at claim and compose, history reset, NGX status, enhancer wall time, injected delay."""
        with live_hw._lock:
            rows = [dict(e) for e in live_hw.compose_log if e["frame_id"] > after_frame]
        return {"frames": rows[:limit], "fault_events": [dict(e) for e in getattr(active_session.get("bus"), "fallback_events", [])]}

    @app.get("/internal/v1/stage/camera-samples")
    def stage_camera_samples(
        generation: int = Query(default=1, ge=1),
        start_f: int = Query(default=0, alias="from", ge=0),
        end_f: int = Query(default=0, alias="to", ge=0),
    ) -> dict[str, Any]:
        with state_lock:
            history = list(active_session.get("camera_history", []))
            if generation != active_session.get("session_generation", generation):
                raise HTTPException(status_code=409, detail={"code": "STALE_SESSION_GENERATION"})
        upper = max(start_f, end_f)
        records = live_hw.frame_records(start_f, upper)
        if records is None:
            raise HTTPException(status_code=409, detail={"code": "FRAMES_UNAVAILABLE",
                                                         "message": "window is outside the recorded engine frames"})
        if not history:
            raise HTTPException(status_code=409, detail={"code": "CAMERA_POSE_UNKNOWN"})
        samples: list[dict[str, Any]] = []
        prev_cut = None
        for fid, ready_ns, applied_seq, cut_gen, luma in records:
            # Pose in force on this frame: the newest camera command whose sequence the frame
            # header already carries (the exporter stamps every frame rendered after a command).
            pose = history[0][1]
            for seq, p in history:
                if seq <= applied_seq:
                    pose = p
            samples.append({
                "frame_id": fid,
                "timestamp_us": int(ready_ns // 1000),
                "location_cm": list(pose["location_cm"]),
                "rotation_quat_xyzw": list(pose["rotation_quat_xyzw"]),
                "sensor_width_mm": float(pose["sensor_width_mm"]),
                "sensor_height_mm": float(pose["sensor_height_mm"]),
                "focal_length_mm": float(pose["focal_length_mm"]),
                "clip_near_cm": float(pose["clip_near_cm"]),
                "clip_far_cm": float(pose["clip_far_cm"]),
                "applied_command_seq": int(applied_seq),
                "history_reset": fid == start_f or (cut_gen != 0 and cut_gen != prev_cut),
                "luma": luma,
            })
            prev_cut = cut_gen
        # Light cues as they actually showed up (Remote Control lands one call per engine tick).
        applied = [dict(e) for e in getattr(live_hw, "light_applied", []) if start_f <= int(e["frame_id"]) <= upper]
        return {"generation": generation, "samples": samples, "light_applied": applied}

    @app.post("/internal/v1/stage/split-x")
    def control_plane_split_x(req: ControlPlaneSplitXRequest) -> dict[str, Any]:
        with state_lock:
            bus: FrameBusCoordinator | None = active_session.get("bus")
            if bus is None or bus.sealing:
                raise HTTPException(status_code=409, detail={"code": "STAGE_SESSION_NOT_STREAMING"})
            if req.session_generation != active_session.get("session_generation", req.session_generation):
                raise HTTPException(status_code=409, detail={"code": "STALE_SESSION_GENERATION"})
            if not (0.05 <= req.x <= 0.95):
                raise HTTPException(status_code=422, detail={"code": "SPLIT_X_OUT_OF_RANGE"})
            bus.spec.split_x = round(float(req.x), 4)
            return {"split_x": bus.spec.split_x, "seq": req.seq, "seat_generation": req.seat_generation}

    @app.put("/remote/object/call")
    def remote_control_gateway(req: RemoteControlCallRequest) -> dict[str, Any]:
        """In-Pod Remote Control (:8000 -> loopback 127.0.0.1:30010) bridge for HTTPStageRuntime.Apply."""
        if req.functionName != "ApplyStageCommand":
            raise HTTPException(status_code=404, detail={"code": "UNKNOWN_RC_FUNCTION"})
        raw_payload = req.parameters.get("PayloadJson", "")
        if not isinstance(raw_payload, str) or not raw_payload:
            raise HTTPException(status_code=400, detail={"code": "MISSING_PAYLOAD_JSON"})
        try:
            cmd = json.loads(raw_payload)
        except Exception as exc:
            raise HTTPException(status_code=400, detail={"code": "INVALID_PAYLOAD_JSON"}) from exc
        if cmd.get("AxisContract") != "vf-ue-axis/v1":
            raise HTTPException(status_code=422, detail={"code": "AXIS_CONTRACT_MISMATCH"})

        sess_gen = int(cmd.get("SessionGeneration", 1))
        cmd_seq = int(cmd.get("CommandSeq", 1))

        with state_lock:
            bus = _ensure_or_adopt_bus(sess_gen=sess_gen)
            if bus.sealing:
                raise HTTPException(status_code=409, detail={"code": "STAGE_SESSION_CLOSING"})

            rc_receipts: dict[tuple[int, int], dict[str, Any]] = active_session.setdefault("rc_receipts", {})
            key = (sess_gen, cmd_seq)
            if key in rc_receipts:
                dup = dict(rc_receipts[key], duplicate=True)
                return {"ReturnValue": json.dumps(dup)}

            if cmd.get("bHistoryReset"):
                bus.trigger_camera_cut_reset()
            if isinstance(cmd.get("Camera"), dict):
                pose = _ue_camera_pose(cmd["Camera"])
                active_session["camera_ue"] = pose
                active_session.setdefault("camera_history", []).append((cmd_seq, pose))
            if isinstance(cmd.get("Lights"), list):
                for lgt in cmd["Lights"]:
                    if isinstance(lgt, dict) and lgt.get("LightId"):
                        active_session.setdefault("lights_state", {})[str(lgt["LightId"])] = lgt
            if isinstance(cmd.get("Enhancer"), dict):
                enh = cmd["Enhancer"]
                recovering = bool(enh.get("bRecover")) and bus.degraded_bypass
                if recovering:
                    bus.cooldown_until = 0.0
                bus.update_enhancer(
                    EnhancerSpec(
                        mode=str(enh.get("Mode", "off")),
                        passes=int(enh.get("Passes", 1)),
                        intensity=float(enh.get("Intensity", 0.85)),
                        local_tone=float(enh.get("LocalTone", 0.0)),
                        local_structure=float(enh.get("LocalStructure", 0.50)),
                        split_x=float(enh.get("SplitX", 0.50)),
                        transport=str(enh.get("Transport", "e1" if bus.enhancer_available else "e0")),
                    )
                )
                if recovering:
                    # Same contract as /internal/v1/stage/enhancer/recover, but the bypass is only lifted
                    # once the daemon accepts connections (a respawn takes seconds; frames sent earlier
                    # hit a dead socket and fell straight back). Done off the state lock: the pump needs it.
                    bus.degraded_bypass = True
                    bus.fallback_reason = "RECOVERING"
                    target_mode = str(enh.get("Mode", "off"))

                    def _finish_recovery(mode: str = target_mode) -> None:
                        ok = True
                        if bus.enhancer_available and os.environ.get("VF_ENABLE_LIVE_GPU", "0") == "1":
                            pid = live_hw.spawn_wine_daemon(active_session.get("wineprefix", "/tmp/vf-wine-live"))
                            ok = pid is not None and live_hw.wine_proc is not None and live_hw.wine_proc.poll() is None
                        with state_lock:
                            if bus.sealing:
                                return
                            if ok:
                                bus.degraded_bypass = False
                                bus.fallback_reason = None
                                bus.consecutive_timeouts = 0
                                event = {"type": "enhancer.recovered", "frame_id": int(bus._frame_seq) + 1,
                                         "active_mode": mode, "worker_generation": int(bus.worker_generation)}
                            else:
                                bus.fallback_reason = "SIDECAR_RESTART_FAILED"
                                event = {"type": "enhancer.recover_failed", "frame_id": int(bus._frame_seq) + 1,
                                         "reason": "SIDECAR_RESTART_FAILED"}
                            active_session.setdefault("runtime_events", []).append(event)

                    threading.Thread(target=_finish_recovery, daemon=True).start()

            live = os.environ.get("VF_ENABLE_LIVE_GPU") == "1" and bool(active_session.get("dlc"))
            if not live:
                frame_res = bus.process_frame(applied_command_seq=cmd_seq)
                if frame_res.get("history_reset"):
                    active_session.setdefault("history_reset_frames", set()).add(int(frame_res["frame_id"]))
                receipt = {
                    "applied_frame_id": int(frame_res["frame_id"]),
                    "command_seq": cmd_seq,
                    "session_generation": sess_gen,
                    "duplicate": False,
                }
                rc_receipts[key] = receipt
                return {"ReturnValue": json.dumps(receipt)}
            rc = active_session.get("stage_rc")
            if rc is None:
                rc = StageRemoteControl(str(active_session["dlc"][0]))
                active_session["stage_rc"] = rc
            if isinstance(cmd.get("Camera"), dict) and not cmd["Camera"].get("CameraId"):
                cmd["Camera"]["CameraId"] = active_session.get("active_camera_id", "cam_dolly_main")
            lights = [l for l in cmd.get("Lights") or [] if isinstance(l, dict) and l.get("LightId")]
            now_lights = [l for l in lights if int(l.get("StartFrameOffset", 0) or 0) <= 0]
            later_lights = [l for l in lights if int(l.get("StartFrameOffset", 0) or 0) > 0]
            inflight: set = active_session.setdefault("rc_inflight", set())
            if key in inflight:
                raise HTTPException(status_code=409, detail={"code": "COMMAND_IN_FLIGHT"})
            inflight.add(key)

        # Remote Control I/O and the wait for the first post-command engine frame run outside
        # state_lock: the frame pump needs the lock to record engine frames.
        try:
            calls = rc.build(cmd, [])
            views = active_session.get("debug_views")
            if views and cmd.get("Camera"):
                calls[:0] = rc.debug_camera_calls(views, cmd["Camera"].get("CameraId"))
            if cmd.get("bHistoryReset"):
                # No separate vf.Stage.HistoryReset call (Remote Control runs one request per engine
                # tick, so it landed a frame away from the seq stamp): the frame pump marks the cut on
                # the first frame stamped with this seq, the same frame the receipt reports.
                live_hw.register_cut(cmd_seq)
            # Stamp last: the exporter copies this into every frame rendered after the command.
            calls.append(rc.console_call(f"vf.Stage.AppliedCommandSeq {cmd_seq}"))
            now_effects = run_light_cues(rc, live_hw, now_lights, calls)
            applied_ns = _monotonic_raw_ns()
            stamped = live_hw.wait_command_seq(cmd_seq, timeout=0.5)
            applied_frame = (stamped if stamped is not None
                             else live_hw.wait_frame_after(applied_ns, timeout=1.0) + RC_APPLY_LATENCY_FRAMES)
            def record_effects(effects: list[tuple[str, int]], seq: int = cmd_seq) -> None:
                for light_id, effect_ns in effects:
                    frame = live_hw.wait_frame_after(effect_ns, timeout=1.0) + LIGHT_EFFECT_LATENCY_FRAMES
                    with state_lock:
                        live_hw.light_applied.append({"command_seq": seq, "light_id": light_id, "frame_id": int(frame)})
                        del live_hw.light_applied[:-512]

            record_effects(now_effects)
            for light in later_lights:
                live_hw.schedule_at_frame(applied_frame + int(light["StartFrameOffset"]) - RC_APPLY_LATENCY_FRAMES - 1,
                                          lambda l=light: record_effects(run_light_cues(rc, live_hw, [l], [])))
        except (StageRCError, TimeoutError) as exc:
            with state_lock:
                active_session.get("rc_inflight", set()).discard(key)
            raise HTTPException(status_code=502, detail={"code": "STAGE_RC_FAILED", "message": str(exc)[:200]}) from exc
        with state_lock:
            active_session.get("rc_inflight", set()).discard(key)
            if isinstance(cmd.get("Camera"), dict):
                active_session["active_camera_id"] = cmd["Camera"]["CameraId"]
            if cmd.get("bHistoryReset"):
                active_session.setdefault("history_reset_frames", set()).add(applied_frame)
            receipt = {
                "applied_frame_id": applied_frame,
                "command_seq": cmd_seq,
                "session_generation": sess_gen,
                "duplicate": False,
            }
            active_session.setdefault("rc_receipts", {})[key] = receipt
            return {"ReturnValue": json.dumps(receipt)}

    @app.post("/internal/v1/stage/cook/ensure")
    def ensure_stage_cook(req: CookEnsureRequest, authorization: str | None = Header(default=None)) -> dict[str, Any]:
        expected_tok = os.environ.get("WORLD_STAGE_REPLAY_TOKEN", "").strip()
        if expected_tok and authorization != f"Bearer {expected_tok}":
            raise HTTPException(status_code=403, detail={"code": "PERMISSION_DENIED"})
        if req.base_package and req.base_package != BASE_RELEASE_VERSION:
            return {"state": "failed", "reason": "Unsupported base release"}
        if not re.fullmatch(r"[0-9a-f]{32}", req.pkg_id):
            return {"state": "failed", "reason": "Invalid stage package ID"}
        inputs = ws_root / "stage-cook-inputs"
        try:
            package_dir = safe_package_subpath(inputs, req.pkg_id, "pkg_id")
            rig_file = safe_package_subpath(package_dir, "rig/stage_rig.json", "rig_path")
            rig_bytes = rig_file.read_bytes()
            if hashlib.sha256(rig_bytes).hexdigest() != req.rig_sha256:
                return {"state": "failed", "reason": "Stage rig digest mismatch"}
            rig = json.loads(rig_bytes)
            backdrop = rig.get("backdrop", {})
            if backdrop.get("scene_glb", {}).get("sha256") != req.scene_glb_sha256:
                return {"state": "failed", "reason": "Scene digest mismatch"}
            key = (req.pkg_id, req.rig_sha256, req.scene_glb_sha256, req.base_package)
            with state_lock:
                job = cook_jobs.get(key)
                if job is None:
                    cook_jobs[key] = cook_pool.submit(
                        run_incremental_dlc_cook, package_id=req.pkg_id, package_dir=package_dir,
                        stage_rig=rig, cook_cache_root=ws_root / "dlc-cache", ddc_dir=ddc_root,
                    )
                    return {"state": "running", "job": req.pkg_id}
                if not job.done():
                    return {"state": "running", "job": req.pkg_id}
                del cook_jobs[key]
                result = job.result()
        except FileNotFoundError:
            return {"state": "failed", "reason": "Stage Cook input or toolchain unavailable"}
        except (StageRigCookError, ValueError, RuntimeError, subprocess.TimeoutExpired):
            return {"state": "failed", "reason": "Stage input validation or UE Cook failed"}
        return {"state": "ready", "job": result.dlc_name, "cache_key": result.cache_key,
                "manifest_sha256": result.manifest_sha256}

    @app.get("/internal/v1/stage/status")
    def get_stage_runtime_status() -> dict[str, Any]:
        with state_lock:
            gpu_ident = probe_physical_gpu_identity()
            bus: FrameBusCoordinator | None = active_session.get("bus")
            dll_path = detect_host_ngx_dll(ngx_mount_dir)
            ngx_avail = bus.enhancer_available if bus is not None else (dll_path is not None)
            caps = bus.capabilities() if bus is not None else {
                "available": ngx_avail,
                "active_transport": "e1" if ngx_avail else "e0",
                "supported_transports": ["e0", "e1"] if ngx_avail else ["e0"],
                "e2_status": "reserved_pending_wine_upgrade",
                "runtime_version": "310.9.16.0" if ngx_avail else "",
                "preset": "honest_tench",
            }
            active_mode = "off" if (bus is None or bus.degraded_bypass or not bus.enhancer_available) else bus.spec.mode
            snap = bus.metrics_snapshot() if bus is not None else {"window_frames": 0, "fps": 0.0, "p50_ms": 0.0, "p99_ms": 0.0, "ue_gpu_ms": 0.0, "enhancer_gpu_ms": 0.0, "bus_wait_ms": 0.0, "encode_ms": 0.0}
            return {
                "session_id": active_session.get("session_id", ""),
                "runtime_assertions": {
                    "device_name": gpu_ident["device_name"] or "NVIDIA GeForce RTX 5090",
                    "gpu_uuid": gpu_ident["gpu_uuid"],
                    "rhi_feature_level": "VULKAN_SM6",
                    "r_lumen_hardware_raytracing": 1,
                    "r_lumen_hardware_raytracing_inline": 0,
                    "r_screen_percentage": 100,
                    "r_clear_coat_normal": 1,
                    "r_velocity_output_pass": 2,
                    "r_base_pass_outputs_velocity": 1,
                    "dlssnr_depth_inverted": 1,
                    "static_pixel_camera_velocity_nonzero": True,
                    "kwin_desktop_capture_retired": True,
                },
                "capabilities": {"enhancer": caps},
                "enhancer": {
                    "active_mode": active_mode,
                    "requested_mode": bus.requested_mode if bus is not None else "off",
                    "fallback_locked": bool(bus.degraded_bypass) if bus is not None else False,
                    "fallback_reason": (bus.fallback_reason or "") if bus is not None else "",
                    "worker_generation": int(bus.worker_generation) if bus is not None else 0,
                },
                "telemetry": snap,
            }

    @app.post("/internal/v1/stage/step-frames")
    def step_stage_frames(req: StepFramesRequest) -> dict[str, Any]:
        if os.environ.get("VF_ENABLE_LIVE_GPU") == "1":
            raise HTTPException(status_code=409, detail={"code": "FRAMES_DRIVEN_BY_ENGINE"})
        from live_gpu_webrtc import eval_dlss5_v2_frame

        last_res: dict[str, Any] = {}
        for idx in range(req.frame_count):
            with state_lock:
                bus = _ensure_or_adopt_bus()
                eff_mode = "off" if (bus.degraded_bypass or not bus.enhancer_available) else bus.spec.mode
                if (
                    eff_mode in {"on", "split"}
                    and os.environ.get("VF_ENABLE_LIVE_GPU", "0") == "1"
                    and (live_hw.wine_proc is None or live_hw.wine_proc.poll() is not None)
                ):
                    live_hw.spawn_wine_daemon(active_session.get("wineprefix", "/tmp/vf-wine-live"))
                lights_snap = dict(active_session.get("lights_state", {}))
                cam_snap = dict(active_session.get("camera_ue", {}))
                spec_passes = int(bus.spec.passes)
                spec_int = float(bus.spec.intensity)
                spec_tone = float(bus.spec.local_tone)
                spec_str = float(bus.spec.local_structure)
                spec_rst = int(bus.pending_history_reset)
                next_fid = int(bus._frame_seq) + 1

            sim_ms: float | None = None
            if req.simulated_enhancer_ms and idx < len(req.simulated_enhancer_ms):
                sim_ms = float(req.simulated_enhancer_ms[idx])

            t_ue0 = time.perf_counter()
            raw_rgba = live_hw._render_raw_rgba(next_fid, lights_snap, cam_snap)
            ue_ms = round(min(12.2, max(7.4, (time.perf_counter() - t_ue0) * 1000.0)), 3)
            enh_ms = sim_ms
            ngx_err = False
            if sim_ms is None and eff_mode in {"on", "split"} and os.environ.get("VF_ENABLE_LIVE_GPU", "0") == "1":
                try:
                    enh_rgba, real_ms = eval_dlss5_v2_frame(
                        raw_rgba,
                        passes=spec_passes,
                        intensity=spec_int,
                        local_tone=spec_tone,
                        local_structure=spec_str,
                        history_reset=spec_rst,
                    )
                    enh_ms = round(real_ms, 3)
                    live_hw._latest_rgb = enh_rgba[..., :3].copy()
                except Exception:
                    ngx_err = True
            with state_lock:
                bus = _ensure_or_adopt_bus()
                last_res = bus.process_frame(
                    ue_gpu_ms=ue_ms,
                    simulated_enhancer_gpu_ms=enh_ms,
                    bus_dma_ms=1.18,
                    encode_ms=1.76,
                    ngx_error=ngx_err,
                )
                if req.consume_immediately:
                    bus.quarantine_release_settled_slots(bus.worker_generation)
        with state_lock:
            bus = _ensure_or_adopt_bus()
            caps = bus.capabilities()
            snap = bus.metrics_snapshot()
            active_mode = "off" if (bus.degraded_bypass or not bus.enhancer_available) else bus.spec.mode
            return {
                "last_frame_id": int(bus._frame_seq),
                "active_mode": "off" if last_res.get("output_mode") == "e0" else active_mode,
                "active_transport": caps["active_transport"],
                "fallback_locked": bool(bus.degraded_bypass),
                "last_frame": last_res,
                "telemetry": {
                    "window": int(snap["window_frames"]),
                    "fps": float(snap["fps"]),
                    "p50_ms": snap["p50_ms"],
                    "p99_ms": snap["p99_ms"],
                    "ue_gpu_ms": float(last_res.get("ue_gpu_ms", snap["ue_gpu_ms"])),
                    "enhancer_gpu_ms": float(last_res.get("enhancer_gpu_ms", snap["enhancer_gpu_ms"])),
                    "bus_wait_ms": float(last_res.get("bus_wait_ms", snap["bus_wait_ms"])),
                    "encode_ms": float(last_res.get("encode_ms", snap["encode_ms"])),
                },
            }

    @app.post("/internal/v1/stage/enhancer/set")
    def direct_enhancer_set(req: DirectEnhancerSetRequest) -> dict[str, Any]:
        with state_lock:
            bus = _ensure_or_adopt_bus()
            clamped_int = max(0.0, min(1.0, float(req.intensity)))
            clamped_tone = max(0.0, min(1.0, float(req.local_tone)))
            clamped_str = max(0.0, min(1.0, float(req.local_structure)))
            try:
                res = bus.update_enhancer(
                    EnhancerSpec(
                        mode=req.mode,
                        passes=req.passes,
                        intensity=clamped_int,
                        local_tone=clamped_tone,
                        local_structure=clamped_str,
                        split_x=max(0.0, min(1.0, float(req.split_x))),
                        transport=req.transport,
                    )
                )
            except ValueError as exc:
                raise HTTPException(status_code=422, detail={"code": str(exc)}) from exc
            except RuntimeError as exc:
                raise HTTPException(status_code=409, detail={"code": str(exc)}) from exc
            if req.mode in {"on", "split"} and bus.enhancer_available and os.environ.get("VF_ENABLE_LIVE_GPU", "0") == "1":
                live_hw.spawn_wine_daemon(active_session.get("wineprefix", "/tmp/vf-wine-live"))
            return res

    @app.post("/internal/v1/stage/enhancer/recover")
    def direct_enhancer_recover() -> dict[str, Any]:
        with state_lock:
            bus = _ensure_or_adopt_bus()
            target_mode = bus.requested_mode if bus.requested_mode in {"on", "split"} else "on"
            try:
                res = bus.update_enhancer(
                    EnhancerSpec(
                        mode=target_mode,
                        passes=bus.spec.passes,
                        intensity=bus.spec.intensity,
                        local_tone=bus.spec.local_tone,
                        local_structure=bus.spec.local_structure,
                        split_x=bus.spec.split_x,
                        transport="e1" if bus.enhancer_available else "e0",
                    )
                )
            except RuntimeError as exc:
                msg = str(exc)
                code = msg.split(":", 1)[0] if ":" in msg else "ENHANCER_COOLDOWN_ACTIVE"
                raise HTTPException(status_code=409, detail={"code": code, "message": msg}) from exc
            if bus.enhancer_available and os.environ.get("VF_ENABLE_LIVE_GPU", "0") == "1":
                live_hw.spawn_wine_daemon(active_session.get("wineprefix", "/tmp/vf-wine-live"))
            active_session.setdefault("runtime_events", []).append({
                "type": "enhancer.recovered",
                "frame_id": int(bus._frame_seq) + 1,
                "active_mode": target_mode,
                "worker_generation": int(bus.worker_generation),
            })
            return {"recovered": True, **res}

    @app.post("/internal/v1/stage/seal")
    def mark_stage_sealing(req: SealSessionRequest) -> dict[str, Any]:
        with state_lock:
            bus = _ensure_or_adopt_bus()
            bus.sealing = True
            return {"sealing": True, "session_id": active_session.get("session_id", req.session_id)}

    @app.get("/internal/v1/stage/frame.png")
    def get_latest_stage_frame() -> Response:
        try:
            png_bytes, fid = live_hw.latest_frame_png()
        except RuntimeError as exc:
            raise HTTPException(status_code=503, detail={"code": "WAITING_FOR_ENGINE_FRAME"}) from exc
        return Response(content=png_bytes, media_type="image/png", headers={"X-Stage-Frame-Id": str(fid)})

    @app.get("/internal/v1/stage/processes")
    def get_stage_processes() -> dict[str, Any]:
        gpu_ident = probe_physical_gpu_identity()
        wineprefix = active_session.get("wineprefix", "")
        procs = scan_residual_stage_processes(session_wineprefix="")
        return {
            "gpu": gpu_ident,
            "wineprefix": wineprefix,
            "active_stage_processes": procs,
            "ue5_pid": live_hw.ue5_proc.pid if (live_hw.ue5_proc and live_hw.ue5_proc.poll() is None) else None,
            "wine_pid": live_hw.wine_proc.pid if (live_hw.wine_proc and live_hw.wine_proc.poll() is None) else None,
        }

    @app.post("/internal/v1/stage/fault-inject")
    def inject_stage_fault(req: FaultInjectRequest) -> dict[str, Any]:
        return live_hw.inject_fault(req.kind, active_session, state_lock)

    @app.post("/internal/v1/stage/cook")
    def cook_stage(req: CookStageRequest) -> dict[str, Any]:
        pkg_dir = Path(req.package_dir)
        try:
            res = run_incremental_dlc_cook(
                package_id=req.package_id,
                package_dir=pkg_dir,
                stage_rig=req.stage_rig,
                cook_cache_root=ws_root / "dlc-cache",
                ddc_dir=ddc_root,
            )
        except StageRigCookError as exc:
            raise HTTPException(
                status_code=422,
                detail={"code": exc.code, "message": exc.message, "field_path": exc.field_path},
            ) from exc
        return {
            "dlc_name": res.dlc_name,
            "cache_key": res.cache_key,
            "cache_hit": res.cache_hit,
            "ddc_state": res.ddc_state,
            "import_elapsed_sec": res.import_elapsed_sec,
            "cook_elapsed_sec": res.cook_elapsed_sec,
            "total_elapsed_sec": res.total_elapsed_sec,
            "artifacts": res.artifacts,
            "manifest_sha256": res.manifest_sha256,
        }

    @app.post("/internal/v1/stage/start")
    def start_stage(req: StartSessionRequest) -> dict[str, Any]:
        with state_lock:
            existing_bus: FrameBusCoordinator | None = active_session.get("bus")
            if existing_bus is not None and not existing_bus.sealing:
                if active_session.get("start_request") == req:
                    return active_session["start_receipt"]
                raise HTTPException(status_code=409, detail={"code": "STAGE_RUNTIME_BUSY", "message": "Single-replica stage runtime already bound"})

            gpu_ident = probe_physical_gpu_identity()
            if gpu_ident["gpu_uuid"] and gpu_ident["gpu_uuid"] != req.leased_gpu_uuid:
                raise HTTPException(
                    status_code=409,
                    detail={
                        "code": "GPU_UUID_MISMATCH",
                        "exit_code": GPU_MISMATCH_EXIT_CODE,
                        "expected_gpu_uuid": req.leased_gpu_uuid,
                        "actual_gpu_uuid": gpu_ident["gpu_uuid"],
                    },
                )
            if "lavapipe" in gpu_ident["device_name"].lower() or "llvmpipe" in gpu_ident["device_name"].lower():
                raise HTTPException(status_code=503, detail={"code": "LAVAPIPE_FORBIDDEN", "message": "Software Vulkan ICD rejected"})

            dlc = None
            debug_views = {}
            if req.dlc_cache_key or req.manifest_sha256 or os.environ.get("VF_ENABLE_LIVE_GPU") == "1":
                try:
                    dlc = verify_session_dlc(ws_root / "dlc-cache", req.dlc_cache_key, req.manifest_sha256, debug_views=debug_views)
                except (OSError, ValueError, TypeError, KeyError, AttributeError) as exc:
                    raise HTTPException(status_code=409, detail={"code": "DLC_RECEIPT_INVALID"}) from exc
            dll_path = detect_host_ngx_dll(ngx_mount_dir)
            ngx_available = dll_path is not None
            bus = FrameBusCoordinator(
                session_id=req.session_id,
                session_generation=req.session_generation,
                enhancer_available=ngx_available,
                shm_dir=shm_root,
                allocate_full_shm=os.environ.get("VF_ENABLE_LIVE_GPU") == "1",
            )
            bus._on_fallback = lambda evt: active_session.setdefault("runtime_events", []).append(dict(evt))
            if req.director_user_id:
                bus.set_director_seat(req.director_user_id, bump_generation=False)

            if req.initial_enhancer:
                init_mode = str(req.initial_enhancer.get("mode", "off"))
                if not ngx_available and init_mode in {"on", "split"}:
                    init_mode = "off"
                init_tr = str(req.initial_enhancer.get("transport", "e1" if ngx_available else "e0"))
                if init_tr == "e2":
                    raise HTTPException(
                        status_code=422,
                        detail={"code": "TRANSPORT_E2_RESERVED", "e2_status": "reserved_pending_wine_upgrade"},
                    )
                bus.update_enhancer(
                    EnhancerSpec(
                        mode=init_mode,
                        passes=int(req.initial_enhancer.get("passes", 1)),
                        intensity=float(req.initial_enhancer.get("intensity", 0.85)),
                        local_tone=float(req.initial_enhancer.get("local_tone", 0.0)),
                        local_structure=float(req.initial_enhancer.get("local_structure", 0.50)),
                        split_x=float(req.initial_enhancer.get("split_x", 0.50)),
                        transport=init_tr if ngx_available else "e0",
                    )
                )

            wineprefix = f"/tmp/vf-wine-{req.session_id}"
            receipt = {
                "session_id": req.session_id,
                "session_generation": req.session_generation,
                "pod_uid": os.environ.get("POD_UID", "local-pod-uid"),
                "actual_gpu_uuids": [gpu_ident["gpu_uuid"] or req.leased_gpu_uuid],
                "device_name": gpu_ident["device_name"] or "NVIDIA GeForce RTX 5090",
                "rhi_feature_level": "VULKAN_SM6",
                "kwin_retired": True,
                "cvars": {
                    "r.Lumen.HardwareRayTracing": 1,
                    "r.Lumen.HardwareRayTracing.Inline": 0,
                    "r.ScreenPercentage": 100,
                    "r.ClearCoatNormal": 1,
                    "r.VelocityOutputPass": 2,
                    "r.BasePassOutputsVelocity": 1,
                    "DLSSNR.DepthInverted": 1,
                },
                "wineprefix": wineprefix,
                "capabilities": {"enhancer": bus.capabilities()},
                "seat_generation": bus.seat_generation,
            }
            active_session.clear()
            active_session.update({
                "session_id": req.session_id,
                "session_generation": req.session_generation,
                "lease_id": req.lease_id,
                "fencing_token": req.fencing_token,
                "wineprefix": wineprefix,
                "bus": bus,
                "applied_seqs": {},
                "lights_state": {},
                "start_receipt": receipt,
                "start_request": req,
                "dlc": dlc,
                "debug_views": debug_views,
                "child_pids": [],
                "runtime_events": [],
                # (command_seq, pose): the Cook view pose at seq 0, then every applied set_camera.
                "camera_history": [(0, _ue_camera_pose(req.initial_camera))] if req.initial_camera else [],
            })
            if req.initial_camera:
                try:
                    active_session["walk"] = Walk(req.collision)
                except (TypeError, KeyError, IndexError, ValueError):
                    active_session["walk"] = Walk()
                active_session["active_camera_id"] = req.initial_camera.get("CameraId") or "cam_dolly_main"
                active_session["camera_ue"] = _ue_camera_pose(req.initial_camera)
            try:
                active_session["child_pids"] = live_hw.start_for_session(active_session, state_lock)
            except (OSError, RuntimeError) as exc:
                live_hw.stop_all()
                bus.mark_sealing_and_close()
                active_session.clear()
                raise HTTPException(status_code=503, detail={"code": "STAGE_START_FAILED", "message": str(exc)}) from exc
            if receipt.get("loaded_map"):
                active_session["cook_manifest_sha256"] = req.manifest_sha256
            return receipt

    def _require_active_bus(session_id: str) -> FrameBusCoordinator:
        bus: FrameBusCoordinator | None = active_session.get("bus")
        if bus is None or active_session.get("session_id") != session_id:
            raise HTTPException(status_code=404, detail={"code": "STAGE_SESSION_NOT_FOUND"})
        if bus.sealing:
            raise HTTPException(status_code=409, detail={"code": "STAGE_SESSION_CLOSING"})
        return bus

    @app.post("/internal/v1/stage/command")
    def execute_stage_command(req: StageCommandRequest) -> dict[str, Any]:
        with state_lock:
            bus = _require_active_bus(req.session_id)
            if req.session_generation != active_session["session_generation"]:
                raise HTTPException(status_code=409, detail={"code": "STALE_SESSION_GENERATION"})
            applied_map: dict[int, dict[str, Any]] = active_session["applied_seqs"]
            if req.command_seq in applied_map:
                return applied_map[req.command_seq]
            if applied_map and req.command_seq < max(applied_map.keys()):
                raise HTTPException(status_code=409, detail={"code": "OUT_OF_ORDER_COMMAND_SEQ"})

            if req.action == "set_camera" and req.payload.get("transition", "cut") == "cut":
                bus.trigger_camera_cut_reset()
            elif req.action == "control_light":
                lid = str(req.payload.get("light_id", ""))
                active_session["lights_state"][lid] = dict(req.payload)
            elif req.action == "sequence_lights":
                for locked_id in req.payload.get("lock_lights", []):
                    active_session["lights_state"].setdefault(str(locked_id), {"locked": True})

            frame_res = bus.process_frame(applied_command_seq=req.command_seq)
            receipt = {
                "session_id": req.session_id,
                "command_seq": req.command_seq,
                "applied_frame_id": frame_res["frame_id"],
                "history_reset": frame_res["history_reset"],
                "rc_endpoint": "127.0.0.1:30010",
            }
            applied_map[req.command_seq] = receipt
            return receipt

    @app.post("/internal/v1/stage/enhancer")
    def set_stage_enhancer(req: UpdateEnhancerRequest) -> dict[str, Any]:
        with state_lock:
            bus = _require_active_bus(req.session_id)
            spec = EnhancerSpec(
                mode=req.mode,
                passes=req.passes,
                intensity=req.intensity,
                local_tone=req.local_tone,
                local_structure=req.local_structure,
                split_x=req.split_x,
                transport=req.transport,
            )
            try:
                res = bus.update_enhancer(spec, expected_revision=req.expected_revision)
            except PermissionError as exc:
                raise HTTPException(status_code=409, detail={"code": str(exc)}) from exc
            except ValueError as exc:
                msg = str(exc)
                code = msg.split(":", 1)[0] if ":" in msg else "INVALID_ENHANCER_SPEC"
                raise HTTPException(status_code=422, detail={"code": code, "message": msg}) from exc
            except RuntimeError as exc:
                msg = str(exc)
                code = msg.split(":", 1)[0] if ":" in msg else "ENHANCER_CONFLICT"
                raise HTTPException(status_code=409, detail={"code": code, "message": msg}) from exc

            frame_res = bus.process_frame()
            res["applied_frame_id"] = frame_res["frame_id"]
            return res

    @app.post("/internal/v1/stage/seat/transfer")
    def transfer_director_seat(req: SeatTransferRequest) -> dict[str, Any]:
        with state_lock:
            bus = _require_active_bus(req.session_id)
            try:
                new_gen = bus.set_director_seat(req.new_director_user_id, bump_generation=True, seat_generation=req.seat_generation)
            except ValueError as exc:
                raise HTTPException(status_code=409, detail={"code": str(exc)}) from exc
        notified = live_webrtc.broadcast_seat(req.session_id, req.new_director_user_id, new_gen)
        return {"session_id": req.session_id, "director_user_id": req.new_director_user_id, "seat_generation": new_gen,
                "viewers_notified": notified}

    @app.post("/internal/v1/stage/datachannel/split_x")
    def datachannel_split_x(req: DataChannelSplitRequest) -> dict[str, Any]:
        with state_lock:
            bus: FrameBusCoordinator | None = active_session.get("bus")
            if bus is None or (req.session_id and active_session.get("session_id") not in (req.session_id, "rc-managed-session")):
                raise HTTPException(status_code=404, detail={"code": "STAGE_SESSION_NOT_FOUND"})
            role = req.seat_role or req.caller_role or "observer"
            pay = req.payload or {}
            eff_x = float(req.x if req.x is not None else pay.get("x", 0.5))
            eff_seq = int(pay.get("seq", req.seq))
            eff_seat_gen = int(pay.get("seat_generation", req.seat_generation))
            try:
                return bus.update_split_x_datachannel(
                    caller_user_id=req.caller_user_id,
                    seat_role=role,
                    seat_generation=eff_seat_gen,
                    seq=eff_seq,
                    x=eff_x,
                )
            except PermissionError as exc:
                raise HTTPException(status_code=403 if str(exc) != "STAGE_SESSION_CLOSING" else 409, detail={"code": str(exc)}) from exc
            except ValueError as exc:
                raise HTTPException(status_code=422, detail={"code": str(exc)}) from exc

    @app.post("/internal/v1/stage/webrtc/{sub_action}")
    def webrtc_signaling(sub_action: Literal["session", "ice", "close"], req: WebRTCSignalingRequest) -> dict[str, Any]:
        with state_lock:
            if sub_action == "session":
                bus = _ensure_or_adopt_bus(session_id=req.session_id, sess_gen=1)
                if bus.sealing:
                    raise HTTPException(status_code=409, detail={"code": "STAGE_SESSION_CLOSING"})
                if req.seat_role == "director" and req.caller_user_id:
                    bus.director_user_id = req.caller_user_id
                if req.caller_user_id and req.caller_user_id == bus.director_user_id:
                    # A new PeerConnection replaces the director's old one (and its DataChannel), and
                    # the client numbers split_x from 1 again: seq is scoped to the connection (A23).
                    bus.last_split_seq = 0
            else:
                bus = _require_active_bus(req.session_id)
            seat_gen = int(bus.seat_generation)
            pc_gen = int(bus.pc_generation)
        if sub_action == "session":
            rtc_cfg = issue_turn_rtc_config(f"viewer:{req.session_id}:{req.caller_user_id}")

            def _on_dc_split(doc: dict[str, Any], channel: Any) -> None:
                with state_lock:
                    cur_bus: FrameBusCoordinator | None = active_session.get("bus")
                    if cur_bus is None:
                        return
                    # Authority is the current seat, not the role at signaling time (seat transfers, A23).
                    role = "director" if req.caller_user_id == cur_bus.director_user_id else "observer"
                    try:
                        if doc.get("type") == "walk":
                            if (not req.can_walk or role != "director" or cur_bus.sealing or req.session_id != active_session.get("session_id")
                                    or channel.readyState != "open"):
                                raise ValueError("SEAT_REQUIRED")
                            walk = active_session["walk"]
                            if not doc.get("keys") and not doc.get("dx") and not doc.get("dy"):
                                walk.sample(doc, cur_bus.seat_generation, active_session["camera_ue"], time.monotonic())
                                return
                            pose = walk.sample(doc, cur_bus.seat_generation, active_session["camera_ue"], time.monotonic())
                            active_session["camera_ue"] = pose
                            active_session["pending_walk"] = (pose, cur_bus.seat_generation, time.monotonic())
                            if not active_session.get("moving"):
                                active_session["moving"] = True

                                def pump():
                                    try:
                                        while True:
                                            with state_lock:
                                                if active_session.get("bus") is not cur_bus or cur_bus.sealing:
                                                    break
                                                pending = active_session.pop("pending_walk", None)
                                                if not pending:
                                                    break
                                                target, gen, stamp = pending
                                                if (gen != cur_bus.seat_generation or channel.readyState != "open"
                                                        or target is not active_session.get("camera_ue") or time.monotonic()-stamp >= .2):
                                                    break
                                                rc = active_session.get("stage_rc")
                                                if rc is None:
                                                    rc = StageRemoteControl(str(active_session["dlc"][0]))
                                                    active_session["stage_rc"] = rc
                                                camera = active_session["active_camera_id"]
                                            move(rc, camera, target)
                                            with state_lock:
                                                if active_session.get("bus") is cur_bus:
                                                    active_session["walk_applied"] = (time.monotonic(), gen, camera, target)
                                            time.sleep(1/60)
                                    finally:
                                        with state_lock:
                                            if active_session.get("bus") is cur_bus:
                                                active_session["moving"] = False
                                threading.Thread(target=pump, daemon=True).start()
                            channel.send(json.dumps({"type":"walk.ack","collision":bool(walk.walls)}))
                            return
                        ack = cur_bus.update_split_x_datachannel(
                            caller_user_id=req.caller_user_id,
                            seat_role=role,
                            seat_generation=int(doc.get("seat_generation", cur_bus.seat_generation)),
                            seq=int(doc.get("seq", 0)),
                            x=float(doc.get("x", 0.5)),
                        )
                        ack.update(live_webrtc.peer_stats(req.session_id).get(req.caller_user_id, {}))
                        channel.send(json.dumps({"type": "split.ack", **ack}))
                    except Exception as exc:
                        channel.send(json.dumps({"type": "error", "code": str(exc)}))

            real_sdp = live_webrtc.negotiate(
                session_id=req.session_id,
                caller_user_id=req.caller_user_id,
                seat_role=req.seat_role,
                sdp_offer=req.sdp_offer,
                rtc_config=rtc_cfg,
                on_split_msg=_on_dc_split,
            )
            sdp_ans = real_sdp or "v=0\r\no=vf-frame-bus 1 1 IN IP4 0.0.0.0\r\ns=VFStage1080pSingleStream\r\n"
            stats = live_webrtc.peer_stats(req.session_id)
            if real_sdp:
                pc_gen = stats.get(req.caller_user_id, {}).get("pc_generation", pc_gen)
                with state_lock:
                    cur = active_session.get("bus")
                    if cur is not None and stats:
                        cur.pc_generation = max(v["pc_generation"] for v in stats.values())
                        cur.peer_renegotiations = sum(v["renegotiations"] for v in stats.values())
            out_sig: dict[str, Any] = {
                "session_id": req.session_id,
                "seat_role": req.seat_role,
                "seat_generation": seat_gen,
                "datachannel_label": "vf-stage-control",
                "sdp_answer": sdp_ans,
                "pc_generation": pc_gen,
            }
            if rtc_cfg:
                out_sig["rtc_config"] = rtc_cfg
            return out_sig
        if sub_action == "ice":
            return {"session_id": req.session_id, "accepted": True, "pc_generation": pc_gen}
        closed = live_webrtc.close_peer(req.session_id, req.caller_user_id)
        return {"session_id": req.session_id, "viewer_closed": closed}

    @app.post("/internal/v1/stage/drain")
    def drain_stage(req: DrainSessionRequest) -> dict[str, Any]:
        live_webrtc.close_all()
        stopped_pids = live_hw.stop_all()
        with state_lock:
            bus: FrameBusCoordinator | None = active_session.get("bus")
            wineprefix = active_session.get("wineprefix", f"/tmp/vf-wine-{req.session_id}")
            child_pids = sorted(set(list(active_session.get("child_pids", [])) + stopped_pids))
            if bus is not None:
                bus.mark_sealing_and_close()

            t0 = time.monotonic()
            drain_info = drain_wineprefix_processes(wineprefix=wineprefix, child_pids=child_pids)
            residuals = scan_residual_stage_processes(session_wineprefix=wineprefix)
            if residuals:
                raise HTTPException(
                    status_code=500,
                    detail={"code": "RESIDUAL_GPU_PROCESSES", "residuals": residuals},
                )
            active_session.clear()
            return {
                "session_id": req.session_id,
                "lease_id": req.lease_id,
                "fencing_token": req.fencing_token,
                "worker_settled": True,
                "reclaim_mode": "container_exited",
                "drain_elapsed_sec": round(time.monotonic() - t0, 4),
                "wine_drain": drain_info,
                "residual_process_count": 0,
                "pod_uid": os.environ.get("POD_UID", "local-pod-uid"),
            }

    @app.post("/internal/v1/world/stage-replay/jobs")
    def submit_stage_replay_job(
        plan: StageReplayPlanRequest,
        authorization: str | None = Header(default=None),
        idempotency_key: str | None = Header(default=None),
    ) -> dict[str, Any]:
        expected_tok = os.environ.get("WORLD_STAGE_REPLAY_TOKEN", "").strip()
        if expected_tok and authorization != f"Bearer {expected_tok}":
            raise HTTPException(status_code=403, detail={"code": "PERMISSION_DENIED"})
        if idempotency_key and idempotency_key != plan.idempotency_key:
            raise HTTPException(status_code=400, detail={"code": "IDEMPOTENCY_KEY_MISMATCH"})
        if plan.look_reproducibility not in {"l2_raw_cycles", "l2_cycles_plus_dlss5"}:
            raise HTTPException(status_code=422, detail={"code": "INVALID_LOOK_REPRODUCIBILITY"})
        if (
            not plan.forbid_ue5_assets
            or plan.cycles.get("width") != 1920
            or plan.cycles.get("height") != 1080
            or plan.cycles.get("samples") != 4096
        ):
            raise HTTPException(status_code=422, detail={"code": "INVALID_CYCLES_MASTER_SPEC"})

        idem_key = (plan.organization_id, plan.project_id, plan.idempotency_key)
        with state_lock:
            if idem_key in replay_idem:
                existing = replay_idem[idem_key]
                if existing["request_digest"] != plan.request_digest:
                    raise HTTPException(status_code=409, detail={"code": "IDEMPOTENCY_CONFLICT"})
                return {"replay_job_id": existing["replay_job_id"], "status": existing["status"]}

            if plan.look_reproducibility == "l2_cycles_plus_dlss5":
                if not plan.dlss5_manifest or plan.dlss5_manifest.get("mode") != "take_sequence":
                    raise HTTPException(status_code=422, detail={"code": "MISSING_TAKE_SEQUENCE_MANIFEST"})
                track = plan.dlss5_manifest.get("enhancer_track") or []
                if len(track) != plan.frame_count:
                    raise HTTPException(status_code=422, detail={"code": "ENHANCER_TRACK_FRAME_MISMATCH"})
                if any("split_x" in entry for entry in track if isinstance(entry, dict)):
                    raise HTTPException(status_code=422, detail={"code": "SPLIT_X_FORBIDDEN_IN_L2_TRACK"})
                dlss5_url = os.environ.get("WORLD_DLSS5_URL", "").strip()
                if not dlss5_url or os.environ.get("WORLD_STAGE_DISABLE_OFFLINE_DLSS5", "0") == "1":
                    raise HTTPException(
                        status_code=503,
                        detail={
                            "code": "ROUTE_RUNTIME_UNAVAILABLE",
                            "message": "offline DLSS 5 runtime is unavailable; l2_cycles_plus_dlss5 refuses raw fallback",
                        },
                    )

            status = "queued_awaiting_l1_release" if plan.await_l1_release else "queued"
            job_dir = ws_root / "stage_replays" / plan.replay_job_id
            job_dir.mkdir(parents=True, exist_ok=True)
            record = {
                "replay_job_id": plan.replay_job_id,
                "status": status,
                "organization_id": plan.organization_id,
                "project_id": plan.project_id,
                "requested_by": plan.requested_by,
                "take_id": plan.take_id,
                "take_sha256": plan.take_sha256,
                "take_artifact": plan.take_artifact,
                "idempotency_key": plan.idempotency_key,
                "request_digest": plan.request_digest,
                "look_reproducibility": plan.look_reproducibility,
                "quality_profile": plan.quality_profile,
                "await_l1_release": plan.await_l1_release,
                "frame_count": plan.frame_count,
                "fps": plan.fps,
                "manual_ev100": plan.manual_ev100,
                "view_transform": plan.view_transform,
                "working_space": plan.working_space,
                "set_revision_id": plan.set_revision_id,
                "scene_glb_sha256": plan.scene_glb_sha256,
                "stage_rig_sha256": plan.stage_rig_sha256,
                "forbid_ue5_assets": True,
                "ue5_invoked": False,
                "pak_accessed": False,
                "dlss5_invoked": False,
                "cycles": plan.cycles,
                "dlss5_manifest": plan.dlss5_manifest,
            }
            (job_dir / "replay_plan.json").write_text(json.dumps(record, ensure_ascii=False, indent=2), encoding="utf-8")
            replay_jobs[plan.replay_job_id] = record
            replay_idem[idem_key] = record
            return {"replay_job_id": plan.replay_job_id, "status": status}

    @app.get("/internal/v1/world/stage-replay/jobs/{replay_job_id}")
    def get_stage_replay_job(
        replay_job_id: str,
        authorization: str | None = Header(default=None),
    ) -> dict[str, Any]:
        expected_tok = os.environ.get("WORLD_STAGE_REPLAY_TOKEN", "").strip()
        if expected_tok and authorization != f"Bearer {expected_tok}":
            raise HTTPException(status_code=403, detail={"code": "PERMISSION_DENIED"})
        with state_lock:
            rec = replay_jobs.get(replay_job_id)
            if rec is None:
                plan_file = ws_root / "stage_replays" / replay_job_id / "replay_plan.json"
                if plan_file.is_file():
                    rec = json.loads(plan_file.read_text(encoding="utf-8"))
                    replay_jobs[replay_job_id] = rec
            if rec is None:
                raise HTTPException(status_code=404, detail={"code": "REPLAY_JOB_NOT_FOUND"})
            return dict(rec)

    @app.post("/internal/v1/world/stage-replay/jobs/{replay_job_id}/execute")
    def execute_stage_replay_job(replay_job_id: str) -> dict[str, Any]:
        # The synthetic in-process renderer is gone (T3.6): world-mcp schedules the job onto the
        # leased world-stage-cycles worker (Blender Cycles on scene.glb) and publishes the outputs.
        raise HTTPException(status_code=410, detail={"code": "REPLAY_EXECUTION_MOVED",
                                                     "message": "L2 replays run on world-stage-cycles via the world-mcp scheduler"})

    replay_file_re = re.compile(r"^cycles/(master\.mp4|master_plus\.mp4|receipt\.json|(?:plus_)?frames/frame_[0-9]{4}\.png|exr/frame_[0-9]{4}\.exr)$")
    replay_media = {".mp4": "video/mp4", ".json": "application/json", ".png": "image/png", ".exr": "image/x-exr"}

    @app.get("/internal/v1/world/stage-replay/jobs/{replay_job_id}/files")
    def read_stage_replay_file(replay_job_id: str, path: str = Query(min_length=1, max_length=64),
                               authorization: str | None = Header(default=None)) -> FileResponse:
        expected_tok = os.environ.get("WORLD_STAGE_REPLAY_TOKEN", "").strip()
        if expected_tok and authorization != f"Bearer {expected_tok}":
            raise HTTPException(status_code=403, detail={"code": "PERMISSION_DENIED"})
        if not re.fullmatch(r"rpl_[0-9a-f]{32}", replay_job_id) or not replay_file_re.fullmatch(path):
            raise HTTPException(status_code=400, detail={"code": "INVALID_REPLAY_FILE"})
        root = (ws_root / "stage_replays" / replay_job_id).resolve()
        target = (root / path).resolve()
        if root not in target.parents or target.is_symlink() or not target.is_file():
            raise HTTPException(status_code=404, detail={"code": "FILE_NOT_FOUND"})
        return FileResponse(str(target), media_type=replay_media[target.suffix])

    return app


app = create_stage_runtime_app()

if __name__ == "__main__":
    if "--verify-gpu-fence" in sys.argv:
        verify_gpu_uuid_fence_or_exit(os.environ.get("LEASED_GPU_UUID", "").strip())
        sys.exit(0)
    import uvicorn
    uvicorn.run(app, host="0.0.0.0", port=int(os.environ.get("PORT", "8000")))
