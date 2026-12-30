using System.Net;
using System.Net.Http;
using System.Net.Sockets;
using System.Security.Cryptography;
using System.Text.Json;

namespace Kombify.HomeNode;

/// <summary>
/// The server this node enrolls with, validated like the Linux installer's
/// control-plane URL: HTTPS, or plain HTTP only on loopback. The pairing token is
/// never part of this type.
/// </summary>
public static class HomeNodeTarget
{
    private const int PrivateLanBridgePort = 5264;
    private const string PinPrefix = "sha256//";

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
    /// True only for an explicit RFC1918 IPv4 HTTPS origin on the private-LAN bridge port (5264),
    /// matching <c>privatechannel.NormalizeLANOrigin</c> and <c>install.sh</c>.
    /// </summary>
    public static bool IsPrivateLanOrigin(string normalizedServerUrl)
    {
        if (!Uri.TryCreate(normalizedServerUrl, UriKind.Absolute, out var uri)
            || uri.Scheme != Uri.UriSchemeHttps
            || uri.Port != PrivateLanBridgePort
            || uri.HostNameType != UriHostNameType.IPv4
            || !IPAddress.TryParse(uri.Host, out var ip)
            || ip.AddressFamily != AddressFamily.InterNetwork)
        {
            return false;
        }

        var bytes = ip.GetAddressBytes();
        return bytes[0] == 10
            || (bytes[0] == 172 && bytes[1] >= 16 && bytes[1] <= 31)
            || (bytes[0] == 192 && bytes[1] == 168);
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

        if (!trimmed.StartsWith(PinPrefix, StringComparison.Ordinal))
        {
            throw new ArgumentException("The private LAN pin must be curl's sha256//<base64 SHA-256>.", nameof(value));
        }

        var digest = trimmed[PinPrefix.Length..];
        Span<byte> decoded = stackalloc byte[32];
        if (digest.Length != 44
            || !Convert.TryFromBase64String(digest, decoded, out var written)
            || written != 32
            || !string.Equals(Convert.ToBase64String(decoded), digest, StringComparison.Ordinal))
        {
            throw new ArgumentException("The private LAN pin must be curl's sha256//<base64 SHA-256>.", nameof(value));
        }

        return trimmed;
    }

    /// <summary>
    /// Enforces exact coupling between private-LAN origins and private-LAN pins:
    /// a private-LAN bridge requires its public-key pin, and no other origin may carry one.
    /// </summary>
    public static string? ValidateServerAndPrivateLanPin(string normalizedServerUrl, string? privateLanPin)
    {
        var pin = NormalizePrivateLanPin(privateLanPin);
        var isPrivateLan = IsPrivateLanOrigin(normalizedServerUrl);
        if (isPrivateLan && pin is null)
        {
            throw new ArgumentException(
                "A private LAN control plane requires its sha256// public-key pin.", nameof(privateLanPin));
        }

        if (!isPrivateLan && pin is not null)
        {
            throw new ArgumentException(
                "A private LAN pin is allowed only for a private LAN control plane.", nameof(privateLanPin));
        }

        return pin;
    }

    /// <summary>Validates a 64-character hexadecimal SHA-256 digest and returns lowercase.</summary>
    public static string NormalizeSha256Hex(string? value, string paramName)
    {
        var trimmed = (value ?? "").Trim();
        if (trimmed.Length != 64 || !trimmed.All(char.IsAsciiHexDigit))
        {
            throw new ArgumentException("Expected a 64-character hexadecimal SHA-256 digest.", paramName);
        }

        return trimmed.ToLowerInvariant();
    }

    /// <summary>
    /// Validates and canonicalizes a comma-separated per-architecture Guard binary SHA-256
    /// pin list (<c>amd64=&lt;64-hex&gt;,arm64=&lt;64-hex&gt;</c>), rejecting whitespace,
    /// empty segments, malformed entries, or duplicate canonical architectures.
    /// </summary>
    public static string NormalizeGuardBinaryPins(string? value)
    {
        var trimmed = (value ?? "").Trim();
        if (trimmed.Length == 0 || trimmed.Any(char.IsWhiteSpace))
        {
            throw new ArgumentException("Guard binary SHA-256 pins are required.", nameof(value));
        }

        var entries = new SortedDictionary<string, string>(StringComparer.Ordinal);
        var seenCanonical = new HashSet<string>(StringComparer.Ordinal);
        foreach (var segment in trimmed.Split(','))
        {
            var sep = segment.IndexOf('=');
            if (sep <= 0 || sep != segment.LastIndexOf('='))
            {
                throw new ArgumentException("Guard binary SHA-256 pins must use arch=<64-hex> pairs.", nameof(value));
            }

            var arch = segment[..sep];
            var digest = segment[(sep + 1)..];
            if (!arch.All(ch => ch is (>= 'a' and <= 'z') or (>= '0' and <= '9')))
            {
                throw new ArgumentException("Guard binary SHA-256 pin architecture is invalid.", nameof(value));
            }

            var normalizedDigest = NormalizeSha256Hex(digest, nameof(value));
            if (!seenCanonical.Add(CanonicalArch(arch)))
            {
                throw new ArgumentException("Guard binary SHA-256 pins must not duplicate an architecture.", nameof(value));
            }

            entries.Add(arch, normalizedDigest);
        }

        return string.Join(",", entries.Select(pair => $"{pair.Key}={pair.Value}"));
    }

    /// <summary>
    /// Parses the server's <c>GET /api/v1/workers/install-pins</c> JSON envelope into
    /// canonical <c>HOMELAB_BINARY_SHA256</c> format, failing closed on empty or invalid pins.
    /// </summary>
    public static string ParseGuardInstallPinsJson(string json)
    {
        using var document = JsonDocument.Parse(json);
        if (document.RootElement.ValueKind != JsonValueKind.Object
            || !document.RootElement.TryGetProperty("data", out var data)
            || data.ValueKind != JsonValueKind.Object
            || !data.TryGetProperty("os", out var osElement)
            || osElement.ValueKind != JsonValueKind.String
            || !string.Equals(osElement.GetString(), "linux", StringComparison.Ordinal)
            || !data.TryGetProperty("pins", out var pinsElement)
            || pinsElement.ValueKind != JsonValueKind.Object)
        {
            throw new FormatException("Guard install pins response is invalid.");
        }

        var parts = new List<string>();
        foreach (var property in pinsElement.EnumerateObject())
        {
            if (property.Value.ValueKind != JsonValueKind.String)
            {
                throw new FormatException("Guard install pin digest must be a string.");
            }

            parts.Add($"{property.Name}={property.Value.GetString()}");
        }

        if (parts.Count == 0)
        {
            throw new FormatException("Guard install pins response contains no verified Linux pins.");
        }

        try
        {
            return NormalizeGuardBinaryPins(string.Join(",", parts));
        }
        catch (ArgumentException error)
        {
            throw new FormatException("Guard install pins response is invalid.", error);
        }
    }

    /// <summary>
    /// Creates an <see cref="HttpClientHandler"/> pinned to the exact SPKI SHA-256 public key
    /// of a validated private-LAN bridge (matching <c>privatechannel.PinnedTLSConfig</c>), with
    /// redirects, cookies and proxies disabled. Refuses any non-private-LAN origin.
    /// </summary>
    public static HttpClientHandler CreatePinnedLanHttpHandler(string normalizedServerUrl, string privateLanPin)
    {
        var server = NormalizeServerUrl(normalizedServerUrl);
        var pin = ValidateServerAndPrivateLanPin(server, privateLanPin)
            ?? throw new ArgumentException("A private LAN pin is required.", nameof(privateLanPin));
        var expectedDigest = Convert.FromBase64String(pin[PinPrefix.Length..]);
        var expectedUri = new Uri(server + "/");

        return new HttpClientHandler
        {
            AllowAutoRedirect = false,
            UseCookies = false,
            UseProxy = false,
            ServerCertificateCustomValidationCallback = (request, certificate, _, _) =>
            {
                if (request.RequestUri is null
                    || request.RequestUri.Scheme != Uri.UriSchemeHttps
                    || !string.Equals(request.RequestUri.Host, expectedUri.Host, StringComparison.OrdinalIgnoreCase)
                    || request.RequestUri.Port != expectedUri.Port
                    || certificate is null)
                {
                    return false;
                }

                var spki = certificate.PublicKey.ExportSubjectPublicKeyInfo();
                var gotDigest = SHA256.HashData(spki);
                return CryptographicOperations.FixedTimeEquals(gotDigest, expectedDigest);
            },
        };
    }

    private static string CanonicalArch(string arch) => arch switch
    {
        "x86_64" => "amd64",
        "aarch64" => "arm64",
        "armv7l" => "arm",
        _ => arch,
    };
}
