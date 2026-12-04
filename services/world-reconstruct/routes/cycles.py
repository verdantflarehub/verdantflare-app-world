from typing import Annotated, Literal

from pydantic import BaseModel, ConfigDict, Field, FiniteFloat, model_validator

Digest = Annotated[str, Field(pattern=r"^[0-9a-f]{64}$")]
Name = Annotated[str, Field(min_length=1)]


class Camera(BaseModel):
    model_config = ConfigDict(extra="forbid")
    camera_id: Name
    world_from_camera: Annotated[list[FiniteFloat], Field(min_length=16, max_length=16)]
    intrinsics: Annotated[list[FiniteFloat], Field(min_length=9, max_length=9)]
    exposure_ev: FiniteFloat


class NativeFrame(Camera):
    route: Literal["route_b"]
    source: Literal["cycles_native_path_traced"]
    sha256: Digest


class CyclesManifest(BaseModel):
    model_config = ConfigDict(extra="forbid")
    route: Literal["route_b"]
    scene_sha256: Digest
    frozen_camera_table_sha256: Digest
    units: Literal["meters"]
    frames: Annotated[list[NativeFrame], Field(min_length=2)]

    @model_validator(mode="after")
    def unique_views(self):
        if len({f.camera_id for f in self.frames}) != len(self.frames):
            raise ValueError("duplicate camera")
        return self


DELIVERABLES = {
    "scene.spz": "3DGS trained on frozen native Cycles views",
    "scene.glb": {"mesh": "original", "UV0": "original_materials",
                  "UV1": "baked_gi", "emission": "preserved"},
}
