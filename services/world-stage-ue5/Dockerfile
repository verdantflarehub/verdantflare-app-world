# syntax=docker/dockerfile:1.7
# world-stage-ue5 single-GPU runtime container image.
# Hard redline (CL05 / Section 7.2): ZERO proprietary nvngx_dlssnr.dll weights or Epic credentials
# are ever baked into this image; NGX DLLs are mounted read-only from controlled 5090 host volumes.

FROM ubuntu:24.04

ARG APP_VERSION=0.1.0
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
    libvulkan1 \
    python3 \
    python3-pip \
    python3-venv \
    xvfb \
    && rm -rf /var/lib/apt/lists/*

WORKDIR /app
COPY VERSION pyproject.toml cook_runner.py frame_bus_engine.py main.py /app/
COPY vf-frame-bus /app/vf-frame-bus
COPY ue5-plugin /app/ue5-plugin

# Compile native Linux Frame Bus C++ ring/composer shared library
RUN mkdir -p /app/build && \
    g++ -O3 -std=c++20 -shared -fPIC /app/vf-frame-bus/src/vf_frame_bus.cpp \
        -I/app/vf-frame-bus/include -o /app/build/libvf_frame_bus.so && \
    python3 -m venv /opt/venv && \
    /opt/venv/bin/pip install --no-cache-dir "fastapi>=0.115.0" "numpy>=1.26.0" "pillow>=10.4.0" "pydantic>=2.9.0" "uvicorn>=0.30.0"

ENV PATH="/opt/venv/bin:${PATH}"
EXPOSE 8000

CMD ["python3", "/app/main.py"]
