namespace Kombify.HomeNode;

/// <summary>
/// The <c>/etc/wsl.conf</c> of the dedicated distribution. WSL starts systemd only
/// when <c>[boot] systemd=true</c> is set, and the file may already hold other
/// settings, so the merge keeps every other line and only converges that one key.
/// </summary>
public static class WslConfDocument
{
    private const string BootSection = "[boot]";
    private const string SystemdKey = "systemd";

    public static string Merge(string? existing)
    {
        var lines = (existing ?? "").Replace("\r\n", "\n").Split('\n');
        var result = new List<string>();
        var inBoot = false;
        var bootSeen = false;
        var systemdWritten = false;

        foreach (var line in lines)
        {
            var trimmed = line.Trim();
            if (trimmed.Length >= 2 && trimmed.StartsWith('[') && trimmed.EndsWith(']'))
            {
                if (inBoot && !systemdWritten)
                {
                    result.Add(SystemdKey + "=true");
                }

                inBoot = trimmed.Equals(BootSection, StringComparison.OrdinalIgnoreCase);
                if (inBoot)
                {
                    bootSeen = true;
                    systemdWritten = false;
                }

                result.Add(line);
                continue;
            }

            if (inBoot && IsSystemdAssignment(trimmed))
            {
                continue;
            }

            result.Add(line);
        }

        if (inBoot && !systemdWritten)
        {
            result.Add(SystemdKey + "=true");
        }

        if (!bootSeen)
        {
            while (result.Count > 0 && result[^1].Trim().Length == 0)
            {
                result.RemoveAt(result.Count - 1);
            }

            result.Add(BootSection);
            result.Add(SystemdKey + "=true");
        }

        return string.Join("\n", result).TrimEnd('\n') + "\n";
    }

    public static bool HasSystemdEnabled(string? text)
    {
        var inBoot = false;
        foreach (var line in (text ?? "").Replace("\r\n", "\n").Split('\n'))
        {
            var trimmed = line.Trim();
            if (trimmed.Length >= 2 && trimmed.StartsWith('[') && trimmed.EndsWith(']'))
            {
                inBoot = trimmed.Equals(BootSection, StringComparison.OrdinalIgnoreCase);
                continue;
            }

            if (inBoot && IsSystemdAssignment(trimmed))
            {
                var value = trimmed[(trimmed.IndexOf('=') + 1)..].Trim();
                return value.Equals("true", StringComparison.OrdinalIgnoreCase);
            }
        }

        return false;
    }

    private static bool IsSystemdAssignment(string trimmed) =>
        trimmed.StartsWith(SystemdKey, StringComparison.OrdinalIgnoreCase)
        && trimmed.Contains('=')
        && trimmed[..trimmed.IndexOf('=')].Trim().Equals(SystemdKey, StringComparison.OrdinalIgnoreCase);

    /// <summary>The shell snippet that installs the merged file atomically.</summary>
    public static string WriteCommand(string target) =>
        "set -e; tmp=$(mktemp); cat > \"$tmp\"; chmod 0644 \"$tmp\"; mv -f \"$tmp\" " + target;

    public static string ReadCommand(string path) =>
        "if [ -e " + path + " ]; then cat " + path + "; fi";
}
