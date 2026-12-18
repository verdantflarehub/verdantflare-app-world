FROM registry.cn-qingdao.aliyuncs.com/wod/verdantflare-app:world-capture-v0.1.1

WORKDIR /app
ENV TORCH_HOME=/opt/torch_home

RUN pip install --no-cache-dir \
      torchmetrics \
      scikit-learn \
      matplotlib \
      tqdm && \
    mkdir -p /opt/torch_home && \
    python3 -c "import torchvision, lpips; torchvision.models.alexnet(weights='DEFAULT'); lpips.LPIPS(net='alex')" && \
    chmod -R a+rX /opt/torch_home

COPY VERSION pyproject.toml main.py pipeline.py spz_v2.py setup_gsplat_vendor.py /app/
RUN python3 /app/setup_gsplat_vendor.py /app/gsplat_official && \
    HF_HUB_OFFLINE=1 TRANSFORMERS_OFFLINE=1 python3 -c "import sys; sys.path.insert(0, '/app/gsplat_official'); import simple_trainer; import lpips; lpips.LPIPS(net='alex'); print('GSPLAT_OFFLINE_VERIFY_OK')"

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
