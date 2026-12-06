FROM registry.cn-qingdao.aliyuncs.com/wod/verdantflare-app:video-minimax-h3-fasth3-v0.1.3

WORKDIR /app
COPY VERSION pyproject.toml main.py /app/
RUN pip install --no-cache-dir fastapi uvicorn pydantic numpy opencv-python-headless

ENV WORLD_DLSS5_WORKSPACE=/workspace
ENV WORLD_DLSS5_PEAK_BUDGET_MIB=8192
ENV DLSS5_DAEMON_PORT=19502
ENV REQUIRE_STATION_LEASE=1

EXPOSE 8000
ENTRYPOINT []
CMD ["uvicorn", "main:app", "--host", "0.0.0.0", "--port", "8000"]
