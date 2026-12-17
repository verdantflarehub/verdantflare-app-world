using UnrealBuildTool;

public class VFFrameBusExporter : ModuleRules
{
    public VFFrameBusExporter(ReadOnlyTargetRules Target) : base(Target)
    {
        PCHUsage = ModuleRules.PCHUsageMode.UseExplicitOrSharedPCHs;

        PublicDependencyModuleNames.AddRange(new string[]
        {
            "Core",
            "CoreUObject",
            "Engine",
            "RenderCore",
            "Renderer",
            "RHI",
            "VulkanRHI"
        });

        PrivateDependencyModuleNames.AddRange(new string[]
        {
            "Projects",
            "Json",
            "JsonUtilities"
        });
    }
}
