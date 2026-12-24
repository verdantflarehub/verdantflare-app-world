"""Optional indoor SPZ replay. Compare optical-axis depths on opaque GLB first hits."""

from __future__ import annotations

import json
from pathlib import Path
from typing import Annotated, Literal

import numpy as np
from pydantic import BaseModel, ConfigDict, Field, FiniteFloat


class DepthAudit(BaseModel):
    model_config = ConfigDict(extra="forbid")
    spz_path: str = Field(min_length=1, pattern=r"\.spz$")
    sha256: str = Field(pattern=r"^[0-9a-f]{64}$")
    poses: Annotated[
        list[Annotated[list[FiniteFloat], Field(min_length=16, max_length=16)]],
        Field(min_length=1, max_length=1024),
    ]
    fov_y: float = Field(gt=5, lt=160, allow_inf_nan=False)
    width: int = Field(strict=True, ge=64, le=1920)
    height: int = Field(strict=True, ge=64, le=1080)
    transparent_materials: list[str] = Field(default_factory=list, max_length=64)
    previews: list[Annotated[int, Field(strict=True, ge=0, le=1023)]] = Field(
        default_factory=list, max_length=16
    )
    # For preview rays, measure foreground alpha from centers on the camera side of an axis plane.
    section_axis: Literal[0, 1, 2] = 0
    section_m: FiniteFloat | None = None


def summarize(expected, truth, opaque):
    behind = opaque & (expected > truth + 0.20)
    count = int(opaque.sum())
    return dict(
        valid=count,
        behind=int(behind.sum()),
        ratio=float(behind.sum() / count) if count else None,
    )


def measure(config, parts, held, tensors, background, out: Path, convert, convention):
    import torch
    from embreex.rtcore_scene import EmbreeScene
    from embreex.mesh_construction import TriangleMesh
    from gsplat.rendering import rasterization
    from PIL import Image

    scene = EmbreeScene()
    triangles = np.concatenate([p[0] for p in parts]).astype(np.float32)
    visible = np.concatenate(
        [np.full(len(t), name not in config.transparent_materials) for t, name in parts]
    )
    mesh = TriangleMesh(scene, triangles)
    xyz, rotations, sizes, opacity, colors = tensors
    results = {"held": [], "route": []}

    def probe(kind, index, view, intr, w, h):
        if w * h > 4096 * 4096 or not np.isfinite(view).all():
            raise ValueError("Invalid depth view")
        v = torch.as_tensor(view, dtype=torch.float32, device=xyz.device)[None]
        k = torch.as_tensor(intr, dtype=torch.float32, device=xyz.device)[None]

        def draw(alpha):
            return rasterization(
                means=xyz,
                quats=rotations,
                scales=sizes,
                opacities=alpha,
                colors=colors,
                sh_degree=2,
                viewmats=v,
                Ks=k,
                width=w,
                height=h,
                near_plane=0.05,
                far_plane=200.0,
                render_mode="RGB+ED",
                packed=False,
            )[:2]

        image, coverage = draw(opacity)
        expected = image[0, :, :, 3].cpu().numpy()
        inverse = np.linalg.inv(view)
        center = inverse[:3, 3]
        rays = inverse[:3, :3] @ np.linalg.inv(intr)
        # Unnormalized directions have camera Z=1, so Embree t equals gsplat's expected Z.
        xs = (np.arange(w, dtype=np.float32) + 0.5)[:, None] * rays[:, 0]
        ys = (np.arange(h, dtype=np.float32) + 0.5)[:, None] * rays[:, 1] + rays[:, 2]
        dirs = np.ascontiguousarray((ys[:, None] + xs).reshape(-1, 3), dtype=np.float32)
        origin = np.ascontiguousarray(center + dirs * 0.05, dtype=np.float32)
        hit = scene.run(origin, dirs, query="INTERSECT", output=1)
        ids = hit["primID"]
        opaque = ((ids >= 0) & visible[ids] & (hit["tfar"] < 199.95)).reshape(h, w)
        truth = hit["tfar"].reshape(h, w) + 0.05
        row = summarize(expected, truth, opaque)
        row.update(index=index, pixels=w * h)
        if kind == "route" and index in config.previews:
            rgb = image[0, :, :, :3] + (1 - coverage[0]) * background
            Image.fromarray((rgb.clamp(0, 1) * 255).round().byte().cpu().numpy()).save(
                out / f"probe-{index}.png"
            )
            if config.section_m is not None:
                axis = config.section_axis
                selected = (xyz[:, axis] - config.section_m) * float(
                    center[axis] - config.section_m
                ) >= 0
                _, front = draw(opacity * selected)
                fg = front[0, :, :, 0].cpu().numpy()
                Image.fromarray(np.rint(fg.clip(0, 1) * 255).astype(np.uint8)).save(
                    out / f"front-{index}.png"
                )
                mask = opaque & (expected > truth + 0.20)
                Image.fromarray(mask).save(out / f"behind-{index}.png")
                if mask.any():
                    row["front_median_on_behind"] = float(np.median(fg[mask]))
        results[kind].append(row)

    for j, (_, _, view, intr, w, h) in enumerate(held):
        probe("held", j, view, intr, w, h)
    w, h = config.width, config.height
    f = h / (2 * np.tan(np.deg2rad(config.fov_y) / 2))
    intr = np.array([[f, 0, w / 2], [0, f, h / 2], [0, 0, 1]], dtype=np.float32)
    for j, pose in enumerate(config.poses):
        probe("route", j, convert(pose, convention), intr, w, h)
        if j % 30 == 0:
            print("Depth audit", j, len(config.poses), flush=True)
    (out / "depth.json").write_text(json.dumps(results), encoding="utf-8")
    return results
