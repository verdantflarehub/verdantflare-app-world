# world-stage-cycles: leased L2 Blender Cycles render worker.
# Base: the Blender 4.5.14 worker image already verified on the 5090 dev node
# (blender-worker-v0.1.24); pinned by digest so only the small layers below are new.
# The plus branch (A19) runs the L1 NGX daemon in this Pod: the binary comes from the
# world-stage-ue5 runtime image by digest; Proton and the NGX DLLs are mounted by the chart.
# No NVIDIA binary is baked into this image.
FROM registry.cn-qingdao.aliyuncs.com/wod/verdantflare-app@sha256:07a2aad2e6639ae238b15d44869707d8bb4c5b75be4112a5b6dbc4b72dfa6885 AS stage-runtime

FROM registry.cn-qingdao.aliyuncs.com/wod/verdantflare-app@sha256:5bc4329e23d1c3a56f1a4387daa410932222cd1917be989ee93e792f277bf8d3
ARG APP_VERSION=0.0.0
USER root
RUN set -eu; \
    apt-get update; \
    apt-get install -y --no-install-recommends xvfb; \
    rm -rf /var/lib/apt/lists/*; \
    test -z "$(find / -xdev -name 'nvngx_dlssnr.dll' 2>/dev/null)"
COPY --from=stage-runtime --chown=1000:1000 /app/dlss5-daemon/dlss5_stream_daemon.exe /app/dlss5-daemon/dlss5_stream_daemon.exe
COPY --chown=1000:1000 VERSION server.py render_take.py take_math.py encode_frames.py enhance_math.py enhance_take.py /app/
RUN set -eu; \
    test -x /opt/blender/blender; \
    command -v Xvfb; \
    py="$(ls -1 /opt/blender/*/python/bin/python3.* | grep -E 'python3\.[0-9]+$' | head -1)"; \
    test -x "$py"; ln -sf "$py" /usr/local/bin/vf-blender-python; \
    /usr/local/bin/vf-blender-python -c "import json, http.server, hashlib, numpy, OpenImageIO"
USER 1000:1000
ENV PYTHONDONTWRITEBYTECODE=1 PYTHONUNBUFFERED=1 \
    BLENDER_BIN=/opt/blender/blender \
    WORLD_STAGE_WORKSPACE=/workspace \
    CONTAINER_NAME=cycles \
    DLSS5_DAEMON_EXE=/app/dlss5-daemon/dlss5_stream_daemon.exe \
    DLSS5_NGX_ROOT=/host_data/models/dlss5-nr \
    VF_CYCLES_VERSION=${APP_VERSION}
EXPOSE 8000
ENTRYPOINT []
CMD ["/usr/local/bin/vf-blender-python", "/app/server.py"]
