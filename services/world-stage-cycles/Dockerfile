# world-stage-cycles: leased L2 Blender Cycles render worker.
# Base: the Blender 4.5.14 worker image already verified on the 5090 dev node
# (blender-worker-v0.1.24); pinned by digest so only the small layers below are new.
FROM registry.cn-qingdao.aliyuncs.com/wod/verdantflare-app@sha256:5bc4329e23d1c3a56f1a4387daa410932222cd1917be989ee93e792f277bf8d3
ARG APP_VERSION=0.0.0
USER root
COPY --chown=1000:1000 VERSION server.py render_take.py take_math.py /app/
RUN set -eu; \
    test -x /opt/blender/blender; \
    py="$(ls -1 /opt/blender/*/python/bin/python3.* | grep -E 'python3\.[0-9]+$' | head -1)"; \
    test -x "$py"; ln -sf "$py" /usr/local/bin/vf-blender-python; \
    /usr/local/bin/vf-blender-python -c "import json, http.server, hashlib"
USER 1000:1000
ENV PYTHONDONTWRITEBYTECODE=1 PYTHONUNBUFFERED=1 \
    BLENDER_BIN=/opt/blender/blender \
    WORLD_STAGE_WORKSPACE=/workspace \
    CONTAINER_NAME=cycles \
    VF_CYCLES_VERSION=${APP_VERSION}
EXPOSE 8000
ENTRYPOINT []
CMD ["/usr/local/bin/vf-blender-python", "/app/server.py"]
