FROM registry.cn-qingdao.aliyuncs.com/wod/verdantflare-app:world-capture-v0.1.2

WORKDIR /app
ENV TORCH_HOME=/opt/torch_home

RUN apt-get update && \
    apt-get install -y --no-install-recommends libegl1 libgl1 libgomp1 && \
    rm -rf /var/lib/apt/lists/* && \
    pip install --no-cache-dir imageio-ffmpeg

COPY VERSION pyproject.toml main.py pipeline.py spz_v2.py setup_gsplat_vendor.py /app/
RUN python3 /app/setup_gsplat_vendor.py /app/gsplat_official && \
    HF_HUB_OFFLINE=1 TRANSFORMERS_OFFLINE=1 python3 -c "import sys; sys.path.insert(0, '/app/gsplat_official'); import simple_trainer, lpips, cv2, open3d as o3d, trimesh, imageio_ffmpeg; lpips.LPIPS(net='alex'); _ = o3d.t.geometry.RaycastingScene(); print('GSPLAT_AND_O3D_OFFLINE_VERIFY_OK')"

ENV WORLD_CAPTURE_WORKSPACE=/workspace
ENV WORLD_CAPTURE_MODELS_DIR=/models/world-capture
ENV WORLD_CAPTURE_GSPLAT_EXAMPLES=/app/gsplat_official
ENV WORLD_CAPTURE_PEAK_BUDGET_MIB=10240
ENV WORLD_CAPTURE_MIN_PSNR=0.0
ENV WORLD_CAPTURE_MAX_EMPTY_RATIO=1.0
ENV REQUIRE_STATION_LEASE=1
ENV HF_HUB_OFFLINE=1
ENV TRANSFORMERS_OFFLINE=1

EXPOSE 8000
ENTRYPOINT []
CMD ["uvicorn", "main:app", "--host", "0.0.0.0", "--port", "8000"]
