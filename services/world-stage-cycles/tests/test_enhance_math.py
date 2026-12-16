import math
import struct
import sys
import unittest
from pathlib import Path

import numpy as np

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
import enhance_math as em  # noqa: E402


def _camera(pos, yaw_deg=0.0, lens=24.0, sensor=36.0):
    """Blender camera looking along +Y (world, Z up) rotated by yaw about Z."""
    # Camera local axes: x right, y up, z backwards. Looking along +Y means -z = +Y.
    yaw = math.radians(yaw_deg)
    fwd = np.array([-math.sin(yaw), math.cos(yaw), 0.0])
    up = np.array([0.0, 0.0, 1.0])
    right = np.cross(fwd, up)
    m = np.eye(4)
    m[:3, 0], m[:3, 1], m[:3, 2], m[:3, 3] = right, up, -fwd, pos
    return {"matrix_world": m.tolist(), "lens_mm": lens, "sensor_width_mm": sensor, "sensor_fit": "HORIZONTAL", "shift_x": 0.0, "shift_y": 0.0}


class VelocityCodecTest(unittest.TestCase):
    def test_round_trip_through_the_daemon_decode(self):
        rng = np.random.default_rng(1)
        mv = rng.uniform(-300, 300, size=(64, 64, 2))
        mv[0, :4] = [[0, 0], [0.01, -0.01], [1919, 0], [-1919, 1079]]
        back = em.decode_ue_velocity(em.encode_ue_velocity(mv))
        err = np.abs(back - mv)
        self.assertLess(float(err.max()), 0.05 * max(1.0, float(np.abs(mv).max()) / 100))
        self.assertLess(float(np.abs(back[0, 0]).max()), 1e-3)

    def test_matches_the_daemon_lut_formula_exactly(self):
        # decodeUEVelocityComponent: v = e/65535*invDiv - 32767/65535*invDiv; v*|v|*0.5; x -> -v*W/2, y -> v*H/2
        e = np.array([1, 1000, 32767, 32768, 50000, 65535], dtype=np.uint16)
        inv = np.float32(1.0) / np.float32(0.499 * 0.5)
        v = e.astype(np.float32) / np.float32(65535.0) * inv - np.float32(32767.0) / np.float32(65535.0) * inv
        np.testing.assert_allclose(em.decode_ue_velocity_component(e), v * np.abs(v) * 0.5, rtol=1e-6, atol=1e-9)

    def test_zero_motion_is_written_not_unwritten(self):
        packed = em.encode_ue_velocity(np.zeros((2, 2, 2)))
        self.assertTrue(((packed & 0xFFFF) != 0).all())

    def test_packs_x_low_y_high_like_rg16(self):
        packed = int(em.encode_ue_velocity(np.array([[[10.0, -20.0]]]))[0, 0])
        lo, hi = struct.unpack("<HH", struct.pack("<I", packed))
        self.assertAlmostEqual(float(-em.decode_ue_velocity_component(np.array([lo], np.uint16))[0] * 0.5 * em.W), 10.0, delta=0.05)
        self.assertAlmostEqual(float(em.decode_ue_velocity_component(np.array([hi], np.uint16))[0] * 0.5 * em.H), -20.0, delta=0.05)


class GeometryTest(unittest.TestCase):
    def setUp(self):
        h, w = 9, 16
        self.cam = em.Camera(_camera([0, 0, 1.5]), width=w, height=h)
        # A wall 5 m ahead, filling the view: positions for each pixel center.
        ys, xs = np.mgrid[0:h, 0:w] + 0.5
        z = 5.0
        cx = (xs - w / 2) / self.cam.focal_px * z
        cy = -(ys - h / 2) / self.cam.focal_px * z
        self.pos = np.stack([cx, np.full_like(cx, z), 1.5 + cy], -1)
        self.sky = np.zeros((h, w), dtype=bool)
        self.sky[0, 0] = True
        self.w, self.h = w, h

    def test_projection_returns_pixel_centers(self):
        px = self.cam.project(self.pos)
        ys, xs = np.mgrid[0:self.h, 0:self.w] + 0.5
        np.testing.assert_allclose(px[..., 0], xs, atol=1e-9)
        np.testing.assert_allclose(px[..., 1], ys, atol=1e-9)

    def test_planar_depth_and_reverse_z(self):
        z = self.cam.planar_depth(self.pos)
        np.testing.assert_allclose(z, 5.0, atol=1e-9)
        d = em.device_depth(z, self.sky, 0.1)
        self.assertEqual(float(d[0, 0]), 0.0)
        self.assertAlmostEqual(float(d[1, 1]), 0.02, places=6)

    def test_reprojected_motion_for_a_sideways_move(self):
        prev = em.Camera(_camera([-0.5, 0, 1.5]), width=self.w, height=self.h)
        mv, valid = em.reprojected_motion(self.pos, self.sky, self.cam, prev)
        # The camera moved +0.5 m right, so a point was further right in the previous frame: prev - cur x > 0.
        expect = 0.5 / 5.0 * self.cam.focal_px
        self.assertFalse(valid[0, 0])
        np.testing.assert_allclose(mv[valid][:, 0], expect, atol=1e-9)
        np.testing.assert_allclose(mv[valid][:, 1], 0.0, atol=1e-9)

    def test_calibration_picks_the_matching_vector_reading(self):
        prev = em.Camera(_camera([-0.5, 0, 1.5], yaw_deg=2.0), width=self.w, height=self.h)
        ref, valid = em.reprojected_motion(self.pos, self.sky, self.cam, prev)
        # Synthesize a Vector pass whose ZW (y up) holds cur - prev.
        vec = np.zeros((self.h, self.w, 4))
        vec[..., 2], vec[..., 3] = -ref[..., 0], ref[..., 1]
        best, scores = em.calibrate_vector_convention(vec, ref, valid)
        self.assertEqual(best, "zw_cur_minus_prev")
        self.assertLess(scores[best]["median_px"], 1e-9)


if __name__ == "__main__":
    unittest.main()
