namespace Kombify.HomeNode;

/// <summary>
/// The <c>/etc/wsl.conf</c> of the dedicated distribution. WSL starts systemd only
/// when <c>[boot] systemd=true</c> is set. The node is isolated from Windows only
/// when interop (running Windows executables, the Windows PATH) and the automount
/// of Windows drives (<c>/mnt/c</c>, fstab mounts) are off. The file may already
/// hold other settings, so the merge keeps every other line and only converges
/// the keys below.
/// </summary>
public static class WslConfDocument
{
    private const string BootSection = "[boot]";
    private const string SystemdKey = "systemd";

    private static readonly (string Section, (string Key, string Value)[] Keys)[] Required =
    [
        (BootSection, [(SystemdKey, "true")]),
        ("[interop]", [("enabled", "false"), ("appendWindowsPath", "false")]),
        ("[automount]", [("enabled", "false"), ("mountFsTab", "false")]),
    ];

    public static string Merge(string? existing)
    {
        var lines = (existing ?? "").Replace("\r\n", "\n").Split('\n');
        var result = new List<string>();
        var current = -1;
        var written = new bool[Required.Length];

        void Flush()
        {
            if (current >= 0 && !written[current])
            {
                // Keys go right after the section's last non-blank line, so a re-run is byte-identical.
                var at = result.Count;
                while (at > 0 && result[at - 1].Trim().Length == 0)
                {
                    at--;
                }

                result.InsertRange(at, Required[current].Keys.Select(entry => entry.Key + "=" + entry.Value));
                written[current] = true;
            }
        }

        foreach (var line in lines)
        {
            var trimmed = line.Trim();
            if (IsSectionHeader(trimmed))
            {
                Flush();
                current = SectionIndex(trimmed);
                if (current >= 0)
                {
                    // Every occurrence of a required section carries the keys, so a
                    // duplicate section cannot win with the old values.
                    written[current] = false;
                }

                result.Add(line);
                continue;
            }

            if (current >= 0 && IsRequiredAssignment(current, trimmed))
            {
                continue;
            }

            result.Add(line);
        }

        Flush();

        for (var index = 0; index < Required.Length; index++)
        {
            if (SectionSeen(lines, index))
            {
                continue;
            }

            while (result.Count > 0 && result[^1].Trim().Length == 0)
            {
                result.RemoveAt(result.Count - 1);
            }

            if (result.Count > 0)
            {
                result.Add("");
            }

            result.Add(Required[index].Section);
            AddKeys(result, index);
        }

        return string.Join("\n", result).TrimEnd('\n') + "\n";
    }

    public static bool HasSystemdEnabled(string? text) => HasValue(text, 0, SystemdKey, "true");

    /// <summary>True when every isolation key (interop and automount off) holds its required value.</summary>
    public static bool HasIsolation(string? text)
    {
        for (var index = 1; index < Required.Length; index++)
        {
            foreach (var (key, value) in Required[index].Keys)
            {
                if (!HasValue(text, index, key, value))
                {
                    return false;
                }
            }
        }

        return true;
    }

    private static bool HasValue(string? text, int sectionIndex, string key, string value)
    {
        var current = -1;
        var result = false;
        foreach (var line in (text ?? "").Replace("\r\n", "\n").Split('\n'))
        {
            var trimmed = line.Trim();
            if (IsSectionHeader(trimmed))
            {
                current = SectionIndex(trimmed);
                continue;
            }

            if (current == sectionIndex && IsAssignment(trimmed, key))
            {
                // The last assignment wins, as it does for WSL.
                result = trimmed[(trimmed.IndexOf('=') + 1)..].Trim().Equals(value, StringComparison.OrdinalIgnoreCase);
            }
        }

        return result;
    }

    private static void AddKeys(List<string> result, int sectionIndex)
    {
        foreach (var (key, value) in Required[sectionIndex].Keys)
        {
            result.Add(key + "=" + value);
        }
    }

    private static bool IsSectionHeader(string trimmed) =>
        trimmed.Length >= 2 && trimmed.StartsWith('[') && trimmed.EndsWith(']');

    private static int SectionIndex(string trimmed)
    {
        for (var index = 0; index < Required.Length; index++)
        {
            if (trimmed.Equals(Required[index].Section, StringComparison.OrdinalIgnoreCase))
            {
                return index;
            }
        }

        return -1;
    }

    private static bool SectionSeen(string[] lines, int index) =>
        lines.Any(line => IsSectionHeader(line.Trim()) && SectionIndex(line.Trim()) == index);

    private static bool IsRequiredAssignment(int sectionIndex, string trimmed) =>
        Required[sectionIndex].Keys.Any(entry => IsAssignment(trimmed, entry.Key));

    private static bool IsAssignment(string trimmed, string key) =>
        trimmed.Contains('=')
        && trimmed[..trimmed.IndexOf('=')].Trim().Equals(key, StringComparison.OrdinalIgnoreCase);

    /// <summary>The shell snippet that installs the merged file atomically.</summary>
    public static string WriteCommand(string target) =>
        "set -e; tmp=$(mktemp); cat > \"$tmp\"; chmod 0644 \"$tmp\"; mv -f \"$tmp\" " + target;

    public static string ReadCommand(string path) =>
        "if [ -e " + path + " ]; then cat " + path + "; fi";
}
