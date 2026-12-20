# syntax=docker/dockerfile:1

# Inherits the verified commercial-permissive CUDA COLMAP 4.2.1 MVS binary
# (/opt/colmap-mvs/bin/colmap-mvs + /opt/colmap-mvs/LICENSE_AUDIT.txt) built in v0.1.7
# (zero SiftGPU/LSD/CGAL/SuiteSparse/JBIG/Qt/FFmpeg/LibRaw).
FROM registry.cn-qingdao.aliyuncs.com/wod/verdantflare-app:world-capture-v0.1.7

WORKDIR /app
ENV TORCH_HOME=/opt/torch_home

COPY VERSION pyproject.toml main.py pipeline.py mesh_fill.py spz_v2.py setup_gsplat_vendor.py /app/
RUN python3 /app/setup_gsplat_vendor.py /app/gsplat_official && \
    /opt/colmap-mvs/bin/colmap-mvs --version && \
    python3 -c "import numpy as np, open3d as o3d, open3d.core as o3c, scipy.spatial, trimesh, cv2; \
from diffusers import MarigoldDepthPipeline; \
from transformers import AutoImageProcessor, UperNetForSemanticSegmentation; \
import mesh_fill; \
from pathlib import Path; \
dev=o3c.Device('CPU:0'); \
vbg=o3d.t.geometry.VoxelBlockGrid(('tsdf','weight','color'),(o3c.float32,o3c.float32,o3c.float32),((1,),(1,),(3,)),0.02,16,5000,dev); \
K=o3c.Tensor(np.array([[120.,0.,80.],[0.,120.,60.],[0.,0.,1.]],dtype=np.float64),device=dev); \
E=o3c.Tensor(np.eye(4,dtype=np.float64),device=dev); \
d=o3d.t.geometry.Image(o3c.Tensor(np.full((120,160,1),1.5,dtype=np.float32),device=dev)); \
c=o3d.t.geometry.Image(o3c.Tensor(np.full((120,160,3),0.7,dtype=np.float32),device=dev)); \
bc=vbg.compute_unique_block_coordinates(d,K,E,1.0,3.0,4.0); \
vbg.integrate(bc,d,c,K,K,E,1.0,3.0,4.0); \
m=vbg.extract_triangle_mesh(weight_threshold=0.5).to_legacy(); \
nt=len(m.triangles); \
zmed=float(np.median(np.asarray(m.vertices)[:,2])) if len(m.vertices) else 0.0; \
v0=np.array([[0,0,0],[1,0,0],[0,1,0]],dtype=np.float32); f0=np.array([[0,1,2]],dtype=np.int32); n0=np.tile([0.,0.,1.],(3,1)).astype(np.float32); \
gp=Path('/tmp/smoke_tagged.glb'); \
cnt=mesh_fill.export_tagged_glb_scene(m, {'floor':(v0,f0,n0),'wall':(v0+2.,f0,n0),'ceiling':(np.zeros((0,3),np.float32),np.zeros((0,3),np.int32),np.zeros((0,3),np.float32))}, m, gp); \
sc=trimesh.load(str(gp)); gp.unlink(missing_ok=True); \
assert {'mvs_tsdf_base','plane_patch_floor','plane_patch_wall','mono_depth_patch'}.issubset(set(sc.graph.nodes_geometry)); \
print('O3D_VBG_R6_SMOKE_OK tris=', nt, 'z_med=', round(zmed,3), 'glb_nodes=', sorted(sc.graph.nodes_geometry)); \
assert nt > 500 and abs(zmed - 1.5) < 0.05"

ENV WORLD_CAPTURE_WORKSPACE=/workspace
ENV WORLD_CAPTURE_MODELS_DIR=/models/world-capture
ENV WORLD_CAPTURE_GSPLAT_EXAMPLES=/app/gsplat_official
ENV WORLD_CAPTURE_COLMAP_MVS_BIN=/opt/colmap-mvs/bin/colmap-mvs
ENV WORLD_CAPTURE_PEAK_BUDGET_MIB=10240
ENV WORLD_CAPTURE_MIN_PSNR=0.0
ENV WORLD_CAPTURE_MAX_EMPTY_RATIO=1.0
ENV REQUIRE_STATION_LEASE=1
ENV HF_HUB_OFFLINE=1
ENV TRANSFORMERS_OFFLINE=1

EXPOSE 8000
ENTRYPOINT []
CMD ["uvicorn", "main:app", "--host", "0.0.0.0", "--port", "8000"]
