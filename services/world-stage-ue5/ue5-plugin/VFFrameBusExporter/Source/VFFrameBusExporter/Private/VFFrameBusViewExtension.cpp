#include "VFFrameBusViewExtension.h"
#include "PostProcess/PostProcessMaterialInputs.h"
#include "RenderGraphBuilder.h"
#include "RenderGraphUtils.h"
#include "ScreenPass.h"
#include "RHI.h"
#include "HAL/IConsoleManager.h"
#include "Misc/Paths.h"
#include "Misc/CommandLine.h"
#include "Misc/Parse.h"
#include "ShaderCodeLibrary.h"
#include "SceneRenderTargetParameters.h"
#include "RHIGPUReadback.h"

#if PLATFORM_LINUX
#include <fcntl.h>
#include <sys/mman.h>
#include <sys/stat.h>
#include <time.h>
#include <unistd.h>
#endif

#include "frame_bus_protocol.h"

DEFINE_LOG_CATEGORY_STATIC(LogVFFrameBus, Log, All);

// Set by the stage runtime over Remote Control after it applies a command, so the
// first frame rendered after the command carries its sequence in the slot header.
static TAutoConsoleVariable<int32> CVarVFStageAppliedCommandSeq(
    TEXT("vf.Stage.AppliedCommandSeq"), 0,
    TEXT("Latest stage command_seq applied by the VerdantFlare stage runtime."), ECVF_Default);
// Camera-cut counter bumped by the runtime; each new value marks the next exported frame
// with history_reset (the render thread never writes console variables).
static TAutoConsoleVariable<int32> CVarVFStageHistoryReset(
    TEXT("vf.Stage.HistoryReset"), 0,
    TEXT("Camera-cut generation; a changed value sets history_reset on the next exported frame."), ECVF_Default);

namespace
{
    uint64 MonotonicRawNs()
    {
#if PLATFORM_LINUX
        struct timespec ts {};
        clock_gettime(CLOCK_MONOTONIC_RAW, &ts);
        return static_cast<uint64>(ts.tv_sec) * 1000000000ull + static_cast<uint64>(ts.tv_nsec);
#else
        return 0ull;
#endif
    }

    int32 GetCVarIntOr(const TCHAR* Name, int32 Fallback)
    {
        if (IConsoleVariable* CVar = IConsoleManager::Get().FindConsoleVariable(Name))
        {
            return CVar->GetInt();
        }
        return Fallback;
    }
}

FVFFrameBusViewExtension::FVFFrameBusViewExtension(
    const FAutoRegister& AutoRegister,
    const FString& InShmPath,
    uint64 InSessionGeneration
)
    : FSceneViewExtensionBase(AutoRegister)
    , ShmPath(InShmPath)
    , SessionGeneration(InSessionGeneration)
{
    OpenAndValidateSharedRing();
}

FVFFrameBusViewExtension::~FVFFrameBusViewExtension()
{
#if PLATFORM_LINUX
    if (ShmBasePtr != nullptr && ShmBasePtr != MAP_FAILED)
    {
        munmap(ShmBasePtr, ShmTotalBytes);
        ShmBasePtr = nullptr;
    }
    if (ShmFd >= 0)
    {
        close(ShmFd);
        ShmFd = -1;
    }
#endif
}

bool FVFFrameBusViewExtension::OpenAndValidateSharedRing()
{
#if PLATFORM_LINUX
    FTCHARToUTF8 PathUtf8(*ShmPath);
    ShmFd = open(PathUtf8.Get(), O_RDWR, 0600);
    if (ShmFd < 0)
    {
        UE_LOG(LogVFFrameBus, Warning, TEXT("[VFFrameBus] Shared ring not opened yet at %s"), *ShmPath);
        return false;
    }
    ShmTotalBytes = VF_FRAME_BUS_TOTAL_BYTES;
    struct stat Info {};
    if (fstat(ShmFd, &Info) != 0 || Info.st_size != static_cast<off_t>(ShmTotalBytes))
    {
        UE_LOG(LogVFFrameBus, Error, TEXT("Frame Bus ring has an invalid length"));
        close(ShmFd);
        ShmFd = -1;
        return false;
    }
    ShmBasePtr = mmap(nullptr, ShmTotalBytes, PROT_READ | PROT_WRITE, MAP_SHARED, ShmFd, 0);
    if (ShmBasePtr == MAP_FAILED)
    {
        ShmBasePtr = nullptr;
        close(ShmFd);
        ShmFd = -1;
        return false;
    }
    if ((reinterpret_cast<uintptr_t>(ShmBasePtr) % VF_FRAME_BUS_PAGE_ALIGN) != 0u)
    {
        UE_LOG(LogVFFrameBus, Error, TEXT("[VFFrameBus] Shared ring base pointer is not 4096-byte page aligned"));
        munmap(ShmBasePtr, ShmTotalBytes);
        ShmBasePtr = nullptr;
        close(ShmFd);
        ShmFd = -1;
        return false;
    }
    return true;
#else
    return false;
#endif
}

void FVFFrameBusViewExtension::AssertBlackwellHardwareGatesOnce() const
{
    if (bHardwareValidated)
    {
        return;
    }
    const FString AdapterName = GRHIAdapterName;
    checkf(!AdapterName.Contains(TEXT("llvmpipe"), ESearchCase::IgnoreCase) &&
           !AdapterName.Contains(TEXT("lavapipe"), ESearchCase::IgnoreCase),
           TEXT("[VFFrameBus] Software Vulkan fallback forbidden: %s"), *AdapterName);
    checkf(GetCVarIntOr(TEXT("r.Lumen.HardwareRayTracing"), 0) == 1,
           TEXT("[VFFrameBus] r.Lumen.HardwareRayTracing must be locked to 1"));
    checkf(GetCVarIntOr(TEXT("r.Lumen.HardwareRayTracing.Inline"), 1) == 0,
           TEXT("[VFFrameBus] r.Lumen.HardwareRayTracing.Inline must be locked to 0 on Blackwell"));
    checkf(GetCVarIntOr(TEXT("r.ScreenPercentage"), 0) == 100,
           TEXT("[VFFrameBus] 1:1 native 1920x1080 requires r.ScreenPercentage == 100"));
    checkf(GetCVarIntOr(TEXT("r.ClearCoatNormal"), 0) == 1,
           TEXT("[VFFrameBus] r.ClearCoatNormal must be enabled for wet_clearcoat_normal role"));
    bHardwareValidated = true;
}

void FVFFrameBusViewExtension::BeginRenderViewFamily(FSceneViewFamily& InViewFamily)
{
    AssertBlackwellHardwareGatesOnce();
    if (ShmBasePtr == nullptr)
    {
        OpenAndValidateSharedRing();
    }
}

// GPU timestamp at the start of the view family (before the scene renders); paired with one after
// tonemap. -RenderOffscreen never presents, so the engine's own GPU frame timer stays at 0.
void FVFFrameBusViewExtension::PreRenderViewFamily_RenderThread(FRDGBuilder& GraphBuilder, FSceneViewFamily& InViewFamily)
{
    if (!GSupportsTimestampRenderQueries)
    {
        return;
    }
    FColorCapture& Next = Captures[(FrameCounter.Load() + 1) % UE_ARRAY_COUNT(Captures)];
    if (!Next.GpuStart)
    {
        Next.GpuStart = RHICreateRenderQuery(RQT_AbsoluteTime);
        Next.GpuEnd = RHICreateRenderQuery(RQT_AbsoluteTime);
    }
    FRHIRenderQuery* Query = Next.GpuStart.GetReference();
    GraphBuilder.AddPass(RDG_EVENT_NAME("VFStageGpuStart"), ERDGPassFlags::NeverCull,
        [Query](FRHICommandListImmediate& RHICmdList) { RHICmdList.EndRenderQuery(Query); });
}

void FVFFrameBusViewExtension::TriggerHistoryReset()
{
    PendingHistoryReset.Store(1u);
}

void FVFFrameBusViewExtension::RecordAppliedCommandSeq(uint64 CommandSeq)
{
    LatestAppliedCommandSeq.Store(CommandSeq);
}

void FVFFrameBusViewExtension::SubscribeToPostProcessingPass(
    EPostProcessingPass PassId,
    const FSceneView& View,
    FAfterPassCallbackDelegateArray& InOutPassCallbacks,
    bool bIsPassEnabled
)
{
    if (PassId == EPostProcessingPass::Tonemap && bIsPassEnabled)
    {
        InOutPassCallbacks.Add(FAfterPassCallbackDelegate::CreateRaw(
            this, &FVFFrameBusViewExtension::PostTonemapExport_RenderThread
        ));
    }
}

FScreenPassTexture FVFFrameBusViewExtension::PostTonemapExport_RenderThread(
    FRDGBuilder& GraphBuilder,
    const FSceneView& View,
    const FPostProcessMaterialInputs& Inputs
)
{
    FScreenPassTexture SceneColor = FScreenPassTexture::CopyFromSlice(
        GraphBuilder, Inputs.GetInput(EPostProcessMaterialInput::SceneColor)
    );
    if (!SceneColor.IsValid() || ShmBasePtr == nullptr)
    {
        return Inputs.ReturnUntouchedSceneColorForPostProcessing(GraphBuilder);
    }

    const FIntPoint Extent = SceneColor.ViewRect.Size();
    if (Extent.X != static_cast<int32>(VF_FRAME_BUS_WIDTH) || Extent.Y != static_cast<int32>(VF_FRAME_BUS_HEIGHT))
    {
        return Inputs.ReturnUntouchedSceneColorForPostProcessing(GraphBuilder);
    }

    const uint64 CurFrameId = ++FrameCounter;
    FColorCapture& Capture = Captures[CurFrameId % UE_ARRAY_COUNT(Captures)];
    if (!Capture.Readback)
    {
        Capture.Readback = MakeUnique<FRHIGPUTextureReadback>(TEXT("VFStageColor"));
    }
    if (!Capture.DepthReadback)
    {
        Capture.DepthReadback = MakeUnique<FRHIGPUTextureReadback>(TEXT("VFStageDepth"));
        Capture.VelocityReadback = MakeUnique<FRHIGPUTextureReadback>(TEXT("VFStageVelocity"));
    }
    if (Capture.FrameId)
    {
        if (!Capture.Readback->IsReady()
            || (Capture.bHasDepth && !Capture.DepthReadback->IsReady())
            || (Capture.bHasVelocity && !Capture.VelocityReadback->IsReady()))
        {
            return Inputs.ReturnUntouchedSceneColorForPostProcessing(GraphBuilder);
        }

        if (Capture.bGpuTimed)
        {
            uint64 StartUs = 0, EndUs = 0;
            if (RHIGetRenderQueryResult(Capture.GpuStart.GetReference(), StartUs, false)
                && RHIGetRenderQueryResult(Capture.GpuEnd.GetReference(), EndUs, false) && EndUs > StartUs)
            {
                Capture.UeGpuMs = static_cast<float>(EndUs - StartUs) / 1000.0f;
            }
        }

        uint8* BaseBytes = static_cast<uint8*>(ShmBasePtr);
        auto* ChosenHdr = reinterpret_cast<VFFrameBusSlotHeader*>(
            BaseBytes + (Capture.FrameId % VF_FRAME_BUS_RING_SLOTS) * VF_FRAME_BUS_SLOT_BYTES);
        if (__atomic_load_n(&ChosenHdr->slot_state, __ATOMIC_ACQUIRE) == VF_SLOT_FREE)
        {
            uint8* SlotBytes = reinterpret_cast<uint8*>(ChosenHdr);
            const SIZE_T RowBytes = static_cast<SIZE_T>(Extent.X) * 4u;
            // Copies Extent rows from a locked readback into a tightly packed 4-byte plane. For
            // 8-byte source texels (A16B16G16R16 velocity) only the first 4 bytes (R16,G16) are kept.
            auto CopyPlane = [&](FRHIGPUTextureReadback* Readback, uint32 Offset, uint32 SrcTexelBytes) -> bool
            {
                int32 Pitch = 0;  // in texels
                const uint8* Pixels = static_cast<const uint8*>(Readback->Lock(Pitch));
                const bool bOk = Pixels && Pitch >= Extent.X;
                if (bOk)
                {
                    for (int32 Row = 0; Row < Extent.Y; ++Row)
                    {
                        const uint8* Src = Pixels + static_cast<SIZE_T>(Row) * Pitch * SrcTexelBytes;
                        uint8* Dst = SlotBytes + Offset + Row * RowBytes;
                        if (SrcTexelBytes == 4u)
                        {
                            FMemory::Memcpy(Dst, Src, RowBytes);
                        }
                        else
                        {
                            for (int32 X = 0; X < Extent.X; ++X)
                            {
                                FMemory::Memcpy(Dst + X * 4, Src + static_cast<SIZE_T>(X) * SrcTexelBytes, 4);
                            }
                        }
                    }
                }
                Readback->Unlock();
                return bOk;
            };
            const uint32 DepthOffset = VF_FRAME_BUS_HEADER_STRIDE + VF_FRAME_BUS_PLANE_BYTES;
            const uint32 MotionOffset = VF_FRAME_BUS_HEADER_STRIDE + 2u * VF_FRAME_BUS_PLANE_BYTES;
            if (CopyPlane(Capture.Readback.Get(), VF_FRAME_BUS_HEADER_STRIDE, 4u))
            {
                const bool bDepth = Capture.bHasDepth && CopyPlane(Capture.DepthReadback.Get(), DepthOffset, 4u);
                const bool bVelocity = Capture.bHasVelocity
                    && CopyPlane(Capture.VelocityReadback.Get(), MotionOffset, Capture.VelocityTexelBytes);
                ChosenHdr->magic = VF_FRAME_BUS_MAGIC;
                ChosenHdr->proto_version = VF_FRAME_BUS_PROTO_VERSION;
                ChosenHdr->session_generation = SessionGeneration;
                ChosenHdr->slot_generation = ++SlotGenerationCounter;
                ChosenHdr->frame_id = Capture.FrameId;
                ChosenHdr->applied_command_seq = Capture.AppliedSeq;
                ChosenHdr->width = VF_FRAME_BUS_WIDTH;
                ChosenHdr->height = VF_FRAME_BUS_HEIGHT;
                ChosenHdr->color_format = 37u;
                ChosenHdr->depth_format = bDepth ? 100u : 0u;      // VK_FORMAT_R32_SFLOAT, device Z
                ChosenHdr->mv_format = bVelocity ? 77u : 0u;       // VK_FORMAT_R16G16_UNORM, raw UE velocity
                ChosenHdr->mv_encoding = bVelocity ? 1u : 0u;
                ChosenHdr->depth_inverted = 1u;
                ChosenHdr->history_reset = Capture.HistoryReset;
                ChosenHdr->color_offset = VF_FRAME_BUS_HEADER_STRIDE;
                ChosenHdr->color_stride = VF_FRAME_BUS_WIDTH * 4u;
                ChosenHdr->depth_offset = DepthOffset;
                ChosenHdr->depth_stride = VF_FRAME_BUS_WIDTH * 4u;
                ChosenHdr->mv_offset = MotionOffset;
                ChosenHdr->mv_stride = VF_FRAME_BUS_WIDTH * 4u;
                ChosenHdr->out_offset = VF_FRAME_BUS_HEADER_STRIDE + 3u * VF_FRAME_BUS_PLANE_BYTES;
                ChosenHdr->out_stride = VF_FRAME_BUS_WIDTH * 4u;
                ChosenHdr->ue_gpu_ms = Capture.UeGpuMs;
                ChosenHdr->ue_gpu_done_ns = MonotonicRawNs();

                __atomic_store_n(&ChosenHdr->slot_state, VF_SLOT_RAW_READY, __ATOMIC_RELEASE);
            }
        }
    }

    FRDGTextureDesc Desc = FRDGTextureDesc::Create2D(Extent, PF_R8G8B8A8, FClearValueBinding::None,
        TexCreate_ShaderResource | TexCreate_RenderTargetable);
    FRDGTextureRef ExportColor = GraphBuilder.CreateTexture(Desc, TEXT("VFStageRGBA8"));
    AddDrawTexturePass(GraphBuilder, View, SceneColor, FScreenPassTexture(ExportColor));
    AddEnqueueCopyPass(GraphBuilder, Capture.Readback.Get(), ExportColor);

    Capture.bHasDepth = false;
    Capture.bHasVelocity = false;
    if (Inputs.SceneTextures.SceneTextures)
    {
        const FSceneTextureUniformParameters* Scene = Inputs.SceneTextures.SceneTextures->GetParameters().GetContents();
        if (Scene && Scene->SceneDepthTexture)
        {
            FRDGTextureDesc DepthDesc = FRDGTextureDesc::Create2D(Extent, PF_R32_FLOAT, FClearValueBinding::None,
                TexCreate_ShaderResource | TexCreate_RenderTargetable);
            FRDGTextureRef ExportDepth = GraphBuilder.CreateTexture(DepthDesc, TEXT("VFStageDepthR32F"));
            AddDrawTexturePass(GraphBuilder, View, FScreenPassTexture(Scene->SceneDepthTexture, SceneColor.ViewRect),
                FScreenPassTexture(ExportDepth));
            AddEnqueueCopyPass(GraphBuilder, Capture.DepthReadback.Get(), ExportDepth);
            Capture.bHasDepth = true;
        }
        const FRDGTextureRef Velocity = Scene ? Scene->GBufferVelocityTexture : nullptr;
        const EPixelFormat VelocityFormat = Velocity ? Velocity->Desc.Format : PF_Unknown;
        if (Velocity && (VelocityFormat == PF_G16R16 || VelocityFormat == PF_A16B16G16R16)
            && Velocity->Desc.Extent.X >= Extent.X && Velocity->Desc.Extent.Y >= Extent.Y)
        {
            AddEnqueueCopyPass(GraphBuilder, Capture.VelocityReadback.Get(), Velocity);
            Capture.VelocityTexelBytes = VelocityFormat == PF_G16R16 ? 4u : 8u;
            Capture.bHasVelocity = true;
        }
    }
    Capture.FrameId = CurFrameId;
    Capture.HistoryReset = PendingHistoryReset.Exchange(0u);
    const int32 CutGeneration = CVarVFStageHistoryReset.GetValueOnRenderThread();
    if (CutGeneration != LastCutGeneration)
    {
        LastCutGeneration = CutGeneration;
        Capture.HistoryReset = 1u;
    }
    const uint64 CVarSeq = static_cast<uint64>(FMath::Max(0, CVarVFStageAppliedCommandSeq.GetValueOnRenderThread()));
    Capture.AppliedSeq = FMath::Max(LatestAppliedCommandSeq.Load(), CVarSeq);
    Capture.UeGpuMs = 0.0f;
    Capture.bGpuTimed = false;
    if (GSupportsTimestampRenderQueries && Capture.GpuEnd)
    {
        FRHIRenderQuery* Query = Capture.GpuEnd.GetReference();
        GraphBuilder.AddPass(RDG_EVENT_NAME("VFStageGpuEnd"), ERDGPassFlags::NeverCull,
            [Query](FRHICommandListImmediate& RHICmdList) { RHICmdList.EndRenderQuery(Query); });
        Capture.bGpuTimed = true;
    }

    return Inputs.ReturnUntouchedSceneColorForPostProcessing(GraphBuilder);
}

void FVFFrameBusExporterModule::StartupModule()
{
    const TCHAR* Command = FCommandLine::Get();
    FString Map;
    while (FParse::Token(Command, Map, false))
    {
        if (Map.StartsWith(TEXT("/StagePkg_")) && Map.RemoveFromEnd(TEXT("/Stage")))
        {
            const FString Library = Map.RightChop(1);
            const FString Content = FPaths::Combine(FPaths::ProjectPluginsDir(), Library, TEXT("Content"));
            if (!FShaderCodeLibrary::OpenLibrary(Library, Content))
            {
                UE_LOG(LogVFFrameBus, Fatal, TEXT("Could not open stage shader library %s"), *Library);
            }
            break;
        }
    }
    FString ShmPath = FPlatformMisc::GetEnvironmentVariable(TEXT("VF_FRAME_BUS_SHM_PATH"));
    if (ShmPath.IsEmpty())
    {
        ShmPath = TEXT("/dev/shm/vf_frame_bus_default");
    }
    FString GenStr = FPlatformMisc::GetEnvironmentVariable(TEXT("VF_SESSION_GENERATION"));
    uint64 SessionGen = GenStr.IsEmpty() ? 1ull : FCString::Strtoui64(*GenStr, nullptr, 10);
    ViewExtension = FSceneViewExtensions::NewExtension<FVFFrameBusViewExtension>(ShmPath, SessionGen);
}

void FVFFrameBusExporterModule::ShutdownModule()
{
    ViewExtension.Reset();
}

IMPLEMENT_MODULE(FVFFrameBusExporterModule, VFFrameBusExporter)
