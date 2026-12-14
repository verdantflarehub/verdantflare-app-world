// Native Linux C++ Frame Bus bridge library (libvf_frame_bus.so).
// Implements lock-free/acquire-release 3-slot ring coordination, CPU fallback coaxial split_x
// composition (paired with cuda_split_x.cu on GPU), and strict late-write rejection by
// (session_generation, slot_generation, worker_generation, frame_id, param_revision).

#include "../include/frame_bus_protocol.h"
#include <algorithm>
#include <atomic>
#include <cstring>
#include <time.h>

namespace
{
    uint64_t monotonic_ns()
    {
        struct timespec ts {};
        clock_gettime(CLOCK_MONOTONIC_RAW, &ts);
        return static_cast<uint64_t>(ts.tv_sec) * 1000000000ull + static_cast<uint64_t>(ts.tv_nsec);
    }
}

extern "C" {

// One consumer per session. UE owns a slot again only after the copy completes.
int vf_bus_read_color(void* base, size_t bytes, uint64_t generation, uint64_t after,
                      uint8_t* rgba, size_t capacity, uint64_t* frame, uint64_t* ready_ns)
{
    if (!base || bytes != VF_FRAME_BUS_TOTAL_BYTES || !rgba || capacity < VF_FRAME_BUS_PLANE_BYTES ||
        !frame || !ready_ns || reinterpret_cast<uintptr_t>(base) % VF_FRAME_BUS_PAGE_ALIGN)
        return -1;
    VFFrameBusSlotHeader* next = nullptr;
    for (unsigned i = 0; i < VF_FRAME_BUS_RING_SLOTS; ++i) {
        auto* header = reinterpret_cast<VFFrameBusSlotHeader*>(
            static_cast<uint8_t*>(base) + i * VF_FRAME_BUS_SLOT_BYTES);
        if (__atomic_load_n(&header->slot_state, __ATOMIC_ACQUIRE) != VF_SLOT_RAW_READY)
            continue;
        if (header->magic != VF_FRAME_BUS_MAGIC || header->proto_version != VF_FRAME_BUS_PROTO_VERSION ||
            header->session_generation != generation || header->color_offset != VF_FRAME_BUS_HEADER_STRIDE ||
            header->width != VF_FRAME_BUS_WIDTH || header->height != VF_FRAME_BUS_HEIGHT ||
            header->color_stride != VF_FRAME_BUS_WIDTH * 4 || header->color_format != 37)
            return -1;
        if (header->frame_id <= after) {
            __atomic_store_n(&header->slot_state, VF_SLOT_FREE, __ATOMIC_RELEASE);
            continue;
        }
        if (!next || header->frame_id < next->frame_id)
            next = header;
    }
    if (!next)
        return 0;
    std::memcpy(rgba, reinterpret_cast<uint8_t*>(next) + next->color_offset, VF_FRAME_BUS_PLANE_BYTES);
    *frame = next->frame_id;
    *ready_ns = next->ue_gpu_done_ns;
    __atomic_store_n(&next->slot_state, VF_SLOT_FREE, __ATOMIC_RELEASE);
    return 1;
}

// Per-frame metadata returned with vf_bus_read_frame (layout mirrored by ctypes in live_gpu_webrtc.py).
struct VFFrameMeta {
    uint64_t frame_id;
    uint64_t ready_ns;
    uint64_t applied_command_seq;
    uint32_t depth_format;
    uint32_t mv_format;
    uint32_t mv_encoding;
    uint32_t history_reset;
    float    ue_gpu_ms;
    uint32_t reserved;
};

// Like vf_bus_read_color, but also copies the depth and motion planes when the exporter
// published them (depth_format / mv_format non-zero); planes are left untouched otherwise.
int vf_bus_read_frame(void* base, size_t bytes, uint64_t generation, uint64_t after,
                      uint8_t* rgba, uint8_t* depth, uint8_t* motion, size_t capacity, VFFrameMeta* meta)
{
    if (!base || bytes != VF_FRAME_BUS_TOTAL_BYTES || !rgba || !meta ||
        capacity < VF_FRAME_BUS_PLANE_BYTES || reinterpret_cast<uintptr_t>(base) % VF_FRAME_BUS_PAGE_ALIGN)
        return -1;
    VFFrameBusSlotHeader* next = nullptr;
    for (unsigned i = 0; i < VF_FRAME_BUS_RING_SLOTS; ++i) {
        auto* header = reinterpret_cast<VFFrameBusSlotHeader*>(
            static_cast<uint8_t*>(base) + i * VF_FRAME_BUS_SLOT_BYTES);
        if (__atomic_load_n(&header->slot_state, __ATOMIC_ACQUIRE) != VF_SLOT_RAW_READY)
            continue;
        if (header->magic != VF_FRAME_BUS_MAGIC || header->proto_version != VF_FRAME_BUS_PROTO_VERSION ||
            header->session_generation != generation || header->color_offset != VF_FRAME_BUS_HEADER_STRIDE ||
            header->width != VF_FRAME_BUS_WIDTH || header->height != VF_FRAME_BUS_HEIGHT ||
            header->color_stride != VF_FRAME_BUS_WIDTH * 4 || header->color_format != 37)
            return -1;
        if (header->frame_id <= after) {
            __atomic_store_n(&header->slot_state, VF_SLOT_FREE, __ATOMIC_RELEASE);
            continue;
        }
        if (!next || header->frame_id < next->frame_id)
            next = header;
    }
    if (!next)
        return 0;
    auto* slot = reinterpret_cast<uint8_t*>(next);
    std::memcpy(rgba, slot + next->color_offset, VF_FRAME_BUS_PLANE_BYTES);
    // depth / motion may be null when the caller does not need them (E0): skips 16.6 MB of copies.
    if (depth && next->depth_format)
        std::memcpy(depth, slot + next->depth_offset, VF_FRAME_BUS_PLANE_BYTES);
    if (motion && next->mv_format)
        std::memcpy(motion, slot + next->mv_offset, VF_FRAME_BUS_PLANE_BYTES);
    meta->frame_id = next->frame_id;
    meta->ready_ns = next->ue_gpu_done_ns;
    meta->applied_command_seq = next->applied_command_seq;
    meta->depth_format = next->depth_format;
    meta->mv_format = next->mv_format;
    meta->mv_encoding = next->mv_encoding;
    meta->history_reset = next->history_reset;
    meta->ue_gpu_ms = next->ue_gpu_ms;
    meta->reserved = 0;
    __atomic_store_n(&next->slot_state, VF_SLOT_FREE, __ATOMIC_RELEASE);
    return 1;
}

// Like vf_bus_read_frame for color/meta, but keeps the slot ENHANCING for the E1 daemon (which reads
// color/depth/motion and writes the output plane in place). Returns the slot index, -1 on error, -2 if none.
int vf_bus_claim_frame(void* base, size_t bytes, uint64_t generation, uint64_t after,
                       uint8_t* rgba, size_t capacity, VFFrameMeta* meta)
{
    if (!base || bytes != VF_FRAME_BUS_TOTAL_BYTES || !rgba || !meta || capacity < VF_FRAME_BUS_PLANE_BYTES ||
        reinterpret_cast<uintptr_t>(base) % VF_FRAME_BUS_PAGE_ALIGN)
        return -1;
    int chosen = -2;
    VFFrameBusSlotHeader* next = nullptr;
    for (unsigned i = 0; i < VF_FRAME_BUS_RING_SLOTS; ++i) {
        auto* header = reinterpret_cast<VFFrameBusSlotHeader*>(static_cast<uint8_t*>(base) + i * VF_FRAME_BUS_SLOT_BYTES);
        if (__atomic_load_n(&header->slot_state, __ATOMIC_ACQUIRE) != VF_SLOT_RAW_READY)
            continue;
        if (header->magic != VF_FRAME_BUS_MAGIC || header->session_generation != generation)
            return -1;
        if (header->frame_id <= after) {
            __atomic_store_n(&header->slot_state, VF_SLOT_FREE, __ATOMIC_RELEASE);
            continue;
        }
        if (!next || header->frame_id < next->frame_id) {
            next = header;
            chosen = static_cast<int>(i);
        }
    }
    if (!next)
        return -2;
    std::memcpy(rgba, reinterpret_cast<uint8_t*>(next) + next->color_offset, VF_FRAME_BUS_PLANE_BYTES);
    meta->frame_id = next->frame_id;
    meta->ready_ns = next->ue_gpu_done_ns;
    meta->applied_command_seq = next->applied_command_seq;
    meta->depth_format = next->depth_format;
    meta->mv_format = next->mv_format;
    meta->mv_encoding = next->mv_encoding;
    meta->history_reset = next->history_reset;
    meta->ue_gpu_ms = next->ue_gpu_ms;
    meta->reserved = 0;
    __atomic_store_n(&next->slot_state, VF_SLOT_ENHANCING, __ATOMIC_RELEASE);
    return chosen;
}

void vf_bus_release_slot(void* base, size_t bytes, int slot)
{
    if (!base || bytes != VF_FRAME_BUS_TOTAL_BYTES || slot < 0 || slot >= static_cast<int>(VF_FRAME_BUS_RING_SLOTS))
        return;
    auto* header = reinterpret_cast<VFFrameBusSlotHeader*>(static_cast<uint8_t*>(base) + slot * VF_FRAME_BUS_SLOT_BYTES);
    __atomic_store_n(&header->slot_state, VF_SLOT_FREE, __ATOMIC_RELEASE);
}

int vf_bus_init_ring(void* shm_base, size_t total_bytes, uint64_t session_generation)
{
    if (shm_base == nullptr || total_bytes < VF_FRAME_BUS_TOTAL_BYTES)
    {
        return -1;
    }
    if ((reinterpret_cast<uintptr_t>(shm_base) % VF_FRAME_BUS_PAGE_ALIGN) != 0u)
    {
        return -2;
    }
    uint8_t* base = static_cast<uint8_t*>(shm_base);
    for (uint32_t i = 0; i < VF_FRAME_BUS_RING_SLOTS; ++i)
    {
        auto* hdr = reinterpret_cast<VFFrameBusSlotHeader*>(base + static_cast<size_t>(i) * VF_FRAME_BUS_SLOT_BYTES);
        std::memset(hdr, 0, sizeof(VFFrameBusSlotHeader));
        hdr->magic = VF_FRAME_BUS_MAGIC;
        hdr->proto_version = VF_FRAME_BUS_PROTO_VERSION;
        hdr->session_generation = session_generation;
        hdr->width = VF_FRAME_BUS_WIDTH;
        hdr->height = VF_FRAME_BUS_HEIGHT;
        hdr->depth_inverted = 1u;
        hdr->color_offset = VF_FRAME_BUS_HEADER_STRIDE;
        hdr->color_stride = VF_FRAME_BUS_WIDTH * 4u;
        hdr->depth_offset = VF_FRAME_BUS_HEADER_STRIDE + VF_FRAME_BUS_PLANE_BYTES;
        hdr->depth_stride = VF_FRAME_BUS_WIDTH * 4u;
        hdr->mv_offset = VF_FRAME_BUS_HEADER_STRIDE + 2u * VF_FRAME_BUS_PLANE_BYTES;
        hdr->mv_stride = VF_FRAME_BUS_WIDTH * 4u;
        hdr->out_offset = VF_FRAME_BUS_HEADER_STRIDE + 3u * VF_FRAME_BUS_PLANE_BYTES;
        hdr->out_stride = VF_FRAME_BUS_WIDTH * 4u;
        __atomic_store_n(&hdr->slot_state, VF_SLOT_FREE, __ATOMIC_RELEASE);
    }
    return 0;
}

int vf_bus_validate_late_output(
    const VFFrameBusSlotHeader* hdr,
    uint64_t expected_session_gen,
    uint64_t expected_slot_gen,
    uint64_t expected_worker_gen,
    uint64_t expected_frame_id,
    uint64_t expected_param_rev
)
{
    if (hdr == nullptr || hdr->magic != VF_FRAME_BUS_MAGIC || hdr->proto_version != VF_FRAME_BUS_PROTO_VERSION)
    {
        return 0;
    }
    const uint32_t state = __atomic_load_n(&hdr->slot_state, __ATOMIC_ACQUIRE);
    if (state != VF_SLOT_OUTPUT_READY || hdr->ngx_eval_status != 0u)
    {
        return 0;
    }
    if (hdr->session_generation != expected_session_gen ||
        hdr->slot_generation != expected_slot_gen ||
        hdr->worker_generation != expected_worker_gen ||
        hdr->frame_id != expected_frame_id ||
        hdr->param_revision != expected_param_rev)
    {
        return 0;
    }
    return 1;
}

void vf_bus_compose_split_x_cpu(
    const uint8_t* raw_rgba,
    const uint8_t* enhanced_rgba,
    uint8_t* out_rgba,
    uint32_t width,
    uint32_t height,
    float split_x,
    uint32_t mode
)
{
    const size_t row_bytes = static_cast<size_t>(width) * 4u;
    if (mode == VF_ENHANCER_OFF || enhanced_rgba == nullptr)
    {
        std::memcpy(out_rgba, raw_rgba, row_bytes * height);
        return;
    }
    if (mode == VF_ENHANCER_ON)
    {
        std::memcpy(out_rgba, enhanced_rgba, row_bytes * height);
        return;
    }

    const float clamped = std::max(0.0f, std::min(1.0f, split_x));
    const int32_t split_col = static_cast<int32_t>(clamped * static_cast<float>(width));
    for (uint32_t y = 0; y < height; ++y)
    {
        const uint32_t* raw_row = reinterpret_cast<const uint32_t*>(raw_rgba + y * row_bytes);
        const uint32_t* enh_row = reinterpret_cast<const uint32_t*>(enhanced_rgba + y * row_bytes);
        uint32_t* out_row = reinterpret_cast<uint32_t*>(out_rgba + y * row_bytes);
        for (uint32_t x = 0; x < width; ++x)
        {
            const int32_t dx = static_cast<int32_t>(x) - split_col;
            if (dx >= -1 && dx <= 1)
            {
                out_row[x] = (dx == 0) ? 0xFFFFFFFFu : 0xFF51C4F5u;
            }
            else if (dx < -1)
            {
                out_row[x] = raw_row[x];
            }
            else
            {
                out_row[x] = enh_row[x];
            }
        }
    }
}

uint64_t vf_bus_now_ns()
{
    return monotonic_ns();
}

}  // extern "C"
