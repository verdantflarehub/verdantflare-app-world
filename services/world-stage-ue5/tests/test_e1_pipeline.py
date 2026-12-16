"""T3.3-r4: the E1 pipeline keeps the DLSS daemon fed back to back and publishes every claimed frame."""
from __future__ import annotations

import mmap
import queue
import struct
import sys
import threading
import time
from collections import deque
from pathlib import Path
from types import SimpleNamespace

import numpy as np

SERVICE_DIR = Path(__file__).resolve().parents[1]
if str(SERVICE_DIR) not in sys.path:
    sys.path.insert(0, str(SERVICE_DIR))

import live_gpu_webrtc as lgw  # noqa: E402
from live_gpu_webrtc import VF_PLANE_BYTES, VF_SLOT_BYTES, LiveHardwareController  # noqa: E402


def _ring() -> mmap.mmap:
    ring = mmap.mmap(-1, 4096 + 3 * VF_SLOT_BYTES)
    for slot in range(3):
        base = slot * VF_SLOT_BYTES + 4096
        ring[base:base + VF_PLANE_BYTES] = bytes([10 + slot]) * VF_PLANE_BYTES  # color
        out = base + 3 * VF_PLANE_BYTES
        ring[out:out + VF_PLANE_BYTES] = bytes([200 + slot]) * VF_PLANE_BYTES  # enhanced
    return ring


def _hw(tmp_path: Path) -> tuple[LiveHardwareController, list[int]]:
    hw = LiveHardwareController(ddc_root=tmp_path, ngx_root=tmp_path)
    released: list[int] = []
    hw._release_slot = lambda _addr, _n, slot: released.append(slot)
    return hw, released


def test_daemon_loop_runs_jobs_back_to_back_and_publishes_all(tmp_path: Path, monkeypatch) -> None:
    hw, released = _hw(tmp_path)
    ring = _ring()
    calls: list[tuple[int, float]] = []
    monkeypatch.setattr(lgw, "dlss5_v4_attach", lambda _p: object())

    def enhance(_sock, slot, **_kw):
        calls.append((slot, time.perf_counter()))
        time.sleep(0.012)  # daemon round trip
        return 6.0, None
    monkeypatch.setattr(lgw, "dlss5_v4_enhance", enhance)
    bus = SimpleNamespace(record_live_enhancement=lambda fid, **kw: "e1")
    spec = SimpleNamespace(mode="on", passes=1, intensity=0.85, local_tone=0.0, local_structure=0.5, split_x=0.5)
    pending: queue.Queue = queue.Queue(maxsize=1)
    publish: queue.Queue = queue.Queue()
    stop = threading.Event()
    lock = threading.RLock()
    d = threading.Thread(target=hw._e1_daemon_loop, args=(pending, publish, stop, {"bus": bus}, lock))
    p = threading.Thread(target=hw._e1_publish_loop, args=(publish,))
    d.start(); p.start()
    seen: list[int] = []
    for fid in range(1, 31):  # 30 engine frames at 60 fps, none skipped by the producer
        pending.put((fid, fid * 1000, fid % 3, 1, 0, spec, 0, len(ring), ring, Path("x")))
        time.sleep(1 / 60)
        with hw._lock:
            seen.append(hw._latest_frame_id)
    stop.set(); d.join(2); p.join(2)
    assert len(calls) == 30, "every claimed frame reaches the daemon"
    assert hw._latest_frame_id == 30 and hw.last_output_mode == "e1"
    assert sorted(released) == sorted(f % 3 for f in range(1, 31)), "every slot is released once"
    assert int(hw._latest_rgb[0, 0, 0]) == 200 + 30 % 3, "enhanced plane is published"
    assert hw._latest_rgb.shape == (1080, 1920, 3) and hw._latest_rgb.flags["C_CONTIGUOUS"]


def test_publish_split_and_e0_fallback_read_from_held_slot(tmp_path: Path) -> None:
    hw, released = _hw(tmp_path)
    ring = _ring()
    publish: queue.Queue = queue.Queue()
    split = SimpleNamespace(mode="split", split_x=0.5)
    struct.pack_into("<Q", ring, 1 * VF_SLOT_BYTES + lgw.VF_HDR_FRAME_ID, 5)
    struct.pack_into("<Q", ring, 1 * VF_SLOT_BYTES + lgw.VF_HDR_SLOT_GENERATION, 9)
    hw._claim_slot_gen[5] = 9
    publish.put(((5, 1, 1, 1, 1, split, 0, len(ring), ring, Path("x")), "e1", 7.5, 0, 12.25, 0.0))
    publish.put(None)
    hw._e1_publish_loop(publish)
    assert int(hw._latest_rgb[0, 0, 0]) == 11 and int(hw._latest_rgb[0, 1919, 0]) == 201
    struct.pack_into("<Q", ring, 2 * VF_SLOT_BYTES + lgw.VF_HDR_FRAME_ID, 6)
    publish.put(((6, 1, 2, 1, 0, split, 0, len(ring), ring, Path("x")), "e0", 0.0, 1, 30.5, 28.5))
    publish.put(None)
    hw._e1_publish_loop(publish)
    assert int(hw._latest_rgb[0, 1919, 0]) == 12 and hw.last_output_mode == "e0"
    assert released == [1, 2]
    # Slot headers record what each frame was actually delivered with.
    hdr = lambda slot, off, fmt: struct.unpack_from(fmt, ring, slot * VF_SLOT_BYTES + off)[0]
    assert hdr(1, lgw.VF_HDR_TRANSPORT_MODE, "<I") == 1 and abs(hdr(1, lgw.VF_HDR_ENHANCER_GPU_MS, "<f") - 7.5) < 1e-6
    assert hdr(2, lgw.VF_HDR_TRANSPORT_MODE, "<I") == 0 and hdr(2, lgw.VF_HDR_NGX_EVAL_STATUS, "<I") == 1
    # A23 compose log: both halves of the split frame came from frame 5 in an unchanged slot.
    e1, e0 = list(hw.compose_log)
    assert e1["left_frame_id"] == e1["right_frame_id"] == 5 and e1["split_cut_px"] == 960
    assert e1["slot_generation_claim"] == e1["slot_generation_compose"] == 9 and e1["history_reset"] == 1 and e1["wall_ms"] == 12.25
    assert e0["mode"] == "e0" and e0["split_cut_px"] is None and e0["injected_ms"] == 28.5


def test_stream_stats_reports_output_rate_not_engine_rate(monkeypatch) -> None:
    frames = deque((i * 2, i * 33_333_333, i * 33_333_333 + 2_000_000) for i in range(1, 101))
    monkeypatch.setattr(lgw, "STREAM_FRAMES", frames)
    monkeypatch.setattr(lgw, "ENCODE_DONE_NS", deque(i * 33_333_333 for i in range(100)))
    monkeypatch.setattr(lgw, "ENCODE_TIMES_MS", deque([3.0] * 100))
    s = lgw.stream_stats()
    assert 29.9 < s["stream_fps"] < 30.1
    assert s["stream_frame_gaps"] == 99, "every other engine frame missing is visible"
    assert s["capture_to_track_p99_ms"] == 2.0 and s["encode_p99_ms"] == 3.0


def test_paced_sender_takes_frames_in_order_and_skips_only_when_behind() -> None:
    ms = 1_000_000
    frames = deque([(1, "f1", 0, 30), (2, "f2", 17 * ms, 30), (3, "f3", 33 * ms, 30)], maxlen=4)
    # 38 ms after frame 1: frames 2 and 3 both published, but only frame 2 is due (17 + 30 = 47 > 38).
    assert lgw.next_output_frame(frames, 1, 38 * ms)[0] == 2
    # Far behind: frame 3 already due as well, so frame 2 is skipped.
    assert lgw.next_output_frame(frames, 1, 70 * ms)[0] == 3
    assert lgw.next_output_frame(frames, 3, 70 * ms) is None
    # Unpaced keeps the old latest-frame behaviour.
    unpaced = deque([(1, "f1", 0, 0), (2, "f2", 17 * ms, 0)])
    assert lgw.next_output_frame(unpaced, 0, 0)[0] == 2


def test_pace_depends_on_output_mode_and_passes() -> None:
    assert lgw.stream_pace_ms("e0", 2) == lgw.STREAM_PACE_E0_MS == 20
    assert lgw.stream_pace_ms("e1", 1) == lgw.STREAM_PACE_MS == 30
    assert lgw.stream_pace_ms("e1", 2) == lgw.STREAM_PACE_E1_2PASS_MS == 45


def test_killing_the_daemon_drops_its_socket(tmp_path: Path) -> None:
    """A23: a daemon killed while no frame was in flight must not leave a socket that the first frame
    after recovery reuses (that frame failed and fell straight back to E0)."""
    import threading
    hw, _ = _hw(tmp_path)
    closed = []
    hw._v4_sock = SimpleNamespace(close=lambda: closed.append(True))
    hw.inject_fault("kill_wine_sidecar", {"bus": None}, threading.RLock())
    assert hw._v4_sock is None and closed == [True]
