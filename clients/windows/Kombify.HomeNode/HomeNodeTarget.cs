namespace Kombify.HomeNode;

/// <summary>
/// The server this node enrolls with, validated like the Linux installer's
/// control-plane URL: HTTPS, or plain HTTP only on loopback. The pairing token is
/// never part of this type.
/// </summary>
public static class HomeNodeTarget
{
    public static string NormalizeServerUrl(string? value)
    {
        var trimmed = (value ?? "").Trim().TrimEnd('/');
        if (!Uri.TryCreate(trimmed, UriKind.Absolute, out var uri)
            || string.IsNullOrEmpty(uri.Host)
            || !string.IsNullOrEmpty(uri.UserInfo)
            || (uri.AbsolutePath.Length > 0 && uri.AbsolutePath != "/")
            || uri.Query.Length > 0
            || uri.Fragment.Length > 0
            || (uri.Scheme != Uri.UriSchemeHttps && !(uri.Scheme == Uri.UriSchemeHttp && uri.IsLoopback)))
        {
            throw new ArgumentException("The Home Node server URL must be an origin: HTTPS, or HTTP on loopback.", nameof(value));
        }

        return trimmed;
    }

    /// <summary>
    /// The pin a private-LAN install command carries: curl's
    /// <c>sha256//&lt;base64 SHA-256&gt;</c> of the control plane's public key.
    /// </summary>
    public static string? NormalizePrivateLanPin(string? value)
    {
        var trimmed = (value ?? "").Trim();
        if (trimmed.Length == 0)
        {
            return null;
        }

        const string prefix = "sha256//";
        if (!trimmed.StartsWith(prefix, StringComparison.Ordinal))
        {
            throw new ArgumentException("The private LAN pin must be curl's sha256//<base64 SHA-256>.", nameof(value));
        }

        var digest = trimmed[prefix.Length..];
        if (digest.Length != 44 || !digest.All(ch => char.IsAsciiLetterOrDigit(ch) || ch is '+' or '/' or '='))
        {
            throw new ArgumentException("The private LAN pin must be curl's sha256//<base64 SHA-256>.", nameof(value));
        }

        return trimmed;
    }
}
