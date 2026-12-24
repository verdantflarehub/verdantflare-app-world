FROM registry.cn-qingdao.aliyuncs.com/wod/verdantflare-app:video-minimax-h3-fasth3-v0.1.3

WORKDIR /app
COPY VERSION pyproject.toml main.py depth_audit.py spz_v2.py /app/
RUN pip install --no-cache-dir fastapi==0.115.12 uvicorn==0.34.0 pydantic==2.11.3 plyfile==1.1 pillow==11.1.0 numpy==1.26.4 gsplat==1.5.3 embreex==4.4.0.post1

ENV WORLD_3DGS_WORKSPACE=/workspace
ENV WORLD_3DGS_PEAK_BUDGET_MIB=16384
ENV WORLD_3DGS_MIN_PSNR=26.0
ENV WORLD_3DGS_MAX_EMPTY_RATIO=0.02
ENV REQUIRE_STATION_LEASE=1

EXPOSE 8000
ENTRYPOINT []
CMD ["uvicorn", "main:app", "--host", "0.0.0.0", "--port", "8000"]
