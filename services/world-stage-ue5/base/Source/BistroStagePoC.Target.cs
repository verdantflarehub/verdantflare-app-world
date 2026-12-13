using UnrealBuildTool;

public class BistroStagePoCTarget : TargetRules
{
    public BistroStagePoCTarget(TargetInfo Target) : base(Target)
    {
        Type = TargetType.Game;
        ExtraModuleNames.Add("BistroStagePoC");
        DefaultBuildSettings = BuildSettingsVersion.V5;
        IncludeOrderVersion = EngineIncludeOrderVersion.Unreal5_5;
    }
}
