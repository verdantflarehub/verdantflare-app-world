"""Reproduce the UE 16^3 grading table from Blender 4.5's bundled OCIO config.

Run with Python, numpy and opencolorio 2.6.0. The input shaper is a fixed
linear gain of 1/8 before UE's sRGB-encoded LUT lookup, undone here.
"""
import sys
from pathlib import Path
import numpy as np
import PyOpenColorIO as ocio


def bake(config):
    transform = ocio.LookTransform(src="Linear Rec.709", dst="AgX Base sRGB",
                                   looks="AgX - Medium High Contrast")
    cpu = ocio.Config.CreateFromFile(str(config)).getProcessor(transform).getDefaultCPUProcessor()
    g, b, r = np.indices((16, 16, 16))
    code = np.stack([r, g, b], axis=-1).astype(np.float32).reshape(-1, 3) / 15
    lin = np.where(code <= .04045, code / 12.92, ((code + .055) / 1.055)**2.4) * 8
    cpu.applyRGB(lin)
    return np.rint(np.clip(lin, 0, 1)*255).astype(np.uint8)


if __name__ == "__main__":
    pixels = bake(sys.argv[1])
    Path(sys.argv[2]).write_bytes(b"".join(row.tobytes().hex().encode()+b"\n"
                                           for row in pixels.reshape(-1, 16, 3)))
