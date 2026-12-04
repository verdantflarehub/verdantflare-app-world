from typing import Annotated, Literal

from pydantic import BaseModel, ConfigDict, Field, model_validator

from .cycles import Camera, CyclesManifest, Digest, Name


class EnhancedFrame(Camera):
    parent_sha256: Digest
    sha256: Digest
    native_buffers: dict[Name, Digest] = Field(min_length=1)


class DLSSManifest(BaseModel):
    model_config = ConfigDict(extra="forbid")
    route: Literal["route_c"]
    runtime_version: Name
    capability: Literal["dlss5_sim2real"]
    mode: Literal["still", "6_cam_bev"]
    purpose: Literal["display_only"]
    frames: list[EnhancedFrame]

    @model_validator(mode="after")
    def check_views(self):
        count = 6 if self.mode == "6_cam_bev" else 1
        if len(self.frames) != count or len({f.camera_id for f in self.frames}) != count:
            raise ValueError("incorrect camera coverage")
        return self


def validate_training_manifest(manifest: object) -> CyclesManifest:
    """Validate every training view before handing its manifest to the trainer."""
    return CyclesManifest.model_validate(manifest)
