#pragma once
// Unified 256-Byte cache-line-aligned Frame Bus slot header shared between:
//   1. UE5.5.4 -RenderOffscreen FVFFrameBusViewExtension (Linux Vulkan RHI)
//   2. Native Linux vf-frame-bus bridge daemon (CUDA split_x + GstCudaMemory NVENC)
//   3. Wine/PE dlssnr_worker.exe (VK_EXT_external_memory_host zero-memcpy DMA / reserved E2)

#include <stdint.h>

#ifdef __cplusplus
extern "C" {
#endif

#define VF_FRAME_BUS_MAGIC          0x56464642u  // "VFFB"
#define VF_FRAME_BUS_PROTO_VERSION  1u
#define VF_FRAME_BUS_RING_SLOTS     3u
#define VF_FRAME_BUS_PAGE_ALIGN     4096u
#define VF_FRAME_BUS_WIDTH          1920u
#define VF_FRAME_BUS_HEIGHT         1080u

// Plane byte sizes for locked 1920x1080 1:1 native pipeline:
//   Header:      4096 B (256 B active header + page padding for external_memory_host alignment)
//   Color_RGBA8: 1920 * 1080 * 4 = 8,294,400 B
//   Depth_R32F:  1920 * 1080 * 4 = 8,294,400 B
//   Motion_RG16F:1920 * 1080 * 4 = 8,294,400 B
//   EnhancedOut: 1920 * 1080 * 4 = 8,294,400 B
//   Per-slot aligned stride: 33,181,696 B (~33.18 MB), 3 slots = 99,545,088 B (~99.55 MB)
#define VF_FRAME_BUS_HEADER_STRIDE  4096u
#define VF_FRAME_BUS_PLANE_BYTES    (VF_FRAME_BUS_WIDTH * VF_FRAME_BUS_HEIGHT * 4u)
#define VF_FRAME_BUS_SLOT_BYTES     (VF_FRAME_BUS_HEADER_STRIDE + 4u * VF_FRAME_BUS_PLANE_BYTES)
#define VF_FRAME_BUS_TOTAL_BYTES    (VF_FRAME_BUS_RING_SLOTS * VF_FRAME_BUS_SLOT_BYTES)

typedef enum VFFrameSlotState : uint32_t {
    VF_SLOT_FREE         = 0u,
    VF_SLOT_RAW_READY    = 1u,
    VF_SLOT_ENHANCING    = 2u,
    VF_SLOT_OUTPUT_READY = 3u,
    VF_SLOT_QUARANTINED  = 4u  // Timed-out slot isolated until in-flight GPU fence/worker settles
} VFFrameSlotState;

typedef enum VFFrameTransportMode : uint32_t {
    VF_TRANSPORT_E0_BYPASS  = 0u,
    VF_TRANSPORT_E1_SHM_DMA = 1u,
    VF_TRANSPORT_E2_FD_NT   = 2u  // Reserved pending Wine dual-ABI unixlib upgrade
} VFFrameTransportMode;

typedef enum VFEnhancerDisplayMode : uint32_t {
    VF_ENHANCER_OFF   = 0u,
    VF_ENHANCER_ON    = 1u,
    VF_ENHANCER_SPLIT = 2u
} VFEnhancerDisplayMode;

typedef struct VFEnhancerSlotParams {
    uint32_t mode;                  // VFEnhancerDisplayMode
    uint32_t passes;                // 1 or 2 (2-Pass uses 2 independent NGX handles; Pass 2 forces local_tone = 0.0f)
    uint32_t preset;                // 1 = honest_tench
    uint32_t reserved0;
    float    intensity;             // [0.0, 1.0]
    float    local_tone;            // [0.0, 1.0] on Pass 1; forced 0.0 on Pass 2
    float    local_structure;       // [0.0, 1.0]
    float    split_x;               // [0.0, 1.0] coaxial single-stream comparison curtain
} VFEnhancerSlotParams;

#pragma pack(push, 1)
typedef struct alignas(64) VFFrameBusSlotHeader {
    uint32_t magic;                 // VF_FRAME_BUS_MAGIC
    uint32_t proto_version;         // VF_FRAME_BUS_PROTO_VERSION
    uint32_t slot_state;            // Atomic VFFrameSlotState (paired with GPU fence before publish)
    uint32_t transport_mode;        // VFFrameTransportMode

    uint64_t session_generation;    // Monotonic stage session epoch
    uint64_t slot_generation;       // Monotonic ring-slot reuse counter
    uint64_t worker_generation;     // Incremented on sidecar restart after 10s cooldown
    uint64_t frame_id;              // Monotonic UE5 rendered frame counter

    uint64_t param_revision;        // Applied enhancer_revision for late-write validation
    uint64_t applied_command_seq;   // Latest UE5 Remote Control command_seq reflected in this frame

    uint32_t width;                 // 1920
    uint32_t height;                // 1080
    uint32_t color_format;          // VK_FORMAT_R8G8B8A8_UNORM = 37
    uint32_t depth_format;          // VK_FORMAT_R32_SFLOAT = 100
    uint32_t mv_format;             // VK_FORMAT_R16G16_SFLOAT = 83, or R16G16_UNORM = 77 with mv_encoding = 1
    uint32_t depth_inverted;        // Hard-locked 1 (UE5 Reversed-Z: near=1.0, inf=0.0)
    uint32_t history_reset;         // 1 on camera cut, preset change, or sidecar recovery frame
    uint32_t ngx_eval_status;       // 0 = OK, non-zero = NVSDK_NGX_Result failure

    uint32_t color_offset;          // 4096
    uint32_t color_stride;          // 7680
    uint32_t depth_offset;          // 4096 + 8294400
    uint32_t depth_stride;          // 7680
    uint32_t mv_offset;             // 4096 + 16588800
    uint32_t mv_stride;             // 7680
    uint32_t out_offset;            // 4096 + 24883200
    uint32_t out_stride;            // 7680

    float    jitter_x_px;           // Sub-pixel TSR jitter (post-tonemap de-jittered <= 0.25 px)
    float    jitter_y_px;
    float    manual_ev100;          // Locked stage_rig.color_pipeline.manual_ev100
    float    enhancer_gpu_ms;       // Pure GPU VkQueryPool duration reported by dlssnr_worker.exe

    VFEnhancerSlotParams enhancer;  // 32 B

    uint64_t ue_gpu_done_ns;        // CLOCK_MONOTONIC_RAW timestamp after UE5 RDG fence
    uint64_t bus_dispatch_ns;       // Timestamp when slot dispatched to enhancer
    uint64_t enhancer_done_ns;      // Timestamp when OUTPUT_READY published
    uint64_t encode_done_ns;        // Timestamp when CUDA split_x + NVENC completed

    float    ue_gpu_ms;             // UE5 GPU frame time (RHIGetGPUFrameCycles) when this frame was captured
    uint32_t mv_encoding;           // 0 = none, 1 = raw UE GBufferVelocity (R16G16_UNORM, EncodeVelocityToTexture)
    uint8_t  reserved_pad[40];      // Pad struct to exact 256 Bytes (4 cache lines)
} VFFrameBusSlotHeader;
#pragma pack(pop)

#ifdef __cplusplus
static_assert(sizeof(VFFrameBusSlotHeader) == 256, "VFFrameBusSlotHeader must be 256 bytes");
}
#endif
