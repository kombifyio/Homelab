namespace Kombify.HomeNode;

/// <summary>
/// Translation keys of the Home Node surface. The engine never returns English
/// prose, so the same plan and the same refusal read in every language the
/// client ships.
/// </summary>
public static class HomeNodeMessages
{
    /// <summary>A desktop PC sleeps; the node and its apps pause with it.</summary>
    public const string UptimeExpectation = "homelab.home_node.uptime.desktop_pc";

    /// <summary>Shared with the host preflight (host_preflight.go) so both surfaces say the same thing.</summary>
    public const string MigrationGuidance = "homelab.preflight.migration.home_node_to_dedicated";

    public const string BlockedNotWindows = "homelab.home_node.blocked.not_windows";
    public const string BlockedWindowsTooOld = "homelab.home_node.blocked.windows_too_old";
    public const string BlockedDiskLow = "homelab.home_node.blocked.disk_low";
    public const string BlockedRootfsMissing = "homelab.home_node.blocked.rootfs_missing";

    public const string StepEnableWsl = "homelab.home_node.step.enable_wsl";
    public const string StepImportDistribution = "homelab.home_node.step.import_distribution";
    public const string StepConfigureSystemd = "homelab.home_node.step.configure_systemd";
    public const string StepRestartDistribution = "homelab.home_node.step.restart_distribution";
    public const string StepVerifySystemd = "homelab.home_node.step.verify_systemd";
    public const string StepInstallGuard = "homelab.home_node.step.install_guard";
    public const string StepVerifyNode = "homelab.home_node.step.verify_node";

    public const string ErrorCommandFailed = "homelab.home_node.error.command_failed";
    public const string ErrorPairingTokenUnavailable = "homelab.home_node.error.pairing_token_unavailable";
    public const string ErrorSystemdUnavailable = "homelab.home_node.error.systemd_unavailable";
}
