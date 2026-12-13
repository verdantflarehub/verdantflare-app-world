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

#if PLATFORM_LINUX
#include <fcntl.h>
#include <sys/mman.h>
#include <sys/stat.h>
#include <time.h>
#include <unistd.h>
#endif

#include "frame_bus_protocol.h"

DEFINE_LOG_CATEGORY_STATIC(LogVFFrameBus, Log, All);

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
    if (Capture.FrameId)
    {
        if (!Capture.Readback->IsReady())
        {
            return Inputs.ReturnUntouchedSceneColorForPostProcessing(GraphBuilder);
        }

        uint8* BaseBytes = static_cast<uint8*>(ShmBasePtr);
        auto* ChosenHdr = reinterpret_cast<VFFrameBusSlotHeader*>(
            BaseBytes + (Capture.FrameId % VF_FRAME_BUS_RING_SLOTS) * VF_FRAME_BUS_SLOT_BYTES);
        if (__atomic_load_n(&ChosenHdr->slot_state, __ATOMIC_ACQUIRE) == VF_SLOT_FREE)
        {
            int32 Pitch = 0;
            const uint8* Pixels = static_cast<const uint8*>(Capture.Readback->Lock(Pitch));
            if (Pixels && Pitch >= Extent.X)
            {
                uint8* Color = reinterpret_cast<uint8*>(ChosenHdr) + VF_FRAME_BUS_HEADER_STRIDE;
                for (int32 Row = 0; Row < Extent.Y; ++Row)
                {
                    FMemory::Memcpy(Color + Row * Extent.X * 4, Pixels + Row * Pitch * 4, Extent.X * 4);
                }
                ChosenHdr->magic = VF_FRAME_BUS_MAGIC;
                ChosenHdr->proto_version = VF_FRAME_BUS_PROTO_VERSION;
                ChosenHdr->session_generation = SessionGeneration;
                ChosenHdr->slot_generation = ++SlotGenerationCounter;
                ChosenHdr->frame_id = Capture.FrameId;
                ChosenHdr->applied_command_seq = Capture.AppliedSeq;
                ChosenHdr->width = VF_FRAME_BUS_WIDTH;
                ChosenHdr->height = VF_FRAME_BUS_HEIGHT;
                ChosenHdr->color_format = 37u;
                ChosenHdr->depth_format = 0u;
                ChosenHdr->mv_format = 0u;
                ChosenHdr->depth_inverted = 1u;
                ChosenHdr->history_reset = Capture.HistoryReset;
                ChosenHdr->color_offset = VF_FRAME_BUS_HEADER_STRIDE;
                ChosenHdr->color_stride = VF_FRAME_BUS_WIDTH * 4u;
                ChosenHdr->depth_offset = VF_FRAME_BUS_HEADER_STRIDE + VF_FRAME_BUS_PLANE_BYTES;
                ChosenHdr->depth_stride = VF_FRAME_BUS_WIDTH * 4u;
                ChosenHdr->mv_offset = VF_FRAME_BUS_HEADER_STRIDE + 2u * VF_FRAME_BUS_PLANE_BYTES;
                ChosenHdr->mv_stride = VF_FRAME_BUS_WIDTH * 4u;
                ChosenHdr->out_offset = VF_FRAME_BUS_HEADER_STRIDE + 3u * VF_FRAME_BUS_PLANE_BYTES;
                ChosenHdr->out_stride = VF_FRAME_BUS_WIDTH * 4u;
                ChosenHdr->ue_gpu_done_ns = MonotonicRawNs();

                __atomic_store_n(&ChosenHdr->slot_state, VF_SLOT_RAW_READY, __ATOMIC_RELEASE);
            }
            if (Pixels)
            {
                Capture.Readback->Unlock();
            }
        }
    }

    FRDGTextureDesc Desc = FRDGTextureDesc::Create2D(Extent, PF_R8G8B8A8, FClearValueBinding::None,
        TexCreate_ShaderResource | TexCreate_RenderTargetable);
    FRDGTextureRef ExportColor = GraphBuilder.CreateTexture(Desc, TEXT("VFStageRGBA8"));
    AddDrawTexturePass(GraphBuilder, View, SceneColor, FScreenPassTexture(ExportColor));
    AddEnqueueCopyPass(GraphBuilder, Capture.Readback.Get(), ExportColor);
    Capture.FrameId = CurFrameId;
    Capture.HistoryReset = PendingHistoryReset.Exchange(0u);
    Capture.AppliedSeq = LatestAppliedCommandSeq.Load();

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
