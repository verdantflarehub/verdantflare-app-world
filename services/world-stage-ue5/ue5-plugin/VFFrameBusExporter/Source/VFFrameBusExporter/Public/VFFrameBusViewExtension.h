#pragma once

#include "CoreMinimal.h"
#include "SceneViewExtension.h"
#include "Modules/ModuleManager.h"

class FVFFrameBusViewExtension final : public FSceneViewExtensionBase
{
public:
    FVFFrameBusViewExtension(const FAutoRegister& AutoRegister, const FString& InShmPath, uint64 InSessionGeneration);
    virtual ~FVFFrameBusViewExtension() override;

    virtual void SetupViewFamily(FSceneViewFamily& InViewFamily) override {}
    virtual void SetupView(FSceneViewFamily& InViewFamily, FSceneView& InView) override {}
    virtual void BeginRenderViewFamily(FSceneViewFamily& InViewFamily) override;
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
    mutable bool bHardwareValidated = false;
};

class FVFFrameBusExporterModule final : public IModuleInterface
{
public:
    virtual void StartupModule() override;
    virtual void ShutdownModule() override;

private:
    TSharedPtr<FVFFrameBusViewExtension, ESPMode::ThreadSafe> ViewExtension;
};
