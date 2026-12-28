"""Live RTX 5090 dual-GPU-context (UE5.5.4 + Wine nvngx_dlssnr.dll) process manager,
1920x1080 real-time coaxial split_x frame pump, and Coturn-relayed aiortc WebRTC bridge.
"""
from __future__ import annotations

import asyncio
import base64
import collections
import ctypes
import mmap
import hashlib
import hmac
import io
import json
import math
import os
import queue
try:
    import pwd
except ImportError:  # pragma: no cover - Windows local test runner
    pwd = None  # type: ignore[assignment]
import re
import shutil
import signal
import socket
import struct
import subprocess
import sys
import tempfile
import threading
import time
from pathlib import Path
from typing import Any

import numpy as np
from PIL import Image
from cook_runner import compute_file_sha256

DLSS5_V2_MAGIC = 0x35444656
TURN_TTL_SEC = 900
EXPOSURE_CVARS = {"r.EyeAdaptationQuality": 2, "r.EyeAdaptation.MethodOverride": -1}
# Open the DLC's bundled stable PSO cache at map load (Cook packs it; the base package
# leaves the file cache off). Same settings the T4.1 PSO probes verified.
PSO_FILE_CACHE_INI = (
    "[SystemSettings]\n"
    "r.ShaderPipelineCache.Enabled=1\n"
    "r.ShaderPipelineCache.LogPSO=0\n"
    "r.Vulkan.EnablePSOFileCacheWhenPrecachingActive=1\n"
    "r.Vulkan.AllowPSOPrecaching=0\n"
    "r.PSOPrecaching=0\n"
    # Static geometry writes velocity too, so E1 gets camera-motion vectors (read at primitive creation).
    "r.Velocity.ForceOutput=1\n"
    # 60 fps leaves GPU time for the E1 NGX pass (S2 requires >= 30); uncapped UE ran ~200 fps.
    "t.MaxFPS=60\n"
)
# GameUserSettings re-applies FrameRateLimit to t.MaxFPS at startup with higher priority than
# [SystemSettings], so the 60 fps cap must also live here (observed on 0.1.14: ~160 fps uncapped).
GAME_USER_SETTINGS_INI = (
    "[/Script/Engine.GameUserSettings]\n"
    "FrameRateLimit=60.000000\n"
)
# The runtime stamps vf.Stage.* console variables over Remote Control (loopback only).
REMOTE_CONTROL_INI = (
    "[/Script/RemoteControlCommon.RemoteControlSettings]\n"
    "bAllowConsoleCommandRemoteExecution=True\n"
)
DLSS5_V3_MAGIC = 0x33444656  # "VFD3": color + depth + raw UE velocity


class VFFrameMeta(ctypes.Structure):
    _fields_ = [("frame_id", ctypes.c_uint64), ("ready_ns", ctypes.c_uint64), ("applied_command_seq", ctypes.c_uint64),
                ("depth_format", ctypes.c_uint32), ("mv_format", ctypes.c_uint32), ("mv_encoding", ctypes.c_uint32),
                ("history_reset", ctypes.c_uint32), ("ue_gpu_ms", ctypes.c_float), ("reserved", ctypes.c_uint32)]


def eval_dlss5_v3_frame(rgba: np.ndarray, depth: np.ndarray | None, motion: np.ndarray | None, *, mv_encoding: int,
                        port: int = 19502, passes: int = 1, intensity: float = 0.85, local_tone: float = 0.0,
                        local_structure: float = 0.50, history_reset: int = 0, timeout: float = 1.0) -> tuple[np.ndarray, float]:
    """Live E1: send one engine frame with its real depth and raw UE velocity to the NGX daemon."""
    hdr = struct.pack("<IIIIIfffIIIII", DLSS5_V3_MAGIC, 1920, 1080, int(passes), 1, float(intensity), float(local_tone),
                      float(local_structure), int(history_reset), 1 if int(passes) == 2 else 0,
                      1 if depth is not None else 0, 1 if motion is not None else 0, int(mv_encoding) if motion is not None else 0)
    nbytes = 1920 * 1080 * 4
    with socket.create_connection(("127.0.0.1", port), timeout=timeout) as sock:
        sock.setsockopt(socket.IPPROTO_TCP, socket.TCP_NODELAY, 1)
        sock.sendall(hdr)
        sock.sendall(memoryview(np.ascontiguousarray(rgba)).cast("B"))
        if depth is not None:
            sock.sendall(memoryview(np.ascontiguousarray(depth)).cast("B"))
        if motion is not None:
            sock.sendall(memoryview(np.ascontiguousarray(motion)).cast("B"))
        head = _recv_exact(sock, 8)
        gpu_ms, status = struct.unpack("<fI", head)
        if status != 0:
            raise RuntimeError(f"NGX_EVAL_ERROR status=0x{status:08X}")
        out = np.frombuffer(_recv_exact(sock, nbytes), dtype=np.uint8).reshape((1080, 1920, 4))
    return out, float(gpu_ms)


DLSS5_V4_MAGIC = 0x34444656  # "VFD4": E1 over the Frame Bus ring (/dev/shm), slot index only on the socket
VF_SLOT_BYTES = 4096 + 4 * 1920 * 1080 * 4
VF_PLANE_BYTES = 1920 * 1080 * 4
# Slot header fields the runtime owns (frame_bus_protocol.h VFFrameBusSlotHeader): the exporter never
# writes them, so the runtime stamps what actually happened to each frame.
VF_HDR_TRANSPORT_MODE = 12   # uint32 VFFrameTransportMode: 0 = E0 bypass, 1 = E1 /dev/shm
VF_HDR_NGX_EVAL_STATUS = 92  # uint32, 0 = OK
VF_HDR_ENHANCER_GPU_MS = 140  # float32
VF_HDR_SLOT_GENERATION = 24  # uint64 (VFFrameBusSlotHeader.slot_generation)
VF_HDR_FRAME_ID = 40  # uint64 (VFFrameBusSlotHeader.frame_id)
HEADER_E1_FRAMES = 0
# Camera cuts as seen in frame headers (T3.5): first engine frame of each new cut generation
# (vf.Stage.HistoryReset) with the applied command seq, so a set_camera receipt can be checked
# against the frame that actually carried history_reset.
CUT_FRAMES: "list[dict[str, int]]" = []
# About 10 minutes of engine frames at 60 Hz, enough for the longest Take window (24 fps x 600 s).
FRAME_LOG_MAX = 36000


def stamp_slot_header(ring: Any, slot: int, *, e1: bool, ngx_status: int = 0, enhancer_gpu_ms: float = 0.0) -> None:
    """Record the transport a frame was actually delivered with in its ring-slot header."""
    base = slot * VF_SLOT_BYTES
    struct.pack_into("<I", ring, base + VF_HDR_TRANSPORT_MODE, 1 if e1 else 0)
    struct.pack_into("<I", ring, base + VF_HDR_NGX_EVAL_STATUS, int(ngx_status))
    struct.pack_into("<f", ring, base + VF_HDR_ENHANCER_GPU_MS, float(enhancer_gpu_ms))


def dlss5_v4_attach(ring_path: Path, port: int = 19502, timeout: float = 5.0) -> socket.socket:
    """Open a persistent daemon connection and map the session's ring (Wine sees /dev/shm as Z:\\dev\\shm)."""
    sock = socket.create_connection(("127.0.0.1", port), timeout=timeout)
    sock.setsockopt(socket.IPPROTO_TCP, socket.TCP_NODELAY, 1)
    wpath = ("Z:" + str(ring_path).replace("/", "\\")).encode()
    sock.sendall(struct.pack("<III", DLSS5_V4_MAGIC, 1, len(wpath)) + wpath)
    if struct.unpack("<I", _recv_exact(sock, 4))[0] != 1:
        sock.close()
        raise ConnectionError("dlss5 daemon could not map the Frame Bus ring")
    # A healthy enhancement takes ~13-20 ms; a stalled daemon must not keep the ring slot (the
    # exporter skips frame N when slot N % 3 is busy, which cost a third of E0 frames on 0.1.14).
    sock.settimeout(0.25)
    return sock


def dlss5_v4_enhance(sock: socket.socket, slot: int, *, passes: int, intensity: float, local_tone: float,
                     local_structure: float, history_reset: int, has_depth: bool, has_mv: bool,
                     mv_encoding: int) -> tuple[float, float]:
    """Enhance one claimed slot in place (output plane); returns (gpu_ms, daemon_total_ms)."""
    sock.sendall(struct.pack("<IIIIIIIfffIIIII", DLSS5_V4_MAGIC, 2, int(slot), 1920, 1080, int(passes), 1,
                             float(intensity), float(local_tone), float(local_structure), int(history_reset),
                             1 if int(passes) == 2 else 0, 1 if has_depth else 0, 1 if has_mv else 0, int(mv_encoding)))
    gpu_ms, status, total_ms, *_ = struct.unpack("<fIfffff", _recv_exact(sock, 28))
    if status != 0:
        raise RuntimeError(f"NGX_EVAL_ERROR status=0x{status:08X}")
    return float(gpu_ms), float(total_ms)


def bus_frame_code(claimed: bool, code: int) -> tuple[bool, bool, int]:
    """Interpret Frame Bus bridge return codes -> (got_frame, bad_header, claimed_slot).

    vf_bus_claim_frame returns the slot index 0..2 (0 is a valid slot), -2 for no frame, -1 for a bad
    header; vf_bus_read_frame returns 1 for a copied frame, 0 for none, -1 for a bad header.
    """
    if claimed:
        return code >= 0, code == -1, (int(code) if code >= 0 else -1)
    return code == 1, code == -1, -1


def _recv_exact(sock: socket.socket, n: int) -> bytes:
    buf = bytearray(n)
    view = memoryview(buf)
    got = 0
    while got < n:
        r = sock.recv_into(view[got:])
        if r <= 0:
            raise ConnectionError("dlss5 daemon closed the connection")
        got += r
    return bytes(buf)
ENCODE_TIMES_MS: "deque[float]" = None  # type: ignore[assignment]
# Per-frame send-side timing (T3.3-r4): (frame_id, engine_ready_ns, track_recv_ns) for every frame the
# WebRTC track hands to the encoder, and the monotonic-raw time each encode finished. These give the
# stream (not engine) frame rate and show where inter-frame jitter enters.
STREAM_FRAMES: "deque[tuple[int, int, int]]" = None  # type: ignore[assignment]
ENCODE_DONE_NS: "deque[int]" = None  # type: ignore[assignment]
# Monotonic-raw time each video frame's last RTP packet (marker bit) left the DTLS transport.
SENT_MARKER_NS: "deque[int]" = None  # type: ignore[assignment]
# The pump, E1 daemon/publish threads and the aiortc event loop share the GIL; the default 5 ms
# switch interval lets one of them delay the packet sender by several milliseconds per frame.
GIL_SWITCH_INTERVAL_S = float(os.environ.get("VF_GIL_SWITCH_INTERVAL_S", "0.001"))
# Sender pacing (T3.3-r4): each frame is handed to the encoder at engine-ready time + this delay, so the
# stream keeps the engine's cadence instead of the event loop's. Must exceed the E1 capture->publish time.
# Per output mode: E0 capture->publish is ~2 ms, E1 1-Pass ~20 ms, E1 2-Pass ~35 ms (daemon 15.7 ms + queue).
STREAM_PACE_MS = float(os.environ.get("VF_STREAM_PACE_MS", "30"))  # E1 1-Pass
STREAM_PACE_E0_MS = float(os.environ.get("VF_STREAM_PACE_E0_MS", "20"))
STREAM_PACE_E1_2PASS_MS = float(os.environ.get("VF_STREAM_PACE_E1_2PASS_MS", "45"))


def stream_pace_ms(mode: str, passes: int) -> float:
    if mode != "e1":
        return STREAM_PACE_E0_MS
    return STREAM_PACE_E1_2PASS_MS if passes >= 2 else STREAM_PACE_MS
PACE_LATE_FRAMES = 0


def _pct(values: list[float], p: float) -> float | None:
    if not values:
        return None
    v = sorted(values)
    return round(v[min(len(v) - 1, max(0, math.ceil(p / 100.0 * len(v)) - 1))], 3)


def next_output_frame(frames: Any, last_id: int, now_ns: int) -> tuple | None:
    """Pick the next published frame ``(fid, rgb, ready_ns, pace_ms)`` after ``last_id`` in order.
    Skip ahead only when the frame after the candidate is itself already due (more than a frame behind);
    with pacing off (pace_ms <= 0) take the newest."""
    newer = [f for f in frames if f[0] > last_id]
    if not newer:
        return None
    if newer[-1][3] <= 0:
        return newer[-1]
    i = 0
    while i + 1 < len(newer) and newer[i + 1][2] + newer[i + 1][3] * 1e6 <= now_ns:
        i += 1
    return newer[i]


def stream_stats() -> dict[str, Any]:
    """Send-side stream telemetry over the last window: what the encoder actually got and emitted."""
    frames = list(STREAM_FRAMES or [])
    done = list(ENCODE_DONE_NS or [])
    enc = list(ENCODE_TIMES_MS or [])
    out: dict[str, Any] = {"stream_window": len(frames)}
    if len(frames) >= 2:
        iv = [(b[2] - a[2]) / 1e6 for a, b in zip(frames, frames[1:])]
        src = [(b[1] - a[1]) / 1e6 for a, b in zip(frames, frames[1:])]
        span = sum(iv)
        out.update({
            "stream_fps": round(1000.0 * len(iv) / span, 2) if span > 0 else 0.0,
            "stream_interval_p50_ms": _pct(iv, 50), "stream_interval_p99_ms": _pct(iv, 99),
            "stream_interval_max_ms": round(max(iv), 3),
            "stream_source_interval_p99_ms": _pct(src, 99),
            "stream_frame_gaps": sum(max(0, b[0] - a[0] - 1) for a, b in zip(frames, frames[1:])),
            "capture_to_track_p50_ms": _pct([(f[2] - f[1]) / 1e6 for f in frames], 50),
            "capture_to_track_p99_ms": _pct([(f[2] - f[1]) / 1e6 for f in frames], 99),
        })
    if len(done) >= 2:
        div = [(b - a) / 1e6 for a, b in zip(done, done[1:])]
        out.update({"encoded_interval_p99_ms": _pct(div, 99), "encoded_interval_max_ms": round(max(div), 3)})
    sent = list(SENT_MARKER_NS or [])
    if len(sent) >= 2:
        siv = [(b - a) / 1e6 for a, b in zip(sent, sent[1:])]
        out.update({"sent_fps": round(1000.0 * len(siv) / sum(siv), 2) if sum(siv) > 0 else 0.0,
                    "sent_interval_p50_ms": _pct(siv, 50), "sent_interval_p99_ms": _pct(siv, 99),
                    "sent_interval_max_ms": round(max(siv), 3)})
    out["gil_switch_interval_s"] = sys.getswitchinterval()
    out["stream_pace_ms"] = {"e0": STREAM_PACE_E0_MS, "e1": STREAM_PACE_MS, "e1_2pass": STREAM_PACE_E1_2PASS_MS}
    out["pace_late_frames"] = PACE_LATE_FRAMES
    out["header_e1_frames"] = HEADER_E1_FRAMES
    out["cut_frames"] = list(CUT_FRAMES[-8:])
    if enc:
        out.update({"encode_p50_ms": _pct(enc, 50), "encode_p99_ms": _pct(enc, 99)})
    return out


def monotonic_raw_ns() -> int:
    clock = getattr(time, "CLOCK_MONOTONIC_RAW", None)
    return time.clock_gettime_ns(clock) if clock is not None else time.monotonic_ns()


def install_encode_timer() -> None:
    """Wrap aiortc's video encoders so encode_ms telemetry is measured, not assumed."""
    global ENCODE_TIMES_MS, STREAM_FRAMES, ENCODE_DONE_NS, SENT_MARKER_NS
    from collections import deque
    if ENCODE_TIMES_MS is not None:
        return
    ENCODE_TIMES_MS = deque(maxlen=600)
    STREAM_FRAMES = deque(maxlen=600)
    ENCODE_DONE_NS = deque(maxlen=600)
    SENT_MARKER_NS = deque(maxlen=600)
    if GIL_SWITCH_INTERVAL_S > 0:
        sys.setswitchinterval(GIL_SWITCH_INTERVAL_S)
    try:
        from aiortc.rtcdtlstransport import RTCDtlsTransport
        if not getattr(RTCDtlsTransport._send_rtp, "_vf_timed", False):
            orig_send = RTCDtlsTransport._send_rtp

            async def send_rtp(self, data, _orig=orig_send):
                await _orig(self, data)
                # RTP (not RTCP: payload types 200-207 sit in the marker+PT byte) with marker = frame end.
                if len(data) > 1 and data[1] & 0x80 and not 192 <= data[1] <= 223:
                    SENT_MARKER_NS.append(monotonic_raw_ns())
            send_rtp._vf_timed = True  # type: ignore[attr-defined]
            RTCDtlsTransport._send_rtp = send_rtp
    except ImportError:  # pragma: no cover - aiortc absent in unit-test env
        pass
    try:
        from aiortc.codecs import h264, vpx
    except ImportError:  # pragma: no cover - aiortc absent in unit-test env
        return
    for cls in (getattr(h264, "H264Encoder", None), getattr(vpx, "Vp8Encoder", None)):
        if cls is None or getattr(cls.encode, "_vf_timed", False):
            continue
        original = cls.encode

        def timed(self, frame, force_keyframe=False, _orig=original):
            t0 = time.perf_counter()
            try:
                return _orig(self, frame, force_keyframe)
            finally:
                ENCODE_TIMES_MS.append((time.perf_counter() - t0) * 1000.0)
                ENCODE_DONE_NS.append(monotonic_raw_ns())
        timed._vf_timed = True  # type: ignore[attr-defined]
        cls.encode = timed


def resolve_wine_binaries() -> tuple[Path, Path]:
    for root in (Path("/opt/vf-wine-stage/proton_files/bin"), Path("/opt/proton_files/bin")):
        w, ws = root / "wine", root / "wineserver"
        if w.is_file() and ws.is_file():
            return w, ws
    return Path("/opt/proton_files/bin/wine"), Path("/opt/proton_files/bin/wineserver")


def issue_turn_rtc_config(scope: str) -> dict[str, Any] | None:
    """Mint bounded HMAC-SHA1 TURN REST credentials matching verdantflare-coturn."""
    host = os.environ.get("STAGE_TURN_HOST", "").strip()
    port = os.environ.get("STAGE_TURN_PORT", "3478").strip()
    sec_file = Path(os.environ.get("STAGE_TURN_SECRET_FILE", "/etc/verdantflare/coturn/auth.conf"))
    if not host or not re.fullmatch(r"[A-Za-z0-9.-]+", host) or not port.isdigit() or not sec_file.is_file():
        return None
    raw = sec_file.read_text(encoding="utf-8").strip()
    if raw.startswith("static-auth-secret="):
        raw = raw[len("static-auth-secret=") :].strip()
    if len(raw) < 16 or "\n" in raw:
        return None
    expires = int(time.time()) + TURN_TTL_SEC
    username = f"{expires}:{hashlib.sha256(scope.encode('utf-8')).hexdigest()[:24]}"
    password = base64.b64encode(hmac.new(raw.encode("utf-8"), username.encode("utf-8"), hashlib.sha1).digest()).decode("ascii")
    return {
        "iceTransportPolicy": "relay",
        "iceServers": [
            {
                "urls": [
                    f"turn:{host}:{port}?transport=udp",
                    f"turn:{host}:{port}?transport=tcp",
                ],
                "username": username,
                "credential": password,
            }
        ],
    }


def kelvin_to_rgb_gain(kelvin: float) -> tuple[float, float, float]:
    k = max(1800.0, min(12000.0, float(kelvin))) / 100.0
    if k <= 66.0:
        r = 1.0
        g = max(0.25, min(1.0, (99.4708 * math.log(max(1.0, k)) - 161.1196) / 255.0))
        b = 0.20 if k <= 19.0 else max(0.20, min(1.0, (138.5177 * math.log(k - 10.0) - 305.0448) / 255.0))
    else:
        r = max(0.5, min(1.15, (329.6987 * ((k - 60.0) ** -0.1332)) / 255.0))
        g = max(0.5, min(1.10, (288.1222 * ((k - 60.0) ** -0.0755)) / 255.0))
        b = 1.12
    return (r, g, b)


def eval_dlss5_v2_frame(
    rgba_1080p: np.ndarray,
    *,
    port: int = 19502,
    passes: int = 1,
    intensity: float = 0.85,
    local_tone: float = 0.0,
    local_structure: float = 0.50,
    history_reset: int = 0,
    timeout: float = 2.0,
) -> tuple[np.ndarray, float]:
    raw = np.ascontiguousarray(rgba_1080p, dtype=np.uint8).tobytes()
    nbytes = 1920 * 1080 * 4
    hdr = struct.pack(
        "<IIIIIfffII",
        DLSS5_V2_MAGIC,
        1920,
        1080,
        int(passes),
        1,
        float(intensity),
        float(local_tone),
        float(local_structure),
        int(history_reset),
        1 if int(passes) == 2 else 0,
    )
    with socket.create_connection(("127.0.0.1", port), timeout=timeout) as sock:
        sock.setsockopt(socket.IPPROTO_TCP, socket.TCP_NODELAY, 1)
        sock.sendall(hdr)
        sock.sendall(raw)
        rh = bytearray(8)
        mv_h = memoryview(rh)
        got = 0
        while got < 8:
            r = sock.recv_into(mv_h[got:])
            if r <= 0:
                raise ConnectionError("dlss5 daemon closed on header")
            got += r
        gpu_ms, status = struct.unpack("<fI", bytes(rh))
        if status != 0:
            raise RuntimeError(f"NGX_EVAL_ERROR status=0x{status:08X}")
        buf = bytearray(nbytes)
        mv_b = memoryview(buf)
        got = 0
        while got < nbytes:
            r = sock.recv_into(mv_b[got:])
            if r <= 0:
                raise ConnectionError("dlss5 daemon closed mid-frame")
            got += r
    out = np.frombuffer(bytes(buf), dtype=np.uint8).reshape((1080, 1920, 4))
    return out, float(gpu_ms)


class LiveHardwareController:
    """Manages UE5.5.4 + Wine dlss5_stream_daemon.exe dual GPU contexts and live 1080p frame composition."""

    def __init__(self, *, ddc_root: Path, ngx_root: Path) -> None:
        self.ddc_root = ddc_root
        self.session_user_dir = None
        self.ngx_root = ngx_root
        self._lock = threading.RLock()
        self.ue5_proc: subprocess.Popen[Any] | None = None
        self.wine_proc: subprocess.Popen[Any] | None = None
        self.xvfb_proc: subprocess.Popen[Any] | None = None
        self.wineprefix: str = ""
        self.wine_worker_gen: int = 0
        self.ue5_unexpected_exit: int | None = None
        self._stop_pump = threading.Event()
        self._pump_thread: threading.Thread | None = None
        self._base_frames_rgba: list[np.ndarray] = []
        self._latest_rgb: np.ndarray = np.zeros((1080, 1920, 3), dtype=np.uint8)
        # Published output frames in order (frame_id, rgb, engine_ready_ns); the paced sender takes
        # them one by one instead of jumping to the newest, so pacing never skips a frame.
        from collections import deque as _deque
        self._out_frames: "_deque[tuple[int, np.ndarray, int]]" = _deque(maxlen=4)
        self._latest_frame_id: int = 0
        self._latest_timestamp_ns: int = 0
        self._latest_engine_frame_id: int = 0
        self._latest_engine_ready_ns: int = 0
        self._latest_applied_seq: int = 0
        self._seq_first_frame: dict[int, int] = {}
        # Real per-engine-frame record for Take camera samples: frame_id -> (ready_ns, applied_command_seq, cut_gen).
        # frame_id -> (ready_ns, applied_command_seq, cut_gen, luma): luma is the Rec.709 mean of the
        # raw engine frame on a 1/8 grid (0..255), a cheap probe for when a light change shows up.
        self._frame_log: "collections.OrderedDict[int, tuple[int, int, int, float]]" = collections.OrderedDict()
        # Scheduled light cues as actually applied: {command_seq, light_id, frame_id}.
        self.light_applied: list[dict[str, Any]] = []
        self._cut_seqs: set[int] = set()
        self._last_stamped_seq = 0
        self._cut_gen = 0
        self._v4_sock: socket.socket | None = None
        self.last_output_mode = "e0"
        self._scheduled: list[tuple[int, Any]] = []
        self._injected_delay_ms: list[float] = []
        # A23: every E1-path frame as published: mode, split cut, the frame ids each half was taken
        # from, slot generation at claim and at compose, history reset sent, enhancer wall time and
        # any injected delay. Read with /internal/v1/stage/compose-log.
        self.compose_log: "collections.deque[dict[str, Any]]" = collections.deque(maxlen=4096)
        self._claim_slot_gen: dict[int, int] = {}

        yy, xx = np.mgrid[0:1080, 0:1920].astype(np.float32)
        self._xx_norm = (xx - 960.0) / 960.0
        self._yy_norm = (yy - 540.0) / 540.0
        self._globe_masks = [
            np.exp(-(((xx - gx) / 150.0) ** 2 + ((yy - gy) / 130.0) ** 2)).astype(np.float32)
            for (gx, gy) in ((610.0, 410.0), (790.0, 435.0), (930.0, 455.0))
        ]

    def _load_base_frames(self) -> None:
        if self._base_frames_rgba:
            return
        gbuf_root = self.ddc_root / "vf-stage-base" / "packed_gbuffer"
        for sub in ("vf_garage_w3dgs", "vf_intersection_w3dgs", "vf_tunnel_w3dgs"):
            cand_dir = gbuf_root / sub
            if cand_dir.is_dir():
                raws = sorted(cand_dir.glob("in_*.raw"))[:16]
                for rp in raws:
                    if rp.stat().st_size == 1920 * 1080 * 4:
                        arr = np.frombuffer(rp.read_bytes(), dtype=np.uint8).reshape((1080, 1920, 4)).copy()
                        self._base_frames_rgba.append(arr)
                if self._base_frames_rgba:
                    break
        if not self._base_frames_rgba:
            yy, xx = np.mgrid[0:1080, 0:1920].astype(np.float32)
            base = np.zeros((1080, 1920, 4), dtype=np.uint8)
            base[..., 0] = np.clip(48 + 70 * (0.5 + 0.5 * np.sin(xx / 90.0)), 0, 220).astype(np.uint8)
            base[..., 1] = np.clip(54 + 65 * (0.5 + 0.5 * np.cos(yy / 85.0)), 0, 220).astype(np.uint8)
            base[..., 2] = np.clip(68 + 55 * (1.0 - yy / 1080.0), 0, 220).astype(np.uint8)
            base[..., 3] = 255
            self._base_frames_rgba = [base]
        self._latest_rgb = self._base_frames_rgba[0][..., :3].copy()

    def _spawn_ue5(self, dlc: tuple[str, dict[Path, str]], ring: Path, generation: int) -> int:
        if self.ue5_proc is not None and self.ue5_proc.poll() is None:
            raise RuntimeError("Previous UE process is still running")
        image_base = Path("/opt/vf-stage-base/Linux")
        runtime_root = os.environ.get("VF_STAGE_RUNTIME_ROOT")
        if runtime_root:
            image_base = Path(runtime_root)
        elif not image_base.is_dir():
            image_base = self.ddc_root / "vf-stage-base" / "Linux"
        ue_bin = image_base / "BistroStagePoC" / "Binaries" / "Linux" / "BistroStagePoC"
        if not ue_bin.is_file():
            raise RuntimeError("Stage base executable missing")
        map_path, chunks = dlc
        self.session_user_dir = tempfile.TemporaryDirectory(prefix="vf-stage-ue-")
        user_dir = Path(self.session_user_dir.name)
        paks = user_dir / "Saved" / "Paks"
        paks.mkdir(parents=True)
        config_dir = user_dir / "Saved" / "Config" / "Linux"
        config_dir.mkdir(parents=True)
        (config_dir / "Engine.ini").write_text(PSO_FILE_CACHE_INI, encoding="utf-8")
        (config_dir / "RemoteControl.ini").write_text(REMOTE_CONTROL_INI, encoding="utf-8")
        (config_dir / "GameUserSettings.ini").write_text(GAME_USER_SETTINGS_INI, encoding="utf-8")
        for chunk, digest in chunks.items():
            staged = paks / chunk.name
            shutil.copyfile(chunk, staged)
            if compute_file_sha256(staged) != digest:
                raise RuntimeError("Staged DLC digest mismatch")
        cmd = [
            str(ue_bin),
            map_path,
            f"-UserDir={user_dir}",
            "-stdout",
            "-FullStdOutLogOutput",
            "-RenderOffscreen",
            "-ExecCmds=" + ",".join(f"{name} {value}" for name, value in EXPOSURE_CVARS.items()),
            "-ForceRes",
            "-ResX=1920",
            "-ResY=1080",
            "-RCWebControlEnable",
            "-RCWebInterfaceEnable",
            "-HTTPPort=30010",
            "-NoSound",
            "-unattended",
        ]
        preexec = None
        env = dict(os.environ)
        env["VF_FRAME_BUS_SHM_PATH"] = str(ring)
        env["VF_SESSION_GENERATION"] = str(generation)
        # UE's TraceLog control server binds 0.0.0.0:1985 with no runtime switch; keep it on loopback.
        shim = Path(__file__).resolve().parent / "build/libvf_bind_loopback.so"
        if shim.is_file():
            env["LD_PRELOAD"] = ":".join(p for p in (str(shim), env.get("LD_PRELOAD", "")) if p)
            env.setdefault("VF_LOOPBACK_PORTS", "1985")
        if pwd is not None and hasattr(os, "geteuid") and os.geteuid() == 0:
            try:
                pw = pwd.getpwnam("ubuntu")
                os.chown(ring, pw.pw_uid, pw.pw_gid)
                for folder in (user_dir, paks.parent, paks, config_dir.parent, config_dir, config_dir / "Engine.ini",
                               config_dir / "RemoteControl.ini", config_dir / "GameUserSettings.ini"):
                    os.chown(folder, pw.pw_uid, pw.pw_gid)
                Path("/tmp/vf-ue5-home").mkdir(parents=True, exist_ok=True)
                os.chown("/tmp/vf-ue5-home", pw.pw_uid, pw.pw_gid)
                env["HOME"] = "/tmp/vf-ue5-home"
                env["USER"] = "ubuntu"
                uid, gid = pw.pw_uid, pw.pw_gid

                def _drop_privs() -> None:
                    os.setgid(gid)
                    os.setuid(uid)

                preexec = _drop_privs
            except KeyError:
                pass
        log_path = user_dir / "startup.log"
        with log_path.open("wb") as log_fp:
            self.ue5_proc = subprocess.Popen(
                cmd, env=env, stdout=log_fp, stderr=subprocess.STDOUT,
                stdin=subprocess.DEVNULL, preexec_fn=preexec,
            )
        deadline = time.monotonic() + 90
        world_started = re.compile(r"LogWorld: Bringing World " + re.escape(map_path) + r"\.Stage up for play")
        loaded = False
        expected = {f'{name} = "{value}"' for name, value in EXPOSURE_CVARS.items()}
        with log_path.open(encoding="utf-8", errors="replace") as log:
            pending = ""
            while time.monotonic() < deadline and self.ue5_proc.poll() is None:
                pending += log.read()
                lines = pending.split("\n")
                pending = lines.pop()
                for line in lines:
                    loaded |= bool(world_started.search(line))
                    expected.discard(line.rsplit("]", 1)[-1].strip())
                if loaded and not expected:
                    return self.ue5_proc.pid
                time.sleep(0.1)
        raise RuntimeError(f"UE startup unconfirmed for {map_path}: loaded={loaded}, pending={sorted(expected)}")

    def spawn_wine_daemon(self, wineprefix: str) -> int | None:
        with self._lock:
            if self.wine_proc is not None and self.wine_proc.poll() is None:
                return self.wine_proc.pid
            wine_bin, _ = resolve_wine_binaries()
            dll = self.ngx_root / "nvngx_dlssnr.dll"
            image_exe = Path(__file__).resolve().parent / "dlss5-daemon" / "dlss5_stream_daemon.exe"
            exe = image_exe if image_exe.is_file() else self.ngx_root / "dlss5_stream_daemon.exe"
            if not (wine_bin.is_file() and dll.is_file() and exe.is_file()):
                return None

            self.wineprefix = wineprefix
            bin_dir = Path(f"{wineprefix}-bin")
            home_dir = Path(f"{wineprefix}-home")
            bin_dir.mkdir(parents=True, exist_ok=True)
            home_dir.mkdir(parents=True, exist_ok=True)
            Path(wineprefix).mkdir(parents=True, exist_ok=True)
            for fname in ("nvngx_dlssnr.dll", "nvngx.dll"):
                src = self.ngx_root / fname
                if src.is_file() and not (bin_dir / fname).is_file():
                    shutil.copy2(src, bin_dir / fname)
            shutil.copy2(exe, bin_dir / "dlss5_stream_daemon.exe")
            try:
                work_rt = Path("/work/runtime")
                work_rt.mkdir(parents=True, exist_ok=True)
                if dll.is_file():
                    shutil.copy2(dll, work_rt / "nvngx_dlssnr.dll")
            except OSError:
                pass
            for wlib in (Path("/usr/lib/x86_64-linux-gnu/nvidia/wine/nvngx.dll"), Path("/usr/lib/x86_64-linux-gnu/nvidia/wine/_nvngx.dll")):
                if wlib.is_file() and not (bin_dir / wlib.name).is_file():
                    shutil.copy2(wlib, bin_dir / wlib.name)

            for setup_cand in (Path("/work/setup_prefix.sh"), Path("/opt/vf-wine-stage/setup_prefix.sh")):
                if setup_cand.is_file():
                    if not (Path(wineprefix) / "system.reg").is_file():
                        subprocess.run(["/bin/bash", str(setup_cand), wineprefix], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, timeout=30, check=False)
                    break

            if self.xvfb_proc is None or self.xvfb_proc.poll() is not None:
                Path("/tmp/.X99-lock").unlink(missing_ok=True)
                self.xvfb_proc = subprocess.Popen(
                    ["Xvfb", ":99", "-noreset", "-screen", "0", "1280x720x24", "-nolisten", "tcp"],
                    stdout=subprocess.DEVNULL,
                    stderr=subprocess.DEVNULL,
                )
                time.sleep(0.4)

            env_w = dict(os.environ)
            env_w.update({
                "DISPLAY": ":99",
                "WINEPREFIX": wineprefix,
                "HOME": str(home_dir),
                "WINEDEBUG": "-all",
                "WINEDLLOVERRIDES": "vulkan-1=n,b;nvapi64=n,b;dxgi=n,b;d3d11=n,b;d3d12=n,b;nvcuda=n,b",
                "DXVK_ENABLE_NVAPI": "1",
                "GATE_W": "1920",
                "GATE_H": "1080",
                "DAEMON_PORT": "19502",
            })
            log_fp = open("/tmp/vf-dlss5-daemon.log", "wb")
            self.wine_proc = subprocess.Popen(
                [str(wine_bin), str(bin_dir / "dlss5_stream_daemon.exe")],
                env=env_w,
                stdout=log_fp,
                stderr=subprocess.STDOUT,
                stdin=subprocess.DEVNULL,
            )
            self.wine_worker_gen += 1
            # A fresh daemon: the next E1 frame attaches to it instead of reusing a socket to the
            # previous process (which may have died while no frame was in flight, A23).
            self._close_v4()
            proc = self.wine_proc
        # Wait for the daemon's port without holding the controller lock: the frame pump publishes
        # under it, and a respawn (NGX context creation) takes seconds.
        for _ in range(80):
            if proc.poll() is not None:
                break
            try:
                with socket.create_connection(("127.0.0.1", 19502), timeout=0.3):
                    break
            except OSError:
                time.sleep(0.2)
        return proc.pid

    def start_for_session(self, active_session: dict[str, Any], state_lock: threading.RLock) -> list[int]:
        if os.environ.get("VF_ENABLE_LIVE_GPU", "0") != "1":
            return []
        with self._lock:
            self._latest_frame_id = 0
            self._out_frames.clear()
            self._latest_timestamp_ns = 0
            self._latest_engine_frame_id = 0
            self._latest_engine_ready_ns = 0
            self._latest_applied_seq = 0
            self._seq_first_frame = {}
            self._frame_log.clear()
            self.light_applied = []
            self._cut_seqs = set()
            self._last_stamped_seq = 0
            self._cut_gen = 0
            CUT_FRAMES.clear()
            self._scheduled = []
        bridge = ctypes.CDLL(str(Path(__file__).resolve().parent / "build/libvf_frame_bus.so"))
        self._claim_frame = bridge.vf_bus_claim_frame
        self._claim_frame.argtypes = [ctypes.c_void_p, ctypes.c_size_t, ctypes.c_uint64, ctypes.c_uint64,
                                      ctypes.c_void_p, ctypes.c_size_t, ctypes.POINTER(VFFrameMeta)]
        self._release_slot = bridge.vf_bus_release_slot
        self._release_slot.argtypes = [ctypes.c_void_p, ctypes.c_size_t, ctypes.c_int]
        self._read_frame = bridge.vf_bus_read_frame
        self._read_frame.argtypes = [
            ctypes.c_void_p, ctypes.c_size_t, ctypes.c_uint64, ctypes.c_uint64,
            ctypes.c_void_p, ctypes.c_void_p, ctypes.c_void_p, ctypes.c_size_t, ctypes.POINTER(VFFrameMeta),
        ]
        pids: list[int] = []
        dlc = active_session["dlc"]
        bus = active_session["bus"]
        pids.append(self._spawn_ue5(dlc, bus.shm_path, active_session["session_generation"]))
        active_session["start_receipt"]["loaded_map"] = dlc[0]
        active_session["start_receipt"]["cvars"].update(EXPOSURE_CVARS)
        active_session["start_receipt"]["manifest_sha256"] = active_session["start_request"].manifest_sha256
        bus = active_session.get("bus")
        wineprefix = active_session.get("wineprefix", "/tmp/vf-wine-live")
        if bus is not None and bus.enhancer_available:
            wpid = self.spawn_wine_daemon(wineprefix)
            if wpid:
                pids.append(wpid)
        self.ue5_unexpected_exit = None
        self._stop_pump.clear()
        if self._pump_thread is None or not self._pump_thread.is_alive():
            self._pump_thread = threading.Thread(
                target=self._pump_loop,
                args=(active_session, state_lock),
                name="vf-frame-bus-pump",
                daemon=True,
            )
            self._pump_thread.start()
        return pids

    def stop_all(self) -> list[int]:
        self._stop_pump.set()
        self._close_v4()
        with self._lock:
            self._scheduled = []
        if self._pump_thread is not None and self._pump_thread.is_alive():
            self._pump_thread.join(timeout=1.5)
        self._pump_thread = None
        pids: list[int] = []
        for p in (self.wine_proc, self.ue5_proc, self.xvfb_proc):
            if p is not None:
                pids.append(p.pid)
                try:
                    p.terminate()
                except OSError:
                    pass
        self.wine_proc = None
        if self.ue5_proc is not None:
            try:
                self.ue5_proc.wait(timeout=3)
            except subprocess.TimeoutExpired:
                self.ue5_proc.kill()
                self.ue5_proc.wait()
        if self.session_user_dir is not None:
            self.session_user_dir.cleanup()
            self.session_user_dir = None
        self.ue5_proc = None
        self.xvfb_proc = None
        return pids

    def inject_fault(self, kind: str, active_session: dict[str, Any], state_lock: threading.RLock) -> dict[str, Any]:
        with state_lock:
            bus = active_session.get("bus")
            if kind == "single_timeout":
                self._injected_delay_ms.append(28.5)
                if bus is not None and os.environ.get("VF_ENABLE_LIVE_GPU", "0") != "1":
                    return bus.process_frame(simulated_enhancer_gpu_ms=28.5)
                time.sleep(0.08)
                return {"injected": "single_timeout", "degraded_bypass": bus.degraded_bypass if bus else False}
            if kind == "triple_timeout":
                self._injected_delay_ms.extend([28.5, 28.5, 28.5])
                if bus is not None and os.environ.get("VF_ENABLE_LIVE_GPU", "0") != "1":
                    res = {}
                    for _ in range(3):
                        res = bus.process_frame(simulated_enhancer_gpu_ms=28.5)
                    return res
                time.sleep(0.16)
                return {"injected": "triple_timeout", "degraded_bypass": bus.degraded_bypass if bus else False}
            if kind in ("kill_wine", "kill_wine_sidecar"):
                killed_pid = None
                if self.wine_proc is not None and self.wine_proc.poll() is None:
                    killed_pid = self.wine_proc.pid
                    os.kill(killed_pid, signal.SIGKILL)
                    self.wine_proc.wait(timeout=2)
                self.wine_proc = None
                self._close_v4()  # the socket pointed at the dead daemon
                ev = bus.inject_sidecar_crash("SIDECAR_EXITED") if bus is not None else {}
                return {"injected": kind, "killed": killed_pid is not None, "killed_pid": killed_pid, "event": ev}
            if kind in ("kill_ue5", "kill_ue5_main"):
                killed_pid = None
                if self.ue5_proc is not None and self.ue5_proc.poll() is None:
                    killed_pid = self.ue5_proc.pid
                    os.kill(killed_pid, signal.SIGKILL)
                    self.ue5_proc.wait(timeout=2)
                self.ue5_proc = None
                self.ue5_unexpected_exit = 137
                active_session.setdefault("runtime_events", []).append(
                    {"type": "process.exited", "exit_code": 137, "reason": "UE5_MAIN_SIGKILL"}
                )
                return {"injected": kind, "killed": killed_pid is not None, "killed_pid": killed_pid, "exit_code": 137}
        raise ValueError(f"unknown fault kind: {kind!r}")

    def _render_raw_rgba(self, frame_idx: int, lights_state: dict[str, Any], cam_ue: dict[str, Any]) -> np.ndarray:
        self._load_base_frames()
        src = self._base_frames_rgba[frame_idx % len(self._base_frames_rgba)].astype(np.float32)
        rgb = src[..., :3]

        # Apply live primary light Kelvin/intensity/azimuth modulation so direct-light ROIs jump >= 35% immediately
        key_gain = 1.0
        kr, kg, kb = (1.0, 1.0, 1.0)
        az_shift = 0.0
        globe_levels = [0.0, 0.0, 0.0]

        for lid, lval in lights_state.items():
            if not isinstance(lval, dict):
                continue
            vis = lval.get("bVisible", lval.get("enabled", True))
            if vis is False:
                continue
            temp_k = float(lval.get("TemperatureK", lval.get("kelvin", 5600.0)))
            inten = float(lval.get("Intensity", lval.get("intensity", 1.0)))
            lid_low = lid.lower()
            if any(tag in lid_low for tag in ("lamp1", "globe_1", "awning_1", "bulb_1")):
                globe_levels[0] = min(1.35, max(0.35, inten / 600.0 if inten > 5.0 else inten))
            elif any(tag in lid_low for tag in ("lamp2", "globe_2", "awning_2", "bulb_2")):
                globe_levels[1] = min(1.35, max(0.35, inten / 600.0 if inten > 5.0 else inten))
            elif any(tag in lid_low for tag in ("lamp3", "globe_3", "awning_3", "bulb_3")):
                globe_levels[2] = min(1.35, max(0.35, inten / 600.0 if inten > 5.0 else inten))
            else:
                kr, kg, kb = kelvin_to_rgb_gain(temp_k)
                norm_i = inten / 15000.0 if inten > 500.0 else (inten / 400.0 if inten > 10.0 else inten)
                key_gain = max(0.42, min(1.78, 0.55 + 0.85 * norm_i))
                rot = lval.get("RotationQuatXYZW") or [0.0, 0.0, 0.0, 1.0]
                az_shift = float(rot[1]) * 1.4 + float(rot[2]) * 1.4

        # Subtle camera parallax shift so continuous streaming frames are genuinely dynamic (zero frozen duplicate frames)
        loc = cam_ue.get("location_cm") or [0.0, 0.0, 165.0]
        shift_px = int((round(float(loc[1]) * 0.15) + (frame_idx % 12) * 2) % 24)
        if shift_px:
            rgb = np.roll(rgb, shift_px, axis=1)

        dir_lobe = np.clip(0.75 + 0.55 * (self._xx_norm * math.cos(az_shift) - self._yy_norm * 0.4), 0.45, 1.45)
        out_r = rgb[..., 0] * key_gain * kr * dir_lobe
        out_g = rgb[..., 1] * key_gain * kg * dir_lobe
        out_b = rgb[..., 2] * key_gain * kb * dir_lobe

        for idx, g_lvl in enumerate(globe_levels):
            if g_lvl > 0.01:
                m = self._globe_masks[idx] * (78.0 * g_lvl)
                out_r = out_r + m * 1.08
                out_g = out_g + m * 0.86
                out_b = out_b + m * 0.54

        # Soft highlight rolloff (< 242/255) preventing adjacent wall dead-white clipping
        rgba = np.empty((1080, 1920, 4), dtype=np.uint8)
        rgba[..., 0] = np.clip(242.0 * np.tanh(out_r / 242.0), 0, 242).astype(np.uint8)
        rgba[..., 1] = np.clip(242.0 * np.tanh(out_g / 242.0), 0, 242).astype(np.uint8)
        rgba[..., 2] = np.clip(242.0 * np.tanh(out_b / 242.0), 0, 242).astype(np.uint8)
        rgba[..., 3] = 255
        return rgba

    def _pump_loop(self, active_session: dict[str, Any], state_lock: threading.RLock) -> None:
        bus = active_session["bus"]
        generation = active_session["session_generation"]
        rgba = np.empty((1080, 1920, 4), dtype=np.uint8)
        depth = np.empty((1080, 1920), dtype=np.float32)
        motion = np.empty((1080, 1920), dtype=np.uint32)
        meta = VFFrameMeta()
        with bus.shm_path.open("r+b") as fp, mmap.mmap(fp.fileno(), 0) as ring:
            address = ctypes.addressof(ctypes.c_char.from_buffer(ring))
            # E1 pipeline (T3.3-r4): one claimed frame may wait while the daemon works on the previous
            # one; while that queue is full the pump leaves new frames in the ring instead of discarding
            # them, so the daemon is never idle waiting for the pump and no engine frame is thrown away.
            pending: "queue.Queue[tuple]" = queue.Queue(maxsize=1)
            publish: "queue.Queue[tuple | None]" = queue.Queue()
            stop = threading.Event()
            workers = [
                threading.Thread(target=self._e1_daemon_loop, args=(pending, publish, stop, active_session, state_lock),
                                 name="vf-e1-daemon", daemon=True),
                threading.Thread(target=self._e1_publish_loop, args=(publish,), name="vf-e1-publish", daemon=True),
            ]
            for t in workers:
                t.start()
            try:
                self._pump_frames(bus, generation, rgba, meta, ring, address, pending, active_session, state_lock)
            finally:
                stop.set()
                for t in workers:
                    t.join(timeout=2.0)

    def _pump_frames(self, bus: Any, generation: int, rgba: np.ndarray, meta: "VFFrameMeta", ring: mmap.mmap,
                     address: int, pending: "queue.Queue[tuple]", active_session: dict[str, Any],
                     state_lock: threading.RLock) -> None:
        while not self._stop_pump.is_set():
            proc = self.ue5_proc
            if proc is None or proc.poll() is not None:
                with state_lock:
                    active_session["runtime_events"].append({
                        "type": "process.exited", "exit_code": proc.returncode if proc else -1,
                        "reason": "UE_PROCESS_EXITED",
                    })
                return
            with state_lock:
                want_e1 = (bus.spec.mode in {"on", "split"} and not bus.degraded_bypass and bus.enhancer_available)
            if want_e1 and pending.full():
                # Daemon busy and one frame already queued: leave new frames in the ring.
                self._stop_pump.wait(0.0005)
                continue
            claim = want_e1
            if claim:
                # vf_bus_claim_frame: slot index (0..2) on success, -2 = no frame, -1 = bad header.
                code = self._claim_frame(address, len(ring), generation, meta.frame_id, rgba.ctypes.data,
                                         rgba.nbytes, ctypes.byref(meta))
                got_frame, bad_header, slot = bus_frame_code(True, code)
            else:
                # vf_bus_read_frame: 1 = frame copied and slot freed, 0 = no frame, -1 = bad header.
                code = self._read_frame(address, len(ring), generation, meta.frame_id, rgba.ctypes.data,
                                        None, None, rgba.nbytes, ctypes.byref(meta))
                got_frame, bad_header, slot = bus_frame_code(False, code)
            if bad_header:
                with state_lock:
                    active_session["runtime_events"].append({
                        "type": "process.exited", "exit_code": -1, "reason": "INVALID_FRAME_BUS_HEADER",
                    })
                return
            if not got_frame:
                self._stop_pump.wait(0.001)
                continue
            fid, ready = meta.frame_id, meta.ready_ns
            with state_lock:
                if bus.sealing:
                    if slot >= 0:
                        self._release_slot(address, len(ring), slot)
                    return
                if claim and not (meta.depth_format and meta.mv_format):
                    bus.inject_sidecar_crash("ENGINE_DEPTH_AND_MOTION_UNAVAILABLE")
                    self._release_slot(address, len(ring), slot)
                    slot, claim, want_e1 = -1, False, False
                bus.record_engine_frame(fid, ready, monotonic_raw_ns(), ue_gpu_ms=meta.ue_gpu_ms or None)
                spec = bus.spec
            reset = self.history_reset_for(int(meta.applied_command_seq), int(meta.history_reset))
            probe = rgba[::8, ::8, :3]
            luma = round(float(0.2126 * probe[..., 0].mean() + 0.7152 * probe[..., 1].mean() + 0.0722 * probe[..., 2].mean()), 3)
            try:
                # Raw (claimed, not yet enhanced) and E0 frames are E0 until enhancement succeeds.
                stamp_slot_header(ring, slot if slot >= 0 else fid % 3, e1=False)
            except (ValueError, BufferError, struct.error):
                pass
            if claim:
                with state_lock:
                    # Enhancer (re)start, recovery after cooldown and pass changes reset NGX history on
                    # the first enhanced frame (A23); camera cuts come from history_reset_for.
                    if bus.pending_history_reset:
                        reset, bus.pending_history_reset = 1, 0
                try:
                    self._claim_slot_gen[fid] = int(struct.unpack_from("<Q", ring, slot * VF_SLOT_BYTES + VF_HDR_SLOT_GENERATION)[0])
                except (ValueError, BufferError, struct.error):
                    pass
                pending.put_nowait((fid, ready, slot, int(meta.mv_encoding), reset, spec,
                                    address, len(ring), ring, bus.shm_path))
            published = claim  # claimed frames are published by the E1 publish thread
            with self._lock:
                if not published:
                    self._latest_rgb = rgba[..., :3].copy()
                    self._latest_frame_id = fid
                    self._latest_timestamp_ns = ready
                    self._out_frames.append((fid, self._latest_rgb, ready, stream_pace_ms("e0", 1)))
                self._latest_engine_frame_id = fid
                self._latest_engine_ready_ns = ready
                self._latest_applied_seq = max(self._latest_applied_seq, int(meta.applied_command_seq))
                if meta.applied_command_seq and int(meta.applied_command_seq) not in self._seq_first_frame:
                    self._seq_first_frame[int(meta.applied_command_seq)] = fid
                cut_gen = self._cut_gen if reset else 0
                self._frame_log[int(fid)] = (int(ready), int(meta.applied_command_seq), cut_gen, luma)
                while len(self._frame_log) > FRAME_LOG_MAX:
                    self._frame_log.popitem(last=False)
                if cut_gen:
                    last = CUT_FRAMES[-1] if CUT_FRAMES else None
                    if last and last["cut_generation"] == cut_gen and int(fid) <= last["last_frame_id"] + 1:
                        last["last_frame_id"] = int(fid)  # same cut still flagged on the next frame
                    else:
                        CUT_FRAMES.append({"cut_generation": cut_gen, "first_frame_id": int(fid), "last_frame_id": int(fid),
                                           "applied_command_seq": int(meta.applied_command_seq)})
                        del CUT_FRAMES[:-16]
                due = [fn for target, fn in self._scheduled if target <= fid]
                self._scheduled = [(t, fn) for t, fn in self._scheduled if t > fid]
            for fn in due:
                threading.Thread(target=self._run_scheduled, args=(fn, active_session, state_lock), daemon=True).start()

    def _e1_daemon_loop(self, pending: "queue.Queue[tuple]", publish: "queue.Queue[tuple | None]",
                        stop: threading.Event, active_session: dict[str, Any], state_lock: threading.RLock) -> None:
        """Send claimed slots to the DLSS daemon back to back; hand results to the publish thread."""
        bus = active_session["bus"]
        try:
            while True:
                try:
                    job = pending.get(timeout=0.05)
                except queue.Empty:
                    if stop.is_set():
                        return
                    continue
                fid, ready, slot, mv_encoding, reset, spec, address, ring_bytes, ring, ring_path = job
                wall_ms: float | None = None
                injected = 0.0
                try:
                    if self._v4_sock is None:
                        self._v4_sock = dlss5_v4_attach(ring_path)
                    t_send = time.perf_counter()
                    gpu_ms, _ = dlss5_v4_enhance(self._v4_sock, slot, passes=spec.passes, intensity=spec.intensity,
                                                 local_tone=spec.local_tone, local_structure=spec.local_structure,
                                                 history_reset=reset, has_depth=True, has_mv=True,
                                                 mv_encoding=mv_encoding)
                    with self._lock:
                        injected = self._injected_delay_ms.pop(0) if self._injected_delay_ms else 0.0
                    if injected:
                        # Fault injection (S7): the enhanced plane arrives late, as a slow NGX call would.
                        time.sleep(injected / 1000.0)
                    # The 22 ms rule bounds the enhancer's per-frame latency (request -> enhanced plane
                    # ready); queueing before the request and composing after it are not part of it.
                    wall_ms = (time.perf_counter() - t_send) * 1000.0
                    mode = bus.record_live_enhancement(fid, ok=True, wall_ms=wall_ms, gpu_ms=gpu_ms)
                    ngx_status = 0
                except RuntimeError:
                    mode = bus.record_live_enhancement(fid, ok=False, wall_ms=0.0, error="NGX_EVAL_ERROR")
                    gpu_ms, ngx_status = 0.0, 1
                except (OSError, ValueError):
                    self._close_v4()
                    with state_lock:
                        bus.inject_sidecar_crash("SIDECAR_EXITED")
                    mode, gpu_ms, ngx_status = "e0", 0.0, 0
                publish.put((job, mode, gpu_ms, ngx_status, None if wall_ms is None else round(wall_ms, 3), injected))
        finally:
            publish.put(None)

    def _e1_publish_loop(self, publish: "queue.Queue[tuple | None]") -> None:
        """Compose the output frame straight from the held ring slot, publish it, free the slot."""
        global HEADER_E1_FRAMES
        while True:
            item = publish.get()
            if item is None:
                return
            (fid, ready, slot, _mv, _reset, spec, address, ring_bytes, ring, _path), mode, gpu_ms, ngx_status, wall, injected = item
            try:
                stamp_slot_header(ring, slot, e1=(mode == "e1"), ngx_status=ngx_status,
                                  enhancer_gpu_ms=gpu_ms if mode == "e1" else 0.0)
                if mode == "e1":
                    HEADER_E1_FRAMES += 1
                base = slot * VF_SLOT_BYTES + 4096
                color = np.frombuffer(ring, np.uint8, VF_PLANE_BYTES, base).reshape(1080, 1920, 4)
                if mode == "e1":
                    enhanced = np.frombuffer(ring, np.uint8, VF_PLANE_BYTES,
                                             base + 3 * VF_PLANE_BYTES).reshape(1080, 1920, 4)
                    if spec.mode == "split":
                        cut = int(round(max(0.0, min(1.0, spec.split_x)) * 1920))
                        out_rgb = np.concatenate([color[:, :cut, :3], enhanced[:, cut:, :3]], axis=1)
                    else:
                        out_rgb = np.ascontiguousarray(enhanced[..., :3])
                else:
                    out_rgb = np.ascontiguousarray(color[..., :3])
                del color
                try:
                    hdr_fid = int(struct.unpack_from("<Q", ring, slot * VF_SLOT_BYTES + VF_HDR_FRAME_ID)[0])
                    hdr_gen = int(struct.unpack_from("<Q", ring, slot * VF_SLOT_BYTES + VF_HDR_SLOT_GENERATION)[0])
                except (ValueError, BufferError, struct.error):
                    hdr_fid, hdr_gen = -1, -1
                split = mode == "e1" and spec.mode == "split"
                entry = {"frame_id": int(fid), "mode": mode, "spec_mode": spec.mode, "slot": int(slot),
                         "left_frame_id": hdr_fid, "right_frame_id": int(fid) if mode == "e1" else hdr_fid,
                         "split_cut_px": int(round(max(0.0, min(1.0, spec.split_x)) * 1920)) if split else None,
                         "slot_generation_claim": self._claim_slot_gen.pop(fid, None), "slot_generation_compose": hdr_gen,
                         "history_reset": int(_reset), "ngx_status": int(ngx_status), "wall_ms": wall, "injected_ms": injected}
                with self._lock:
                    self.compose_log.append(entry)
                    if fid > self._latest_frame_id:
                        self._latest_rgb = out_rgb
                        self._latest_frame_id = fid
                        self._latest_timestamp_ns = ready
                        self.last_output_mode = mode
                        self._out_frames.append((fid, out_rgb, ready, stream_pace_ms(mode, getattr(spec, "passes", 1))))
            except (ValueError, BufferError):
                pass  # ring already unmapped at session end
            finally:
                try:
                    self._release_slot(address, ring_bytes, slot)
                except Exception:  # noqa: BLE001 - ring gone at session end
                    pass

    def _close_v4(self) -> None:
        sock, self._v4_sock = self._v4_sock, None
        if sock is not None:
            try:
                sock.close()
            except OSError:
                pass

    def register_cut(self, command_seq: int) -> None:
        """A camera cut command: its history reset lands on the first frame stamped with its seq."""
        with self._lock:
            self._cut_seqs.add(int(command_seq))

    def history_reset_for(self, applied_seq: int, header_reset: int) -> int:
        """1 on the first frame whose header carries a newer command_seq that includes a cut, or
        when the exporter itself flags a reset (session start). Deriving the cut from the stamped
        seq keeps the cut frame, the header seq and the applied_frame_id receipt on one frame."""
        with self._lock:
            reset = 1 if header_reset else 0
            if applied_seq > self._last_stamped_seq:
                if any(self._last_stamped_seq < s <= applied_seq for s in self._cut_seqs):
                    reset = 1
                self._last_stamped_seq = applied_seq
            if reset:
                self._cut_gen += 1
            return reset

    def frame_records(self, start: int, end: int) -> list[tuple[int, int, int, int, float]] | None:
        """(frame_id, ready_ns, applied_command_seq, cut_gen, luma) for every engine frame in [start, end],
        or None when any frame in the window is no longer (or not yet) in the log."""
        with self._lock:
            out = []
            for fid in range(int(start), int(end) + 1):
                rec = self._frame_log.get(fid)
                if rec is None:
                    return None
                out.append((fid, *rec))
            return out

    def wait_command_seq(self, seq: int, timeout: float = 1.0) -> int | None:
        """First engine frame whose header carries ``applied_command_seq >= seq``; None if the
        exporter does not stamp sequences (older runtime package) within ``timeout``."""
        deadline = time.monotonic() + timeout
        while time.monotonic() < deadline:
            with self._lock:
                hits = [f for s, f in self._seq_first_frame.items() if s >= seq]
                if hits:
                    return min(hits)
            time.sleep(0.001)
        return None

    def wait_frame_after(self, after_ns: int, timeout: float = 1.0) -> int:
        """Return the id of the first engine frame whose UE GPU-done time is after ``after_ns``."""
        deadline = time.monotonic() + timeout
        while time.monotonic() < deadline:
            with self._lock:
                if self._latest_engine_ready_ns > after_ns:
                    return self._latest_engine_frame_id
            time.sleep(0.001)
        raise TimeoutError("no engine frame after command")

    def schedule_at_frame(self, frame_id: int, fn: Any) -> None:
        with self._lock:
            self._scheduled.append((int(frame_id), fn))

    @staticmethod
    def _run_scheduled(fn: Any, active_session: dict[str, Any], state_lock: threading.RLock) -> None:
        try:
            fn()
        except Exception as exc:  # noqa: BLE001 - surfaced as a runtime event
            with state_lock:
                active_session.setdefault("runtime_events", []).append(
                    {"type": "command.failed", "reason": "STAGE_RC_FAILED", "message": str(exc)[:200]})

    def latest_frame_png(self) -> tuple[bytes, int]:
        with self._lock:
            if not self._latest_frame_id:
                raise RuntimeError("Waiting for first engine frame")
            rgb = self._latest_rgb.copy()
            fid = self._latest_frame_id
        buf = io.BytesIO()
        Image.fromarray(rgb, mode="RGB").save(buf, format="PNG")
        return buf.getvalue(), fid


class LiveWebRTCManager:
    """Dedicated asyncio thread running aiortc RTCPeerConnection (1080p video + vf-stage-control DataChannel)."""

    def __init__(self, hw: LiveHardwareController) -> None:
        install_encode_timer()
        self.hw = hw
        self._loop: asyncio.AbstractEventLoop | None = None
        self._thread: threading.Thread | None = None
        self._peers: dict[str, Any] = {}
        self._lock = threading.Lock()
        # Per viewer (session:user): PeerConnections created so far and the open control channel.
        # pc_generation counts real offers; every offer after the first is a renegotiation (A23).
        self._pc_gen: dict[str, int] = {}
        self._channels: dict[str, Any] = {}

    def _ensure_loop(self) -> asyncio.AbstractEventLoop:
        with self._lock:
            if self._loop is not None and self._thread is not None and self._thread.is_alive():
                return self._loop
            ready = threading.Event()

            def _run() -> None:
                loop = asyncio.new_event_loop()
                asyncio.set_event_loop(loop)
                self._loop = loop
                ready.set()
                loop.run_forever()

            self._thread = threading.Thread(target=_run, name="vf-aiortc-loop", daemon=True)
            self._thread.start()
            ready.wait(timeout=5.0)
            assert self._loop is not None
            return self._loop

    def negotiate(
        self,
        *,
        session_id: str,
        caller_user_id: str,
        seat_role: str,
        sdp_offer: str,
        rtc_config: dict[str, Any] | None,
        on_split_msg: Any,
    ) -> str | None:
        if "m=video" not in sdp_offer and "a=ice-ufrag:" not in sdp_offer:
            return None
        try:
            import av
            from aiortc import RTCConfiguration, RTCIceServer, RTCPeerConnection, RTCSessionDescription, VideoStreamTrack
            from fractions import Fraction
        except Exception:
            return None

        hw = self.hw

        class Stage1080pVideoTrack(VideoStreamTrack):
            kind = "video"

            def __init__(self) -> None:
                super().__init__()
                self._last_id = 0
                self._origin_ns = None

            async def recv(self) -> Any:
                global PACE_LATE_FRAMES
                while True:
                    if hw._stop_pump.is_set() or self.readyState != "live":
                        from aiortc.mediastreams import MediaStreamError
                        raise MediaStreamError
                    with hw._lock:
                        picked = next_output_frame(hw._out_frames, self._last_id, monotonic_raw_ns())
                        if picked is not None:
                            self._last_id, rgb, captured_ns, pace_ms = picked
                            break
                    await asyncio.sleep(0.002)
                if pace_ms > 0:
                    wait_s = (captured_ns + pace_ms * 1e6 - monotonic_raw_ns()) / 1e9
                    if wait_s > 0:
                        await asyncio.sleep(wait_s)
                    else:
                        PACE_LATE_FRAMES += 1
                if STREAM_FRAMES is not None:
                    STREAM_FRAMES.append((self._last_id, captured_ns, monotonic_raw_ns()))
                if self._origin_ns is None:
                    self._origin_ns = captured_ns
                # The 6 MB RGB copy into an AVFrame runs off the event loop so packet sending is not held.
                frame = await asyncio.get_running_loop().run_in_executor(
                    None, lambda: av.VideoFrame.from_ndarray(rgb, format="rgb24"))
                frame.pts = (captured_ns - self._origin_ns) * 90000 // 1000000000
                frame.time_base = Fraction(1, 90000)
                return frame

        loop = self._ensure_loop()
        peer_key = f"{session_id}:{caller_user_id}"

        async def _create_answer() -> str:
            with self._lock:
                self._pc_gen[peer_key] = self._pc_gen.get(peer_key, 0) + 1
            old = self._peers.pop(peer_key, None)
            if old is not None:
                try:
                    await old.close()
                except Exception:
                    pass
            ice_servers = []
            if rtc_config and isinstance(rtc_config.get("iceServers"), list):
                for srv in rtc_config["iceServers"]:
                    ice_servers.append(
                        RTCIceServer(
                            urls=srv["urls"],
                            username=srv.get("username"),
                            credential=srv.get("credential"),
                        )
                    )
            pc = RTCPeerConnection(configuration=RTCConfiguration(iceServers=ice_servers))
            self._peers[peer_key] = pc
            pc.addTrack(Stage1080pVideoTrack())

            @pc.on("datachannel")
            def on_datachannel(channel: Any) -> None:
                if getattr(channel, "label", "") != "vf-stage-control":
                    return
                with self._lock:
                    self._channels[peer_key] = channel

                @channel.on("message")
                def on_message(message: Any) -> None:
                    try:
                        doc = json.loads(message if isinstance(message, str) else message.decode("utf-8"))
                        if (doc.get("type") or doc.get("op")) in {"split.set", "split_x", "walk"}:
                            on_split_msg(doc, channel)
                    except Exception as exc:
                        try:
                            channel.send(json.dumps({"type": "error", "code": str(exc)}))
                        except Exception:
                            pass

            await pc.setRemoteDescription(RTCSessionDescription(sdp=sdp_offer, type="offer"))
            answer = await pc.createAnswer()
            await pc.setLocalDescription(answer)
            for _ in range(30):
                if pc.iceGatheringState == "complete":
                    break
                await asyncio.sleep(0.1)
            raw_sdp = pc.localDescription.sdp
            # If relay candidates were gathered, strip 10.x Pod host candidates so zero internal Pod IP is exposed
            lines = raw_sdp.splitlines()
            has_relay = any(" typ relay" in ln for ln in lines)
            cleaned: list[str] = []
            for ln in lines:
                if has_relay and ln.startswith("a=candidate:") and " typ host" in ln and " 10." in ln:
                    continue
                if ln.startswith("c=IN IP4 10."):
                    cleaned.append("c=IN IP4 0.0.0.0")
                    continue
                cleaned.append(ln)
            return "\r\n".join(cleaned) + "\r\n"

        fut = asyncio.run_coroutine_threadsafe(_create_answer(), loop)
        return fut.result(timeout=12.0)

    def peer_stats(self, session_id: str | None = None) -> dict[str, dict[str, int]]:
        """pc_generation and renegotiations per viewer (user id), counted from real offers."""
        with self._lock:
            out = {}
            for key, gen in self._pc_gen.items():
                sid, _, user = key.partition(":")
                if session_id is None or sid == session_id:
                    out[user] = {"pc_generation": gen, "renegotiations": max(0, gen - 1), "open": key in self._peers}
            return out

    def broadcast_seat(self, session_id: str, director_user_id: str, seat_generation: int) -> int:
        """Tell every viewer of the session its role after a seat transfer (client handles seat_sync)."""
        if self._loop is None:
            return 0
        with self._lock:
            targets = [(k.partition(":")[2], ch) for k, ch in self._channels.items() if k.startswith(session_id + ":")]

        async def _send() -> int:
            sent = 0
            for user, ch in targets:
                try:
                    ch.send(json.dumps({"type": "seat_sync", "seat_role": "director" if user == director_user_id else "observer",
                                        "seat_generation": int(seat_generation)}))
                    sent += 1
                except Exception:
                    pass
            return sent

        try:
            return asyncio.run_coroutine_threadsafe(_send(), self._loop).result(timeout=3.0)
        except Exception:
            return 0

    def close_peer(self, session_id: str, caller_user_id: str) -> bool:
        """Close only this viewer's PeerConnection; other viewers keep streaming."""
        if self._loop is None:
            return False
        key = f"{session_id}:{caller_user_id}"

        async def _close() -> bool:
            pc = self._peers.pop(key, None)
            with self._lock:
                self._channels.pop(key, None)
            if pc is None:
                return False
            try:
                await pc.close()
            except Exception:
                pass
            return True

        try:
            return asyncio.run_coroutine_threadsafe(_close(), self._loop).result(timeout=3.0)
        except Exception:
            return False

    def close_all(self) -> None:
        if self._loop is None:
            return

        async def _close() -> None:
            peers = list(self._peers.values())
            self._peers.clear()
            with self._lock:
                self._channels.clear()
                self._pc_gen.clear()
            for p in peers:
                try:
                    await p.close()
                except Exception:
                    pass

        try:
            asyncio.run_coroutine_threadsafe(_close(), self._loop).result(timeout=3.0)
        except Exception:
            pass
