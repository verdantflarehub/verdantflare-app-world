"""L2 plus branch: enhance the Cycles frames with the L1 NGX daemon inside the same leased Pod (A19).

Run with Blender's bundled Python (numpy + OpenImageIO) after render_take.py reached "rendered":
    vf-blender-python enhance_take.py job.json
Per frame it sends the AgX PNG (RGBA8), reverse-Z device depth derived from the Position pass and
the Vector-pass motion re-encoded as UE velocity to dlss5_stream_daemon (V3, same header as L1 E1),
with passes / intensity / local tone / local structure / history reset from the Take's enhancer
track. Raw Cycles frames are kept; enhanced frames go to plus_frames/ and master_plus.mp4.
A missing NGX runtime fails the job (never a silent raw-Cycles "plus").
"""
from __future__ import annotations

import hashlib
import json
import os
import shutil
import socket
import struct
import subprocess
import sys
import time
from pathlib import Path

import numpy as np

HERE = Path(__file__).resolve().parent
sys.path.insert(0, str(HERE))
import enhance_math as em  # noqa: E402

V3_MAGIC = 0x33444656  # "VFD3": color + depth + raw UE velocity
PORT = int(os.environ.get("DLSS5_DAEMON_PORT", "19502"))
NGX_ROOT = Path(os.environ.get("DLSS5_NGX_ROOT", "/host_data/models/dlss5-nr"))
DAEMON_EXE = Path(os.environ.get("DLSS5_DAEMON_EXE", str(HERE / "dlss5-daemon" / "dlss5_stream_daemon.exe")))
WINE_ROOTS = (Path("/opt/vf-wine-stage/proton_files/bin"), Path("/opt/proton_files/bin"))
WINE_LIBS = Path("/usr/lib/x86_64-linux-gnu/nvidia/wine")
BLENDER = os.environ.get("BLENDER_BIN", "/opt/blender/blender")
# A static scene's Vector pass must agree with the Position reprojection.
MV_MEDIAN_TOL_PX = 0.25
MV_CALIBRATE_MIN_PX = 1.0


class EnhancerUnavailable(RuntimeError):
    pass


def _write_json(path: Path, doc: dict) -> None:
    tmp = path.with_suffix(".tmp")
    tmp.write_text(json.dumps(doc, indent=1), encoding="utf-8")
    os.replace(tmp, path)


def _sha256(path: Path) -> str:
    h = hashlib.sha256()
    with path.open("rb") as f:
        for chunk in iter(lambda: f.read(1 << 20), b""):
            h.update(chunk)
    return h.hexdigest()


def _recv_exact(sock: socket.socket, n: int) -> bytes:
    buf = bytearray()
    while len(buf) < n:
        chunk = sock.recv(min(1 << 20, n - len(buf)))
        if not chunk:
            raise ConnectionError("daemon closed the connection")
        buf.extend(chunk)
    return bytes(buf)


def v3_header(entry: dict, has_depth: bool, has_mv: bool, reset: int) -> bytes:
    passes = int(entry["passes"])
    return struct.pack("<IIIIIfffIIIII", V3_MAGIC, em.W, em.H, passes, 1, float(entry["intensity"]), float(entry["local_tone"]),
                       float(entry["local_structure"]), int(reset), 1 if passes == 2 else 0, 1 if has_depth else 0,
                       1 if has_mv else 0, 1 if has_mv else 0)


def enhance_frame(sock: socket.socket, rgba: np.ndarray, depth: np.ndarray, motion: np.ndarray, entry: dict, reset: int) -> tuple[np.ndarray, float]:
    sock.sendall(v3_header(entry, True, True, reset))
    sock.sendall(memoryview(np.ascontiguousarray(rgba, dtype=np.uint8)).cast("B"))
    sock.sendall(memoryview(np.ascontiguousarray(depth, dtype=np.float32)).cast("B"))
    sock.sendall(memoryview(np.ascontiguousarray(motion, dtype=np.uint32)).cast("B"))
    gpu_ms, status = struct.unpack("<fI", _recv_exact(sock, 8))
    if status != 0:
        raise RuntimeError(f"NGX_EVAL_ERROR status=0x{status:08X}")
    out = np.frombuffer(_recv_exact(sock, em.W * em.H * 4), dtype=np.uint8).reshape((em.H, em.W, 4))
    return out, float(gpu_ms)


class Daemon:
    """dlss5_stream_daemon under Proton + Xvfb, launched like the L1 runtime does."""

    def __init__(self, workdir: Path, log_path: Path):
        self.prefix = workdir / "wine"
        self.log_path = log_path
        self.proc: subprocess.Popen | None = None
        self.xvfb: subprocess.Popen | None = None
        self.wineserver: Path | None = None

    def start(self, timeout_s: float = 240.0) -> dict:
        wine = next((r / "wine" for r in WINE_ROOTS if (r / "wine").is_file()), None)
        missing = [str(p) for p in (NGX_ROOT / "nvngx_dlssnr.dll", DAEMON_EXE) if not p.is_file()]
        if wine is None:
            missing.append("proton wine")
        if missing:
            raise EnhancerUnavailable("missing " + ", ".join(missing))
        self.wineserver = wine.parent / "wineserver"
        bin_dir, home = Path(f"{self.prefix}-bin"), Path(f"{self.prefix}-home")
        for d in (bin_dir, home, self.prefix):
            d.mkdir(parents=True, exist_ok=True)
        for src in (NGX_ROOT / "nvngx_dlssnr.dll", NGX_ROOT / "nvngx.dll", WINE_LIBS / "nvngx.dll", WINE_LIBS / "_nvngx.dll"):
            if src.is_file() and not (bin_dir / src.name).is_file():
                shutil.copy2(src, bin_dir / src.name)
        shutil.copy2(DAEMON_EXE, bin_dir / DAEMON_EXE.name)
        try:  # the daemon's fallback load path, as the L1 runtime stages it
            work_rt = Path("/work/runtime")
            work_rt.mkdir(parents=True, exist_ok=True)
            shutil.copy2(NGX_ROOT / "nvngx_dlssnr.dll", work_rt / "nvngx_dlssnr.dll")
        except OSError:
            pass
        self.setup = {"script": None, "exit_code": None}
        for setup in (Path("/work/setup_prefix.sh"), Path("/opt/vf-wine-stage/setup_prefix.sh")):
            if setup.is_file():
                self.setup["script"] = str(setup)
                if not (self.prefix / "system.reg").is_file():
                    with self.log_path.with_name("wine-setup.log").open("ab") as slog:
                        res = subprocess.run(["/bin/bash", str(setup), str(self.prefix)], stdout=slog, stderr=subprocess.STDOUT,
                                             timeout=180, check=False, env=dict(os.environ, HOME=str(home)))
                    self.setup["exit_code"] = res.returncode
                break
        Path("/tmp/.X99-lock").unlink(missing_ok=True)
        self.xvfb = subprocess.Popen(["Xvfb", ":99", "-noreset", "-screen", "0", "1280x720x24", "-nolisten", "tcp"],
                                     stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        time.sleep(0.5)
        env = dict(os.environ)
        env.update({"DISPLAY": ":99", "WINEPREFIX": str(self.prefix), "HOME": str(home), "WINEDEBUG": "-all",
                    "WINEDLLOVERRIDES": "vulkan-1=n,b;nvapi64=n,b;dxgi=n,b;d3d11=n,b;d3d12=n,b;nvcuda=n,b",
                    "DXVK_ENABLE_NVAPI": "1", "GATE_W": str(em.W), "GATE_H": str(em.H), "DAEMON_PORT": str(PORT)})
        log = self.log_path.open("ab")
        self.proc = subprocess.Popen([str(wine), str(bin_dir / DAEMON_EXE.name)], env=env, stdout=log, stderr=subprocess.STDOUT,
                                     stdin=subprocess.DEVNULL, start_new_session=True)
        deadline = time.time() + timeout_s
        while time.time() < deadline:
            if self.proc.poll() is not None:
                raise EnhancerUnavailable(f"daemon exited with {self.proc.returncode} before listening (prefix setup {self.setup})")
            try:
                with socket.create_connection(("127.0.0.1", PORT), timeout=1.0):
                    return {"daemon_sha256": _sha256(DAEMON_EXE), "ngx_dll_sha256": _sha256(NGX_ROOT / "nvngx_dlssnr.dll"),
                            "wine": str(wine), "port": PORT, "prefix_setup": self.setup}
            except OSError:
                time.sleep(1.0)
        raise EnhancerUnavailable(f"daemon did not listen within {timeout_s:.0f} s")

    def stop(self) -> None:
        if self.proc is not None and self.proc.poll() is None:
            self.proc.terminate()
            try:
                self.proc.wait(timeout=10)
            except subprocess.TimeoutExpired:
                self.proc.kill()
        if self.wineserver is not None and self.wineserver.is_file():
            env = dict(os.environ, WINEPREFIX=str(self.prefix))
            subprocess.run([str(self.wineserver), "-k"], env=env, timeout=10, check=False,
                           stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        if self.xvfb is not None and self.xvfb.poll() is None:
            self.xvfb.terminate()


def _read_exr(path: Path) -> dict[str, np.ndarray]:
    import OpenImageIO as oiio  # type: ignore

    inp = oiio.ImageInput.open(str(path))
    if inp is None:
        raise RuntimeError(f"cannot open {path.name}: {oiio.geterror()}")
    try:
        spec = inp.spec()
        names = list(spec.channelnames)
        px = inp.read_image(0, 0, 0, spec.nchannels, "float")
    finally:
        inp.close()
    px = np.asarray(px).reshape(spec.height, spec.width, spec.nchannels)

    def layer(prefix: str, suffix_sets: tuple[tuple[str, ...], ...]) -> np.ndarray:
        for suffixes in suffix_sets:
            idx = [names.index(f"{prefix}.{s}") for s in suffixes if f"{prefix}.{s}" in names]
            if len(idx) == len(suffixes):
                return px[..., idx]
        raise RuntimeError(f"{path.name}: layer {prefix} not found in {names}")

    depth_ch = [i for i, n in enumerate(names) if n.startswith("Depth.")]
    if len(depth_ch) != 1:
        raise RuntimeError(f"{path.name}: expected one Depth channel in {names}")
    return {"depth": px[..., depth_ch[0]],
            "vector": layer("Vector", (("X", "Y", "Z", "W"), ("R", "G", "B", "A"))),
            "position": layer("Position", (("X", "Y", "Z"), ("R", "G", "B")))}


def _read_rgba(path: Path) -> np.ndarray:
    import OpenImageIO as oiio  # type: ignore

    inp = oiio.ImageInput.open(str(path))
    if inp is None:
        raise RuntimeError(f"cannot open {path.name}: {oiio.geterror()}")
    try:
        spec = inp.spec()
        px = np.asarray(inp.read_image(0, 0, 0, spec.nchannels, "uint8")).reshape(spec.height, spec.width, spec.nchannels)
    finally:
        inp.close()
    if (spec.width, spec.height) != (em.W, em.H) or spec.nchannels < 3:
        raise RuntimeError(f"{path.name}: unexpected frame {spec.width}x{spec.height}x{spec.nchannels}")
    rgba = np.full((em.H, em.W, 4), 255, dtype=np.uint8)
    rgba[..., :3] = px[..., :3]
    return rgba


def _write_png(path: Path, rgba: np.ndarray) -> None:
    import OpenImageIO as oiio  # type: ignore

    out = oiio.ImageOutput.create(str(path))
    if out is None or not out.open(str(path), oiio.ImageSpec(em.W, em.H, 3, "uint8")):
        raise RuntimeError(f"cannot write {path.name}")
    try:
        out.write_image(np.ascontiguousarray(rgba[..., :3]))
    finally:
        out.close()


def main() -> None:
    job_path = Path(sys.argv[1])
    job = json.loads(job_path.read_text(encoding="utf-8"))
    out_dir = Path(job["out_dir"])
    take, track = job["take_log"], job.get("enhancer_track") or []
    receipt = json.loads((out_dir / "receipt.json").read_text(encoding="utf-8"))
    frames = receipt["frames"]
    n = len(frames)
    if len(track) != n:
        raise RuntimeError(f"enhancer_track has {len(track)} entries for {n} frames")
    cam_track = take.get("camera_track") or []
    plus_dir = out_dir / "plus_frames"
    plus_dir.mkdir(parents=True, exist_ok=True)
    progress = json.loads((out_dir / "progress.json").read_text(encoding="utf-8"))
    progress.update(state="enhancing", enhanced_done=0)
    _write_json(out_dir / "progress.json", progress)

    t0 = time.time()
    daemon = Daemon(Path("/tmp") / f"vf-cycles-{job_path.parent.parent.name}", out_dir / "dlss5-daemon.log")
    runtime = daemon.start()
    per_frame, convention, calibration, fresh = [], None, None, True
    try:
        with socket.create_connection(("127.0.0.1", PORT), timeout=120.0) as sock:
            sock.setsockopt(socket.IPPROTO_TCP, socket.TCP_NODELAY, 1)
            prev_cam = None
            for idx, f in enumerate(frames):
                entry = track[idx]
                cam = em.Camera(f["camera"])
                dst = plus_dir / f"frame_{idx:04d}.png"
                if not entry.get("enabled", False):
                    # L1 showed the un-enhanced frame here: keep the Cycles frame and restart history next time.
                    shutil.copy2(out_dir / "frames" / f["png"], dst)
                    per_frame.append({"index": idx, "frame_id": f["frame_id"], "enabled": False, "png": dst.name, "sha256": _sha256(dst)})
                    fresh, prev_cam = True, cam
                    continue
                exr = _read_exr(out_dir / "exr" / f["exr"])
                sky = ~np.isfinite(exr["depth"]) | (exr["depth"] >= em.SKY_Z_M)
                near = float((cam_track[idx] if idx < len(cam_track) else {}).get("clip_near_m", 0.1))
                depth = em.device_depth(cam.planar_depth(exr["position"]), sky, near)
                reset = 1 if (fresh or int(entry.get("history_reset", 0)) or (idx < len(cam_track) and cam_track[idx].get("history_reset"))) else 0
                check = None
                if prev_cam is not None and not reset:
                    ref, valid = em.reprojected_motion(exr["position"], sky, cam, prev_cam)
                    moving = valid & (np.linalg.norm(ref, axis=-1) >= MV_CALIBRATE_MIN_PX)
                    if convention is None and moving.sum() > 1000:
                        convention, calibration = em.calibrate_vector_convention(exr["vector"], ref, valid)
                    use = convention or "xy_prev_minus_cur"
                    mv = em.VECTOR_CONVENTIONS[use](exr["vector"])
                    check = em.motion_error(mv, ref, valid)
                    if convention is not None and check["median_px"] > MV_MEDIAN_TOL_PX:
                        raise RuntimeError(f"Vector pass disagrees with reprojection at frame {idx}: {check}")
                else:
                    mv = np.zeros((em.H, em.W, 2), dtype=np.float64)
                motion = em.encode_ue_velocity(np.where(sky[..., None], 0.0, mv))
                rgba = _read_rgba(out_dir / "frames" / f["png"])
                out, gpu_ms = enhance_frame(sock, rgba, depth, motion, entry, reset)
                _write_png(dst, out)
                per_frame.append({"index": idx, "frame_id": f["frame_id"], "enabled": True, "passes": int(entry["passes"]),
                                  "intensity": float(entry["intensity"]), "local_tone": float(entry["local_tone"]),
                                  "local_structure": float(entry["local_structure"]), "history_reset": reset, "ngx_status": 0,
                                  "gpu_ms": round(gpu_ms, 3), "near_m": near, "sky_fraction": round(float(sky.mean()), 6),
                                  "mv_check": check, "png": dst.name, "sha256": _sha256(dst)})
                fresh, prev_cam = False, cam
                progress.update(enhanced_done=idx + 1)
                _write_json(out_dir / "progress.json", progress)
    finally:
        daemon.stop()

    progress.update(state="encoding_plus")
    _write_json(out_dir / "progress.json", progress)
    master = out_dir / "master_plus.mp4"
    subprocess.run([BLENDER, "--background", "--factory-startup", "--disable-autoexec", "--python", str(HERE / "encode_frames.py"),
                    "--", str(plus_dir), str(n), str(int(take.get("fps", 24))), str(master)], check=True,
                   stdout=subprocess.DEVNULL, stderr=subprocess.STDOUT)
    receipt["enhancement"] = {
        "engine": "dlss5_stream_daemon", "protocol": "VFD3", "preset": "honest_tench", "purpose": "display_only",
        "depth": "reverse_z_device near/planar_z from Position", "motion": "Cycles Vector pass as UE GBufferVelocity (gamma)",
        "vector_convention": convention or "no_motion_observed", "vector_calibration": calibration, "runtime": runtime,
        "frames": per_frame, "video": {"path": master.name, "bytes": master.stat().st_size, "sha256": _sha256(master)},
        "elapsed_s": round(time.time() - t0, 3),
    }
    _write_json(out_dir / "receipt.json", receipt)
    progress.update(state="done")
    _write_json(out_dir / "progress.json", progress)


if __name__ == "__main__":
    try:
        main()
    except Exception as exc:
        try:
            out = Path(json.loads(Path(sys.argv[1]).read_text(encoding="utf-8"))["out_dir"])
            code = "ENHANCER_UNAVAILABLE" if isinstance(exc, EnhancerUnavailable) else "ENHANCE_FAILED"
            _write_json(out / "progress.json", {"state": "failed", "error": f"{code}: {type(exc).__name__}: {exc}"})
        finally:
            raise
