import math
import sys
import unittest
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
import take_math as tm  # noqa: E402


class TakeMathTest(unittest.TestCase):
    def test_position_y_up_to_z_up(self):
        self.assertEqual(tm.gltf_to_blender_position([1.0, 2.0, 3.0]), (1.0, -3.0, 2.0))

    def test_identity_camera_looks_along_blender_plus_y(self):
        q = tm.gltf_xyzw_to_blender_wxyz([0, 0, 0, 1])
        fwd = tm.rotate_vec_wxyz(q, (0.0, 0.0, -1.0))
        up = tm.rotate_vec_wxyz(q, (0.0, 1.0, 0.0))
        # glTF forward -Z maps to Blender +Y, glTF up +Y maps to Blender +Z.
        for a, b in zip(fwd, (0.0, 1.0, 0.0)):
            self.assertAlmostEqual(a, b, places=9)
        for a, b in zip(up, (0.0, 0.0, 1.0)):
            self.assertAlmostEqual(a, b, places=9)

    def test_orientation_matches_position_mapping(self):
        # A glTF yaw of 90 deg about +Y turns forward (-Z) into -X; Blender must agree after mapping.
        s = math.sqrt(0.5)
        q = tm.gltf_xyzw_to_blender_wxyz([0.0, s, 0.0, s])
        fwd = tm.rotate_vec_wxyz(q, (0.0, 0.0, -1.0))
        expect = tm.gltf_to_blender_position([-1.0, 0.0, 0.0])
        for a, b in zip(fwd, expect):
            self.assertAlmostEqual(a, b, places=9)

    def test_fov(self):
        self.assertAlmostEqual(tm.horizontal_fov_rad(36.0, 18.0), 2 * math.atan(1.0))

    def test_ev100_reference(self):
        # EV100 such that 1.2 * 2^EV == 683 gives zero stops.
        ev = math.log2(683.0 / 1.2)
        self.assertAlmostEqual(tm.ev100_to_blender_exposure(ev), 0.0, places=9)
        self.assertAlmostEqual(tm.ev100_to_blender_exposure(ev + 1) - tm.ev100_to_blender_exposure(ev), -1.0, places=9)

    def test_light_power(self):
        self.assertAlmostEqual(tm.light_power("point", "cd", 683.0 / (4 * math.pi)), 1.0)
        self.assertAlmostEqual(tm.light_power("directional", "lux", 683.0), 1.0)
        self.assertAlmostEqual(tm.light_power("rect", "lm", 683.0), 1.0)
        with self.assertRaises(ValueError):
            tm.light_power("directional", "cd", 1.0)
        with self.assertRaises(ValueError):
            tm.light_power("point", "cd", float("nan"))

    def test_kelvin_warm_vs_cool(self):
        warm = tm.kelvin_to_linear_rgb(2700)
        cool = tm.kelvin_to_linear_rgb(9000)
        self.assertEqual(max(warm), 1.0)
        self.assertGreater(warm[0], warm[2])
        self.assertGreater(cool[2], cool[0])

    def test_light_states_apply_events_from_their_frame(self):
        rig = [{"light_id": "g1", "kind": "point", "position_m": [0, 2, 0], "rotation_xyzw": [0, 0, 0, 1],
                "luminous_intensity_cd": 100.0, "kelvin": 2700, "tint_rgb": [1, 1, 1], "enabled": False}]
        track = [{"frame_id": 12, "light_id": "g1", "photometry": {"unit": "cd", "value": 400.0}, "enabled": True, "command_seq": 3}]
        states = tm.light_states_per_frame(rig, track, start_frame=10, frame_count=4)
        self.assertFalse(states[0]["g1"]["enabled"])
        self.assertFalse(states[1]["g1"]["enabled"])
        self.assertTrue(states[2]["g1"]["enabled"])
        self.assertEqual(states[3]["g1"]["value"], 400.0)


if __name__ == "__main__":
    unittest.main()
