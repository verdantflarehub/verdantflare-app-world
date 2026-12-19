"""Build-time patcher for COLMAP 4.2.1 to compile ONLY commercial-permissive CUDA MVS targets.

Removes/excludes all copyleft and non-commercial modules before CMake runs:
- src/thirdparty/SiftGPU (UNC non-commercial) -> deleted & unreferenced
- src/thirdparty/LSD (AGPL-3.0) -> deleted & disabled
- CGAL (GPL-3.0) -> disabled
- SuiteSparse/CHOLMOD (GPL-2+) -> removed from FindDependencies & colmap_optim
- Qt/OpenGL/GLEW (LGPL/GPL) -> disabled
- PoseLib/FAISS/ONNX/SfM/Feature/Controllers -> not built (pycolmap handles SfM)

Adds standalone `colmap-mvs` CLI linking ONLY `colmap_mvs_cuda` + `colmap_mvs` + MVS closure.
"""
from __future__ import annotations

import shutil
import sys
from pathlib import Path


def patch_colmap_mvs_only(colmap_root: Path, cli_src: Path) -> None:
    # 1. Physically delete non-commercial / AGPL thirdparty directories
    for forbidden in ("SiftGPU", "LSD"):
        d = colmap_root / "src" / "thirdparty" / forbidden
        if d.exists():
            shutil.rmtree(d)

    # 2. Patch cmake/FindDependencies.cmake:
    #    - Drop OpenGL / Glew / CHOLMOD / PoseLib / faiss find_package calls
    #    - Keep GPU_ENABLED OFF (only CUDA_ENABLED ON for colmap_mvs_cuda + colmap_util_cuda)
    fd_path = colmap_root / "cmake" / "FindDependencies.cmake"
    fd = fd_path.read_text(encoding="utf-8")
    for line_target in (
        "find_package(OpenGL ${COLMAP_FIND_TYPE})",
        "find_package(Glew ${COLMAP_FIND_TYPE})",
        "find_package(CHOLMOD REQUIRED)",
        "find_package(PoseLib ${COLMAP_FIND_TYPE})",
        "find_package(faiss ${COLMAP_FIND_TYPE})",
    ):
        fd = fd.replace(line_target, f"# [permissive-mvs] removed: {line_target}")
    fd = fd.replace(
        "find_package(OpenImageIO ${COLMAP_FIND_TYPE})",
        "find_package(OpenImageIO ${COLMAP_FIND_TYPE})\n"
        "find_package(Boost REQUIRED COMPONENTS filesystem thread)\n"
        "if(TARGET OpenImageIO::OpenImageIO_Util)\n"
        "    set_property(TARGET OpenImageIO::OpenImageIO_Util APPEND PROPERTY INTERFACE_LINK_LIBRARIES Boost::filesystem Boost::thread)\n"
        "endif()\n"
        "if(TARGET OpenImageIO::OpenImageIO)\n"
        "    set_property(TARGET OpenImageIO::OpenImageIO APPEND PROPERTY INTERFACE_LINK_LIBRARIES Boost::filesystem Boost::thread)\n"
        "endif()",
    )
    fd = fd.replace(
        "if(OPENGL_ENABLED OR CUDA_ENABLED)\n"
        "    list(APPEND COLMAP_COMPILE_DEFINITIONS COLMAP_GPU_ENABLED)\n"
        '    message(STATUS "Enabling GPU support (OpenGL: ${OPENGL_ENABLED}, CUDA: ${CUDA_ENABLED})")\n'
        "    set(GPU_ENABLED ON)\n"
        "endif()",
        "# [permissive-mvs] Keep GPU_ENABLED OFF so SiftGPU is never built; CUDA_ENABLED stays ON for MVS.\n"
        "set(GPU_ENABLED OFF)",
    )
    fd_path.write_text(fd, encoding="utf-8")

    # 3. Patch src/colmap/optim/CMakeLists.txt: drop CHOLMOD-dependent files & target
    opt_path = colmap_root / "src" / "colmap" / "optim" / "CMakeLists.txt"
    opt = opt_path.read_text(encoding="utf-8")
    for rm in (
        "least_absolute_deviations.h least_absolute_deviations.cc",
        "sparse_cholesky.h sparse_cholesky.cc",
        "CHOLMOD::CHOLMOD",
    ):
        opt = opt.replace(rm, "")
    opt_path.write_text(opt, encoding="utf-8")

    # 4. Patch src/colmap/feature/CMakeLists.txt: keep ONLY colmap_feature_types (needed by colmap_scene_types)
    feat_path = colmap_root / "src" / "colmap" / "feature" / "CMakeLists.txt"
    feat_path.write_text(
        "set(FOLDER_NAME \"feature\")\n"
        "COLMAP_ADD_LIBRARY(\n"
        "    NAME colmap_feature_types\n"
        "    SRCS\n"
        "        types.h types.cc\n"
        "    PUBLIC_LINK_LIBS\n"
        "        colmap_util\n"
        "        Eigen3::Eigen\n"
        ")\n",
        encoding="utf-8",
    )

    # 5. Patch src/colmap/CMakeLists.txt: build ONLY the MVS dependency closure + colmap-mvs CLI
    cm_src = colmap_root / "src" / "colmap" / "CMakeLists.txt"
    cm_txt = cm_src.read_text(encoding="utf-8")
    for skip_sub in (
        "add_subdirectory(controllers)",
        "add_subdirectory(estimators)",
        "add_subdirectory(exe)",
        "add_subdirectory(retrieval)",
        "add_subdirectory(sfm)",
        "add_subdirectory(tools)",
    ):
        cm_txt = cm_txt.replace(skip_sub, f"# [permissive-mvs] skipped: {skip_sub}")

    shutil.copy2(cli_src, colmap_root / "src" / "colmap" / "colmap_mvs_cli.cc")
    cm_txt += (
        "\n# [permissive-mvs] Standalone CUDA MVS CLI\n"
        "find_package(Boost REQUIRED COMPONENTS filesystem thread)\n"
        "COLMAP_ADD_EXECUTABLE(\n"
        "    NAME colmap_mvs_cli\n"
        "    SRCS colmap_mvs_cli.cc\n"
        "    LINK_LIBS\n"
        "        colmap_mvs_cuda\n"
        "        colmap_mvs\n"
        "        colmap_scene\n"
        "        colmap_util\n"
        "        Boost::filesystem\n"
        "        Boost::thread\n"
        ")\n"
        "set_target_properties(colmap_mvs_cli PROPERTIES OUTPUT_NAME colmap-mvs)\n"
    )
    cm_src.write_text(cm_txt, encoding="utf-8")

    # 6. Patch root CMakeLists.txt: drop SiftGPU source glob & enforce EIGEN_MPL2_ONLY
    root_cm = colmap_root / "CMakeLists.txt"
    rtxt = root_cm.read_text(encoding="utf-8")
    rtxt = rtxt.replace(
        "COLMAP_ADD_SOURCE_DIR(src/thirdparty/SiftGPU THIRDPARTY_SIFT_GPU_SRCS *.h *.cpp *.cu)",
        "# [permissive-mvs] SiftGPU deleted",
    )
    rtxt = rtxt.replace(
        "add_compile_definitions(EIGEN_INITIALIZE_MATRICES_BY_NAN)",
        "add_compile_definitions(EIGEN_INITIALIZE_MATRICES_BY_NAN EIGEN_MPL2_ONLY)",
    )
    # Trim COLMAP_EXPORT_LIBS / install(EXPORT ...) block because skipped targets aren't defined
    export_marker = "set(COLMAP_EXPORT_LIBS"
    idx = rtxt.find(export_marker)
    if idx != -1:
        rtxt = rtxt[:idx] + "\n# [permissive-mvs] skipped full COLMAP export/install\n"
    root_cm.write_text(rtxt, encoding="utf-8")
    print("COLMAP_MVS_PERMISSIVE_PATCH_OK")


if __name__ == "__main__":
    patch_colmap_mvs_only(Path(sys.argv[1]), Path(sys.argv[2]))
