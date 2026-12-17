#pragma once

#include "CoreMinimal.h"
#include "Kismet/BlueprintFunctionLibrary.h"
#include "VFStageBatchLibrary.generated.h"

// Remote Control serves one request per engine tick, so a stage command split over several
// calls lands over several frames. The stage runtime sends the whole command here instead:
// one Remote Control call, applied within a single game-thread tick.
UCLASS()
class VFFRAMEBUSEXPORTER_API UVFStageBatchLibrary : public UBlueprintFunctionLibrary
{
    GENERATED_BODY()

public:
    // CallsJson is a JSON array of Remote Control calls ({"objectPath", "functionName",
    // "parameters"}), run in order. Only BlueprintCallable functions are run, as Remote Control
    // itself allows. Returns an empty string on success, otherwise "<index>:<functionName>: <reason>"
    // for the first call that failed; the calls before it stay applied.
    UFUNCTION(BlueprintCallable, Category = "VerdantFlare|Stage")
    static FString ApplyCalls(const FString& CallsJson);
};
