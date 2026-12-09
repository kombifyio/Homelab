using System.Reflection;
using System.Text;

namespace Kombify.HomeNode;

/// <summary>
/// The bootstrap script that prepares the Linux node from inside the
/// distribution. It is embedded in this assembly, so the signed client carries
/// exactly the script it runs and nothing is downloaded for it.
/// </summary>
public static class HomeNodeBootstrap
{
    public const string ResourceName = "home-node-bootstrap.sh";

    public static string Script()
    {
        using var stream = typeof(HomeNodeBootstrap).Assembly.GetManifestResourceStream(ResourceName)
            ?? throw new InvalidOperationException("This build carries no Home Node bootstrap script.");
        using var reader = new StreamReader(stream, Encoding.UTF8, detectEncodingFromByteOrderMarks: true);
        return reader.ReadToEnd();
    }
}
