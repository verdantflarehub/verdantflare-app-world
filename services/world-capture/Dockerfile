# syntax=docker/dockerfile:1

# Inherits the verified commercial-permissive CUDA COLMAP 4.2.1 MVS binary
# (/opt/colmap-mvs/bin/colmap-mvs + /opt/colmap-mvs/LICENSE_AUDIT.txt) built in v0.1.7
# (zero SiftGPU/LSD/CGAL/SuiteSparse/JBIG/Qt/FFmpeg/LibRaw).
FROM registry.cn-qingdao.aliyuncs.com/wod/verdantflare-app:world-capture-v0.1.7

WORKDIR /app
ENV TORCH_HOME=/opt/torch_home

COPY VERSION pyproject.toml main.py pipeline.py spz_v2.py setup_gsplat_vendor.py /app/
RUN python3 /app/setup_gsplat_vendor.py /app/gsplat_official && \
    /opt/colmap-mvs/bin/colmap-mvs --version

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
