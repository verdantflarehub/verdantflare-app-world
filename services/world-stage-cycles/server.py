"""world-stage-cycles: leased L2 Cycles render worker (stdlib only; runs on Blender's bundled Python).

The Pod is scaled 0 -> 1 by the operator engine against a :5056 lease held by world-stage-ue5,
reports its identity for bind-target, renders one Take at a time with Blender in background mode,
and is scaled back to 0 (container_exited reclaim). Inputs and outputs live on the shared
/workspace volume: the staged set package under stage-cook-inputs/<pkg_id>/ and the job directory
under stage_replays/<job_id>/cycles/. The plus branch (l2_cycles_plus_dlss5) then runs
enhance_take.py in the same Pod and lease: the L1 NGX daemon over the Cycles frames (A19).
"""
from __future__ import annotations

import hashlib
import json
import os
import re
import signal
import subprocess
import sys
import threading
import time
from http import HTTPStatus
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path

PROTOCOL = "stage-cycles/v1"
CONTAINER_NAME = os.environ.get("CONTAINER_NAME", "cycles")
WORKSPACE = Path(os.environ.get("WORLD_STAGE_WORKSPACE", "/workspace"))
BLENDER = os.environ.get("BLENDER_BIN", "/opt/blender/blender")
HERE = Path(__file__).resolve().parent
JOB_RE = re.compile(r"^rpl_[0-9a-f]{32}$")
PKG_RE = re.compile(r"^[0-9a-f]{32}$")
HEX64 = re.compile(r"^[0-9a-f]{64}$")
MAX_BODY = 32 << 20

_lock = threading.Lock()
_jobs: dict[str, dict] = {}
_active: dict = {"job_id": None, "proc": None}


def _token() -> str:
    return os.environ.get("WORLD_STAGE_REPLAY_TOKEN", "").strip()


def _sha256(path: Path) -> str:
    h = hashlib.sha256()
    with path.open("rb") as f:
        for chunk in iter(lambda: f.read(1 << 20), b""):
            h.update(chunk)
    return h.hexdigest()


def _gpu_uuids() -> list[str]:
    try:
        out = subprocess.check_output(["nvidia-smi", "--query-gpu=uuid", "--format=csv,noheader"], text=True, timeout=5)
        return [l.strip() for l in out.splitlines() if l.strip()]
    except Exception:
        return []


def identity() -> dict:
    pod_uid = os.environ.get("POD_UID", "").strip()
    try:
        boot_id = Path("/proc/sys/kernel/random/boot_id").read_text(encoding="utf-8").strip()
    except OSError:
        boot_id = ""
    return {
        "protocol_version": PROTOCOL,
        "ready": os.environ.get("NVIDIA_VISIBLE_DEVICES", "").strip().lower() != "all",
        "node_uid": os.environ.get("NODE_UID", "").strip(),
        "pod_uid": pod_uid,
        # Pod-scoped id the node verifier resolves by pod UID + container name.
        "container_id": f"pod-{pod_uid}-{CONTAINER_NAME}" if pod_uid else "",
        "boot_id": boot_id,
        "gpu_uuids": _gpu_uuids(),
        "image_digest": os.environ.get("IMAGE_DIGEST", ""),
        "busy_job_id": _active["job_id"],
    }


def _safe_sub(root: Path, rel: str) -> Path:
    p = (root / rel).resolve()
    if root.resolve() not in p.parents and p != root.resolve():
        raise ValueError(f"path escapes {root}: {rel}")
    if p.is_symlink():
        raise ValueError(f"symlink refused: {rel}")
    return p


def _job_view(job_id: str) -> dict:
    rec = _jobs.get(job_id)
    if rec is None:
        out = WORKSPACE / "stage_replays" / job_id / "cycles"
        if not (out / "progress.json").is_file():
            return {}
        rec = {"job_id": job_id, "out_dir": str(out)}
    out = Path(rec["out_dir"])
    view = {"job_id": job_id, "state": rec.get("state", "unknown"), "exit_code": rec.get("exit_code")}
    try:
        view.update(json.loads((out / "progress.json").read_text(encoding="utf-8")))
    except (OSError, ValueError):
        pass
    if rec.get("error"):
        view["state"], view["error"] = "failed", rec["error"]
    if view.get("state") == "done":
        try:
            view["receipt"] = json.loads((out / "receipt.json").read_text(encoding="utf-8"))
        except (OSError, ValueError):
            view["state"], view["error"] = "failed", "receipt missing"
    return view


def start_job(body: dict) -> tuple[int, dict]:
    job_id, pkg_id, take = body.get("job_id", ""), body.get("pkg_id", ""), body.get("take_log")
    if not JOB_RE.match(job_id) or not PKG_RE.match(pkg_id) or not isinstance(take, dict):
        return 400, {"code": "INVALID_ARGUMENT"}
    look = body.get("look")
    if look not in ("l2_raw_cycles", "l2_cycles_plus_dlss5") or take.get("look_reproducibility") != look:
        return 422, {"code": "LOOK_REPRODUCIBILITY_MISMATCH"}
    track = body.get("enhancer_track")
    if look == "l2_cycles_plus_dlss5":
        err = _validate_track(track, int(take.get("frame_count", -1)))
        if err:
            return 422, {"code": "INVALID_ARGUMENT", "field": "enhancer_track", "message": err}
    else:
        track = None
    samples = int(body.get("samples", 4096))
    if samples != 4096 and os.environ.get("WORLD_STAGE_CYCLES_ALLOW_PREVIEW_SAMPLES") != "1":
        return 422, {"code": "INVALID_ARGUMENT", "field": "samples", "message": "L2 master renders at 4096 spp"}
    with _lock:
        if job_id in _jobs and _jobs[job_id].get("state") in ("running", "done"):
            return 200, _job_view(job_id)
        if _active["job_id"] and _active["job_id"] != job_id:
            return 409, {"code": "WORKER_BUSY", "job_id": _active["job_id"]}
        try:
            pkg = _safe_sub(WORKSPACE / "stage-cook-inputs", pkg_id)
            rig_path = _safe_sub(pkg, "rig/stage_rig.json")
            rig = json.loads(rig_path.read_text(encoding="utf-8"))
            prov = take.get("provenance") or {}
            if _sha256(rig_path) != prov.get("stage_rig_sha256"):
                return 409, {"code": "TAKE_PACKAGE_MISMATCH", "field": "stage_rig_sha256"}
            glb_ref = (rig.get("backdrop") or {}).get("scene_glb") or {}
            glb = _safe_sub(pkg, str(glb_ref.get("path", "backdrop/scene.glb")))
            if not HEX64.match(str(prov.get("scene_glb_sha256", ""))) or _sha256(glb) != prov["scene_glb_sha256"]:
                return 409, {"code": "TAKE_PACKAGE_MISMATCH", "field": "scene_glb_sha256"}
        except (OSError, ValueError) as exc:
            return 409, {"code": "PACKAGE_UNAVAILABLE", "message": str(exc)}
        out = WORKSPACE / "stage_replays" / job_id / "cycles"
        try:
            out.mkdir(parents=True, exist_ok=True)
        except OSError as exc:
            return 409, {"code": "WORKSPACE_UNWRITABLE", "message": f"{type(exc).__name__}: {exc}"}
        job_file = out / "job.json"
        job_file.write_text(json.dumps({"take_log": take, "rig_path": str(rig_path), "scene_glb_path": str(glb),
                                        "out_dir": str(out), "samples": samples, "look": look,
                                        "enhancer_track": track}), encoding="utf-8")
        log = (out / "blender.log").open("ab")
        proc = subprocess.Popen([BLENDER, "--background", "--factory-startup", "--disable-autoexec",
                                 "--python", str(HERE / "render_take.py"), "--", str(job_file)],
                                stdout=log, stderr=subprocess.STDOUT, start_new_session=True)
        _jobs[job_id] = {"job_id": job_id, "out_dir": str(out), "state": "running", "started_at": time.time()}
        _active.update(job_id=job_id, proc=proc)
        threading.Thread(target=_wait, args=(job_id, proc, log, job_file if track else None), daemon=True).start()
    return 202, _job_view(job_id)


def _validate_track(track, frame_count: int) -> str:
    if not isinstance(track, list) or len(track) != frame_count or frame_count < 1:
        return f"must list one entry per Take frame ({frame_count})"
    for i, e in enumerate(track):
        if not isinstance(e, dict) or e.get("frame_id") != i or e.get("passes") not in (1, 2):
            return f"entry {i} must carry frame_id {i} and passes 1|2"
        for k in ("intensity", "local_tone", "local_structure"):
            if not isinstance(e.get(k), (int, float)) or isinstance(e.get(k), bool):
                return f"entry {i} {k} must be a number"
        if not isinstance(e.get("enabled"), bool) or e.get("history_reset") not in (0, 1):
            return f"entry {i} needs enabled (bool) and history_reset 0|1"
    if not any(e["enabled"] for e in track):
        return "no frame is enhanced"
    return ""


def _wait(job_id: str, proc: subprocess.Popen, log, enhance_job: Path | None = None) -> None:
    code = proc.wait()
    if code == 0 and enhance_job is not None:
        with _lock:
            canceled = _jobs[job_id].get("error") == "canceled"
            if not canceled:
                proc = subprocess.Popen([sys.executable, str(HERE / "enhance_take.py"), str(enhance_job)],
                                        stdout=log, stderr=subprocess.STDOUT, start_new_session=True)
                _active.update(proc=proc)
        code = proc.wait() if not canceled else 1
        if code != 0:
            with _lock:
                if not _jobs[job_id].get("error"):
                    _jobs[job_id]["error"] = f"enhancement exited with {code}"
    log.close()
    with _lock:
        rec = _jobs[job_id]
        rec["exit_code"] = code
        rec["state"] = "done" if code == 0 else "failed"
        if code != 0 and not rec.get("error"):
            rec["error"] = f"blender exited with {code}"
        _active.update(job_id=None, proc=None)


def cancel_job(job_id: str) -> tuple[int, dict]:
    with _lock:
        proc = _active["proc"] if _active["job_id"] == job_id else None
        if proc is None:
            return 404, {"code": "NOT_RUNNING"}
        _jobs[job_id]["error"] = "canceled"
    os.killpg(proc.pid, signal.SIGTERM)
    return 202, {"job_id": job_id, "state": "canceling"}


class Handler(BaseHTTPRequestHandler):
    server_version = "world-stage-cycles"

    def log_message(self, fmt, *args):  # keep request logs terse
        sys.stderr.write("%s %s\n" % (self.command, self.path.split("?")[0]))

    def _send(self, code: int, doc: dict) -> None:
        raw = json.dumps(doc).encode()
        self.send_response(code)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(raw)))
        self.end_headers()
        self.wfile.write(raw)

    def _authorized(self) -> bool:
        tok = _token()
        if tok and self.headers.get("Authorization") != f"Bearer {tok}":
            self._send(403, {"code": "PERMISSION_DENIED"})
            return False
        return True

    def do_GET(self):
        path = self.path.split("?")[0]
        if path in ("/livez", "/readyz"):
            return self._send(200, {"ok": True})
        if not self._authorized():
            return None
        if path == "/internal/v1/stage/identity":
            return self._send(200, identity())
        m = re.fullmatch(r"/internal/v1/cycles/jobs/(rpl_[0-9a-f]{32})", path)
        if m:
            with _lock:
                view = _job_view(m.group(1))
            return self._send(200 if view else 404, view or {"code": "NOT_FOUND"})
        return self._send(404, {"code": "NOT_FOUND"})

    def do_POST(self):
        path = self.path.split("?")[0]
        if not self._authorized():
            return None
        n = int(self.headers.get("Content-Length") or 0)
        if n <= 0 or n > MAX_BODY:
            return self._send(413 if n > MAX_BODY else 400, {"code": "INVALID_BODY"})
        try:
            body = json.loads(self.rfile.read(n))
        except ValueError:
            return self._send(400, {"code": "INVALID_JSON"})
        if path == "/internal/v1/cycles/jobs":
            try:
                code, doc = start_job(body)
            except Exception as exc:  # never drop the connection without an answer
                code, doc = 500, {"code": "INTERNAL", "message": f"{type(exc).__name__}: {exc}"}
            return self._send(code, doc)
        m = re.fullmatch(r"/internal/v1/cycles/jobs/(rpl_[0-9a-f]{32})/cancel", path)
        if m:
            code, doc = cancel_job(m.group(1))
            return self._send(code, doc)
        return self._send(404, {"code": "NOT_FOUND"})


def main() -> None:
    srv = ThreadingHTTPServer(("0.0.0.0", int(os.environ.get("PORT", "8000"))), Handler)

    def _stop(*_):
        proc = _active.get("proc")
        if proc is not None:
            try:
                os.killpg(proc.pid, signal.SIGTERM)
            except ProcessLookupError:
                pass
        threading.Thread(target=srv.shutdown, daemon=True).start()

    signal.signal(signal.SIGTERM, _stop)
    srv.serve_forever()


if __name__ == "__main__":
    main()
