"""Pure-Python conversions shared by the Cycles renderer (no bpy import, unit-testable).

Take Log and Stage Rig are engine-neutral: glTF 2.0 Y-up right-handed metres, quaternions
(x, y, z, w), photometric units. Blender is Z-up right-handed metres; cameras and lights in both
look down their local -Z with +Y up, so a glTF orientation maps to Blender by a left rotation of
+90 degrees about X (C), and a position (x, y, z) maps to (x, -z, y).
"""
from __future__ import annotations

import math
from typing import Iterable, Sequence

LUMENS_PER_WATT = 683.0
_S = math.sqrt(0.5)
# +90 deg about X as (w, x, y, z): maps glTF Y-up into Blender Z-up.
C_WXYZ = (_S, _S, 0.0, 0.0)


def gltf_to_blender_position(p: Sequence[float]) -> tuple[float, float, float]:
    x, y, z = (float(v) for v in p)
    return (x, -z, y)


def quat_mul_wxyz(a: Sequence[float], b: Sequence[float]) -> tuple[float, float, float, float]:
    aw, ax, ay, az = a
    bw, bx, by, bz = b
    return (
        aw * bw - ax * bx - ay * by - az * bz,
        aw * bx + ax * bw + ay * bz - az * by,
        aw * by - ax * bz + ay * bw + az * bx,
        aw * bz + ax * by - ay * bx + az * bw,
    )


def normalize_wxyz(q: Sequence[float]) -> tuple[float, float, float, float]:
    n = math.sqrt(sum(float(v) * float(v) for v in q))
    if not math.isfinite(n) or n < 1e-12:
        raise ValueError("degenerate quaternion")
    return tuple(float(v) / n for v in q)  # type: ignore[return-value]


def gltf_xyzw_to_blender_wxyz(q_xyzw: Sequence[float]) -> tuple[float, float, float, float]:
    """Orientation of a camera or light: q_blender = C * q_gltf (both look down local -Z)."""
    x, y, z, w = (float(v) for v in q_xyzw)
    return normalize_wxyz(quat_mul_wxyz(C_WXYZ, normalize_wxyz((w, x, y, z))))


def rotate_vec_wxyz(q: Sequence[float], v: Sequence[float]) -> tuple[float, float, float]:
    w, x, y, z = q
    p = quat_mul_wxyz(quat_mul_wxyz((w, x, y, z), (0.0, *v)), (w, -x, -y, -z))
    return (p[1], p[2], p[3])


def horizontal_fov_rad(sensor_width_mm: float, focal_length_mm: float) -> float:
    return 2.0 * math.atan(float(sensor_width_mm) / (2.0 * float(focal_length_mm)))


def ev100_to_blender_exposure(ev100: float) -> float:
    """Saturation-based exposure: luminance 1.2 * 2^EV100 cd/m^2 maps to scene-linear 1.0.

    Blender lights are in watts at 683 lm/W, so one cd/m^2 is 1/683 in scene-linear units;
    the multiplier is 683 / (1.2 * 2^EV100), returned in stops for view_settings.exposure.
    """
    return math.log2(LUMENS_PER_WATT / (1.2 * (2.0 ** float(ev100))))


def light_power(kind: str, unit: str, value: float) -> float:
    """Blender light energy: W for point/spot/area, W/m^2 (strength) for sun."""
    v = float(value)
    if not math.isfinite(v) or v < 0:
        raise ValueError("photometry must be finite and >= 0")
    if kind == "directional":
        if unit != "lux":
            raise ValueError("directional lights take lux")
        return v / LUMENS_PER_WATT
    if unit == "cd":
        return v * 4.0 * math.pi / LUMENS_PER_WATT
    if unit == "lm":
        return v / LUMENS_PER_WATT
    raise ValueError(f"unsupported unit {unit!r} for {kind}")


def rig_light_photometry(light: dict) -> tuple[str, float]:
    for key, unit in (("illuminance_lux", "lux"), ("luminous_intensity_cd", "cd"), ("luminous_flux_lm", "lm")):
        if light.get(key) is not None:
            return unit, float(light[key])
    raise ValueError(f"light {light.get('light_id')} has no photometry")


def kelvin_to_linear_rgb(kelvin: float) -> tuple[float, float, float]:
    """Planckian locus (Kim et al. cubic spline) -> XYZ -> linear Rec.709, max channel = 1."""
    t = min(25000.0, max(1667.0, float(kelvin)))
    if t <= 4000.0:
        x = -0.2661239e9 / t**3 - 0.2343589e6 / t**2 + 0.8776956e3 / t + 0.179910
    else:
        x = -3.0258469e9 / t**3 + 2.1070379e6 / t**2 + 0.2226347e3 / t + 0.240390
    if t <= 2222.0:
        y = -1.1063814 * x**3 - 1.34811020 * x**2 + 2.18555832 * x - 0.20219683
    elif t <= 4000.0:
        y = -0.9549476 * x**3 - 1.37418593 * x**2 + 2.09137015 * x - 0.16748867
    else:
        y = 3.0817580 * x**3 - 5.87338670 * x**2 + 3.75112997 * x - 0.37001483
    X, Y, Z = x / y, 1.0, (1.0 - x - y) / y
    r = 3.2404542 * X - 1.5371385 * Y - 0.4985314 * Z
    g = -0.9692660 * X + 1.8760108 * Y + 0.0415560 * Z
    b = 0.0556434 * X - 0.2040259 * Y + 1.0572252 * Z
    r, g, b = (max(0.0, c) for c in (r, g, b))
    m = max(r, g, b) or 1.0
    return (r / m, g / m, b / m)


def light_color(kelvin: float, tint: Iterable[float] | None) -> tuple[float, float, float]:
    k = kelvin_to_linear_rgb(kelvin)
    t = tuple(float(v) for v in (tint or (1.0, 1.0, 1.0)))
    return (k[0] * t[0], k[1] * t[1], k[2] * t[2])


def light_states_per_frame(rig_lights: list[dict], light_track: list[dict], frame_ids: Sequence[int]) -> list[dict[str, dict]]:
    """Resolve each light's state for every Take frame.

    ``frame_ids`` are the source engine frame ids of the Take's camera_track (24 fps resampled),
    the same id space as light_track events, which apply from their frame on.
    """
    state: dict[str, dict] = {}
    for l in rig_lights:
        unit, value = rig_light_photometry(l)
        state[l["light_id"]] = {
            "kind": l["kind"], "position_m": list(l["position_m"]), "rotation_xyzw": list(l["rotation_xyzw"]),
            "unit": unit, "value": value, "kelvin": float(l.get("kelvin", 6500.0)),
            "rgb": list(l.get("tint_rgb") or [1.0, 1.0, 1.0]), "enabled": l.get("enabled", True) is not False,
            "cast_shadows": l.get("cast_shadows", True) is not False,
        }
    events = sorted(light_track or [], key=lambda e: (int(e.get("frame_id", 0)), int(e.get("command_seq", 0))))
    out: list[dict[str, dict]] = []
    ei = 0
    for abs_fid in frame_ids:
        abs_fid = int(abs_fid)
        while ei < len(events) and int(events[ei].get("frame_id", 0)) <= abs_fid:
            ev = events[ei]
            cur = state.get(ev.get("light_id"))
            if cur is not None:
                ph = ev.get("photometry") or {}
                if ph.get("unit") in ("lux", "cd", "lm") and ph.get("value") is not None:
                    cur["unit"], cur["value"] = ph["unit"], float(ph["value"])
                for k in ("position_m", "rotation_xyzw", "rgb"):
                    if ev.get(k):
                        cur[k] = list(ev[k])
                if ev.get("kelvin"):
                    cur["kelvin"] = float(ev["kelvin"])
                if "enabled" in ev:
                    cur["enabled"] = bool(ev["enabled"])
            ei += 1
        out.append({k: dict(v) for k, v in state.items()})
    return out
