#pragma once

#include "CoreMinimal.h"
#include "SceneViewExtension.h"
#include "Modules/ModuleManager.h"
#include "RHIGPUReadback.h"

class FVFFrameBusViewExtension final : public FSceneViewExtensionBase
{
public:
    FVFFrameBusViewExtension(const FAutoRegister& AutoRegister, const FString& InShmPath, uint64 InSessionGeneration);
    virtual ~FVFFrameBusViewExtension() override;

    virtual void SetupViewFamily(FSceneViewFamily& InViewFamily) override {}
    virtual void SetupView(FSceneViewFamily& InViewFamily, FSceneView& InView) override {}
    virtual void BeginRenderViewFamily(FSceneViewFamily& InViewFamily) override;
    virtual void PreRenderViewFamily_RenderThread(FRDGBuilder& GraphBuilder, FSceneViewFamily& InViewFamily) override;
    virtual void SubscribeToPostProcessingPass(
        EPostProcessingPass PassId,
        const FSceneView& View,
        FAfterPassCallbackDelegateArray& InOutPassCallbacks,
        bool bIsPassEnabled
    ) override;

    void TriggerHistoryReset();
    void RecordAppliedCommandSeq(uint64 CommandSeq);

private:
    FScreenPassTexture PostTonemapExport_RenderThread(
        FRDGBuilder& GraphBuilder,
        const FSceneView& View,
        const FPostProcessMaterialInputs& Inputs
    );

    bool OpenAndValidateSharedRing();
    void AssertBlackwellHardwareGatesOnce() const;

    FString ShmPath;
    int32   ShmFd = -1;
    void*   ShmBasePtr = nullptr;
    size_t  ShmTotalBytes = 0;
    uint64  SessionGeneration = 1;
    TAtomic<uint64> FrameCounter{0};
    TAtomic<uint64> SlotGenerationCounter{0};
    TAtomic<uint64> LatestAppliedCommandSeq{0};
    TAtomic<uint32> PendingHistoryReset{1};
    int32   LastCutGeneration = 0;
    mutable bool bHardwareValidated = false;
    struct FColorCapture
    {
        TUniquePtr<FRHIGPUTextureReadback> Readback;
        TUniquePtr<FRHIGPUTextureReadback> DepthReadback;
        TUniquePtr<FRHIGPUTextureReadback> VelocityReadback;
        bool bHasDepth = false;
        bool bHasVelocity = false;
        uint64 FrameId = 0;
        uint64 AppliedSeq = 0;
        uint32 HistoryReset = 0;
        float UeGpuMs = 0.0f;
        FRenderQueryRHIRef GpuStart;
        FRenderQueryRHIRef GpuEnd;
        bool bGpuTimed = false;
        uint32 VelocityTexelBytes = 4u;
    };
    FColorCapture Captures[3];
};

class FVFFrameBusExporterModule final : public IModuleInterface
{
public:
    virtual void StartupModule() override;
    virtual void ShutdownModule() override;

private:
    TSharedPtr<FVFFrameBusViewExtension, ESPMode::ThreadSafe> ViewExtension;
};
