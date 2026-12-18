"""Build-time patcher for official gsplat v1.5.3 examples/ inside the container image.

Adds:
1. Pure-PyTorch fused_ssim drop-in (avoids extra CUDA extension compile).
2. Minimal nerfview stub (unused under --disable_viewer).
3. pycolmap 4.2.1 SceneManager adapter (replaces legacy rmbrualla pycolmap).
4. Optional explicit held_out_list.txt split + dynamic person masks/ support in colmap.py.
"""
from __future__ import annotations

import sys
from pathlib import Path


def patch_examples(ex_dir: Path) -> None:
    fused_ssim_code = '''import torch
import torch.nn.functional as F

_WIN_CACHE = {}

def _gaussian_window(window_size: int, sigma: float, channels: int, device, dtype):
    key = (window_size, sigma, channels, device, dtype)
    if key not in _WIN_CACHE:
        coords = torch.arange(window_size, device=device, dtype=dtype) - window_size // 2
        g = torch.exp(-(coords ** 2) / (2 * sigma * sigma))
        g = g / g.sum()
        w2d = (g[:, None] * g[None, :]).unsqueeze(0).unsqueeze(0).expand(channels, 1, window_size, window_size).contiguous()
        _WIN_CACHE[key] = w2d
    return _WIN_CACHE[key]

def fused_ssim(img1: torch.Tensor, img2: torch.Tensor, padding: str = "same", train: bool = True) -> torch.Tensor:
    C = img1.shape[1]
    win = _gaussian_window(11, 1.5, C, img1.device, img1.dtype)
    pad = 5 if padding == "same" else 0
    mu1 = F.conv2d(img1, win, padding=pad, groups=C)
    mu2 = F.conv2d(img2, win, padding=pad, groups=C)
    mu1_sq = mu1 * mu1
    mu2_sq = mu2 * mu2
    mu1_mu2 = mu1 * mu2
    sigma1_sq = (F.conv2d(img1 * img1, win, padding=pad, groups=C) - mu1_sq).clamp(min=0.0)
    sigma2_sq = (F.conv2d(img2 * img2, win, padding=pad, groups=C) - mu2_sq).clamp(min=0.0)
    sigma12 = F.conv2d(img1 * img2, win, padding=pad, groups=C) - mu1_mu2
    C1 = 0.01 ** 2
    C2 = 0.03 ** 2
    ssim_map = ((2.0 * mu1_mu2 + C1) * (2.0 * sigma12 + C2)) / (
        (mu1_sq + mu2_sq + C1) * (sigma1_sq + sigma2_sq + C2) + 1e-8
    )
    return ssim_map.mean()
'''
    (ex_dir / "fused_ssim.py").write_text(fused_ssim_code, encoding="utf-8")

    viser_code = '''class ViserServer:
    def __init__(self, *a, **kw):
        pass

def __getattr__(name):
    return ViserServer
'''
    (ex_dir / "viser.py").write_text(viser_code, encoding="utf-8")

    nerfview_code = '''class CameraState:
    pass

class RenderTabState:
    pass

class Viewer:
    def __init__(self, *a, **kw):
        pass

def apply_float_colormap(x, colormap="turbo"):
    return x
'''
    (ex_dir / "nerfview.py").write_text(nerfview_code, encoding="utf-8")

    adapter_code = '''import numpy as np
import pycolmap

class _CamWrap:
    def __init__(self, cam):
        self.width = cam.width
        self.height = cam.height
        self.camera_type = cam.model.name
        p = cam.params
        if cam.model.name == "PINHOLE":
            self.fx, self.fy, self.cx, self.cy = p[0], p[1], p[2], p[3]
            self.k1 = self.k2 = self.k3 = self.k4 = self.p1 = self.p2 = 0.0
        elif cam.model.name == "SIMPLE_PINHOLE":
            self.fx = self.fy = p[0]
            self.cx, self.cy = p[1], p[2]
            self.k1 = self.k2 = self.k3 = self.k4 = self.p1 = self.p2 = 0.0
        elif cam.model.name == "OPENCV":
            self.fx, self.fy, self.cx, self.cy = p[0], p[1], p[2], p[3]
            self.k1, self.k2, self.p1, self.p2 = p[4], p[5], p[6], p[7]
            self.k3 = self.k4 = 0.0
        elif cam.model.name == "SIMPLE_RADIAL":
            self.fx = self.fy = p[0]
            self.cx, self.cy = p[1], p[2]
            self.k1 = p[3]
            self.k2 = self.k3 = self.k4 = self.p1 = self.p2 = 0.0
        elif cam.model.name == "RADIAL":
            self.fx = self.fy = p[0]
            self.cx, self.cy = p[1], p[2]
            self.k1, self.k2 = p[3], p[4]
            self.k3 = self.k4 = self.p1 = self.p2 = 0.0
        else:
            self.fx = self.fy = p[0]
            self.cx, self.cy = cam.width / 2.0, cam.height / 2.0
            self.k1 = self.k2 = self.k3 = self.k4 = self.p1 = self.p2 = 0.0

class _ImgWrap:
    def __init__(self, im):
        self.name = im.name
        self.camera_id = im.camera_id
        pose = im.cam_from_world() if callable(im.cam_from_world) else im.cam_from_world
        self._R = np.asarray(pose.rotation.matrix(), dtype=np.float64)
        self.tvec = np.asarray(pose.translation, dtype=np.float64)
    def R(self):
        return self._R

class SceneManager:
    def __init__(self, colmap_dir: str):
        self.rec = pycolmap.Reconstruction(colmap_dir)
        self.cameras = {}
        self.images = {}
        self.name_to_image_id = {}
        self.points3D = np.zeros((0, 3), dtype=np.float64)
        self.point3D_colors = np.zeros((0, 3), dtype=np.uint8)
        self.point3D_errors = np.zeros((0,), dtype=np.float64)
        self.point3D_id_to_point3D_idx = {}
        self.point3D_id_to_images = {}

    def load_cameras(self):
        self.cameras = {cid: _CamWrap(cam) for cid, cam in self.rec.cameras.items()}

    def load_images(self):
        for iid, im in self.rec.images.items():
            if not im.has_pose:
                continue
            self.images[iid] = _ImgWrap(im)
            self.name_to_image_id[im.name] = iid

    def load_points3D(self):
        pts, cols, errs = [], [], []
        for idx, (pid, p) in enumerate(self.rec.points3D.items()):
            pts.append(p.xyz)
            cols.append(p.color)
            errs.append(p.error)
            self.point3D_id_to_point3D_idx[pid] = idx
            elems = [(el.image_id, el.point2D_idx) for el in p.track.elements if el.image_id in self.images]
            self.point3D_id_to_images[pid] = elems
        if pts:
            self.points3D = np.asarray(pts, dtype=np.float64)
            self.point3D_colors = np.asarray(cols, dtype=np.uint8)
            self.point3D_errors = np.asarray(errs, dtype=np.float64)
'''
    (ex_dir / "datasets" / "pycolmap_adapter.py").write_text(adapter_code, encoding="utf-8")

    colmap_py = ex_dir / "datasets" / "colmap.py"
    txt = colmap_py.read_text(encoding="utf-8")
    if "from pycolmap import SceneManager" in txt:
        txt = txt.replace("from pycolmap import SceneManager", "from .pycolmap_adapter import SceneManager")

    # Honor explicit held_out_list.txt (frame filenames) when present so train/val split matches CaptureManifest exactly
    split_marker = '        indices = np.arange(len(self.parser.image_names))\n        if split == "train":\n            self.indices = indices[indices % self.parser.test_every != 0]\n        else:\n            self.indices = indices[indices % self.parser.test_every == 0]'
    split_replacement = '''        indices = np.arange(len(self.parser.image_names))
        held_out_file = os.path.join(self.parser.data_dir, "held_out_list.txt")
        if os.path.isfile(held_out_file):
            with open(held_out_file, "r", encoding="utf-8") as hf:
                held_set = {ln.strip() for ln in hf if ln.strip()}
            is_val = np.array([os.path.basename(n) in held_set or n in held_set for n in self.parser.image_names], dtype=bool)
            self.indices = indices[~is_val] if split == "train" else indices[is_val]
        elif split == "train":
            self.indices = indices[indices % self.parser.test_every != 0]
        else:
            self.indices = indices[indices % self.parser.test_every == 0]'''
    if split_marker in txt:
        txt = txt.replace(split_marker, split_replacement)

    mask_marker = '        if mask is not None:\n            data["mask"] = torch.from_numpy(mask).bool()'
    mask_replacement = '''        if self.split == "train":
            dyn_mask_path = os.path.join(self.parser.data_dir, "masks", os.path.basename(self.parser.image_names[index]) + ".png")
            if os.path.exists(dyn_mask_path):
                dm = cv2.imread(dyn_mask_path, cv2.IMREAD_GRAYSCALE)
                if dm is not None:
                    if dm.shape[1] != image.shape[1] or dm.shape[0] != image.shape[0]:
                        dm = cv2.resize(dm, (image.shape[1], image.shape[0]), interpolation=cv2.INTER_NEAREST)
                    dm_bool = dm > 127
                    mask = dm_bool if mask is None else (mask & dm_bool)
                    image = image.copy()
                    image[~mask] = 0
        if mask is not None:
            data["mask"] = torch.from_numpy(mask).bool()'''
    if mask_marker in txt and "dyn_mask_path" not in txt:
        txt = txt.replace(mask_marker, mask_replacement)

    colmap_py.write_text(txt, encoding="utf-8")

    trainer_py = ex_dir / "simple_trainer.py"
    if trainer_py.is_file():
        st_txt = trainer_py.read_text(encoding="utf-8")
        if "def render_traj(self, step: int):" in st_txt and "WORLD_CAPTURE_SKIP_RENDER_TRAJ" not in st_txt:
            st_txt = st_txt.replace(
                "def render_traj(self, step: int):",
                "def render_traj(self, step: int):\n        # WORLD_CAPTURE_SKIP_RENDER_TRAJ: trajectory MP4 unused by pipeline.py\n        return",
            )
            trainer_py.write_text(st_txt, encoding="utf-8")
        elif "def render_traj(" in st_txt and "WORLD_CAPTURE_SKIP_RENDER_TRAJ" not in st_txt:
            import re
            st_txt = re.sub(
                r"(^[ \t]*def render_traj\([^\n]*\):)",
                r"\1\n        # WORLD_CAPTURE_SKIP_RENDER_TRAJ: trajectory MP4 unused by pipeline.py\n        return",
                st_txt,
                count=1,
                flags=re.MULTILINE,
            )
            trainer_py.write_text(st_txt, encoding="utf-8")


if __name__ == "__main__":
    patch_examples(Path(sys.argv[1]))
