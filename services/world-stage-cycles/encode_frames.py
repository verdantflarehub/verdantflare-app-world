"""Encode a numbered PNG sequence into an H.264 master with Blender's VSE.

Used by render_take.py (Cycles frames) and, as a script, by enhance_take.py for the enhanced frames:
    blender -b --factory-startup -P encode_frames.py -- <frames_dir> <count> <fps> <out.mp4>
Frames are display-referred sRGB already, so the encode scene uses the Standard view transform.
"""
from __future__ import annotations

import hashlib
import sys
from pathlib import Path

import bpy  # type: ignore

WIDTH, HEIGHT = 1920, 1080


def _sha256(path: Path) -> str:
    h = hashlib.sha256()
    with path.open("rb") as f:
        for chunk in iter(lambda: f.read(1 << 20), b""):
            h.update(chunk)
    return h.hexdigest()


def encode_mp4(frames_dir: Path, n: int, fps: int, out: Path) -> dict:
    sc = bpy.data.scenes.new("encode")
    sc.render.resolution_x, sc.render.resolution_y, sc.render.resolution_percentage = WIDTH, HEIGHT, 100
    sc.render.fps = int(fps)
    sc.frame_start, sc.frame_end = 1, n
    # Frames are already display-referred AgX sRGB: do not tone-map them twice.
    sc.view_settings.view_transform = "Standard"
    sc.view_settings.look = "None"
    sc.sequence_editor_create()
    strips = getattr(sc.sequence_editor, "strips", None) or sc.sequence_editor.sequences
    first = frames_dir / "frame_0000.png"
    strip = strips.new_image(name="take", filepath=str(first), channel=1, frame_start=1)
    for i in range(1, n):
        strip.elements.append(f"frame_{i:04d}.png")
    strip.colorspace_settings.name = "sRGB"
    sc.render.image_settings.file_format = "FFMPEG"
    sc.render.ffmpeg.format = "MPEG4"
    sc.render.ffmpeg.codec = "H264"
    sc.render.ffmpeg.constant_rate_factor = "HIGH"
    sc.render.ffmpeg.ffmpeg_preset = "GOOD"
    sc.render.ffmpeg.audio_codec = "NONE"
    sc.render.filepath = str(out)
    sc.render.use_file_extension = False
    with bpy.context.temp_override(scene=sc):
        bpy.ops.render.render(animation=True, scene=sc.name)
    return {"path": out.name, "bytes": out.stat().st_size, "sha256": _sha256(out)}


if __name__ == "__main__":
    argv = sys.argv[sys.argv.index("--") + 1:] if "--" in sys.argv else []
    if len(argv) != 4:
        raise SystemExit("usage: blender -b -P encode_frames.py -- <frames_dir> <count> <fps> <out.mp4>")
    encode_mp4(Path(argv[0]), int(argv[1]), int(argv[2]), Path(argv[3]))
