# syntax=docker/dockerfile:1.7
# world-stage-ue5 single-GPU runtime container image.
# Hard redline (CL05 / Section 7.2): ZERO proprietary nvngx_dlssnr.dll weights or Epic credentials
# are ever baked into this image; NGX DLLs are mounted read-only from controlled 5090 host volumes.

# Our own NGX daemon (no NVIDIA binaries) cross-compiled for Wine; the NGX DLLs stay on the host volume.
FROM ubuntu:24.04 AS dlss5-daemon
RUN apt-get update && apt-get install -y --no-install-recommends g++-mingw-w64-x86-64 libvulkan-dev \
    && rm -rf /var/lib/apt/lists/*
COPY dlss5-daemon/dlss5_stream_daemon.cpp /src/
RUN mkdir -p /opt/vkinc && cp -r /usr/include/vulkan /usr/include/vk_video /opt/vkinc/ \
    && x86_64-w64-mingw32-g++ -std=c++17 -O2 -static -I/opt/vkinc /src/dlss5_stream_daemon.cpp -lws2_32 \
       -o /src/dlss5_stream_daemon.exe

FROM registry.cn-qingdao.aliyuncs.com/wod/verdantflare-app:dlss5-nr-0.1.2

ARG APP_VERSION=0.1.2
ENV DEBIAN_FRONTEND=noninteractive \
    PYTHONUNBUFFERED=1 \
    APP_VERSION=${APP_VERSION} \
    NVIDIA_DRIVER_CAPABILITIES=all

RUN apt-get update && apt-get install -y --no-install-recommends \
    ca-certificates \
    ffmpeg \
    g++ \
    gstreamer1.0-plugins-base \
    gstreamer1.0-plugins-good \
    gstreamer1.0-plugins-bad \
    libgl1 \
    libglib2.0-0 \
    libvulkan1 \
    libx11-6 \
    libxcursor1 \
    libxext6 \
    libxi6 \
    libxinerama1 \
    libxkbcommon0 \
    libxrandr2 \
    libxxf86vm1 \
    procps \
    python3 \
    python3-pip \
    python3-venv \
    xvfb \
    && (id -u ubuntu >/dev/null 2>&1 || useradd -m -s /bin/bash ubuntu) \
    && test -z "$(find / -name 'nvngx_dlssnr.dll' 2>/dev/null)" \
    && rm -rf /var/lib/apt/lists/*

WORKDIR /app
COPY VERSION pyproject.toml cook_runner.py import_stage_scene.py frame_bus_engine.py live_gpu_webrtc.py stage_rc.py main.py /app/
COPY vf-frame-bus /app/vf-frame-bus
COPY ue5-plugin /app/ue5-plugin

# Compile native Linux Frame Bus C++ ring/composer shared library and install runtime deps
RUN mkdir -p /app/build && \
    g++ -O3 -std=c++20 -shared -fPIC /app/vf-frame-bus/src/vf_frame_bus.cpp \
        -I/app/vf-frame-bus/include -o /app/build/libvf_frame_bus.so && \
    g++ -x c -O2 -shared -fPIC /app/vf-frame-bus/src/vf_bind_loopback.c -ldl -o /app/build/libvf_bind_loopback.so && \
    python3 -m venv /opt/venv && \
    /opt/venv/bin/pip install --no-cache-dir \
        "aiortc>=1.9.0" \
        "fastapi>=0.115.0" \
        "numpy>=1.26.0" \
        "pillow>=10.4.0" \
        "pydantic>=2.9.0" \
        "uvicorn>=0.30.0"

COPY --from=stage-runtime /Linux/ /opt/vf-stage-base/Linux/
# T3.3-r3 game binary (exporter with depth, velocity, GPU timestamps and command stamps) over the frozen package.
COPY --from=stage-binary /BistroStagePoC /opt/vf-stage-base/Linux/BistroStagePoC/Binaries/Linux/BistroStagePoC
COPY --from=dlss5-daemon /src/dlss5_stream_daemon.exe /app/dlss5-daemon/dlss5_stream_daemon.exe
ENV PATH="/opt/venv/bin:${PATH}" \
    VF_STAGE_RUNTIME_ROOT=/opt/vf-stage-base/Linux
EXPOSE 8000
ENTRYPOINT []
CMD ["/opt/venv/bin/python3", "/app/main.py"]
