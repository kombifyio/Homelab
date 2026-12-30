using System.Security.Cryptography;
using System.Text;

namespace Kombify.HomeNode;

/// <summary>
/// The bootstrap script that prepares the Linux node from inside the
/// distribution, plus the authoritative Linux <c>install.sh</c> carried in the
/// signed assembly: the node runs exactly these normalized bytes, never a copy
/// fetched from the server, and checks their SHA-256 before executing them.
/// </summary>
public static class HomeNodeBootstrap
{
    public const string ResourceName = "home-node-bootstrap.sh";
    public const string InstallerResourceName = "install.sh";

    private static readonly Lazy<string> CachedInstallerSha256 = new(
        () => Convert.ToHexStringLower(SHA256.HashData(InstallerBytes())),
        LazyThreadSafetyMode.ExecutionAndPublication);

    public static string Script()
    {
        using var stream = typeof(HomeNodeBootstrap).Assembly.GetManifestResourceStream(ResourceName)
            ?? throw new InvalidOperationException("This build carries no Home Node bootstrap script.");
        using var reader = new StreamReader(stream, Encoding.UTF8, detectEncodingFromByteOrderMarks: true);
        return reader.ReadToEnd();
    }

    /// <summary>
    /// Normalized (CRLF-to-LF) bytes of the repository <c>install.sh</c> carried
    /// in this signed assembly, matching <c>artifactdelivery.NormalizeLinuxInstaller</c>.
    /// </summary>
    public static byte[] InstallerBytes()
    {
        using var stream = typeof(HomeNodeBootstrap).Assembly.GetManifestResourceStream(InstallerResourceName)
            ?? throw new InvalidOperationException("This build carries no verified Linux installer artifact.");
        using var buffer = new MemoryStream();
        stream.CopyTo(buffer);
        var normalized = NormalizeInstallerBytes(buffer.ToArray());
        if (normalized.Length == 0)
        {
            throw new InvalidOperationException("The embedded Linux installer artifact is empty.");
        }

        return normalized;
    }

    /// <summary>Lowercase 64-hex SHA-256 of the normalized authoritative <c>install.sh</c>.</summary>
    public static string InstallerSha256() => CachedInstallerSha256.Value;

    /// <summary>
    /// <see cref="InstallerBytes"/> as text for a child's standard input. Decoding is strict, so writing
    /// it back as UTF-8 yields the same bytes <see cref="InstallerSha256"/> names.
    /// </summary>
    public static string InstallerScript() =>
        new UTF8Encoding(encoderShouldEmitUTF8Identifier: false, throwOnInvalidBytes: true).GetString(InstallerBytes());

    internal static byte[] NormalizeInstallerBytes(byte[] raw)
    {
        var output = new byte[raw.Length];
        var written = 0;
        for (var i = 0; i < raw.Length; i++)
        {
            if (raw[i] == (byte)'\r' && i + 1 < raw.Length && raw[i + 1] == (byte)'\n')
            {
                continue;
            }

            output[written++] = raw[i];
        }

        if (written == raw.Length)
        {
            return output;
        }

        var trimmed = new byte[written];
        Buffer.BlockCopy(output, 0, trimmed, 0, written);
        return trimmed;
    }
}
