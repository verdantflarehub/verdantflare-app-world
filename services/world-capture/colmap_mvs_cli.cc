// Minimal BSD-3-Clause CLI wrapper around COLMAP 4.2.1 CUDA PatchMatch Stereo
// and StereoFusion. Links ONLY permissive COLMAP MVS targets (zero SiftGPU,
// zero LSD, zero CGAL, zero SuiteSparse/CHOLMOD, zero Qt).
//
// Copyright (c) 2026 VerdantFlare Contributors.
// Licensed under the BSD-3-Clause License (compatible with COLMAP BSD-3-Clause).

#include "colmap/mvs/fusion.h"
#include "colmap/mvs/patch_match.h"
#include "colmap/mvs/patch_match_options.h"
#include "colmap/util/logging.h"
#include "colmap/util/ply.h"
#include "colmap/util/string.h"

#include <cstdlib>
#include <filesystem>
#include <iostream>
#include <string>
#include <unordered_map>
#include <vector>

namespace {

void PrintUsage() {
  std::cout
      << "colmap-mvs (COLMAP 4.2.1 BSD-3-Clause CUDA MVS-only CLI)\n"
      << "Usage:\n"
      << "  colmap-mvs patch_match_stereo --workspace_path <dir> [options]\n"
      << "  colmap-mvs stereo_fusion --workspace_path <dir> --output_path <ply> [options]\n"
      << "  colmap-mvs --version\n"
      << "  colmap-mvs --help\n";
}

bool ParseFlags(int argc,
                char** argv,
                int start_idx,
                std::unordered_map<std::string, std::string>* out) {
  for (int i = start_idx; i < argc; ++i) {
    std::string arg = argv[i];
    if (arg == "-h" || arg == "--help") {
      PrintUsage();
      std::exit(EXIT_SUCCESS);
    }
    if (arg.rfind("--", 0) != 0) {
      std::cerr << "Unexpected positional argument: " << arg << "\n";
      return false;
    }
    auto eq = arg.find('=');
    std::string key;
    std::string val;
    if (eq != std::string::npos) {
      key = arg.substr(2, eq - 2);
      val = arg.substr(eq + 1);
    } else {
      key = arg.substr(2);
      if (i + 1 >= argc) {
        std::cerr << "Missing value for flag: --" << key << "\n";
        return false;
      }
      val = argv[++i];
    }
    (*out)[key] = val;
  }
  return true;
}

bool ParseBool(const std::string& v) {
  return v == "1" || v == "true" || v == "True" || v == "TRUE" || v == "yes";
}

int RunPatchMatch(const std::unordered_map<std::string, std::string>& flags) {
  auto it_ws = flags.find("workspace_path");
  if (it_ws == flags.end() || it_ws->second.empty()) {
    std::cerr << "Missing required flag --workspace_path\n";
    return EXIT_FAILURE;
  }

  colmap::mvs::PatchMatchOptions opt;
  if (auto it = flags.find("max_image_size"); it != flags.end())
    opt.max_image_size = std::stoi(it->second);
  if (auto it = flags.find("window_radius"); it != flags.end())
    opt.window_radius = std::stoi(it->second);
  if (auto it = flags.find("window_step"); it != flags.end())
    opt.window_step = std::stoi(it->second);
  if (auto it = flags.find("num_samples"); it != flags.end())
    opt.num_samples = std::stoi(it->second);
  if (auto it = flags.find("num_iterations"); it != flags.end())
    opt.num_iterations = std::stoi(it->second);
  if (auto it = flags.find("geom_consistency"); it != flags.end())
    opt.geom_consistency = ParseBool(it->second);
  if (auto it = flags.find("filter"); it != flags.end())
    opt.filter = ParseBool(it->second);
  if (auto it = flags.find("filter_min_ncc"); it != flags.end())
    opt.filter_min_ncc = std::stod(it->second);
  if (auto it = flags.find("filter_min_triangulation_angle"); it != flags.end())
    opt.filter_min_triangulation_angle = std::stod(it->second);
  if (auto it = flags.find("filter_min_num_consistent"); it != flags.end())
    opt.filter_min_num_consistent = std::stoi(it->second);
  if (auto it = flags.find("filter_geom_consistency_max_cost");
      it != flags.end())
    opt.filter_geom_consistency_max_cost = std::stod(it->second);
  if (auto it = flags.find("depth_min"); it != flags.end())
    opt.depth_min = std::stod(it->second);
  if (auto it = flags.find("depth_max"); it != flags.end())
    opt.depth_max = std::stod(it->second);
  if (auto it = flags.find("cache_size"); it != flags.end())
    opt.cache_size = std::stod(it->second);
  if (auto it = flags.find("gpu_index"); it != flags.end())
    opt.gpu_index = it->second;
  if (auto it = flags.find("num_threads"); it != flags.end())
    opt.num_threads = std::stoi(it->second);

  std::filesystem::path config_path;
  if (auto it = flags.find("config_path"); it != flags.end())
    config_path = it->second;

  if (!opt.Check()) {
    std::cerr << "Invalid PatchMatchOptions\n";
    return EXIT_FAILURE;
  }

  colmap::mvs::PatchMatchController controller(
      opt,
      std::filesystem::path(it_ws->second),
      "colmap",
      "option-all",
      config_path);
  controller.Run();
  return EXIT_SUCCESS;
}

int RunStereoFusion(const std::unordered_map<std::string, std::string>& flags) {
  auto it_ws = flags.find("workspace_path");
  auto it_out = flags.find("output_path");
  if (it_ws == flags.end() || it_ws->second.empty() ||
      it_out == flags.end() || it_out->second.empty()) {
    std::cerr << "Missing required flags --workspace_path / --output_path\n";
    return EXIT_FAILURE;
  }

  std::string input_type = "geometric";
  if (auto it = flags.find("input_type"); it != flags.end())
    input_type = it->second;
  colmap::StringToLower(&input_type);

  colmap::mvs::StereoFusionOptions opt;
  if (auto it = flags.find("mask_path"); it != flags.end() && !it->second.empty())
    opt.mask_path = std::filesystem::path(it->second);
  if (auto it = flags.find("max_image_size"); it != flags.end())
    opt.max_image_size = std::stoi(it->second);
  if (auto it = flags.find("min_num_pixels"); it != flags.end())
    opt.min_num_pixels = std::stoi(it->second);
  if (auto it = flags.find("max_num_pixels"); it != flags.end())
    opt.max_num_pixels = std::stoi(it->second);
  if (auto it = flags.find("max_reproj_error"); it != flags.end())
    opt.max_reproj_error = std::stod(it->second);
  if (auto it = flags.find("max_depth_error"); it != flags.end())
    opt.max_depth_error = std::stod(it->second);
  if (auto it = flags.find("max_normal_error"); it != flags.end())
    opt.max_normal_error = std::stod(it->second);
  if (auto it = flags.find("check_num_images"); it != flags.end())
    opt.check_num_images = std::stoi(it->second);
  if (auto it = flags.find("cache_size"); it != flags.end())
    opt.cache_size = std::stod(it->second);
  if (auto it = flags.find("num_threads"); it != flags.end())
    opt.num_threads = std::stoi(it->second);

  if (!opt.Check()) {
    std::cerr << "Invalid StereoFusionOptions\n";
    return EXIT_FAILURE;
  }

  colmap::mvs::StereoFusion fuser(
      opt,
      std::filesystem::path(it_ws->second),
      "colmap",
      "option-all",
      input_type);
  fuser.Run();
  const auto& pts = fuser.GetFusedPoints();
  colmap::WriteBinaryPlyPoints(std::filesystem::path(it_out->second), pts);
  std::cout << "STEREO_FUSION_POINTS=" << pts.size() << "\n";
  return EXIT_SUCCESS;
}

}  // namespace

int main(int argc, char** argv) {
  if (argc < 2) {
    PrintUsage();
    return EXIT_FAILURE;
  }
  std::string cmd = argv[1];
  if (cmd == "-h" || cmd == "--help") {
    PrintUsage();
    return EXIT_SUCCESS;
  }
  if (cmd == "--version" || cmd == "-v") {
    std::cout << "colmap-mvs 4.2.1-cuda-permissive (PatchMatchStereo + StereoFusion)\n";
    return EXIT_SUCCESS;
  }

  colmap::InitializeGlog(argv);
  std::unordered_map<std::string, std::string> flags;
  if (!ParseFlags(argc, argv, 2, &flags)) {
    return EXIT_FAILURE;
  }
  if (cmd == "patch_match_stereo") {
    return RunPatchMatch(flags);
  }
  if (cmd == "stereo_fusion") {
    return RunStereoFusion(flags);
  }
  std::cerr << "Unknown command: " << cmd << "\n";
  PrintUsage();
  return EXIT_FAILURE;
}
