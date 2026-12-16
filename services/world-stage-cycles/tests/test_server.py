import hashlib
import json
import os
import sys
import tempfile
import textwrap
import time
import unittest
from pathlib import Path

HERE = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(HERE))


def _sha(b: bytes) -> str:
    return hashlib.sha256(b).hexdigest()


class ServerTest(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        ws = Path(self.tmp.name)
        self.pkg_id = "a" * 32
        pkg = ws / "stage-cook-inputs" / self.pkg_id
        (pkg / "rig").mkdir(parents=True)
        (pkg / "backdrop").mkdir()
        self.glb = b"glTF-fake"
        (pkg / "backdrop" / "scene.glb").write_bytes(self.glb)
        rig = {"backdrop": {"scene_glb": {"path": "backdrop/scene.glb", "sha256": _sha(self.glb)}}, "lights": []}
        self.rig_bytes = json.dumps(rig).encode()
        (pkg / "rig" / "stage_rig.json").write_bytes(self.rig_bytes)
        fake = ws / "fake_blender.py"
        fake.write_text(textwrap.dedent("""
            import json, sys
            from pathlib import Path
            job = json.loads(Path(sys.argv[-1]).read_text())
            out = Path(job["out_dir"])
            (out / "receipt.json").write_text(json.dumps({"renderer": "fake", "samples": job["samples"]}))
            (out / "progress.json").write_text(json.dumps({"state": "done", "frames_done": 1, "frame_count": 1}))
        """))
        os.environ["WORLD_STAGE_WORKSPACE"] = str(ws)
        os.environ["WORLD_STAGE_REPLAY_TOKEN"] = ""
        os.environ.pop("WORLD_STAGE_CYCLES_ALLOW_PREVIEW_SAMPLES", None)
        import importlib
        import server
        self.srv = importlib.reload(server)
        # Fake Blender: the real CLI is "blender --background ... --python render_take.py -- job.json".
        launcher = ws / "blender"
        launcher.write_text(f"#!/bin/sh\nexec {sys.executable} {fake} \"$@\"\n")
        launcher.chmod(0o755)
        self.srv.BLENDER = str(launcher)
        self.ws = ws

    def tearDown(self):
        self.tmp.cleanup()

    def _take(self, **over):
        take = {"look_reproducibility": "l2_raw_cycles", "frame_count": 1,
                "provenance": {"stage_rig_sha256": _sha(self.rig_bytes), "scene_glb_sha256": _sha(self.glb)}}
        take.update(over)
        return take

    def test_identity_uses_pod_scoped_container_id(self):
        os.environ["POD_UID"] = "11111111-2222-3333-4444-555555555555"
        ident = self.srv.identity()
        self.assertEqual(ident["protocol_version"], "stage-cycles/v1")
        self.assertEqual(ident["container_id"], "pod-11111111-2222-3333-4444-555555555555-cycles")

    def test_rejects_preview_samples_and_digest_mismatch(self):
        code, doc = self.srv.start_job({"job_id": "rpl_" + "b" * 32, "pkg_id": self.pkg_id, "look": "l2_raw_cycles",
                                        "take_log": self._take(), "samples": 64})
        self.assertEqual((code, doc["code"]), (422, "INVALID_ARGUMENT"))
        bad = self._take(provenance={"stage_rig_sha256": "0" * 64, "scene_glb_sha256": _sha(self.glb)})
        code, doc = self.srv.start_job({"job_id": "rpl_" + "b" * 32, "pkg_id": self.pkg_id, "look": "l2_raw_cycles", "take_log": bad})
        self.assertEqual((code, doc["code"]), (409, "TAKE_PACKAGE_MISMATCH"))
        code, doc = self.srv.start_job({"job_id": "rpl_" + "b" * 32, "pkg_id": self.pkg_id, "look": "l2_cycles_plus_dlss5",
                                        "take_log": self._take()})
        self.assertEqual((code, doc["code"]), (422, "LOOK_REPRODUCIBILITY_MISMATCH"))

    def test_plus_requires_a_full_enhancer_track(self):
        take = self._take(look_reproducibility="l2_cycles_plus_dlss5", frame_count=2)
        req = {"job_id": "rpl_" + "f" * 32, "pkg_id": self.pkg_id, "look": "l2_cycles_plus_dlss5", "take_log": take}
        code, doc = self.srv.start_job(req)
        self.assertEqual((code, doc["field"]), (422, "enhancer_track"))
        entry = {"frame_id": 0, "enabled": True, "preset": "honest_tench", "passes": 2, "intensity": 0.85, "local_tone": 0.0,
                 "local_structure": 0.5, "history_reset": 1}
        code, doc = self.srv.start_job(dict(req, enhancer_track=[entry]))
        self.assertEqual(code, 422, "one entry for two frames")
        second = dict(entry, frame_id=1, history_reset=0, passes=3)
        code, doc = self.srv.start_job(dict(req, enhancer_track=[entry, second]))
        self.assertEqual(code, 422, "passes must be 1|2")
        off = [dict(entry, enabled=False), dict(entry, frame_id=1, enabled=False, history_reset=0)]
        self.assertIn("no frame", self.srv._validate_track(off, 2))
        ok = [entry, dict(entry, frame_id=1, history_reset=0)]
        self.assertEqual(self.srv._validate_track(ok, 2), "")

    def test_rejects_package_path_escape(self):
        code, doc = self.srv.start_job({"job_id": "rpl_" + "c" * 32, "pkg_id": "../" + "a" * 29, "look": "l2_raw_cycles", "take_log": self._take()})
        self.assertEqual(code, 400)

    @unittest.skipIf(os.name == "nt" or (hasattr(os, "geteuid") and os.geteuid() == 0), "POSIX permissions, non-root")
    def test_unwritable_workspace_is_a_409(self):
        (self.ws / "stage_replays").mkdir()
        (self.ws / "stage_replays").chmod(0o555)
        try:
            code, doc = self.srv.start_job({"job_id": "rpl_" + "e" * 32, "pkg_id": self.pkg_id, "look": "l2_raw_cycles", "take_log": self._take()})
            self.assertEqual((code, doc["code"]), (409, "WORKSPACE_UNWRITABLE"))
        finally:
            (self.ws / "stage_replays").chmod(0o755)

    @unittest.skipIf(os.name == "nt", "POSIX launcher script")
    def test_runs_job_and_reports_receipt(self):
        job_id = "rpl_" + "d" * 32
        code, _ = self.srv.start_job({"job_id": job_id, "pkg_id": self.pkg_id, "look": "l2_raw_cycles", "take_log": self._take()})
        self.assertEqual(code, 202)
        for _ in range(100):
            view = self.srv._job_view(job_id)
            if view.get("state") in ("done", "failed") and self.srv._active["job_id"] is None:
                break
            time.sleep(0.05)
        self.assertEqual(view["state"], "done", view)
        self.assertEqual(view["receipt"]["samples"], 4096)
        again, view2 = self.srv.start_job({"job_id": job_id, "pkg_id": self.pkg_id, "look": "l2_raw_cycles", "take_log": self._take()})
        self.assertEqual((again, view2["state"]), (200, "done"))


if __name__ == "__main__":
    unittest.main()
