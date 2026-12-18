FROM registry.cn-qingdao.aliyuncs.com/wod/verdantflare-app:world-3dgs-v0.1.5

WORKDIR /app
COPY VERSION pyproject.toml main.py pipeline.py spz_v2.py setup_gsplat_vendor.py /app/

RUN pip install --no-cache-dir \
      pycolmap==4.2.1 \
      open3d==0.20.0 \
      trimesh \
      scipy \
      lpips \
      diffusers \
      transformers \
      accelerate \
      safetensors \
      tyro \
      pyyaml \
      imageio \
      scikit-image \
      tensorboard \
      opencv-python-headless && \
    python3 -c "import urllib.request, tarfile, io; raw = urllib.request.urlopen('https://github.com/nerfstudio-project/gsplat/archive/refs/tags/v1.5.3.tar.gz', timeout=120).read(); tf = tarfile.open(fileobj=io.BytesIO(raw), mode='r:gz'); tf.extractall('/opt')" && \
    mv /opt/gsplat-1.5.3/examples /app/gsplat_official && \
    rm -rf /opt/gsplat-1.5.3 && \
    python3 /app/setup_gsplat_vendor.py /app/gsplat_official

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
