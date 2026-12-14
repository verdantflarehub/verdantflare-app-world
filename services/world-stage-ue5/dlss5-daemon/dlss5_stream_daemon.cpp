// RTX 5090 DLSS 5 NR daemon (runs under Wine): V1 1344x768, V2 color-only, V3 color + depth + UE velocity over TCP,
// V4 Frame Bus shared-memory slots (live E1). Built in the world-stage-ue5 image with x86_64-w64-mingw32-g++.
#define WIN32_LEAN_AND_MEAN
#include <winsock2.h>
#include <ws2tcpip.h>
#include <windows.h>
#include <cstdio>
#include <cstdint>
#include <cstdlib>
#include <cstring>
#include <cwchar>
#include <map>
#include <string>
#include <vector>
#include <cmath>
#ifndef VK_NO_PROTOTYPES
#define VK_NO_PROTOTYPES
#endif
#include <vulkan/vulkan.h>

static FILE* g_logf = nullptr;
#define LOG(...) do { fprintf(stderr, "[dlss5d] " __VA_ARGS__); fputc('\n', stderr); fflush(stderr); } while (0)

enum NGXResult { NGX_Success = 0x1, NGX_FAIL_Base = (int)0xBAD00000, NGX_FAIL_InvalidParameter = (int)0xBAD00005 };
#define NGX_SUCCEED(r) ((((unsigned)(r)) & 0xFFF00000) != 0xBAD00000)
struct NVSDK_NGX_Handle; struct NVSDK_NGX_FeatureDiscoveryInfo;
enum NGXResType { NGX_VK_IMAGE_VIEW = 0, NGX_VK_BUFFER = 1 };
struct NVSDK_NGX_ImageViewInfo_VK { VkImageView ImageView; VkImage Image; VkImageSubresourceRange SubresourceRange; VkFormat Format; unsigned int Width, Height; };
struct NVSDK_NGX_Resource_VK { union { NVSDK_NGX_ImageViewInfo_VK ImageViewInfo; struct { VkBuffer Buffer; unsigned int SizeInBytes; } BufferInfo; } Resource; NGXResType Type; bool ReadWrite; };
#define NVSDK_CONV __cdecl
struct NVSDK_NGX_Parameter {
    virtual void NVSDK_CONV Set(const char*, unsigned long long) = 0;
    virtual void NVSDK_CONV Set(const char*, float) = 0;
    virtual void NVSDK_CONV Set(const char*, double) = 0;
    virtual void NVSDK_CONV Set(const char*, unsigned int) = 0;
    virtual void NVSDK_CONV Set(const char*, int) = 0;
    virtual void NVSDK_CONV Set(const char*, void*) = 0;
    virtual void NVSDK_CONV Set2(const char*, void*) = 0;
    virtual void NVSDK_CONV Set3(const char*, void*) = 0;
    virtual unsigned NVSDK_CONV Get(const char*, unsigned long long*) const = 0;
    virtual unsigned NVSDK_CONV Get(const char*, float*) const = 0;
    virtual unsigned NVSDK_CONV Get(const char*, double*) const = 0;
    virtual unsigned NVSDK_CONV Get(const char*, unsigned int*) const = 0;
    virtual unsigned NVSDK_CONV Get(const char*, int*) const = 0;
    virtual unsigned NVSDK_CONV Get(const char*, void**) const = 0;
    virtual unsigned NVSDK_CONV Get2(const char*, void**) const = 0;
    virtual unsigned NVSDK_CONV Get3(const char*, void**) const = 0;
    virtual void NVSDK_CONV Reset() = 0;
};

struct OwnParam final : NVSDK_NGX_Parameter {
    struct PV { int kind = 0; unsigned long long u = 0; float f = 0; double d = 0; void* p = nullptr; };
    std::map<std::string, PV> m;
    void NVSDK_CONV Set(const char* n, unsigned long long v) override { if (!n) return; auto& x = m[n]; x = {}; x.kind = 1; x.u = v; x.f = (float)v; x.d = (double)v; }
    void NVSDK_CONV Set(const char* n, float v) override { if (!n) return; auto& x = m[n]; x = {}; x.kind = 2; x.f = v; x.d = (double)v; x.u = (unsigned long long)v; }
    void NVSDK_CONV Set(const char* n, double v) override { if (!n) return; auto& x = m[n]; x = {}; x.kind = 3; x.d = v; x.f = (float)v; x.u = (unsigned long long)v; }
    void NVSDK_CONV Set(const char* n, unsigned int v) override { if (!n) return; auto& x = m[n]; x = {}; x.kind = 1; x.u = v; x.f = (float)v; x.d = (double)v; }
    void NVSDK_CONV Set(const char* n, int v) override { if (!n) return; auto& x = m[n]; x = {}; x.kind = 1; x.u = (unsigned)v; x.f = (float)v; x.d = (double)v; }
    void NVSDK_CONV Set(const char* n, void* v) override { if (!n) return; auto& x = m[n]; x = {}; x.kind = 4; x.p = v; x.u = (unsigned long long)v; }
    void NVSDK_CONV Set2(const char* n, void* v) override { Set(n, v); }
    void NVSDK_CONV Set3(const char* n, void* v) override { Set(n, v); }
    unsigned NVSDK_CONV Get(const char* n, unsigned long long* v) const override { if (!n || !v) return NGX_FAIL_InvalidParameter; auto it = m.find(n); if (it == m.end()) return NGX_FAIL_InvalidParameter; *v = it->second.u; return NGX_Success; }
    unsigned NVSDK_CONV Get(const char* n, float* v) const override { if (!n || !v) return NGX_FAIL_InvalidParameter; auto it = m.find(n); if (it == m.end()) return NGX_FAIL_InvalidParameter; *v = it->second.f; return NGX_Success; }
    unsigned NVSDK_CONV Get(const char* n, double* v) const override { if (!n || !v) return NGX_FAIL_InvalidParameter; auto it = m.find(n); if (it == m.end()) return NGX_FAIL_InvalidParameter; *v = it->second.d; return NGX_Success; }
    unsigned NVSDK_CONV Get(const char* n, unsigned int* v) const override { if (!n || !v) return NGX_FAIL_InvalidParameter; auto it = m.find(n); if (it == m.end()) return NGX_FAIL_InvalidParameter; *v = (unsigned)it->second.u; return NGX_Success; }
    unsigned NVSDK_CONV Get(const char* n, int* v) const override { if (!n || !v) return NGX_FAIL_InvalidParameter; auto it = m.find(n); if (it == m.end()) return NGX_FAIL_InvalidParameter; *v = (int)it->second.u; return NGX_Success; }
    unsigned NVSDK_CONV Get(const char* n, void** v) const override { if (!n || !v) return NGX_FAIL_InvalidParameter; auto it = m.find(n); if (it == m.end()) { *v = nullptr; return NGX_FAIL_InvalidParameter; } *v = it->second.p ? it->second.p : (void*)(uintptr_t)it->second.u; return NGX_Success; }
    unsigned NVSDK_CONV Get2(const char* n, void** v) const override { if (!n || !v) return NGX_FAIL_InvalidParameter; auto it = m.find(n); if (it == m.end()) return NGX_FAIL_InvalidParameter; *(float*)v = it->second.f; return NGX_Success; }
    unsigned NVSDK_CONV Get3(const char* n, void** v) const override { return Get(n, v); }
    void NVSDK_CONV Reset() override { m.clear(); }
};

typedef unsigned (NVSDK_CONV* PFN_CB)(float);
typedef unsigned (NVSDK_CONV* FnVkInitExt)(unsigned long long, const wchar_t*, VkInstance, VkPhysicalDevice, VkDevice, unsigned, const NVSDK_NGX_FeatureDiscoveryInfo*);
typedef unsigned (NVSDK_CONV* FnVkInit)(unsigned long long, const wchar_t*, VkInstance, VkPhysicalDevice, VkDevice);
typedef unsigned (NVSDK_CONV* FnVkCreateFeature)(VkCommandBuffer, int, NVSDK_NGX_Parameter*, NVSDK_NGX_Handle**);
typedef unsigned (NVSDK_CONV* FnVkCreateFeature1)(VkDevice, VkCommandBuffer, int, NVSDK_NGX_Parameter*, NVSDK_NGX_Handle**);
typedef unsigned (NVSDK_CONV* FnVkEvaluateFeature)(VkCommandBuffer, const NVSDK_NGX_Handle*, const NVSDK_NGX_Parameter*, PFN_CB);
typedef unsigned (NVSDK_CONV* FnVkAllocParams)(NVSDK_NGX_Parameter**);

static decltype(&GetModuleFileNameW) g_realGMFNW = nullptr;
static DWORD WINAPI SpoofedGetModuleFileNameW(HMODULE, LPWSTR filename, DWORD size) {
    static const wchar_t CALLER[] = L"nvngx.dll";
    const DWORD LEN = (DWORD)(sizeof(CALLER)/sizeof(CALLER[0])) - 1;
    if (!filename || !size) { SetLastError(ERROR_INSUFFICIENT_BUFFER); return 0; }
    if (size <= LEN) {
        if (size > 1) memcpy(filename, CALLER, (size-1)*sizeof(wchar_t));
        filename[size-1] = 0; SetLastError(ERROR_INSUFFICIENT_BUFFER); return size;
    }
    memcpy(filename, CALLER, sizeof(CALLER)); return LEN;
}
static void** FindImportSlot(HMODULE module, const char* functionName) {
    if (!module || !functionName) return nullptr;
    unsigned char* base = (unsigned char*)module;
    const IMAGE_DOS_HEADER* dos = (const IMAGE_DOS_HEADER*)base;
    if (dos->e_magic != IMAGE_DOS_SIGNATURE || dos->e_lfanew <= 0) return nullptr;
    const IMAGE_NT_HEADERS* nt = (const IMAGE_NT_HEADERS*)(base + dos->e_lfanew);
    if (nt->Signature != IMAGE_NT_SIGNATURE) return nullptr;
    const auto& dir = nt->OptionalHeader.DataDirectory[IMAGE_DIRECTORY_ENTRY_IMPORT];
    if (!dir.VirtualAddress || !dir.Size) return nullptr;
    IMAGE_IMPORT_DESCRIPTOR* desc = (IMAGE_IMPORT_DESCRIPTOR*)(base + dir.VirtualAddress);
    IMAGE_IMPORT_DESCRIPTOR* descEnd = (IMAGE_IMPORT_DESCRIPTOR*)(base + dir.VirtualAddress + dir.Size);
    for (; desc < descEnd && desc->Name; ++desc) {
        if (!desc->OriginalFirstThunk || !desc->FirstThunk) continue;
        IMAGE_THUNK_DATA* nameT = (IMAGE_THUNK_DATA*)(base + desc->OriginalFirstThunk);
        IMAGE_THUNK_DATA* addrT = (IMAGE_THUNK_DATA*)(base + desc->FirstThunk);
        for (; nameT->u1.AddressOfData; ++nameT, ++addrT) {
            if (IMAGE_SNAP_BY_ORDINAL(nameT->u1.Ordinal)) continue;
            const IMAGE_IMPORT_BY_NAME* imp = (const IMAGE_IMPORT_BY_NAME*)(base + (uint32_t)nameT->u1.AddressOfData);
            if (strcmp((const char*)imp->Name, functionName) == 0)
                return (void**)&addrT->u1.Function;
        }
    }
    return nullptr;
}
static decltype(&GetProcAddress) g_realGPA = nullptr;
static LONG WINAPI FakeWinVerifyTrust(HWND, GUID*, void*) { return 0; }
static BOOL WINAPI FakeCryptVerifySignatureW(void*, const void*, DWORD, void*, const void*, DWORD) { return TRUE; }
static FARPROC WINAPI SpoofedGetProcAddress(HMODULE module, const char* name) {
    if (name && strncmp(name, "wine_", 5) == 0) { SetLastError(ERROR_PROC_NOT_FOUND); return nullptr; }
    if (name && strcmp(name, "WinVerifyTrust") == 0) return (FARPROC)&FakeWinVerifyTrust;
    if (name && strcmp(name, "CryptVerifySignatureW") == 0) return (FARPROC)&FakeCryptVerifySignatureW;
    if (g_realGPA) return g_realGPA(module, name);
    SetLastError(ERROR_INVALID_FUNCTION);
    return nullptr;
}
static bool PatchIat(HMODULE module, const char* funcName, void* hook, void** origOut) {
    void** slot = FindImportSlot(module, funcName);
    if (!slot) return false;
    DWORD old = 0;
    if (!VirtualProtect(slot, sizeof(void*), PAGE_READWRITE, &old)) return false;
    *origOut = (void*)InterlockedExchangePointer((void* volatile*)slot, hook);
    VirtualProtect(slot, sizeof(void*), old, &old);
    FlushInstructionCache(GetCurrentProcess(), slot, sizeof(void*));
    return true;
}
static bool InstallCallerSpoof(HMODULE module) {
    bool ok = PatchIat(module, "GetModuleFileNameW", (void*)&SpoofedGetModuleFileNameW, (void**)&g_realGMFNW);
    PatchIat(module, "GetProcAddress", (void*)&SpoofedGetProcAddress, (void**)&g_realGPA);
    return ok;
}

struct NGXLoggingInfo { void* LoggingCallback; unsigned MinimumLoggingLevel; unsigned char DisableOtherLoggingSinks; unsigned char pad[3]; };
struct NGXPathListInfo { const wchar_t* const* Path; unsigned Length; unsigned pad2[1]; };
struct NGXFeatureCommonInfo { NGXPathListInfo PathListInfo; void* InternalData; NGXLoggingInfo LoggingInfo; };
struct NGXAppId { unsigned IdentifierType; union { void* ProjectDesc; unsigned long long ApplicationId; } v; };
struct NGXFDI { unsigned SDKVersion; int FeatureID; NGXAppId Identifier; const wchar_t* ApplicationDataPath; NGXFeatureCommonInfo* FeatureInfo; };
static void NVSDK_CONV NgxLogCb(const char*, unsigned, unsigned) {}

static void* g_vk = nullptr;
static PFN_vkGetInstanceProcAddr g_gipa = nullptr;
static PFN_vkGetDeviceProcAddr g_gdpa = nullptr;
static VkInstance g_inst = VK_NULL_HANDLE;
static VkPhysicalDevice g_pd = VK_NULL_HANDLE;
static VkDevice g_dev = VK_NULL_HANDLE;
static VkQueue g_queue = VK_NULL_HANDLE;
static VkCommandBuffer g_cmd = VK_NULL_HANDLE;
static VkPhysicalDeviceMemoryProperties g_memProps{};
static FnVkInitExt g_initExt = nullptr;
static FnVkInit g_init = nullptr;
static FnVkCreateFeature g_create = nullptr;
static FnVkCreateFeature1 g_create1 = nullptr;
static FnVkEvaluateFeature g_eval = nullptr;
static FnVkAllocParams g_allocP = nullptr;
static HMODULE g_coreDll = nullptr;

static PFN_vkCreateImage pCreateImage;
static PFN_vkGetImageMemoryRequirements pGetImgReq;
static PFN_vkAllocateMemory pAllocMem;
static PFN_vkBindImageMemory pBindImg;
static PFN_vkCreateImageView pCreateView;
static PFN_vkCreateBuffer pCreateBuf;
static PFN_vkGetBufferMemoryRequirements pGetBufReq;
static PFN_vkBindBufferMemory pBindBuf;
static PFN_vkMapMemory pMapMem;
static PFN_vkBeginCommandBuffer pBeginCmd;
static PFN_vkEndCommandBuffer pEndCmd;
static PFN_vkQueueSubmit pQueueSubmit;
static PFN_vkQueueWaitIdle pQueueWaitIdle;
static PFN_vkCmdPipelineBarrier pBarrier;
static PFN_vkCmdCopyBufferToImage pCopyB2I;
static PFN_vkCmdCopyImageToBuffer pCopyI2B;
static PFN_vkCmdCopyImage pCopyImg;

struct ResolutionCtx {
    uint32_t W = 0, H = 0;
    VkDeviceSize frameBytes = 0;
    VkImage imgC = VK_NULL_HANDLE, imgO = VK_NULL_HANDLE, imgMV = VK_NULL_HANDLE, imgD = VK_NULL_HANDLE;
    VkImageView viewC = VK_NULL_HANDLE, viewO = VK_NULL_HANDLE, viewMV = VK_NULL_HANDLE, viewD = VK_NULL_HANDLE;
    VkDeviceMemory memC = VK_NULL_HANDLE, memO = VK_NULL_HANDLE, memMV = VK_NULL_HANDLE, memD = VK_NULL_HANDLE;
    VkBuffer staging = VK_NULL_HANDLE;
    VkDeviceMemory smem = VK_NULL_HANDLE;
    void* sdata = nullptr;
    // V3: real depth (R32F device Z) and motion (RG16F pixels, prev - cur) staging.
    VkBuffer stagingD = VK_NULL_HANDLE, stagingMV = VK_NULL_HANDLE;
    VkDeviceMemory smemD = VK_NULL_HANDLE, smemMV = VK_NULL_HANDLE;
    void* sdataD = nullptr;
    void* sdataMV = nullptr;
    NVSDK_NGX_Parameter* params1 = nullptr;
    NVSDK_NGX_Parameter* params2 = nullptr;
    OwnParam own1, own2;
    NVSDK_NGX_Handle* handle1 = nullptr;
    NVSDK_NGX_Handle* handle2 = nullptr;
    NVSDK_NGX_Resource_VK resIn{}, resOut{}, resMV{}, resD{};
    bool ready = false;
};

static std::map<uint64_t, ResolutionCtx*> g_ctxs;

static bool makeImage(uint32_t w, uint32_t h, VkFormat fmt, VkImageUsageFlags usage, VkImage* img, VkImageView* view, VkDeviceMemory* mem) {
    VkImageCreateInfo ii{}; ii.sType = VK_STRUCTURE_TYPE_IMAGE_CREATE_INFO; ii.imageType = VK_IMAGE_TYPE_2D;
    ii.format = fmt; ii.extent = {w, h, 1}; ii.mipLevels = 1; ii.arrayLayers = 1; ii.samples = VK_SAMPLE_COUNT_1_BIT;
    ii.tiling = VK_IMAGE_TILING_OPTIMAL; ii.usage = usage; ii.initialLayout = VK_IMAGE_LAYOUT_UNDEFINED;
    if (pCreateImage(g_dev, &ii, nullptr, img) != VK_SUCCESS) return false;
    VkMemoryRequirements mr{}; pGetImgReq(g_dev, *img, &mr);
    uint32_t typeIdx = 0; bool foundMem = false;
    for (uint32_t t = 0; t < g_memProps.memoryTypeCount; ++t)
        if ((mr.memoryTypeBits & (1u << t)) && (g_memProps.memoryTypes[t].propertyFlags & VK_MEMORY_PROPERTY_DEVICE_LOCAL_BIT)) { typeIdx = t; foundMem = true; break; }
    if (!foundMem) for (uint32_t t = 0; t < g_memProps.memoryTypeCount; ++t) if (mr.memoryTypeBits & (1u << t)) { typeIdx = t; break; }
    VkMemoryAllocateInfo mai{}; mai.sType = VK_STRUCTURE_TYPE_MEMORY_ALLOCATE_INFO; mai.allocationSize = mr.size; mai.memoryTypeIndex = typeIdx;
    if (pAllocMem(g_dev, &mai, nullptr, mem) != VK_SUCCESS) return false;
    if (pBindImg(g_dev, *img, *mem, 0) != VK_SUCCESS) return false;
    VkImageViewCreateInfo vi{}; vi.sType = VK_STRUCTURE_TYPE_IMAGE_VIEW_CREATE_INFO; vi.image = *img; vi.viewType = VK_IMAGE_VIEW_TYPE_2D;
    vi.format = fmt; vi.subresourceRange = {VK_IMAGE_ASPECT_COLOR_BIT, 0, 1, 0, 1};
    if (pCreateView(g_dev, &vi, nullptr, view) != VK_SUCCESS) return false;
    return true;
}

static void barrierImg(VkImage img, VkImageLayout from, VkImageLayout to) {
    VkImageMemoryBarrier bar{}; bar.sType = VK_STRUCTURE_TYPE_IMAGE_MEMORY_BARRIER;
    bar.srcQueueFamilyIndex = VK_QUEUE_FAMILY_IGNORED; bar.dstQueueFamilyIndex = VK_QUEUE_FAMILY_IGNORED;
    bar.image = img; bar.subresourceRange = {VK_IMAGE_ASPECT_COLOR_BIT,0,1,0,1};
    bar.oldLayout = from; bar.newLayout = to;
    bar.srcAccessMask = VK_ACCESS_MEMORY_READ_BIT | VK_ACCESS_MEMORY_WRITE_BIT;
    bar.dstAccessMask = VK_ACCESS_MEMORY_READ_BIT | VK_ACCESS_MEMORY_WRITE_BIT;
    pBarrier(g_cmd, VK_PIPELINE_STAGE_ALL_COMMANDS_BIT, VK_PIPELINE_STAGE_ALL_COMMANDS_BIT, 0, 0, nullptr, 0, nullptr, 1, &bar);
}

static NVSDK_NGX_Parameter* allocParamBlock(OwnParam* fallback) {
    if (g_coreDll) {
        auto coreAlloc = reinterpret_cast<FnVkAllocParams>(reinterpret_cast<void*>(GetProcAddress(g_coreDll, "NVSDK_NGX_VULKAN_AllocateParameters")));
        if (coreAlloc) {
            NVSDK_NGX_Parameter* p = nullptr;
            if (coreAlloc(&p) == NGX_Success && p) return p;
        }
    }
    if (g_allocP) {
        NVSDK_NGX_Parameter* p = nullptr;
        if (g_allocP(&p) == NGX_Success && p) return p;
    }
    return fallback;
}

static void initNRParams(NVSDK_NGX_Parameter* p, ResolutionCtx* ctx, unsigned preset) {
    p->Reset();
    p->Set("Width", ctx->W); p->Set("Height", ctx->H);
    p->Set("DLSSNR.Width", ctx->W); p->Set("DLSSNR.Height", ctx->H);
    p->Set("DLSSNR.InputWidth", ctx->W); p->Set("DLSSNR.InputHeight", ctx->H);
    p->Set("DLSSNR.OutputWidth", ctx->W); p->Set("DLSSNR.OutputHeight", ctx->H);
    p->Set("DLSSNR.Output.Width", ctx->W); p->Set("DLSSNR.Output.Height", ctx->H);
    p->Set("DLSSNR.Upscaling", 0u);
    p->Set("DLSSNR.Enabled", 1u);
    p->Set("DLSSNR.Scale", 1.0f); p->Set("DLSSNR.ScalingRatio", 1.0f);
    p->Set("DLSSNR.Hint.Render.Preset", preset);
    p->Set("DLSSNR.Intensity", 1.0f);
    p->Set("DLSSNR.Style", 0u);
    p->Set("DLSSNR.LocalStructureStrength", 0.5f);
    p->Set("DLSSNR.LocalToneStrength", 0.0f);
    p->Set("DLSSNR.UseAutoMask", 0u);
    p->Set("DLSSNR.UICorrection", 0u);
    p->Set("PerfQualityValue", 1u);
    p->Set("CreationNodeMask", 1u); p->Set("VisibilityNodeMask", 1u);
    p->Set("FreeMemOnReleaseFeature", 0u);
}

static void bindNRResources(NVSDK_NGX_Parameter* p, ResolutionCtx* ctx) {
    p->Set("Color", (void*)&ctx->resIn);
    p->Set("Output", (void*)&ctx->resOut);
    p->Set("MVec", (void*)&ctx->resMV);
    p->Set("Depth", (void*)&ctx->resD);
    p->Set("DLSSNR.Color", (void*)&ctx->resIn);
    p->Set("DLSSNR.Output", (void*)&ctx->resOut);
    p->Set("DLSSNR.MVec", (void*)&ctx->resMV);
    p->Set("DLSSNR.Depth", (void*)&ctx->resD);
    p->Set("DLSSNR.Enabled", 1u);
    p->Set("DLSSNR.DepthInverted", 1u);
    p->Set("DLSSNR.ColorSubrectBaseX", 0u); p->Set("DLSSNR.ColorSubrectBaseY", 0u);
    p->Set("DLSSNR.ColorSubrectWidth", ctx->W); p->Set("DLSSNR.ColorSubrectHeight", ctx->H);
    p->Set("DLSSNR.OutputSubrectBaseX", 0u); p->Set("DLSSNR.OutputSubrectBaseY", 0u);
    p->Set("DLSSNR.OutputSubrectWidth", ctx->W); p->Set("DLSSNR.OutputSubrectHeight", ctx->H);
    p->Set("DLSSNR.DepthSubrectBaseX", 0u); p->Set("DLSSNR.DepthSubrectBaseY", 0u);
    p->Set("DLSSNR.DepthSubrectWidth", ctx->W); p->Set("DLSSNR.DepthSubrectHeight", ctx->H);
    p->Set("DLSSNR.MVecSubrectBaseX", 0u); p->Set("DLSSNR.MVecSubrectBaseY", 0u);
    p->Set("DLSSNR.MVecSubrectWidth", ctx->W); p->Set("DLSSNR.MVecSubrectHeight", ctx->H);
    p->Set("DLSSNR.MVecScaleX", 1.0f); p->Set("DLSSNR.MVecScaleY", 1.0f);
}

static ResolutionCtx* getOrCreateCtx(uint32_t W, uint32_t H, unsigned preset) {
    uint64_t key = ((uint64_t)W << 32) | (uint64_t)H;
    auto it = g_ctxs.find(key);
    if (it != g_ctxs.end()) return it->second;

    LOG("[ctx] allocating Vulkan + dual NGX Feature 18 (preset=%u) for %ux%u...", preset, W, H);
    ResolutionCtx* c = new ResolutionCtx();
    c->W = W; c->H = H; c->frameBytes = (VkDeviceSize)W * H * 4;
    if (!makeImage(W, H, VK_FORMAT_R8G8B8A8_UNORM, VK_IMAGE_USAGE_SAMPLED_BIT | VK_IMAGE_USAGE_TRANSFER_DST_BIT, &c->imgC, &c->viewC, &c->memC)) return nullptr;
    if (!makeImage(W, H, VK_FORMAT_R8G8B8A8_UNORM, VK_IMAGE_USAGE_SAMPLED_BIT | VK_IMAGE_USAGE_STORAGE_BIT | VK_IMAGE_USAGE_COLOR_ATTACHMENT_BIT | VK_IMAGE_USAGE_TRANSFER_SRC_BIT, &c->imgO, &c->viewO, &c->memO)) return nullptr;
    if (!makeImage(W, H, VK_FORMAT_R16G16_SFLOAT, VK_IMAGE_USAGE_SAMPLED_BIT | VK_IMAGE_USAGE_TRANSFER_DST_BIT, &c->imgMV, &c->viewMV, &c->memMV)) return nullptr;
    if (!makeImage(W, H, VK_FORMAT_R32_SFLOAT, VK_IMAGE_USAGE_SAMPLED_BIT | VK_IMAGE_USAGE_TRANSFER_DST_BIT, &c->imgD, &c->viewD, &c->memD)) return nullptr;

    VkBufferCreateInfo sbci{}; sbci.sType = VK_STRUCTURE_TYPE_BUFFER_CREATE_INFO; sbci.size = c->frameBytes;
    sbci.usage = VK_BUFFER_USAGE_TRANSFER_SRC_BIT | VK_BUFFER_USAGE_TRANSFER_DST_BIT;
    if (pCreateBuf(g_dev, &sbci, nullptr, &c->staging) != VK_SUCCESS) return nullptr;
    VkMemoryRequirements smr{}; pGetBufReq(g_dev, c->staging, &smr);
    uint32_t stype = UINT32_MAX;
    // Prefer HOST_CACHED: the CPU reads the enhanced frame back out of staging every frame, and
    // uncached (write-combined) memory made that 8 MB read take ~57 ms.
    for (uint32_t t = 0; t < g_memProps.memoryTypeCount && stype == UINT32_MAX; ++t) {
        VkMemoryPropertyFlags f = g_memProps.memoryTypes[t].propertyFlags;
        if ((smr.memoryTypeBits & (1u << t)) && (f & VK_MEMORY_PROPERTY_HOST_VISIBLE_BIT) && (f & VK_MEMORY_PROPERTY_HOST_CACHED_BIT)
            && (f & VK_MEMORY_PROPERTY_HOST_COHERENT_BIT)) stype = t;
    }
    for (uint32_t t = 0; t < g_memProps.memoryTypeCount && stype == UINT32_MAX; ++t)
        if ((smr.memoryTypeBits & (1u << t)) && (g_memProps.memoryTypes[t].propertyFlags & VK_MEMORY_PROPERTY_HOST_VISIBLE_BIT)) stype = t;
    VkMemoryAllocateInfo smai{}; smai.sType = VK_STRUCTURE_TYPE_MEMORY_ALLOCATE_INFO; smai.allocationSize = smr.size; smai.memoryTypeIndex = stype;
    if (pAllocMem(g_dev, &smai, nullptr, &c->smem) != VK_SUCCESS) return nullptr;
    pBindBuf(g_dev, c->staging, c->smem, 0);
    pMapMem(g_dev, c->smem, 0, c->frameBytes, 0, &c->sdata);
    for (int extra = 0; extra < 2; ++extra) {
        VkBuffer* buf = extra == 0 ? &c->stagingD : &c->stagingMV;
        VkDeviceMemory* mem = extra == 0 ? &c->smemD : &c->smemMV;
        void** data = extra == 0 ? &c->sdataD : &c->sdataMV;
        if (pCreateBuf(g_dev, &sbci, nullptr, buf) != VK_SUCCESS) return nullptr;
        if (pAllocMem(g_dev, &smai, nullptr, mem) != VK_SUCCESS) return nullptr;
        pBindBuf(g_dev, *buf, *mem, 0);
        pMapMem(g_dev, *mem, 0, c->frameBytes, 0, data);
    }

    c->resIn.Type = NGX_VK_IMAGE_VIEW; c->resIn.ReadWrite = false;
    c->resIn.Resource.ImageViewInfo = {c->viewC, c->imgC, {VK_IMAGE_ASPECT_COLOR_BIT,0,1,0,1}, VK_FORMAT_R8G8B8A8_UNORM, W, H};
    c->resOut.Type = NGX_VK_IMAGE_VIEW; c->resOut.ReadWrite = true;
    c->resOut.Resource.ImageViewInfo = {c->viewO, c->imgO, {VK_IMAGE_ASPECT_COLOR_BIT,0,1,0,1}, VK_FORMAT_R8G8B8A8_UNORM, W, H};
    c->resMV.Type = NGX_VK_IMAGE_VIEW; c->resMV.ReadWrite = false;
    c->resMV.Resource.ImageViewInfo = {c->viewMV, c->imgMV, {VK_IMAGE_ASPECT_COLOR_BIT,0,1,0,1}, VK_FORMAT_R16G16_SFLOAT, W, H};
    c->resD.Type = NGX_VK_IMAGE_VIEW; c->resD.ReadWrite = false;
    c->resD.Resource.ImageViewInfo = {c->viewD, c->imgD, {VK_IMAGE_ASPECT_COLOR_BIT,0,1,0,1}, VK_FORMAT_R32_SFLOAT, W, H};

    c->params1 = allocParamBlock(&c->own1);
    c->params2 = allocParamBlock(&c->own2);
    initNRParams(c->params1, c, preset);
    initNRParams(c->params2, c, preset);

    VkCommandBufferBeginInfo bi{}; bi.sType = VK_STRUCTURE_TYPE_COMMAND_BUFFER_BEGIN_INFO; bi.flags = VK_COMMAND_BUFFER_USAGE_ONE_TIME_SUBMIT_BIT;
    pBeginCmd(g_cmd, &bi);
    unsigned r1 = g_create1 ? g_create1(g_dev, g_cmd, 18, c->params1, &c->handle1) : g_create(g_cmd, 18, c->params1, &c->handle1);
    unsigned r2 = g_create1 ? g_create1(g_dev, g_cmd, 18, c->params2, &c->handle2) : g_create(g_cmd, 18, c->params2, &c->handle2);
    pEndCmd(g_cmd);
    if (!NGX_SUCCEED(r1) || !c->handle1 || !NGX_SUCCEED(r2) || !c->handle2) {
        LOG("[ctx] CreateFeature(18) failed r1=0x%08X r2=0x%08X", r1, r2);
        return nullptr;
    }
    VkSubmitInfo si{}; si.sType = VK_STRUCTURE_TYPE_SUBMIT_INFO; si.commandBufferCount = 1; si.pCommandBuffers = &g_cmd;
    pQueueSubmit(g_queue, 1, &si, VK_NULL_HANDLE);
    pQueueWaitIdle(g_queue);

    bindNRResources(c->params1, c);
    bindNRResources(c->params2, c);

    VkBufferImageCopy copy{}; copy.imageSubresource = {VK_IMAGE_ASPECT_COLOR_BIT,0,0,1}; copy.imageExtent = {W, H, 1};
    memset(c->sdata, 0, (size_t)c->frameBytes);
    pBeginCmd(g_cmd, &bi);
    barrierImg(c->imgMV, VK_IMAGE_LAYOUT_UNDEFINED, VK_IMAGE_LAYOUT_TRANSFER_DST_OPTIMAL);
    pCopyB2I(g_cmd, c->staging, c->imgMV, VK_IMAGE_LAYOUT_TRANSFER_DST_OPTIMAL, 1, &copy);
    barrierImg(c->imgMV, VK_IMAGE_LAYOUT_TRANSFER_DST_OPTIMAL, VK_IMAGE_LAYOUT_SHADER_READ_ONLY_OPTIMAL);
    pEndCmd(g_cmd);
    pQueueSubmit(g_queue, 1, &si, VK_NULL_HANDLE); pQueueWaitIdle(g_queue);

    float* fp = (float*)c->sdata;
    for (size_t pi = 0; pi < (size_t)W * H; ++pi) fp[pi] = 0.5f;
    pBeginCmd(g_cmd, &bi);
    barrierImg(c->imgD, VK_IMAGE_LAYOUT_UNDEFINED, VK_IMAGE_LAYOUT_TRANSFER_DST_OPTIMAL);
    pCopyB2I(g_cmd, c->staging, c->imgD, VK_IMAGE_LAYOUT_TRANSFER_DST_OPTIMAL, 1, &copy);
    barrierImg(c->imgD, VK_IMAGE_LAYOUT_TRANSFER_DST_OPTIMAL, VK_IMAGE_LAYOUT_SHADER_READ_ONLY_OPTIMAL);
    pEndCmd(g_cmd);
    pQueueSubmit(g_queue, 1, &si, VK_NULL_HANDLE); pQueueWaitIdle(g_queue);

    c->ready = true;
    g_ctxs[key] = c;
    LOG("[ctx] READY %ux%u dual handles h1=%p h2=%p", W, H, (void*)c->handle1, (void*)c->handle2);
    return c;
}

static uint16_t floatToHalf(float f) {
    uint32_t x; memcpy(&x, &f, 4);
    uint32_t sign = (x >> 16) & 0x8000u;
    int32_t exp = (int32_t)((x >> 23) & 0xFF) - 127 + 15;
    uint32_t mant = x & 0x7FFFFFu;
    if (exp <= 0) return (uint16_t)sign;
    if (exp >= 31) return (uint16_t)(sign | 0x7C00u);
    return (uint16_t)(sign | ((uint32_t)exp << 10) | ((mant + 0x1000u) >> 13));
}

// UE5 GBufferVelocity (R16G16 UNORM, VELOCITY_ENCODE_GAMMA) -> NGX motion in pixels, prev - cur.
// V = cur_ndc - prev_ndc (y up); prev_px - cur_px = (-V.x * W/2, +V.y * H/2). Unwritten (x == 0) -> 0.
static float decodeUEVelocityComponent(uint16_t e) {
    const float invDiv = 1.0f / (0.499f * 0.5f);
    float v = (float)e / 65535.0f * invDiv - 32767.0f / 65535.0f * invDiv;
    return v * fabsf(v) * 0.5f;  // VELOCITY_ENCODE_GAMMA
}

// UE5 GBufferVelocity (R16G16 UNORM, gamma encoded) -> NGX motion in pixels, prev - cur, as RG16F.
// V = cur_ndc - prev_ndc (y up); prev_px - cur_px = (-V.x * W/2, +V.y * H/2). Unwritten (x == 0) -> 0.
// Each channel is a 16-bit code, so two 64K lookup tables replace the per-pixel math (10 ms -> ~1 ms).
static void decodeUEVelocityToNGX(const uint32_t* raw, uint16_t* outRG16F, uint32_t W, uint32_t H) {
    static std::vector<uint16_t> lutX, lutY;
    static uint32_t lutW = 0, lutH = 0;
    if (lutW != W || lutH != H) {
        lutX.resize(65536); lutY.resize(65536);
        for (uint32_t e = 0; e < 65536; ++e) {
            float v = decodeUEVelocityComponent((uint16_t)e);
            lutX[e] = floatToHalf(-v * 0.5f * (float)W);
            lutY[e] = floatToHalf(v * 0.5f * (float)H);
        }
        lutW = W; lutH = H;
    }
    const uint16_t* lx = lutX.data();
    const uint16_t* ly = lutY.data();
    for (size_t i = 0, n = (size_t)W * H; i < n; ++i) {
        uint32_t texel = raw[i];
        uint16_t ex = (uint16_t)(texel & 0xFFFFu);
        uint32_t packed = ex ? ((uint32_t)lx[ex] | ((uint32_t)ly[texel >> 16] << 16)) : 0u;
        memcpy(outRG16F + 2 * i, &packed, 4);
    }
}

static void uploadDepthMotion(ResolutionCtx* c, bool depth, bool motion) {
    if (!depth && !motion) return;
    VkCommandBufferBeginInfo bi{}; bi.sType = VK_STRUCTURE_TYPE_COMMAND_BUFFER_BEGIN_INFO; bi.flags = VK_COMMAND_BUFFER_USAGE_ONE_TIME_SUBMIT_BIT;
    VkBufferImageCopy copy{}; copy.imageSubresource = {VK_IMAGE_ASPECT_COLOR_BIT,0,0,1}; copy.imageExtent = {c->W, c->H, 1};
    pBeginCmd(g_cmd, &bi);
    if (depth) {
        barrierImg(c->imgD, VK_IMAGE_LAYOUT_SHADER_READ_ONLY_OPTIMAL, VK_IMAGE_LAYOUT_TRANSFER_DST_OPTIMAL);
        pCopyB2I(g_cmd, c->stagingD, c->imgD, VK_IMAGE_LAYOUT_TRANSFER_DST_OPTIMAL, 1, &copy);
        barrierImg(c->imgD, VK_IMAGE_LAYOUT_TRANSFER_DST_OPTIMAL, VK_IMAGE_LAYOUT_SHADER_READ_ONLY_OPTIMAL);
    }
    if (motion) {
        barrierImg(c->imgMV, VK_IMAGE_LAYOUT_SHADER_READ_ONLY_OPTIMAL, VK_IMAGE_LAYOUT_TRANSFER_DST_OPTIMAL);
        pCopyB2I(g_cmd, c->stagingMV, c->imgMV, VK_IMAGE_LAYOUT_TRANSFER_DST_OPTIMAL, 1, &copy);
        barrierImg(c->imgMV, VK_IMAGE_LAYOUT_TRANSFER_DST_OPTIMAL, VK_IMAGE_LAYOUT_SHADER_READ_ONLY_OPTIMAL);
    }
    pEndCmd(g_cmd);
    VkSubmitInfo si{}; si.sType = VK_STRUCTURE_TYPE_SUBMIT_INFO; si.commandBufferCount = 1; si.pCommandBuffers = &g_cmd;
    pQueueSubmit(g_queue, 1, &si, VK_NULL_HANDLE);
    pQueueWaitIdle(g_queue);
}

int main(int, char**) {
    unsigned defW = 1344, defH = 768;
    if (const char* fw = getenv("GATE_W")) defW = (unsigned)atoi(fw);
    if (const char* fh = getenv("GATE_H")) defH = (unsigned)atoi(fh);

    g_vk = LoadLibraryA("vulkan-1.dll");
    if (!g_vk) return 20;
    g_gipa = reinterpret_cast<PFN_vkGetInstanceProcAddr>(reinterpret_cast<void*>(GetProcAddress((HMODULE)g_vk, "vkGetInstanceProcAddr")));
    g_gdpa = reinterpret_cast<PFN_vkGetDeviceProcAddr>(reinterpret_cast<void*>(GetProcAddress((HMODULE)g_vk, "vkGetDeviceProcAddr")));
    auto vkCreateInstance = reinterpret_cast<PFN_vkCreateInstance>(g_gipa(VK_NULL_HANDLE, "vkCreateInstance"));

    VkApplicationInfo app{}; app.sType = VK_STRUCTURE_TYPE_APPLICATION_INFO; app.pApplicationName = "vf-dlss5-daemon"; app.apiVersion = VK_MAKE_VERSION(1, 2, 0);
    VkInstanceCreateInfo ici{}; ici.sType = VK_STRUCTURE_TYPE_INSTANCE_CREATE_INFO; ici.pApplicationInfo = &app;
    if (vkCreateInstance(&ici, nullptr, &g_inst) != VK_SUCCESS) return 21;

    auto vkEnumPD = reinterpret_cast<PFN_vkEnumeratePhysicalDevices>(g_gipa(g_inst, "vkEnumeratePhysicalDevices"));
    auto vkGetPDP = reinterpret_cast<PFN_vkGetPhysicalDeviceProperties>(g_gipa(g_inst, "vkGetPhysicalDeviceProperties"));
    auto vkGetQFP = reinterpret_cast<PFN_vkGetPhysicalDeviceQueueFamilyProperties>(g_gipa(g_inst, "vkGetPhysicalDeviceQueueFamilyProperties"));
    auto vkCreateDev = reinterpret_cast<PFN_vkCreateDevice>(g_gipa(g_inst, "vkCreateDevice"));
    auto vkGetQueue = reinterpret_cast<PFN_vkGetDeviceQueue>(g_gipa(g_inst, "vkGetDeviceQueue"));
    auto vkCreatePool = reinterpret_cast<PFN_vkCreateCommandPool>(g_gipa(g_inst, "vkCreateCommandPool"));
    auto vkAllocCmds = reinterpret_cast<PFN_vkAllocateCommandBuffers>(g_gipa(g_inst, "vkAllocateCommandBuffers"));
    auto vkEnumExt = reinterpret_cast<PFN_vkEnumerateDeviceExtensionProperties>(g_gipa(g_inst, "vkEnumerateDeviceExtensionProperties"));
    auto vkGetFeats = reinterpret_cast<PFN_vkGetPhysicalDeviceFeatures>(g_gipa(g_inst, "vkGetPhysicalDeviceFeatures"));
    auto vkGetMemProps = reinterpret_cast<PFN_vkGetPhysicalDeviceMemoryProperties>(g_gipa(g_inst, "vkGetPhysicalDeviceMemoryProperties"));

    uint32_t n = 0; vkEnumPD(g_inst, &n, nullptr);
    if (!n) return 22;
    VkPhysicalDevice* pds = new VkPhysicalDevice[n]; vkEnumPD(g_inst, &n, pds);
    uint32_t qfam = 0; bool found = false;
    for (uint32_t i = 0; i < n; ++i) {
        VkPhysicalDeviceProperties p{}; vkGetPDP(pds[i], &p);
        if (p.vendorID == 0x10DE && !found) {
            LOG("GPU selected: %s", p.deviceName);
            g_pd = pds[i];
            uint32_t qn = 0; vkGetQFP(g_pd, &qn, nullptr);
            VkQueueFamilyProperties* qps = new VkQueueFamilyProperties[qn]; vkGetQFP(g_pd, &qn, qps);
            for (uint32_t q = 0; q < qn; ++q) if (qps[q].queueFlags & VK_QUEUE_GRAPHICS_BIT) { qfam = q; break; }
            delete[] qps; found = true;
        }
    }
    delete[] pds;
    if (!found) return 23;

    uint32_t extCount = 0; vkEnumExt(g_pd, nullptr, &extCount, nullptr);
    VkExtensionProperties* exts = new VkExtensionProperties[extCount ? extCount : 1];
    vkEnumExt(g_pd, nullptr, &extCount, exts);
    const char** extNames = new const char*[extCount ? extCount : 1];
    uint32_t used = 0;
    static const char* want[] = {
        "VK_KHR_get_memory_requirements2","VK_KHR_bind_memory2","VK_KHR_dedicated_allocation",
        "VK_KHR_timeline_semaphore","VK_KHR_synchronization2","VK_KHR_create_renderpass2",
        "VK_KHR_depth_stencil_resolve","VK_KHR_draw_indirect_count","VK_KHR_dynamic_rendering",
        "VK_KHR_format_feature_flags2","VK_KHR_maintenance1","VK_KHR_maintenance2","VK_KHR_maintenance3",
        "VK_KHR_maintenance4","VK_KHR_multiview","VK_KHR_push_descriptor",
        "VK_KHR_sampler_ycbcr_conversion","VK_KHR_shader_draw_parameters","VK_KHR_shader_float16_int8",
        "VK_KHR_shader_float_controls","VK_KHR_spirv_1_4","VK_KHR_uniform_buffer_standard_layout",
        "VK_KHR_variable_pointers","VK_KHR_16bit_storage","VK_KHR_shader_atomic_int64",
        "VK_EXT_extended_dynamic_state","VK_EXT_extended_dynamic_state2","VK_EXT_extended_dynamic_state3",
        "VK_EXT_robustness2","VK_EXT_shader_demote_to_helper_invocation","VK_EXT_vertex_attribute_divisor",
        "VK_EXT_external_memory_host","VK_EXT_memory_budget","VK_EXT_separate_stencil_usage",
        "VK_EXT_shader_subgroup_ballot","VK_EXT_shader_subgroup_vote","VK_EXT_descriptor_indexing",
        "VK_KHR_buffer_device_address","VK_KHR_deferred_host_operations","VK_KHR_pipeline_executable_properties",
        "VK_NV_device_diagnostic_checkpoints","VK_NV_shader_subgroup_partitioned","VK_NV_mesh_shader",
        "VK_NV_cuda_kernel_launch","VK_NV_low_latency2","VK_NVX_multiview_per_view_attributes",
        "VK_NVX_binary_import","VK_NVX_cuda_kernel_launch","VK_NVX_image_view_handle",
        "VK_NV_ray_tracing","VK_NV_ray_tracing2","VK_NV_device_generated_commands",
        "VK_NV_shader_sm_builtins","VK_NV_fragment_shader_barycentric","VK_NV_compute_shader_derivatives",
        "VK_NV_shader_image_footprint","VK_NV_cooperative_matrix","VK_NV_cooperative_matrix2",
        "VK_NV_copy_memory_indirect","VK_NV_device_diagnostics_config","VK_NV_linear_color_attachment",
        "VK_NV_memory_decompression","VK_NV_ray_tracing_motion_blur","VK_NV_representative_fragment_test",
        "VK_EXT_image_drm_format_modifier","VK_KHR_external_memory","VK_KHR_external_memory_fd",
        "VK_KHR_external_semaphore","VK_KHR_external_semaphore_fd","VK_KHR_external_fence",
        "VK_KHR_external_fence_fd","VK_KHR_get_physical_device_properties2","VK_KHR_driver_properties",
        "VK_KHR_sampler_mirror_clamp_to_edge","VK_KHR_shader_non_semantic_info", nullptr
    };
    for (uint32_t i = 0; i < extCount; ++i) {
        for (int k = 0; want[k]; ++k) if (strcmp(exts[i].extensionName, want[k]) == 0) { extNames[used++] = exts[i].extensionName; break; }
    }
    float prio = 1.0f;
    VkDeviceQueueCreateInfo qci{}; qci.sType = VK_STRUCTURE_TYPE_DEVICE_QUEUE_CREATE_INFO; qci.queueFamilyIndex = qfam; qci.queueCount = 1; qci.pQueuePriorities = &prio;
    VkPhysicalDeviceFeatures feats{}; vkGetFeats(g_pd, &feats);
    VkDeviceCreateInfo dci{}; dci.sType = VK_STRUCTURE_TYPE_DEVICE_CREATE_INFO; dci.queueCreateInfoCount = 1; dci.pQueueCreateInfos = &qci;
    dci.enabledExtensionCount = used; dci.ppEnabledExtensionNames = extNames; dci.pEnabledFeatures = &feats;
    if (vkCreateDev(g_pd, &dci, nullptr, &g_dev) != VK_SUCCESS) return 24;
    vkGetMemProps(g_pd, &g_memProps);
    vkGetQueue(g_dev, qfam, 0, &g_queue);

    VkCommandPoolCreateInfo pci{}; pci.sType = VK_STRUCTURE_TYPE_COMMAND_POOL_CREATE_INFO; pci.queueFamilyIndex = qfam; pci.flags = VK_COMMAND_POOL_CREATE_RESET_COMMAND_BUFFER_BIT;
    VkCommandPool pool; if (vkCreatePool(g_dev, &pci, nullptr, &pool) != VK_SUCCESS) return 25;
    VkCommandBufferAllocateInfo cai{}; cai.sType = VK_STRUCTURE_TYPE_COMMAND_BUFFER_ALLOCATE_INFO; cai.commandPool = pool; cai.level = VK_COMMAND_BUFFER_LEVEL_PRIMARY; cai.commandBufferCount = 1;
    if (vkAllocCmds(g_dev, &cai, &g_cmd) != VK_SUCCESS) return 26;

    pCreateImage = reinterpret_cast<PFN_vkCreateImage>(g_gipa(g_inst, "vkCreateImage"));
    pGetImgReq = reinterpret_cast<PFN_vkGetImageMemoryRequirements>(g_gipa(g_inst, "vkGetImageMemoryRequirements"));
    pAllocMem = reinterpret_cast<PFN_vkAllocateMemory>(g_gipa(g_inst, "vkAllocateMemory"));
    pBindImg = reinterpret_cast<PFN_vkBindImageMemory>(g_gipa(g_inst, "vkBindImageMemory"));
    pCreateView = reinterpret_cast<PFN_vkCreateImageView>(g_gipa(g_inst, "vkCreateImageView"));
    pCreateBuf = reinterpret_cast<PFN_vkCreateBuffer>(g_gdpa(g_dev, "vkCreateBuffer"));
    pGetBufReq = reinterpret_cast<PFN_vkGetBufferMemoryRequirements>(g_gdpa(g_dev, "vkGetBufferMemoryRequirements"));
    pBindBuf = reinterpret_cast<PFN_vkBindBufferMemory>(g_gdpa(g_dev, "vkBindBufferMemory"));
    pMapMem = reinterpret_cast<PFN_vkMapMemory>(g_gdpa(g_dev, "vkMapMemory"));
    pBeginCmd = reinterpret_cast<PFN_vkBeginCommandBuffer>(g_gipa(g_inst, "vkBeginCommandBuffer"));
    pEndCmd = reinterpret_cast<PFN_vkEndCommandBuffer>(g_gipa(g_inst, "vkEndCommandBuffer"));
    pQueueSubmit = reinterpret_cast<PFN_vkQueueSubmit>(g_gdpa(g_dev, "vkQueueSubmit"));
    pQueueWaitIdle = reinterpret_cast<PFN_vkQueueWaitIdle>(g_gdpa(g_dev, "vkQueueWaitIdle"));
    pBarrier = reinterpret_cast<PFN_vkCmdPipelineBarrier>(g_gdpa(g_dev, "vkCmdPipelineBarrier"));
    pCopyB2I = reinterpret_cast<PFN_vkCmdCopyBufferToImage>(g_gdpa(g_dev, "vkCmdCopyBufferToImage"));
    pCopyI2B = reinterpret_cast<PFN_vkCmdCopyImageToBuffer>(g_gdpa(g_dev, "vkCmdCopyImageToBuffer"));
    pCopyImg = reinterpret_cast<PFN_vkCmdCopyImage>(g_gdpa(g_dev, "vkCmdCopyImage"));

    wchar_t wdir[MAX_PATH]; GetModuleFileNameW(nullptr, wdir, MAX_PATH); wchar_t* slash = wcsrchr(wdir, L'\\'); if (slash) *slash = 0;
    std::wstring dllPath = std::wstring(wdir) + L"\\nvngx_dlssnr.dll";
    HMODULE snip = LoadLibraryExW(dllPath.c_str(), nullptr, LOAD_LIBRARY_SEARCH_DLL_LOAD_DIR | LOAD_LIBRARY_SEARCH_DEFAULT_DIRS);
    if (!snip) {
        dllPath = L"Z:\\work\\runtime\\nvngx_dlssnr.dll";
        snip = LoadLibraryExW(dllPath.c_str(), nullptr, LOAD_LIBRARY_SEARCH_DLL_LOAD_DIR | LOAD_LIBRARY_SEARCH_DEFAULT_DIRS);
    }
    if (!snip) { LOG("nvngx_dlssnr.dll load failed %lu", GetLastError()); return 27; }
    if (!InstallCallerSpoof(snip)) return 27;

    HMODULE nvcuda = LoadLibraryA("nvcuda.dll");
    if (nvcuda) {
        typedef int (*PFN_cuInit)(unsigned);
        auto cuInit = reinterpret_cast<PFN_cuInit>(reinterpret_cast<void*>(GetProcAddress(nvcuda, "cuInit")));
        if (cuInit) cuInit(0);
    }
    HMODULE nvapi = LoadLibraryA("nvapi64.dll");
    if (nvapi) {
        typedef void* (*PFN_QI2)(unsigned);
        auto qi2 = reinterpret_cast<PFN_QI2>(reinterpret_cast<void*>(GetProcAddress(nvapi, "nvapi_QueryInterface")));
        if (qi2) {
            typedef int (*PFN_NvInit)(void);
            auto nvInit = reinterpret_cast<PFN_NvInit>(qi2(0x150e828));
            if (nvInit) nvInit();
        }
    }
    g_coreDll = LoadLibraryExW((std::wstring(wdir) + L"\\nvngx.dll").c_str(), nullptr, LOAD_LIBRARY_SEARCH_DLL_LOAD_DIR | LOAD_LIBRARY_SEARCH_DEFAULT_DIRS);
    if (!g_coreDll) g_coreDll = LoadLibraryExW(L"Z:\\work\\runtime\\nvngx.dll", nullptr, LOAD_LIBRARY_SEARCH_DLL_LOAD_DIR | LOAD_LIBRARY_SEARCH_DEFAULT_DIRS);
    if (g_coreDll) {
        InstallCallerSpoof(g_coreDll);
        typedef unsigned (NVSDK_CONV* FnCoreInitPID)(const char*, int, const char*, const wchar_t*, VkInstance, VkPhysicalDevice, VkDevice);
        auto coreInitPID = reinterpret_cast<FnCoreInitPID>(reinterpret_cast<void*>(GetProcAddress(g_coreDll, "NVSDK_NGX_VULKAN_Init_with_ProjectID")));
        if (!coreInitPID) coreInitPID = reinterpret_cast<FnCoreInitPID>(reinterpret_cast<void*>(GetProcAddress(g_coreDll, "NVSDK_NGX_VULKAN_Init_ProjectID")));
        if (coreInitPID) coreInitPID("7c134ab9-9677-4af5-a2b2-bca943350861", 3, "vf-dlss5-0.2", wdir, g_inst, g_pd, g_dev);
    }
    g_initExt = reinterpret_cast<FnVkInitExt>(reinterpret_cast<void*>(GetProcAddress(snip, "NVSDK_NGX_VULKAN_Init_Ext")));
    g_init = reinterpret_cast<FnVkInit>(reinterpret_cast<void*>(GetProcAddress(snip, "NVSDK_NGX_VULKAN_Init")));
    g_create = reinterpret_cast<FnVkCreateFeature>(reinterpret_cast<void*>(GetProcAddress(snip, "NVSDK_NGX_VULKAN_CreateFeature")));
    g_create1 = reinterpret_cast<FnVkCreateFeature1>(reinterpret_cast<void*>(GetProcAddress(snip, "NVSDK_NGX_VULKAN_CreateFeature1")));
    g_eval = reinterpret_cast<FnVkEvaluateFeature>(reinterpret_cast<void*>(GetProcAddress(snip, "NVSDK_NGX_VULKAN_EvaluateFeature")));
    g_allocP = reinterpret_cast<FnVkAllocParams>(reinterpret_cast<void*>(GetProcAddress(snip, "NVSDK_NGX_VULKAN_AllocateParameters")));
    if (!g_create || !g_eval) return 28;

    static NGXFeatureCommonInfo fci{};
    fci.LoggingInfo.LoggingCallback = (void*)&NgxLogCb; fci.LoggingInfo.MinimumLoggingLevel = 1;
    static NGXFDI fdi{};
    fdi.SDKVersion = 0x14; fdi.FeatureID = 18;
    fdi.Identifier.IdentifierType = 1; fdi.Identifier.v.ApplicationId = 0x0876232Cull;
    fdi.ApplicationDataPath = wdir; fdi.FeatureInfo = &fci;

    unsigned r = (unsigned)0xBAD00000;
    const unsigned long long ids[] = { 0x0876232Cull, 231313132ull, 0x1000000ull, 0ull };
    const unsigned vers[] = { 0x14, 0x15 };
    for (unsigned vi = 0; vi < 2 && !NGX_SUCCEED(r); ++vi) {
        for (unsigned i = 0; i < 4 && !NGX_SUCCEED(r); ++i) {
            if (g_initExt) r = g_initExt(ids[i], wdir, g_inst, g_pd, g_dev, vers[vi], reinterpret_cast<const NVSDK_NGX_FeatureDiscoveryInfo*>(&fdi));
        }
    }
    if (!NGX_SUCCEED(r) && g_init) r = g_init(0x1000000ull, wdir, g_inst, g_pd, g_dev);
    if (!NGX_SUCCEED(r)) { LOG("NGX init failed 0x%08X", r); return 30; }

    if (!getOrCreateCtx(defW, defH, 1u)) return 31;

    WSADATA wsa{};
    if (WSAStartup(MAKEWORD(2, 2), &wsa) != 0) return 60;
    SOCKET lsock = socket(AF_INET, SOCK_STREAM, IPPROTO_TCP);
    if (lsock == INVALID_SOCKET) return 61;
    int opt = 1; setsockopt(lsock, SOL_SOCKET, SO_REUSEADDR, (const char*)&opt, sizeof(opt));
    sockaddr_in addr{}; addr.sin_family = AF_INET; addr.sin_addr.s_addr = htonl(INADDR_LOOPBACK);
    int port = 19502;
    if (const char* pe = getenv("DAEMON_PORT")) port = atoi(pe);
    else if (const char* pe2 = getenv("DLSS5_DAEMON_PORT")) port = atoi(pe2);
    addr.sin_port = htons((u_short)port);
    if (bind(lsock, (sockaddr*)&addr, sizeof(addr)) == SOCKET_ERROR) return 62;
    if (listen(lsock, 8) == SOCKET_ERROR) return 63;
    LOG("READY on 127.0.0.1:%d (default %ux%u, V1+V2 honest_tench enabled)", port, defW, defH);
    fprintf(stdout, "DLSS5_DAEMON_READY %d %u %u\n", port, defW, defH);
    fflush(stdout);

    auto recvAll = [](SOCKET s, void* buf, size_t n) -> bool {
        char* p = (char*)buf; size_t got = 0;
        while (got < n) {
            int rc = recv(s, p + got, (int)((n - got) > 65536 ? 65536 : (n - got)), 0);
            if (rc <= 0) return false;
            got += (size_t)rc;
        }
        return true;
    };
    auto sendAll = [](SOCKET s, const void* buf, size_t n) -> bool {
        const char* p = (const char*)buf; size_t sent = 0;
        while (sent < n) {
            int rc = send(s, p + sent, (int)((n - sent) > 65536 ? 65536 : (n - sent)), 0);
            if (rc <= 0) return false;
            sent += (size_t)rc;
        }
        return true;
    };

    LARGE_INTEGER qpcFreq{}; QueryPerformanceFrequency(&qpcFreq);
    const uint32_t V2_MAGIC = 0x35444656u;
    const uint32_t V3_MAGIC = 0x33444656u;  // "VFD3"
    const uint32_t V4_MAGIC = 0x34444656u;  // "VFD4": Frame Bus shared-memory slot (E1 /dev/shm)
    std::vector<uint32_t> rawMV;
    uint8_t* ringBase = nullptr;
    size_t ringBytes = 0;
    const size_t kHeaderStride = 4096, kPlane = (size_t)1920 * 1080 * 4, kSlot = kHeaderStride + 4 * kPlane;

    for (;;) {
        SOCKET csock = accept(lsock, nullptr, nullptr);
        if (csock == INVALID_SOCKET) continue;
        int nd = 1; setsockopt(csock, IPPROTO_TCP, TCP_NODELAY, (const char*)&nd, sizeof(nd));
        for (;;) {
            uint32_t firstWord = 0;
            if (!recvAll(csock, &firstWord, 4)) break;
            uint32_t W = defW, H = defH, passes = 1, preset = 1, reset = 0, pass2ZeroTone = 0;
            uint32_t hasDepth = 0, hasMV = 0;
            float intensity = 1.0f, tone = 0.0f, structure = 0.5f;
            uint8_t* slotBase = nullptr;

            if (firstWord == V4_MAGIC) {
                uint32_t kind = 0;
                if (!recvAll(csock, &kind, 4)) break;
                if (kind == 1) {  // attach: UTF-8 Windows path of the ring file, e.g. Z:\dev\shm\vf_frame_bus_x
                    uint32_t len = 0;
                    if (!recvAll(csock, &len, 4) || len == 0 || len > 1024) break;
                    std::string path(len, '\0');
                    if (!recvAll(csock, &path[0], len)) break;
                    uint32_t ok = 0;
                    HANDLE fh = CreateFileA(path.c_str(), GENERIC_READ | GENERIC_WRITE, FILE_SHARE_READ | FILE_SHARE_WRITE,
                                            nullptr, OPEN_EXISTING, FILE_ATTRIBUTE_NORMAL, nullptr);
                    if (fh != INVALID_HANDLE_VALUE) {
                        LARGE_INTEGER sz{}; GetFileSizeEx(fh, &sz);
                        HANDLE mh = CreateFileMappingA(fh, nullptr, PAGE_READWRITE, 0, 0, nullptr);
                        if (mh) {
                            void* v = MapViewOfFile(mh, FILE_MAP_ALL_ACCESS, 0, 0, 0);
                            if (v && (size_t)sz.QuadPart >= 3 * kSlot) {
                                if (ringBase) UnmapViewOfFile(ringBase);
                                ringBase = (uint8_t*)v; ringBytes = (size_t)sz.QuadPart; ok = 1;
                            }
                        }
                    }
                    LOG("[v4] attach %s -> %s (%zu bytes)", path.c_str(), ok ? "ok" : "FAILED", ringBytes);
                    if (!sendAll(csock, &ok, 4)) break;
                    continue;
                }
                struct {
                    uint32_t slot, width, height, passes, preset;
                    float intensity, tone, structure;
                    uint32_t reset, pass2_zero_tone, has_depth, has_mv, mv_encoding;
                } v4{};
                if (!recvAll(csock, &v4, sizeof(v4))) break;
                if (!ringBase || v4.slot >= 3 || v4.width != 1920 || v4.height != 1080) {
                    struct { float gpu_ms; uint32_t status; } bad{0.0f, 0xBAD000FFu};
                    if (!sendAll(csock, &bad, sizeof(bad))) break;
                    continue;
                }
                W = v4.width; H = v4.height; passes = v4.passes; preset = v4.preset ? v4.preset : 1u;
                intensity = v4.intensity; tone = v4.tone; structure = v4.structure;
                reset = v4.reset; pass2ZeroTone = v4.pass2_zero_tone;
                hasDepth = v4.has_depth; hasMV = v4.has_mv && v4.mv_encoding == 1u;
                slotBase = ringBase + (size_t)v4.slot * kSlot;
            } else if (firstWord == V3_MAGIC) {
                struct {
                    uint32_t width, height, passes, preset;
                    float intensity, tone, structure;
                    uint32_t reset, pass2_zero_tone, has_depth, has_mv, mv_encoding;
                } v3{};
                if (!recvAll(csock, &v3, sizeof(v3))) break;
                W = v3.width; H = v3.height; passes = v3.passes; preset = v3.preset ? v3.preset : 1u;
                intensity = v3.intensity; tone = v3.tone; structure = v3.structure;
                reset = v3.reset; pass2ZeroTone = v3.pass2_zero_tone;
                hasDepth = v3.has_depth; hasMV = v3.has_mv && v3.mv_encoding == 1u;
                if (v3.has_mv && v3.mv_encoding != 1u) { LOG("[v3] unsupported mv_encoding %u", v3.mv_encoding); break; }
            } else if (firstWord == V2_MAGIC) {
                struct {
                    uint32_t width, height, passes, preset;
                    float intensity, tone, structure;
                    uint32_t reset, pass2_zero_tone;
                } v2{};
                if (!recvAll(csock, &v2, sizeof(v2))) break;
                W = v2.width; H = v2.height; passes = v2.passes; preset = v2.preset ? v2.preset : 1u;
                intensity = v2.intensity; tone = v2.tone; structure = v2.structure;
                reset = v2.reset; pass2ZeroTone = v2.pass2_zero_tone;
            } else {
                struct { uint32_t reset; float intensity, tone, structure; } v1{};
                if (!recvAll(csock, &v1, sizeof(v1))) break;
                passes = firstWord; reset = v1.reset;
                intensity = v1.intensity; tone = v1.tone; structure = v1.structure;
            }
            if (passes < 1) passes = 1;
            if (passes > 2) passes = 2;

            ResolutionCtx* ctx = getOrCreateCtx(W, H, preset);
            if (!ctx) break;
            LARGE_INTEGER tIn{}; QueryPerformanceCounter(&tIn);
            LARGE_INTEGER tC{}, tDe{}, tU{};
            if (slotBase) {
                memcpy(ctx->sdata, slotBase + kHeaderStride, (size_t)ctx->frameBytes);
                if (hasDepth) memcpy(ctx->sdataD, slotBase + kHeaderStride + kPlane, (size_t)ctx->frameBytes);
                QueryPerformanceCounter(&tC);
                if (hasMV) decodeUEVelocityToNGX((const uint32_t*)(slotBase + kHeaderStride + 2 * kPlane), (uint16_t*)ctx->sdataMV, W, H);
                QueryPerformanceCounter(&tDe);
                uploadDepthMotion(ctx, hasDepth != 0, hasMV != 0);
                QueryPerformanceCounter(&tU);
            } else if (!recvAll(csock, ctx->sdata, (size_t)ctx->frameBytes)) break;
            if (firstWord == V3_MAGIC) {
                if (hasDepth && !recvAll(csock, ctx->sdataD, (size_t)ctx->frameBytes)) break;
                if (hasMV) {
                    rawMV.resize((size_t)W * H);
                    if (!recvAll(csock, rawMV.data(), (size_t)ctx->frameBytes)) break;
                    decodeUEVelocityToNGX(rawMV.data(), (uint16_t*)ctx->sdataMV, W, H);
                }
                uploadDepthMotion(ctx, hasDepth != 0, hasMV != 0);
            }

            LARGE_INTEGER tA{}, tB{}; QueryPerformanceCounter(&tA);
            uint32_t status = 0;
            VkCommandBufferBeginInfo bi{}; bi.sType = VK_STRUCTURE_TYPE_COMMAND_BUFFER_BEGIN_INFO; bi.flags = VK_COMMAND_BUFFER_USAGE_ONE_TIME_SUBMIT_BIT;
            VkBufferImageCopy copy{}; copy.imageSubresource = {VK_IMAGE_ASPECT_COLOR_BIT,0,0,1}; copy.imageExtent = {W, H, 1};

            // One command buffer, one submit, one wait for all passes: upload color, evaluate, and for
            // 2-Pass copy pass-1 output to the input image on the GPU (no host round trip), then read back.
            pBeginCmd(g_cmd, &bi);
            barrierImg(ctx->imgC, VK_IMAGE_LAYOUT_UNDEFINED, VK_IMAGE_LAYOUT_TRANSFER_DST_OPTIMAL);
            pCopyB2I(g_cmd, ctx->staging, ctx->imgC, VK_IMAGE_LAYOUT_TRANSFER_DST_OPTIMAL, 1, &copy);
            barrierImg(ctx->imgC, VK_IMAGE_LAYOUT_TRANSFER_DST_OPTIMAL, VK_IMAGE_LAYOUT_SHADER_READ_ONLY_OPTIMAL);
            barrierImg(ctx->imgO, VK_IMAGE_LAYOUT_UNDEFINED, VK_IMAGE_LAYOUT_GENERAL);
            for (uint32_t p = 0; p < passes; ++p) {
                NVSDK_NGX_Parameter* prm = (p == 0) ? ctx->params1 : ctx->params2;
                NVSDK_NGX_Handle* hnd = (p == 0) ? ctx->handle1 : ctx->handle2;
                float effI = (p == 0) ? intensity : (intensity * 0.80f);
                float effT = (p == 0) ? tone : (pass2ZeroTone ? 0.0f : tone);
                prm->Set("DLSSNR.Reset", reset ? 1u : 0u);
                prm->Set("DLSSNR.Intensity", effI);
                prm->Set("DLSSNR.LocalToneStrength", effT);
                prm->Set("DLSSNR.LocalStructureStrength", structure);
                prm->Set("DLSSNR.Style", 0u);
                prm->Set("DLSSNR.UseAutoMask", 0u);
                unsigned evr = g_eval(g_cmd, hnd, prm, nullptr);
                if (!NGX_SUCCEED(evr)) { status = evr; break; }
                if (p + 1 < passes) {
                    barrierImg(ctx->imgO, VK_IMAGE_LAYOUT_GENERAL, VK_IMAGE_LAYOUT_TRANSFER_SRC_OPTIMAL);
                    barrierImg(ctx->imgC, VK_IMAGE_LAYOUT_SHADER_READ_ONLY_OPTIMAL, VK_IMAGE_LAYOUT_TRANSFER_DST_OPTIMAL);
                    VkImageCopy ic{}; ic.srcSubresource = {VK_IMAGE_ASPECT_COLOR_BIT,0,0,1}; ic.dstSubresource = ic.srcSubresource;
                    ic.extent = {W, H, 1};
                    pCopyImg(g_cmd, ctx->imgO, VK_IMAGE_LAYOUT_TRANSFER_SRC_OPTIMAL, ctx->imgC, VK_IMAGE_LAYOUT_TRANSFER_DST_OPTIMAL, 1, &ic);
                    barrierImg(ctx->imgC, VK_IMAGE_LAYOUT_TRANSFER_DST_OPTIMAL, VK_IMAGE_LAYOUT_SHADER_READ_ONLY_OPTIMAL);
                    barrierImg(ctx->imgO, VK_IMAGE_LAYOUT_TRANSFER_SRC_OPTIMAL, VK_IMAGE_LAYOUT_GENERAL);
                }
            }
            if (status == 0) {
                barrierImg(ctx->imgO, VK_IMAGE_LAYOUT_GENERAL, VK_IMAGE_LAYOUT_TRANSFER_SRC_OPTIMAL);
                pCopyI2B(g_cmd, ctx->imgO, VK_IMAGE_LAYOUT_TRANSFER_SRC_OPTIMAL, ctx->staging, 1, &copy);
            }
            pEndCmd(g_cmd);
            {
                VkSubmitInfo si1{}; si1.sType = VK_STRUCTURE_TYPE_SUBMIT_INFO; si1.commandBufferCount = 1; si1.pCommandBuffers = &g_cmd;
                pQueueSubmit(g_queue, 1, &si1, VK_NULL_HANDLE);
                pQueueWaitIdle(g_queue);
            }
            QueryPerformanceCounter(&tB);
            struct { float gpu_ms; uint32_t status; } resp{};
            resp.gpu_ms = (float)((double)(tB.QuadPart - tA.QuadPart) * 1000.0 / (double)qpcFreq.QuadPart);
            resp.status = status;
            if (slotBase) {
                if (status == 0) memcpy(slotBase + kHeaderStride + 3 * kPlane, ctx->sdata, (size_t)ctx->frameBytes);
                LARGE_INTEGER tOut{}; QueryPerformanceCounter(&tOut);
                auto ms = [&](LARGE_INTEGER a, LARGE_INTEGER b) { return (float)((double)(b.QuadPart - a.QuadPart) * 1000.0 / (double)qpcFreq.QuadPart); };
                struct { float gpu_ms; uint32_t status; float total_ms, copy_ms, decode_ms, upload_ms, out_ms; } r4{
                    resp.gpu_ms, status, ms(tIn, tOut), ms(tIn, tC), ms(tC, tDe), ms(tDe, tU), ms(tB, tOut)};
                if (!sendAll(csock, &r4, sizeof(r4))) break;
                continue;
            }
            if (!sendAll(csock, &resp, sizeof(resp))) break;
            if (!sendAll(csock, ctx->sdata, (size_t)ctx->frameBytes)) break;
        }
        closesocket(csock);
    }
    return 0;
}
