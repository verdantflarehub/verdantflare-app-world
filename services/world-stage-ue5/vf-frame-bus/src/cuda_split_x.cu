// Single-stream zero-tearing coaxial comparison curtain kernel (CUDA).
// Composes Raw_UE5 (left of split_x) and Enhanced_DLSS5 (right of split_x) from the
// EXACT SAME frame_id into a single RGBA8 output buffer wrapped as GstCudaMemory for NVENC.
// Zero PeerConnection renegotiation on off <-> on <-> split transitions or 60 Hz curtain drag.

#include <cuda_runtime.h>
#include <stdint.h>

__global__ void vf_compose_split_x_rgba8_kernel(
    const uint8_t* __restrict__ raw_rgba,
    const uint8_t* __restrict__ enhanced_rgba,
    uint8_t* __restrict__ out_rgba,
    uint32_t width,
    uint32_t height,
    uint32_t pitch_bytes,
    int32_t split_col_px,
    uint32_t mode  // 0 = E0 off, 1 = full enhanced, 2 = coaxial split_x
) {
    const uint32_t x = blockIdx.x * blockDim.x + threadIdx.x;
    const uint32_t y = blockIdx.y * blockDim.y + threadIdx.y;
    if (x >= width || y >= height) {
        return;
    }

    const size_t idx = static_cast<size_t>(y) * pitch_bytes + static_cast<size_t>(x) * 4u;
    const uint32_t* raw_px = reinterpret_cast<const uint32_t*>(raw_rgba + idx);
    uint32_t* out_px = reinterpret_cast<uint32_t*>(out_rgba + idx);

    if (mode == 0u || enhanced_rgba == nullptr) {
        *out_px = *raw_px;
        return;
    }

    const uint32_t* enh_px = reinterpret_cast<const uint32_t*>(enhanced_rgba + idx);
    if (mode == 1u) {
        *out_px = *enh_px;
        return;
    }

    const int32_t dx = static_cast<int32_t>(x) - split_col_px;
    if (dx >= -1 && dx <= 1) {
        // Crisp 3-pixel amber/white studio curtain divider (RGBA8: #F5C451FF -> 0xFF51C4F5 little-endian)
        *out_px = (dx == 0) ? 0xFFFFFFFFu : 0xFF51C4F5u;
    } else if (dx < -1) {
        *out_px = *raw_px;
    } else {
        *out_px = *enh_px;
    }
}

extern "C" cudaError_t vf_launch_compose_split_x_rgba8(
    const uint8_t* raw_rgba,
    const uint8_t* enhanced_rgba,
    uint8_t* out_rgba,
    uint32_t width,
    uint32_t height,
    uint32_t pitch_bytes,
    float split_x,
    uint32_t mode,
    cudaStream_t stream
) {
    float clamped = split_x < 0.0f ? 0.0f : (split_x > 1.0f ? 1.0f : split_x);
    int32_t split_col = static_cast<int32_t>(clamped * static_cast<float>(width));
    dim3 block(16, 16);
    dim3 grid((width + block.x - 1u) / block.x, (height + block.y - 1u) / block.y);
    vf_compose_split_x_rgba8_kernel<<<grid, block, 0, stream>>>(
        raw_rgba, enhanced_rgba, out_rgba, width, height, pitch_bytes, split_col, mode
    );
    return cudaGetLastError();
}
