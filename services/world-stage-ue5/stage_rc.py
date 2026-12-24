"""Translate world-mcp ApplyStageCommand payloads into UE5 Remote Control calls.

The packaged stage runtime exposes the stock Remote Control HTTP API on loopback
(``-RCWebControlEnable -HTTPPort=30010``). Lights and cameras spawned by the Cook
importer carry their Stage Rig id as an actor tag, so commands are resolved with
``GameplayStatics.GetAllActorsWithTag`` and applied through ordinary engine
functions (light component setters, actor transform, camera FOV, view target).
Remote Control serves one request per engine tick, and ``/remote/batch`` terminates
the packaged UE 5.5.4 runtime (``StaticShutdownAfterError``, observed on 5090 dev
2026-12-14). A command's calls are therefore sent as one ordinary call to the frame
exporter's ``VFStageBatchLibrary.ApplyCalls``, which runs them in order within one
game-thread tick. A light's color and brightness setters are spread over consecutive
requests, one per tick (``light_phases``): a directional light whose temperature changes
in the same tick as its intensity ramps up over several frames instead of stepping.
``VF_STAGE_RC_BATCH=0`` sends the calls one by one instead (one tick each); the
builders still send only changed values with the visible change last for that path.
"""
from __future__ import annotations

import json
import math
import os
import re
import threading
import urllib.error
import urllib.request
from typing import Any, Callable

GAMEPLAY_STATICS = "/Script/Engine.Default__GameplayStatics"
KISMET_SYSTEM = "/Script/Engine.Default__KismetSystemLibrary"
# Frame exporter plugin entry that runs a list of calls within one engine tick.
STAGE_BATCH_LIBRARY = "/Script/VFFrameBusExporter.Default__VFStageBatchLibrary"
# Light setters that change color or brightness; batched requests carry at most one per light.
COLOR_SETTERS = ("SetIntensity", "SetTemperature", "SetLightColor")
LIGHT_COMPONENT = "LightComponent0"
CAMERA_COMPONENT = "CameraComponent"
# ueIntensityUnit (world-mcp) -> ELightUnits enum names accepted by Remote Control.
INTENSITY_UNITS = {"Candelas": "Candelas", "Lumens": "Lumens", "Unitless": "Unitless", "EV": "EV", "Lux": "Lux"}


class StageRCError(RuntimeError):
    """Raised when a Remote Control call fails or a rig id cannot be resolved."""


def quat_to_rotator(q: list[float] | tuple[float, ...]) -> dict[str, float]:
    """UE FQuat (x, y, z, w) -> FRotator degrees, same formula as FQuat::Rotator."""
    x, y, z, w = (float(v) for v in q)
    n = math.sqrt(x * x + y * y + z * z + w * w) or 1.0
    x, y, z, w = x / n, y / n, z / n, w / n
    singularity = z * x - w * y
    yaw_y = 2.0 * (w * z + x * y)
    yaw_x = 1.0 - 2.0 * (y * y + z * z)
    threshold = 0.4999995
    rad = 180.0 / math.pi
    yaw = math.atan2(yaw_y, yaw_x) * rad
    if singularity < -threshold:
        pitch = -90.0
        roll = -yaw - 2.0 * math.atan2(x, w) * rad
    elif singularity > threshold:
        pitch = 90.0
        roll = yaw - 2.0 * math.atan2(x, w) * rad
    else:
        pitch = math.asin(2.0 * singularity) * rad
        roll = math.atan2(-2.0 * (w * x + y * z), 1.0 - 2.0 * (x * x + y * y)) * rad
    return {"Pitch": pitch, "Yaw": yaw, "Roll": roll}


def horizontal_fov_deg(sensor_width_mm: float, focal_length_mm: float) -> float:
    if sensor_width_mm <= 0 or focal_length_mm <= 0:
        raise StageRCError("camera sensor width and focal length must be positive")
    return math.degrees(2.0 * math.atan(sensor_width_mm / (2.0 * focal_length_mm)))


def _vec(v: list[float]) -> dict[str, float]:
    return {"X": float(v[0]), "Y": float(v[1]), "Z": float(v[2])}


def _call(path: str, fn: str, params: dict[str, Any]) -> dict[str, Any]:
    return {"objectPath": path, "functionName": fn, "parameters": params, "generateTransaction": False}


def light_calls(actor: str, light: dict[str, Any]) -> list[dict[str, Any]]:
    comp = f"{actor}.{LIGHT_COMPONENT}"
    calls = [
        _call(actor, "K2_SetActorLocationAndRotation", {
            "NewLocation": _vec(light["LocationCm"]), "NewRotation": quat_to_rotator(light["RotationQuatXYZW"]),
            "bSweep": False, "bTeleport": True}),
    ]
    unit = light.get("IntensityUnits")
    if unit in INTENSITY_UNITS and unit != "Lux":
        calls.append(_call(comp, "SetIntensityUnits", {"NewIntensityUnits": INTENSITY_UNITS[unit]}))
    calls += [
        _call(comp, "SetIntensity", {"NewIntensity": float(light["Intensity"])}),
        _call(comp, "SetTemperature", {"NewTemperature": float(light["TemperatureK"])}),
        _call(comp, "SetLightColor", {"NewLightColor": {
            "R": float(light["LinearColor"][0]), "G": float(light["LinearColor"][1]),
            "B": float(light["LinearColor"][2]), "A": 1.0}, "bSRGB": False}),
        _call(comp, "SetVisibility", {"bNewVisibility": bool(light["bVisible"]), "bPropagateToChildren": False}),
    ]
    return calls


def camera_calls(actor: str, cam: dict[str, Any], player_controller: str) -> list[dict[str, Any]]:
    comp = f"{actor}.{CAMERA_COMPONENT}"
    calls = [
        _call(actor, "K2_SetActorLocationAndRotation", {
            "NewLocation": _vec(cam["LocationCm"]), "NewRotation": quat_to_rotator(cam["RotationQuatXYZW"]),
            "bSweep": False, "bTeleport": True}),
        _call(comp, "SetFieldOfView", {"InFieldOfView": horizontal_fov_deg(cam["SensorWidthMm"], cam["FocalLengthMm"])}),
        _call(comp, "SetAspectRatio", {"InAspectRatio": float(cam["SensorWidthMm"]) / float(cam["SensorHeightMm"])}),
        _call(player_controller, "SetViewTargetWithBlend", {"NewViewTarget": actor, "BlendTime": 0.0}),
    ]
    return calls


class StageRemoteControl:
    """Resolves tagged rig actors in the loaded stage map and applies commands."""

    def __init__(self, map_path: str, base_url: str = "http://127.0.0.1:30010", timeout: float = 2.0,
                 opener: Callable[[urllib.request.Request, float], Any] | None = None,
                 batch: bool | None = None) -> None:
        if not map_path.startswith("/StagePkg_") or ":" in map_path:
            raise StageRCError("unexpected stage map path")
        self.level = f"{map_path}:PersistentLevel" if "." in map_path else f"{map_path}.{map_path.rsplit('/', 1)[-1]}:PersistentLevel"
        self.base = base_url.rstrip("/")
        self.timeout = timeout
        self._open = opener or (lambda req, t: urllib.request.urlopen(req, timeout=t))
        self.batch = os.environ.get("VF_STAGE_RC_BATCH", "1") != "0" if batch is None else batch
        self._actors: dict[str, str] = {}
        # Last values sent per camera actor, and the current view target (None until the first cut).
        self._camera_state: dict[str, dict[str, float]] = {}
        self._view_target: str | None = None
        # Last values sent per light actor (call name -> parameters).
        self._light_state: dict[str, dict[str, Any]] = {}
        self._pc: str | None = None
        self._lock = threading.Lock()

    def _put(self, path: str, body: dict[str, Any]) -> dict[str, Any]:
        req = urllib.request.Request(self.base + path, data=json.dumps(body).encode(), method="PUT",
                                     headers={"Content-Type": "application/json"})
        try:
            with self._open(req, self.timeout) as resp:
                raw = resp.read()
        except urllib.error.HTTPError as exc:
            raise StageRCError(f"remote control {path} returned HTTP {exc.code}") from exc
        except OSError as exc:
            raise StageRCError(f"remote control {path} unreachable") from exc
        return json.loads(raw or b"{}")

    def actor(self, tag: str) -> str:
        with self._lock:
            if tag in self._actors:
                return self._actors[tag]
        out = self._put("/remote/object/call", _call(GAMEPLAY_STATICS, "GetAllActorsWithTag",
                                                     {"WorldContextObject": self.level, "Tag": tag}))
        found = out.get("OutActors") or []
        if len(found) != 1:
            raise StageRCError(f"rig id {tag!r} resolved to {len(found)} actors")
        with self._lock:
            self._actors[tag] = found[0]
        return found[0]

    def player_controller(self) -> str:
        if self._pc is None:
            out = self._put("/remote/object/call", _call(GAMEPLAY_STATICS, "GetPlayerController",
                                                         {"WorldContextObject": self.level, "PlayerIndex": 0}))
            if not out.get("ReturnValue"):
                raise StageRCError("no player controller in stage map")
            self._pc = out["ReturnValue"]
        return self._pc

    def console_call(self, command: str) -> dict[str, Any]:
        """Console command in the stage world, e.g. the exporter's ``vf.Stage.*`` stamps."""
        if not re.fullmatch(r"vf\.Stage\.[A-Za-z]+ -?\d+", command):
            raise StageRCError("only vf.Stage.* integer stamps are sent as console commands")
        return _call(KISMET_SYSTEM, "ExecuteConsoleCommand", {"WorldContextObject": self.level, "Command": command})

    def debug_camera_calls(self, views: dict[str, str], camera_id: str) -> list[dict]:
        """Only the debug camera map of the verified Cook receipt can enable visualization."""
        if not views:
            return []
        mode = views.get(camera_id)
        command = {"scene": "r.Lumen.Visualize 3", "surface": "r.Lumen.Visualize 5"}.get(mode)
        if command is None:
            command = "r.Lumen.Visualize 0"
        return [_call(KISMET_SYSTEM, "ExecuteConsoleCommand",
                      {"WorldContextObject": self.level, "Command": command})]

    def build(self, cmd: dict[str, Any], lights: list[dict[str, Any]]) -> list[dict[str, Any]]:
        calls: list[dict[str, Any]] = []
        for light in lights:
            calls += self.light_delta_calls(self.actor(str(light["LightId"])), light)[0]
        cam = cmd.get("Camera")
        if isinstance(cam, dict):
            tag = cam.get("CameraId") or "cam_dolly_main"
            calls += self.camera_delta_calls(self.actor(str(tag)), cam)
        return calls

    def light_delta_calls(self, actor: str, light: dict[str, Any]) -> tuple[list[dict[str, Any]], int]:
        """Only the light calls whose values changed, ordered so the visible change is one call.

        Remote Control serves one request per engine tick, so a full light update spreads over
        up to six frames. A light being switched on gets its properties while still hidden and
        becomes visible with the last call; a light being switched off is hidden first. Returns
        (calls, effect_index): the index of the call whose tick shows the change (-1: no change).
        """
        full = light_calls(actor, light)
        visibility = full[-1]
        props = full[:-1]
        with self._lock:
            prev = self._light_state.get(actor)
            changed = [c for c in props if prev is None or prev.get(c["functionName"]) != c["parameters"]]
            vis_changed = prev is None or prev.get(visibility["functionName"]) != visibility["parameters"]
            self._light_state[actor] = {c["functionName"]: c["parameters"] for c in full}
        visible = bool(light["bVisible"])
        if not vis_changed:
            return changed, len(changed) - 1  # visible stays as is: the last property call lands last
        if visible:
            return changed + [visibility], len(changed)  # props while hidden, then show it
        return [visibility] + changed, 0  # hide it first; the rest is invisible

    def light_phases(self, actor: str, light: dict[str, Any]) -> tuple[list[list[dict[str, Any]]], int]:
        """Batched form of light_delta_calls: one Remote Control request per phase.

        Changing a directional light's temperature in the same engine tick as its intensity turns
        the visible step into a ramp over several frames (5090 dev, T3.5: 35 % of the step at
        p50 267 ms instead of 157 ms), so a phase carries at most one color or brightness setter,
        intensity first. A light being switched on is shown in its own last phase; one being
        switched off is hidden in the first. Returns (phases, effect_phase); -1 when nothing changed.
        """
        calls, eff = self.light_delta_calls(actor, light)
        if eff < 0:
            return [], -1
        vis = [c for c in calls if c["functionName"] == "SetVisibility"]
        color = [c for c in calls if c["functionName"] in COLOR_SETTERS]
        other = [c for c in calls if c not in vis and c not in color]
        phases = [p for p in [other + color[:1]] + [[c] for c in color[1:]] if p]
        if not vis:
            return phases, 0
        if light["bVisible"]:
            return phases + [vis], len(phases)
        return [vis + (phases[0] if phases else [])] + phases[1:], 0

    def forget_lights(self) -> None:
        with self._lock:
            self._light_state.clear()

    def camera_delta_calls(self, actor: str, cam: dict[str, Any]) -> list[dict[str, Any]]:
        """Only the camera calls whose values changed; the view-changing call goes last."""
        full = camera_calls(actor, cam, self.player_controller())
        pose, fov, aspect, view = full
        prev = self._camera_state.get(actor, {})
        out = []
        fov_v, aspect_v = fov["parameters"]["InFieldOfView"], aspect["parameters"]["InAspectRatio"]
        if prev.get("fov") != fov_v:
            out.append(fov)
        if prev.get("aspect") != aspect_v:
            out.append(aspect)
        self._camera_state[actor] = {"fov": fov_v, "aspect": aspect_v}
        if self._view_target == actor:
            out.append(pose)  # same camera: the move itself changes the view
        else:
            out += [pose, view]  # switching cameras: place the new one, then cut to it
            self._view_target = actor
        return out

    def run(self, calls: list[dict[str, Any]]) -> None:
        if self.batch and len(calls) > 1:
            self._run_batch(calls)
            return
        for index, call in enumerate(calls):
            try:
                self._put("/remote/object/call", call)
            except StageRCError as exc:
                self.forget_lights()  # the next light command resends every property
                raise StageRCError(f"remote control call {index + 1} of {len(calls)} "
                                   f"({call['functionName']}) failed: {exc}") from exc

    def _run_batch(self, calls: list[dict[str, Any]]) -> None:
        """All calls in one Remote Control request, applied within one engine tick."""
        body = _call(STAGE_BATCH_LIBRARY, "ApplyCalls", {"CallsJson": json.dumps(calls, separators=(",", ":"))})
        try:
            error = str(self._put("/remote/object/call", body).get("ReturnValue") or "")
        except StageRCError as exc:
            self.forget_lights()
            raise StageRCError(f"remote control batch of {len(calls)} calls failed: {exc}") from exc
        if not error:
            return
        self.forget_lights()  # calls before the failed one were applied; resend every property next time
        index, _, rest = error.partition(":")
        function, _, reason = rest.partition(": ")
        if index.lstrip("-").isdigit() and 0 <= int(index) < len(calls):
            raise StageRCError(f"remote control call {int(index) + 1} of {len(calls)} ({function}) failed: {reason}")
        raise StageRCError(f"remote control batch of {len(calls)} calls failed: {error}")
