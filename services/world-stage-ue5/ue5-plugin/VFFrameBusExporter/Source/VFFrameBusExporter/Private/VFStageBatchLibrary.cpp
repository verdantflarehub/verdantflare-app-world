#include "VFStageBatchLibrary.h"

#include "Dom/JsonObject.h"
#include "Dom/JsonValue.h"
#include "JsonObjectConverter.h"
#include "Serialization/JsonReader.h"
#include "Serialization/JsonSerializer.h"
#include "UObject/StructOnScope.h"
#include "UObject/UObjectGlobals.h"

namespace
{
    FString CallError(int32 Index, const FString& FunctionName, const TCHAR* Reason)
    {
        return FString::Printf(TEXT("%d:%s: %s"), Index, FunctionName.IsEmpty() ? TEXT("?") : *FunctionName, Reason);
    }
}

FString UVFStageBatchLibrary::ApplyCalls(const FString& CallsJson)
{
    TArray<TSharedPtr<FJsonValue>> Calls;
    const TSharedRef<TJsonReader<>> Reader = TJsonReaderFactory<>::Create(CallsJson);
    if (!FJsonSerializer::Deserialize(Reader, Calls))
    {
        return CallError(-1, TEXT("ApplyCalls"), TEXT("calls are not a JSON array"));
    }

    for (int32 Index = 0; Index < Calls.Num(); ++Index)
    {
        const TSharedPtr<FJsonObject>* Call = nullptr;
        FString ObjectPath;
        FString FunctionName;
        if (!Calls[Index].IsValid() || !Calls[Index]->TryGetObject(Call) || Call == nullptr || !Call->IsValid())
        {
            return CallError(Index, FunctionName, TEXT("call is not an object"));
        }
        (*Call)->TryGetStringField(TEXT("functionName"), FunctionName);
        if (!(*Call)->TryGetStringField(TEXT("objectPath"), ObjectPath) || FunctionName.IsEmpty())
        {
            return CallError(Index, FunctionName, TEXT("call needs objectPath and functionName"));
        }

        UObject* Target = StaticFindObject(UObject::StaticClass(), nullptr, *ObjectPath);
        if (Target == nullptr)
        {
            return CallError(Index, FunctionName, TEXT("object not found"));
        }
        UFunction* Function = Target->FindFunction(FName(*FunctionName));
        if (Function == nullptr)
        {
            return CallError(Index, FunctionName, TEXT("function not found"));
        }
        // No nesting: a batch never calls ApplyCalls again.
        if (!Function->HasAnyFunctionFlags(FUNC_BlueprintCallable) || Function->GetOuter() == UVFStageBatchLibrary::StaticClass())
        {
            return CallError(Index, FunctionName, TEXT("function is not callable"));
        }

        FStructOnScope Args(Function);
        const TSharedPtr<FJsonObject>* Parameters = nullptr;
        if ((*Call)->TryGetObjectField(TEXT("parameters"), Parameters) && Parameters != nullptr && Parameters->IsValid())
        {
            if (!FJsonObjectConverter::JsonObjectToUStruct(Parameters->ToSharedRef(), Function, Args.GetStructMemory()))
            {
                return CallError(Index, FunctionName, TEXT("parameters do not match the function"));
            }
        }
        Target->ProcessEvent(Function, Args.GetStructMemory());
    }
    return FString();
}
