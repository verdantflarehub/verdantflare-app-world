"""Linux Frame Bus 3-slot ring state machine, hysteresis Auto-Bypass, dual-NGX 2-Pass tracker,
coaxial split_x single-stream composer, and 240-frame 4-segment telemetry aggregator.

Implements all CX07 / CX08 / CX10 / CL01 / S2 / S7 invariants deterministically.
"""
from __future__ import annotations

import collections
import math
import mmap
import struct
import threading
import time
from dataclasses import dataclass, field
from enum import IntEnum
from pathlib import Path
from typing import Any, Callable

VF_FRAME_BUS_MAGIC = 0x56464642
VF_FRAME_BUS_PROTO_VERSION = 1
VF_FRAME_BUS_RING_SLOTS = 3
VF_FRAME_BUS_WIDTH = 1920
VF_FRAME_BUS_HEIGHT = 1080
VF_FRAME_BUS_HEADER_STRIDE = 4096
VF_FRAME_BUS_PLANE_BYTES = VF_FRAME_BUS_WIDTH * VF_FRAME_BUS_HEIGHT * 4
VF_FRAME_BUS_SLOT_BYTES = VF_FRAME_BUS_HEADER_STRIDE + 4 * VF_FRAME_BUS_PLANE_BYTES

FRAME_DEADLINE_MS = 33.3
ENHANCER_MAX_WAIT_MS = 22.0
COMPOSE_ENCODE_RESERVE_MS = 2.2
CONSECUTIVE_TIMEOUT_THRESHOLD = 3
COOLDOWN_SECONDS = 10.0
TELEMETRY_WINDOW = 240


class SlotState(IntEnum):
    FREE = 0
    RAW_READY = 1
    ENHANCING = 2
    OUTPUT_READY = 3
    QUARANTINED = 4


@dataclass
class EnhancerSpec:
    mode: str = "off"          # "off" | "on" | "split"
    passes: int = 1            # 1 | 2
    preset: str = "honest_tench"
    intensity: float = 0.85
    local_tone: float = 0.0
    local_structure: float = 0.50
    split_x: float = 0.50
    transport: str = "e1"      # "e0" | "e1" ("e2" reserved)

    def validate(self, enhancer_available: bool) -> None:
        if self.mode not in {"off", "on", "split"}:
            raise ValueError(f"Unsupported enhancer mode: {self.mode!r}")
        if self.passes not in {1, 2}:
            raise ValueError(f"passes must be 1 or 2, got {self.passes!r}")
        if self.transport == "e2":
            raise ValueError("TRANSPORT_E2_RESERVED: transport='e2' is reserved_pending_wine_upgrade in phase 1")
        if self.transport not in {"e0", "e1"}:
            raise ValueError(f"Unsupported transport: {self.transport!r}")
        for name, val in (
            ("intensity", self.intensity),
            ("local_tone", self.local_tone),
            ("local_structure", self.local_structure),
            ("split_x", self.split_x),
        ):
            if not isinstance(val, (int, float)) or isinstance(val, bool) or not math.isfinite(val) or not (0.0 <= float(val) <= 1.0):
                raise ValueError(f"{name} must be finite in [0.0, 1.0]")
        if self.mode in {"on", "split"} and not enhancer_available:
            raise ValueError("ENHANCER_UNAVAILABLE: host NGX runtime is not mounted; only mode='off' (E0) is available")

    def pass_configs(self) -> list[dict[str, float]]:
        """Dual-NGX-handle temporal isolation rule (T1.2): Pass 2 forces local_tone=0.0."""
        p1 = {
            "ngx_handle_index": 0,
            "intensity": float(self.intensity),
            "local_tone": float(self.local_tone),
            "local_structure": float(self.local_structure),
        }
        if self.passes == 1:
            return [p1]
        p2 = {
            "ngx_handle_index": 1,
            "intensity": round(min(1.0, float(self.intensity) * 0.80), 4),
            "local_tone": 0.0,
            "local_structure": float(self.local_structure),
        }
        return [p1, p2]


@dataclass
class RingSlot:
    slot_index: int
    state: SlotState = SlotState.FREE
    session_generation: int = 0
    slot_generation: int = 0
    worker_generation: int = 0
    frame_id: int = 0
    param_revision: int = 0
    applied_command_seq: int = 0
    history_reset: int = 0
    gpu_fence_signaled: bool = False
    encoder_released: bool = True


@dataclass
class FrameSample:
    frame_id: int
    output_mode: str         # "e0" | "e1_on" | "e1_split"
    total_frame_ms: float
    ue_gpu_ms: float
    enhancer_gpu_ms: float
    bus_wait_ms: float
    encode_ms: float
    history_reset: int
    split_x: float
    left_frame_id: int
    right_frame_id: int


def _percentile(sorted_vals: list[float], pct: float) -> float:
    if not sorted_vals:
        return 0.0
    idx = min(len(sorted_vals) - 1, max(0, math.ceil((pct / 100.0) * len(sorted_vals)) - 1))
    return round(sorted_vals[idx], 4)


class FrameBusCoordinator:
    """Thread-safe 3-slot Frame Bus engine with hysteresis Auto-Bypass and single-stream WebRTC invariants."""

    def __init__(
        self,
        *,
        session_id: str,
        session_generation: int = 1,
        enhancer_available: bool = True,
        shm_dir: Path | None = None,
        clock: Callable[[], float] = time.monotonic,
        on_fallback: Callable[[dict[str, Any]], None] | None = None,
        allocate_full_shm: bool = False,
    ) -> None:
        self._lock = threading.RLock()
        self.session_id = session_id
        self.session_generation = int(session_generation)
        self.enhancer_available = bool(enhancer_available)
        self._clock = clock
        self._on_fallback = on_fallback

        self.worker_generation = 1 if enhancer_available else 0
        self.ngx_handles: list[str] = self._build_ngx_handles(1) if enhancer_available else []
        self.param_revision = 1
        self.spec = EnhancerSpec(
            mode="off",
            passes=1,
            transport="e1" if enhancer_available else "e0",
        )
        self.requested_mode = "off"
        self.degraded_bypass = False
        self.fallback_reason: str | None = None
        self.cooldown_until: float = 0.0
        self.consecutive_timeouts = 0
        self.pending_history_reset = 1
        self.sealing = False

        # Single-stream WebRTC invariants (zero renegotiation across mode switches / curtain drags / fallbacks)
        self.pc_generation = 1
        self.peer_renegotiations = 0

        # Director seat & DataChannel split_x fence
        self.seat_generation = 1
        self.director_user_id: str = ""
        self.last_split_seq = 0

        # 3-slot ring state & telemetry
        self._slot_gen_seq = 0
        self._frame_seq = 0
        self._engine_ring = allocate_full_shm
        self._engine_frames = collections.deque(maxlen=TELEMETRY_WINDOW)
        self._bus_wait_ms = collections.deque(maxlen=TELEMETRY_WINDOW)
        self._enhancer_gpu_ms = collections.deque(maxlen=TELEMETRY_WINDOW)
        self._ue_gpu_ms = collections.deque(maxlen=TELEMETRY_WINDOW)
        self._enhancer_wall_ms = collections.deque(maxlen=TELEMETRY_WINDOW)
        self.live_enhanced_frames = 0
        self.dropped_frames = 0
        self.slots: list[RingSlot] = [RingSlot(slot_index=i) for i in range(VF_FRAME_BUS_RING_SLOTS)]
        self.samples: collections.deque[FrameSample] = collections.deque(maxlen=TELEMETRY_WINDOW)
        self.fallback_events: list[dict[str, Any]] = []

        self._shm_path: Path | None = None
        self._shm_mmap: mmap.mmap | None = None
        self._shm_file: Any = None
        if shm_dir is not None:
            shm_dir.mkdir(parents=True, exist_ok=True)
            self._shm_path = shm_dir / f"vf_frame_bus_{session_id}"
            size = VF_FRAME_BUS_RING_SLOTS * VF_FRAME_BUS_SLOT_BYTES if allocate_full_shm else VF_FRAME_BUS_RING_SLOTS * VF_FRAME_BUS_HEADER_STRIDE
            f = self._shm_path.open("w+b")
            f.truncate(size)
            self._shm_file = f
            self._shm_mmap = mmap.mmap(f.fileno(), size)
            for idx in range(VF_FRAME_BUS_RING_SLOTS):
                self._write_shm_header(idx, VF_FRAME_BUS_MAGIC, VF_FRAME_BUS_PROTO_VERSION, SlotState.FREE, 0)

    def _write_shm_header(self, slot_idx: int, magic: int, version: int, state: SlotState, frame_id: int) -> None:
        if self._shm_mmap is None or self._engine_ring:
            return
        stride = VF_FRAME_BUS_SLOT_BYTES if len(self._shm_mmap) >= VF_FRAME_BUS_RING_SLOTS * VF_FRAME_BUS_SLOT_BYTES else VF_FRAME_BUS_HEADER_STRIDE
        off = slot_idx * stride
        struct.pack_into("<IIIIQQQQ", self._shm_mmap, off, magic, version, int(state), 1 if self.enhancer_available else 0, self.session_generation, self.slots[slot_idx].slot_generation, self.worker_generation, frame_id)

    def _build_ngx_handles(self, passes: int) -> list[str]:
        count = 2 if passes == 2 else 1
        return [f"ngx_handle_gen{self.worker_generation}_p{i + 1}" for i in range(count)]

    def capabilities(self) -> dict[str, Any]:
        with self._lock:
            active_tr = "e0" if (not self.enhancer_available or self.spec.mode == "off" or self.degraded_bypass) else self.spec.transport
            return {
                "available": self.enhancer_available,
                "active_transport": active_tr,
                "supported_transports": ["e0", "e1"] if self.enhancer_available else ["e0"],
                "e2_status": "reserved_pending_wine_upgrade",
                "runtime_version": "310.9.16.0" if self.enhancer_available else "",
                "preset": "honest_tench",
            }

    def set_director_seat(self, director_user_id: str, bump_generation: bool = True, seat_generation: int | None = None) -> int:
        """Move DataChannel authority. ``seat_generation`` pins the control plane's value (A23); it may
        only move forward, so a replayed transfer cannot resurrect an older seat."""
        with self._lock:
            if seat_generation is not None and int(seat_generation) < self.seat_generation:
                raise ValueError("STALE_SEAT_GENERATION")  # refused before anything changes
            self.director_user_id = director_user_id
            if seat_generation is not None:
                if int(seat_generation) > self.seat_generation:
                    self.seat_generation = int(seat_generation)
                    self.last_split_seq = 0
            elif bump_generation:
                self.seat_generation += 1
                self.last_split_seq = 0
            return self.seat_generation

    def update_split_x_datachannel(
        self,
        *,
        caller_user_id: str,
        seat_role: str,
        seat_generation: int,
        seq: int,
        x: float,
    ) -> dict[str, Any]:
        with self._lock:
            if self.sealing:
                raise PermissionError("STAGE_SESSION_CLOSING")
            if seat_role != "director" or (self.director_user_id and caller_user_id != self.director_user_id):
                raise PermissionError("DIRECTOR_SEAT_REQUIRED")
            if int(seat_generation) != self.seat_generation:
                raise PermissionError("STALE_SEAT_GENERATION")
            if not isinstance(x, (int, float)) or isinstance(x, bool) or not math.isfinite(x) or not (0.0 <= float(x) <= 1.0):
                raise ValueError("INVALID_SPLIT_X")
            if int(seq) <= self.last_split_seq:
                raise ValueError("STALE_SPLIT_SEQ")
            self.last_split_seq = int(seq)
            self.spec.split_x = round(float(x), 4)
            return {
                "split_x": self.spec.split_x,
                "seq": self.last_split_seq,
                "seat_generation": self.seat_generation,
                "pc_generation": self.pc_generation,
                "renegotiations": self.peer_renegotiations,
            }

    def update_enhancer(self, new_spec: EnhancerSpec, expected_revision: int | None = None) -> dict[str, Any]:
        with self._lock:
            if self.sealing:
                raise PermissionError("STAGE_SESSION_CLOSING")
            if expected_revision is not None and int(expected_revision) != self.param_revision:
                raise RuntimeError(f"ENHANCER_REVISION_CONFLICT: expected {expected_revision}, actual {self.param_revision}")
            new_spec.validate(self.enhancer_available)

            now = self._clock()
            if self.degraded_bypass and new_spec.mode in {"on", "split"}:
                if now < self.cooldown_until:
                    remaining = round(self.cooldown_until - now, 3)
                    raise RuntimeError(f"ENHANCER_COOLDOWN_ACTIVE: {remaining}s remaining before recovery allowed")
                # Cooldown elapsed & session still streaming: spawn fresh worker generation & dual NGX history!
                self.worker_generation += 1
                self.degraded_bypass = False
                self.fallback_reason = None
                self.consecutive_timeouts = 0
                self.pending_history_reset = 1

            if new_spec.passes != self.spec.passes or (self.spec.mode == "off" and new_spec.mode in {"on", "split"}):
                self.pending_history_reset = 1

            self.requested_mode = new_spec.mode
            self.spec = new_spec
            if self.enhancer_available and new_spec.mode in {"on", "split"}:
                self.ngx_handles = self._build_ngx_handles(new_spec.passes)
            self.param_revision += 1
            return {
                "enhancer_revision": self.param_revision,
                "active_mode": "off" if self.degraded_bypass else self.spec.mode,
                "passes": self.spec.passes,
                "ngx_handles": list(self.ngx_handles),
                "pass_configs": self.spec.pass_configs(),
                "worker_generation": self.worker_generation,
                "pc_generation": self.pc_generation,
                "renegotiations": self.peer_renegotiations,
            }

    def trigger_camera_cut_reset(self) -> None:
        with self._lock:
            self.pending_history_reset = 1

    def quarantine_release_settled_slots(self, settled_worker_generation: int) -> int:
        """Release QUARANTINED slots only after old GPU fence / exited worker generation has settled."""
        with self._lock:
            freed = 0
            for slot in self.slots:
                if slot.state == SlotState.QUARANTINED and slot.worker_generation <= settled_worker_generation:
                    slot.state = SlotState.FREE
                    slot.encoder_released = True
                    self._write_shm_header(slot.slot_index, VF_FRAME_BUS_MAGIC, VF_FRAME_BUS_PROTO_VERSION, SlotState.FREE, 0)
                    freed += 1
            return freed

    def _trigger_degraded_bypass(self, frame_id: int, reason: str) -> None:
        from_mode = self.spec.mode
        self.degraded_bypass = True
        self.fallback_reason = reason
        self.spec.mode = "off"
        self.cooldown_until = self._clock() + COOLDOWN_SECONDS
        evt = {
            "event": "enhancer.fallback",
            "session_id": self.session_id,
            "frame_id": frame_id,
            "from_mode": from_mode,
            "active_mode": "off",
            "reason": reason,
            "cooldown_sec": COOLDOWN_SECONDS,
            "pc_generation": self.pc_generation,
            "renegotiations": self.peer_renegotiations,
        }
        self.fallback_events.append(evt)
        if self._on_fallback is not None:
            self._on_fallback(evt)

    def inject_sidecar_crash(self, reason: str = "SIDECAR_EXITED") -> dict[str, Any]:
        """Immediate single-event fallback when Wine dlssnr_worker.exe exits or is SIGKILLed."""
        with self._lock:
            old_worker_gen = self.worker_generation
            for slot in self.slots:
                if slot.state == SlotState.ENHANCING:
                    slot.state = SlotState.QUARANTINED
            if self.degraded_bypass and self.fallback_events:
                # Already in bypass (e.g. the injector killed the sidecar, then the E1 thread hit the
                # dead socket): one fallback, one event.
                self.quarantine_release_settled_slots(old_worker_gen)
                return {**self.fallback_events[-1], "already_degraded": True}
            self._trigger_degraded_bypass(self._frame_seq, reason)
            # Exited process releases its user-space mappings; settle quarantined slots from dead worker gen
            self.quarantine_release_settled_slots(old_worker_gen)
            return dict(self.fallback_events[-1])

    def process_frame(
        self,
        *,
        ue_gpu_ms: float = 9.9,
        simulated_enhancer_gpu_ms: float | None = None,
        bus_dma_ms: float = 1.26,
        encode_ms: float = 1.95,
        ngx_error: bool = False,
        applied_command_seq: int = 0,
        hold_slot_unreleased: bool = False,
    ) -> dict[str, Any]:
        """Drive one 1920x1080 frame through the 3-slot ring, enforcing GPU fence, deadline & split_x rules."""
        with self._lock:
            self._frame_seq += 1
            fid = self._frame_seq

            # Acquire a FREE slot without ever overwriting in-flight / QUARANTINED GPU memory
            chosen: RingSlot | None = None
            for offset in range(VF_FRAME_BUS_RING_SLOTS):
                cand = self.slots[(fid + offset) % VF_FRAME_BUS_RING_SLOTS]
                if cand.state == SlotState.FREE and cand.encoder_released:
                    chosen = cand
                    break

            if chosen is None:
                self.dropped_frames += 1
                return {
                    "frame_id": fid,
                    "dropped": True,
                    "reason": "RING_SLOTS_EXHAUSTED",
                    "dropped_frames": self.dropped_frames,
                }

            self._slot_gen_seq += 1
            hist_reset = self.pending_history_reset
            self.pending_history_reset = 0

            chosen.state = SlotState.RAW_READY
            chosen.session_generation = self.session_generation
            chosen.slot_generation = self._slot_gen_seq
            chosen.worker_generation = self.worker_generation
            chosen.frame_id = fid
            chosen.param_revision = self.param_revision
            chosen.applied_command_seq = applied_command_seq
            chosen.history_reset = hist_reset
            chosen.gpu_fence_signaled = True  # UE5 RDG fence signaled before RAW_READY publish
            chosen.encoder_released = False
            self._write_shm_header(chosen.slot_index, VF_FRAME_BUS_MAGIC, VF_FRAME_BUS_PROTO_VERSION, SlotState.RAW_READY, fid)

            effective_mode = "off" if (self.degraded_bypass or not self.enhancer_available) else self.spec.mode
            remaining_budget_ms = FRAME_DEADLINE_MS - float(ue_gpu_ms) - COMPOSE_ENCODE_RESERVE_MS
            wait_cap_ms = min(ENHANCER_MAX_WAIT_MS, remaining_budget_ms)

            output_mode = "e0"
            enh_ms = 0.0
            bus_ms = 0.0

            if effective_mode in {"on", "split"}:
                if wait_cap_ms <= 0.0:
                    # Zero remaining budget for this frame: immediate per-frame E0 output without locking bypass
                    output_mode = "e0"
                else:
                    chosen.state = SlotState.ENHANCING
                    default_ngx_ms = 3.05 if self.spec.passes == 1 else 6.12
                    enh_cost = default_ngx_ms if simulated_enhancer_gpu_ms is None else float(simulated_enhancer_gpu_ms)
                    total_enh_wait = enh_cost + float(bus_dma_ms)

                    if ngx_error:
                        chosen.state = SlotState.QUARANTINED
                        self._trigger_degraded_bypass(fid, "NGX_EVAL_ERROR")
                        self.quarantine_release_settled_slots(chosen.worker_generation)
                        output_mode = "e0"
                    elif total_enh_wait > wait_cap_ms:
                        # Timeout: quarantine slot so late write from slow GPU kernel cannot overwrite future frames!
                        chosen.state = SlotState.QUARANTINED
                        self.consecutive_timeouts += 1
                        if self.consecutive_timeouts >= CONSECUTIVE_TIMEOUT_THRESHOLD:
                            self._trigger_degraded_bypass(fid, "FRAME_TIMEOUT")
                        output_mode = "e0"
                        bus_ms = wait_cap_ms
                    else:
                        self.consecutive_timeouts = 0
                        chosen.state = SlotState.OUTPUT_READY
                        enh_ms = enh_cost
                        bus_ms = float(bus_dma_ms)
                        output_mode = "e1_split" if effective_mode == "split" else "e1_on"

            total_ms = round(float(ue_gpu_ms) + bus_ms + enh_ms + float(encode_ms), 4)
            sample = FrameSample(
                frame_id=fid,
                output_mode=output_mode,
                total_frame_ms=total_ms,
                ue_gpu_ms=round(float(ue_gpu_ms), 4),
                enhancer_gpu_ms=round(enh_ms, 4),
                bus_wait_ms=round(bus_ms, 4),
                encode_ms=round(float(encode_ms), 4),
                history_reset=hist_reset,
                split_x=self.spec.split_x,
                # Single-stream split_x strictly binds left Raw_UE5 and right Enhanced_DLSS5 to identical frame_id!
                left_frame_id=fid,
                right_frame_id=fid,
            )
            self.samples.append(sample)

            if chosen.state != SlotState.QUARANTINED and not hold_slot_unreleased:
                chosen.encoder_released = True
                chosen.state = SlotState.FREE
                self._write_shm_header(chosen.slot_index, VF_FRAME_BUS_MAGIC, VF_FRAME_BUS_PROTO_VERSION, SlotState.FREE, 0)

            return {
                "frame_id": fid,
                "dropped": False,
                "slot_index": chosen.slot_index,
                "slot_state_after": chosen.state.name,
                "output_mode": output_mode,
                "history_reset": hist_reset,
                "applied_command_seq": applied_command_seq,
                "left_frame_id": fid,
                "right_frame_id": fid,
                "total_frame_ms": total_ms,
                "degraded_bypass": self.degraded_bypass,
                "fallback_reason": self.fallback_reason,
                "pc_generation": self.pc_generation,
                "renegotiations": self.peer_renegotiations,
            }

    def validate_late_write(
        self,
        *,
        slot_index: int,
        session_generation: int,
        slot_generation: int,
        worker_generation: int,
        frame_id: int,
        param_revision: int,
    ) -> bool:
        """Accept enhanced output ONLY if all 5 generation/revision tokens match an active ENHANCING slot."""
        with self._lock:
            if not (0 <= slot_index < len(self.slots)):
                return False
            slot = self.slots[slot_index]
            if slot.state != SlotState.ENHANCING:
                return False
            return (
                slot.session_generation == session_generation
                and slot.slot_generation == slot_generation
                and slot.worker_generation == worker_generation
                and slot.frame_id == frame_id
                and slot.param_revision == param_revision
            )

    def record_live_enhancement(self, frame_id: int, *, ok: bool, wall_ms: float, gpu_ms: float = 0.0,
                                error: str | None = None) -> str:
        """Apply the E1 fallback rules to one real enhancement attempt on an engine frame.

        Returns the output mode for this frame: ``"e1"`` (use the enhanced image) or ``"e0"``.
        An NGX error degrades immediately; a frame over the per-frame budget is shown as E0
        and three consecutive overruns lock ``degraded_bypass`` (``FRAME_TIMEOUT``).
        """
        with self._lock:
            if self.degraded_bypass or self.sealing:
                return "e0"
            if not ok:
                self._trigger_degraded_bypass(frame_id, error or "NGX_EVAL_ERROR")
                return "e0"
            if wall_ms > ENHANCER_MAX_WAIT_MS:
                self.consecutive_timeouts += 1
                if self.consecutive_timeouts >= CONSECUTIVE_TIMEOUT_THRESHOLD:
                    self._trigger_degraded_bypass(frame_id, "FRAME_TIMEOUT")
                return "e0"
            self.consecutive_timeouts = 0
            self._enhancer_gpu_ms.append(float(gpu_ms))
            self._enhancer_wall_ms.append(float(wall_ms))
            self.live_enhanced_frames += 1
            return "e1"

    def record_engine_frame(self, frame_id: int, ready_ns: int, read_ns: int | None = None,
                            ue_gpu_ms: float | None = None) -> None:
        """Record one engine frame; ``read_ns`` is when the pump copied it off the bus (same clock),
        ``ue_gpu_ms`` the exporter-reported UE GPU frame time when available."""
        with self._lock:
            if ue_gpu_ms:
                self._ue_gpu_ms.append(float(ue_gpu_ms))
            if self._engine_frames:
                self.dropped_frames += max(0, frame_id - self._engine_frames[-1][0] - 1)
            self._engine_frames.append((frame_id, ready_ns))
            if read_ns is not None and read_ns >= ready_ns:
                self._bus_wait_ms.append((read_ns - ready_ns) / 1e6)
            self._frame_seq = frame_id

    def metrics_snapshot(self) -> dict[str, Any]:
        with self._lock:
            if self._engine_ring:
                frames = list(self._engine_frames)
                intervals = sorted((b[1] - a[1]) / 1e6 for a, b in zip(frames, frames[1:]))
                return {
                    "window_frames": len(frames),
                    "fps": 1000 * len(intervals) / sum(intervals) if sum(intervals) > 0 else 0,
                    "p50_ms": _percentile(intervals, 50) if intervals else None,
                    "p95_ms": _percentile(intervals, 95) if intervals else None,
                    "p99_ms": _percentile(intervals, 99) if intervals else None,
                    # Engine frame interval on the bus (upper bound of UE GPU time; no GPU timer in the
                    # exporter yet), pump read latency, and measured encoder time.
                    "ue_gpu_ms": (_percentile(sorted(self._ue_gpu_ms), 50) if self._ue_gpu_ms
                                  else (_percentile(intervals, 50) if intervals else None)),
                    "ue_gpu_ms_source": "exporter_gpu_timer" if self._ue_gpu_ms else "engine_frame_interval",
                    "enhancer_gpu_ms": (0.0 if self.spec.mode == "off" or self.degraded_bypass
                                        else (_percentile(sorted(self._enhancer_gpu_ms), 50) if self._enhancer_gpu_ms else None)),
                    "live_enhanced_frames": self.live_enhanced_frames,
                    "enhancer_wall_ms": _percentile(sorted(self._enhancer_wall_ms), 50) if self._enhancer_wall_ms else None,
                    "bus_wait_ms": _percentile(sorted(self._bus_wait_ms), 50) if self._bus_wait_ms else None,
                    "encode_ms": None,
                    "dropped_frames": self.dropped_frames, "active_mode": self.spec.mode,
                    "degraded_bypass": self.degraded_bypass, "fallback_reason": self.fallback_reason,
                    "pc_generation": self.pc_generation, "renegotiations": self.peer_renegotiations,
                }
            items = list(self.samples)
            if not items:
                return {
                    "window_frames": 0,
                    "fps": 0.0,
                    "p50_ms": 0.0,
                    "p95_ms": 0.0,
                    "p99_ms": 0.0,
                    "ue_gpu_ms": 0.0,
                    "enhancer_gpu_ms": 0.0,
                    "bus_wait_ms": 0.0,
                    "encode_ms": 0.0,
                    "dropped_frames": self.dropped_frames,
                    "active_mode": "off" if self.degraded_bypass else self.spec.mode,
                    "degraded_bypass": self.degraded_bypass,
                    "fallback_reason": self.fallback_reason,
                    "pc_generation": self.pc_generation,
                    "renegotiations": self.peer_renegotiations,
                }
            totals = sorted(s.total_frame_ms for s in items)
            mean_total = sum(totals) / len(totals)
            fps = round(1000.0 / mean_total, 2) if mean_total > 0 else 0.0
            return {
                "window_frames": len(items),
                "fps": fps,
                "p50_ms": _percentile(totals, 50.0),
                "p95_ms": _percentile(totals, 95.0),
                "p99_ms": _percentile(totals, 99.0),
                "ue_gpu_ms": round(sum(s.ue_gpu_ms for s in items) / len(items), 4),
                "enhancer_gpu_ms": round(sum(s.enhancer_gpu_ms for s in items) / len(items), 4),
                "bus_wait_ms": round(sum(s.bus_wait_ms for s in items) / len(items), 4),
                "encode_ms": round(sum(s.encode_ms for s in items) / len(items), 4),
                "dropped_frames": self.dropped_frames,
                "active_mode": "off" if self.degraded_bypass else self.spec.mode,
                "degraded_bypass": self.degraded_bypass,
                "fallback_reason": self.fallback_reason,
                "pc_generation": self.pc_generation,
                "renegotiations": self.peer_renegotiations,
            }

    @property
    def shm_path(self) -> Path:
        if self._shm_path is None:
            raise RuntimeError("Session has no shared Frame Bus")
        return self._shm_path

    def mark_sealing_and_close(self) -> None:
        with self._lock:
            self.sealing = True
            self.cooldown_until = float("inf")
            if self._shm_mmap is not None:
                self._shm_mmap.close()
                self._shm_mmap = None
            if self._shm_file is not None:
                self._shm_file.close()
                self._shm_file = None
            if self._shm_path is not None and self._shm_path.exists():
                try:
                    self._shm_path.unlink()
                except OSError:
                    pass
