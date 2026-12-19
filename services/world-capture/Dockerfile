# syntax=docker/dockerfile:1

# ==============================================================================
# Stage 1: Build commercial-permissive CUDA COLMAP 4.2.1 MVS-only binary
#   - Zero SiftGPU (UNC non-commercial) — physically deleted before CMake
#   - Zero LSD (AGPL-3.0) — physically deleted & -DLSD_ENABLED=OFF
#   - Zero CGAL (GPL-3.0) — -DCGAL_ENABLED=OFF
#   - Zero SuiteSparse/CHOLMOD (GPL-2+) — Ceres 2.2.0 built Eigen-only
#   - Zero libjbig0 (GPL-2+) — libtiff 4.7.0 built with -Djbig=OFF
#   - Zero FFmpeg/LibRaw/Qt/OpenCV — OpenImageIO 2.5.19.1 built minimal static
#   - Eigen3 strictly MPL-2.0 (-DEIGEN_MPL2_ONLY)
#   - Blackwell (RTX 5090 sm_120) safe: emits sm_90 PTX per COLMAP #3514
# ==============================================================================
FROM nvidia/cuda:12.9.1-devel-ubuntu24.04 AS colmap-mvs-builder

ENV DEBIAN_FRONTEND=noninteractive

RUN apt-get update && \
    apt-get install -y --no-install-recommends \
      build-essential \
      cmake \
      ninja-build \
      curl \
      ca-certificates \
      python3 \
      libboost-filesystem-dev \
      libboost-thread-dev \
      libboost-graph-dev \
      libboost-program-options-dev \
      libboost-system-dev \
      zlib1g-dev \
      libopenexr-dev \
      libimath-dev \
      libjpeg-turbo8-dev \
      libpng-dev \
      libpugixml-dev \
      robin-map-dev \
      libfmt-dev \
      libeigen3-dev \
      libgoogle-glog-dev \
      libgflags-dev \
      libsqlite3-dev \
      libmetis-dev && \
    rm -rf /var/lib/apt/lists/*

WORKDIR /src

# 1. libtiff 4.7.0 (BSD-like, strictly without GPL libjbig0)
RUN curl -fsSL https://download.osgeo.org/libtiff/tiff-4.7.0.tar.gz | tar -xz && \
    cmake -S tiff-4.7.0 -B tiff-build -GNinja \
      -DCMAKE_BUILD_TYPE=Release \
      -DCMAKE_INSTALL_PREFIX=/opt/permissive-deps \
      -DBUILD_SHARED_LIBS=OFF \
      -DCMAKE_POSITION_INDEPENDENT_CODE=ON \
      -Djbig=OFF -Dlzma=OFF -Dzstd=OFF -Dwebp=OFF -Dlerc=OFF -Dlibdeflate=OFF \
      -Dtiff-tools=OFF -Dtiff-tests=OFF -Dtiff-docs=OFF -Dtiff-contrib=OFF && \
    cmake --build tiff-build && \
    cmake --install tiff-build && \
    rm -rf tiff-4.7.0 tiff-build

# 2. Ceres Solver 2.2.0 (BSD-3-Clause, Eigen-only, strictly without SuiteSparse/CHOLMOD/LAPACK)
RUN curl -fsSL https://github.com/ceres-solver/ceres-solver/archive/refs/tags/2.2.0.tar.gz | tar -xz && \
    cmake -S ceres-solver-2.2.0 -B ceres-build -GNinja \
      -DCMAKE_BUILD_TYPE=Release \
      -DCMAKE_INSTALL_PREFIX=/opt/permissive-deps \
      -DBUILD_SHARED_LIBS=OFF \
      -DCMAKE_POSITION_INDEPENDENT_CODE=ON \
      -DSUITESPARSE=OFF -DCXSPARSE=OFF -DLAPACK=OFF -DEIGENSPARSE=ON \
      -DMINIGLOG=OFF -DBUILD_TESTING=OFF -DBUILD_EXAMPLES=OFF -DBUILD_BENCHMARKS=OFF && \
    cmake --build ceres-build && \
    cmake --install ceres-build && \
    rm -rf ceres-solver-2.2.0 ceres-build

# 3. OpenImageIO 2.5.19.1 (Apache-2.0, minimal shared lib linking our static JBIG-free libtiff.a)
RUN curl -fsSL https://github.com/AcademySoftwareFoundation/OpenImageIO/archive/refs/tags/v2.5.19.1.tar.gz | tar -xz && \
    cmake -S OpenImageIO-2.5.19.1 -B oiio-build -GNinja \
      -DCMAKE_BUILD_TYPE=Release \
      -DCMAKE_INSTALL_PREFIX=/opt/permissive-deps \
      -DCMAKE_PREFIX_PATH=/opt/permissive-deps \
      -DBUILD_SHARED_LIBS=ON \
      -DCMAKE_INSTALL_RPATH=/opt/colmap-mvs/lib \
      -DCMAKE_POSITION_INDEPENDENT_CODE=ON \
      -DOIIO_BUILD_TOOLS=OFF -DOIIO_BUILD_TESTS=OFF -DINSTALL_DOCS=OFF \
      -DUSE_PYTHON=OFF -DUSE_QT=OFF -DUSE_OPENGL=OFF -DUSE_OPENCV=OFF \
      -DUSE_FFMPEG=OFF -DUSE_LIBRAW=OFF -DUSE_DCMTK=OFF -DUSE_GIF=OFF \
      -DUSE_LIBHEIF=OFF -DUSE_OPENJPEG=OFF -DUSE_WEBP=OFF -DUSE_FREETYPE=OFF \
      -DUSE_PTEX=OFF -DUSE_OPENVDB=OFF -DUSE_TBB=OFF -DUSE_JXL=OFF \
      -DUSE_OCIO=OFF -DUSE_BZIP2=OFF -DUSE_NUKE=OFF -DUSE_R3DSDK=OFF \
      -DENABLE_BMP=ON -DENABLE_JPEG=ON -DENABLE_PNG=ON -DENABLE_PNM=ON -DENABLE_TIFF=ON -DENABLE_OPENEXR=ON \
      -DENABLE_Cineon=OFF -DENABLE_DDS=OFF -DENABLE_DPX=OFF -DENABLE_FITS=OFF \
      -DENABLE_HDR=OFF -DENABLE_ICO=OFF -DENABLE_IFF=OFF -DENABLE_PSD=OFF \
      -DENABLE_RLA=OFF -DENABLE_SGI=OFF -DENABLE_SOFTIMAGE=OFF -DENABLE_TARGA=OFF -DENABLE_ZFILE=OFF && \
    cmake --build oiio-build && \
    cmake --install oiio-build && \
    rm -rf OpenImageIO-2.5.19.1 oiio-build

# 4. COLMAP 4.2.1 CUDA MVS-only binary (BSD-3-Clause + MIT PoissonRecon + BSD-2 VLFeat)
COPY colmap_mvs_cli.cc build_colmap_mvs.py /src/
RUN curl -fsSL https://github.com/colmap/colmap/archive/refs/tags/4.2.1.tar.gz | tar -xz && \
    python3 /src/build_colmap_mvs.py /src/colmap-4.2.1 /src/colmap_mvs_cli.cc && \
    cmake -S colmap-4.2.1 -B colmap-build -GNinja \
      -DCMAKE_BUILD_TYPE=Release \
      -DCMAKE_PREFIX_PATH=/opt/permissive-deps \
      -DCMAKE_EXE_LINKER_FLAGS="-Wl,-rpath,/opt/colmap-mvs/lib" \
      -DCUDA_ENABLED=ON \
      -DCMAKE_CUDA_ARCHITECTURES="89;90-virtual" \
      -DMVS_ENABLED=ON \
      -DGUI_ENABLED=OFF \
      -DOPENGL_ENABLED=OFF \
      -DCGAL_ENABLED=OFF \
      -DLSD_ENABLED=OFF \
      -DONNX_ENABLED=OFF \
      -DDOWNLOAD_ENABLED=OFF \
      -DFETCH_POSELIB=OFF \
      -DFETCH_FAISS=OFF \
      -DFETCH_ONNX=OFF \
      -DTESTS_ENABLED=OFF \
      -DCCACHE_ENABLED=OFF \
      -DCOLMAP_HASH_MAP_BACKEND=STD && \
    cmake --build colmap-build --target colmap_mvs_cli && \
    mkdir -p /opt/colmap-mvs/bin /opt/colmap-mvs/lib && \
    cp colmap-build/src/colmap/colmap-mvs /opt/colmap-mvs/bin/colmap-mvs && \
    cp -a /opt/permissive-deps/lib/libOpenImageIO*.so* /opt/colmap-mvs/lib/ && \
    cp -a /usr/local/cuda/lib64/libcudart.so* /usr/local/cuda/lib64/libcurand.so* /opt/colmap-mvs/lib/ && \
    chmod 0755 /opt/colmap-mvs/bin/colmap-mvs && \
    { \
      echo "=== COLMAP 4.2.1 MVS-ONLY LICENSE AUDIT ==="; \
      echo "Binary: /opt/colmap-mvs/bin/colmap-mvs"; \
      echo "Core: COLMAP 4.2.1 MVS (BSD-3-Clause) + PoissonRecon (MIT) + VLFeat (BSD-2-Clause)"; \
      echo "Deps: Ceres 2.2.0 (BSD-3-Clause, no SuiteSparse), OpenImageIO 2.5.19.1 (Apache-2.0, minimal), libtiff 4.7.0 (BSD-like, no JBIG)"; \
      echo "Excluded: SiftGPU (UNC non-commercial), LSD (AGPL-3.0), CGAL (GPL-3.0), SuiteSparse/CHOLMOD (GPL-2+), libjbig0 (GPL-2+), Qt/FFmpeg/LibRaw"; \
      echo "=== ldd colmap-mvs ==="; \
      ldd /opt/colmap-mvs/bin/colmap-mvs; \
      echo "=== ldd libOpenImageIO ==="; \
      ldd /opt/colmap-mvs/lib/libOpenImageIO.so; \
    } > /opt/colmap-mvs/LICENSE_AUDIT.txt && \
    cat /opt/colmap-mvs/LICENSE_AUDIT.txt && \
    if ldd /opt/colmap-mvs/bin/colmap-mvs /opt/colmap-mvs/lib/libOpenImageIO.so | grep -Ei "cholmod|suitesparse|cgal|siftgpu|lsd|jbig|qt5|qt6|ffmpeg|libav|libraw|fftw|libgmp|libmpfr"; then \
      echo "LICENSE_AUDIT_FAILED: forbidden copyleft/non-commercial shared lib linked!"; exit 1; \
    fi && \
    if nm -C /opt/colmap-mvs/bin/colmap-mvs 2>/dev/null | grep -Ei "SiftGPU|lsd_scale|CGAL::"; then \
      echo "LICENSE_AUDIT_FAILED: forbidden symbol linked!"; exit 1; \
    fi && \
    rm -rf colmap-4.2.1 colmap-build

# ==============================================================================
# Stage 2: Final world-capture runtime image (0.1.7)
# ==============================================================================
FROM registry.cn-qingdao.aliyuncs.com/wod/verdantflare-app:world-capture-v0.1.6

RUN apt-get update && \
    apt-get install -y --no-install-recommends \
      libboost-graph1.83.0 \
      libboost-filesystem1.83.0 \
      libboost-thread1.83.0 \
      libboost-program-options1.83.0 \
      libmetis5 \
      libgoogle-glog0v6t64 \
      libgflags2.2 \
      libsqlite3-0 \
      libjpeg-turbo8 \
      libpng16-16t64 \
      libopenexr-3-1-30 \
      libimath-3-1-29t64 \
      libpugixml1v5 \
      libfmt9 \
      libdeflate0 && \
    rm -rf /var/lib/apt/lists/*

COPY --from=colmap-mvs-builder /opt/colmap-mvs /opt/colmap-mvs

RUN ldd /opt/colmap-mvs/bin/colmap-mvs && \
    if ldd /opt/colmap-mvs/bin/colmap-mvs | grep -E "not found"; then \
      echo "MISSING_SHARED_LIB_FOR_COLMAP_MVS"; exit 1; \
    fi && \
    if ldd /opt/colmap-mvs/bin/colmap-mvs | grep -Ei "cholmod|suitesparse|cgal|siftgpu|lsd|jbig|qt5|qt6|ffmpeg|libav|libraw|fftw|libgmp|libmpfr"; then \
      echo "RUNTIME_LICENSE_AUDIT_FAILED"; exit 1; \
    fi && \
    /opt/colmap-mvs/bin/colmap-mvs --version && \
    /opt/colmap-mvs/bin/colmap-mvs --help

WORKDIR /app
ENV TORCH_HOME=/opt/torch_home

COPY VERSION pyproject.toml main.py pipeline.py spz_v2.py setup_gsplat_vendor.py /app/
RUN python3 /app/setup_gsplat_vendor.py /app/gsplat_official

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
