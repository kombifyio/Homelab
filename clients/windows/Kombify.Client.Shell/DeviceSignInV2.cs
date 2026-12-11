using System.Globalization;
using System.Net;
using System.Net.Http.Headers;
using System.Security.Cryptography;
using System.Text;
using System.Text.Json;

namespace Kombify.Client.Shell;

// Device sign-in v2 for a program whose product server runs the exchange
// (workspace platform/standards/desktop-device-sign-in.v2.md §6.2, D-2026-11-18-16).
// The device key (CNG `kombify-device-v1`, §2) is created by the first interactive
// program of the OS user; a `server` program (Paperwork, Homelab Runtime) only opens it
// and proves it: this file builds the DPoP proof for the Gateway's sign-in route, sends
// it to the program's own server (which forwards it over servicecall, exchanges the
// assertion at Auth0 and mints the product session) and reads the server's answer. The
// assertion never reaches this process, and nothing here creates, exports or deletes the key.

/// <summary>Why the device key could not be used.</summary>
public enum DeviceKeyFault
{
    /// <summary>The store is busy now (TPM or its base services); retried later, never replaced by a software key.</summary>
    Busy,
    /// <summary>The store refused for another reason.</summary>
    Failed,
}

public sealed class DeviceKeyException(DeviceKeyFault fault, Exception inner)
    : Exception("The device key store could not be used (" + fault + ").", inner)
{
    public DeviceKeyFault Fault { get; } = fault;
}

/// <summary>
/// The persisted non-exportable P-256 key of this OS user (v2 §2): the TPM provider first, else the
/// software provider. Opened silently; a program that finds none has no device to sign in with.
/// </summary>
public sealed class DeviceKey : IDisposable
{
    public const string Name = "kombify-device-v1";

    private static readonly CngProvider PlatformProvider = new("Microsoft Platform Crypto Provider");
    private const CngKeyOpenOptions OpenOptions = CngKeyOpenOptions.UserKey | CngKeyOpenOptions.Silent;

    // CNG SECURITY_STATUS values the open branches on (the Companion's device key store uses the same).
    private const int NteBadKeyset = unchecked((int)0x80090016);
    private const int NteNoKey = unchecked((int)0x8009000D);
    private const int NteBadProvider = unchecked((int)0x80090013);
    private const int NteProviderDll = unchecked((int)0x8009001D);
    private const int NteNotSupported = unchecked((int)0x80090029);
    private const int NteDeviceNotReady = unchecked((int)0x80090030);
    private const int NteDeviceNotFound = unchecked((int)0x80090035);

    private readonly CngKey _key;
    private readonly ECDsaCng _ecdsa;

    private DeviceKey(CngKey key)
    {
        _key = key;
        _ecdsa = new ECDsaCng(key);
        var parameters = _ecdsa.ExportParameters(includePrivateParameters: false);
        X = Base64Url(parameters.Q.X!);
        Y = Base64Url(parameters.Q.Y!);
    }

    /// <summary>The public half (JWK members).</summary>
    public string X { get; }
    public string Y { get; }

    /// <summary>
    /// Opens the key of this OS user, or null when there is none. A busy or refusing store throws
    /// <see cref="DeviceKeyException"/>; it is never treated as "no key".
    /// </summary>
    public static DeviceKey? Open()
    {
        if (!OperatingSystem.IsWindows()) return null;
        foreach (var provider in new[] { PlatformProvider, CngProvider.MicrosoftSoftwareKeyStorageProvider })
        {
            try
            {
                return new DeviceKey(CngKey.Open(Name, provider, OpenOptions));
            }
            catch (CryptographicException error) when (error.HResult is NteBadKeyset or NteNoKey
                or NteBadProvider or NteProviderDll or NteNotSupported or NteDeviceNotFound)
            {
                // No key, or no such provider (no TPM), in this store: the next one.
            }
            catch (CryptographicException error) when (error.HResult == NteDeviceNotReady
                || (error.HResult & unchecked((int)0xFFFF0000)) == unchecked((int)0x80280000))
            {
                throw new DeviceKeyException(DeviceKeyFault.Busy, error);
            }
            catch (CryptographicException error)
            {
                throw new DeviceKeyException(DeviceKeyFault.Failed, error);
            }
        }
        return null;
    }

    /// <summary>ES256 signature (IEEE P1363 r||s) over <paramref name="data"/>.</summary>
    internal byte[] Sign(byte[] data) => _ecdsa.SignData(data, HashAlgorithmName.SHA256);

    internal static string Base64Url(ReadOnlySpan<byte> bytes) =>
        Convert.ToBase64String(bytes).TrimEnd('=').Replace('+', '-').Replace('/', '_');

    public void Dispose()
    {
        _ecdsa.Dispose();
        _key.Dispose();
    }
}

/// <summary>The DPoP proof of the device key for one Gateway request (RFC 9449; v2 §6.2 step 2).</summary>
public static class DeviceProof
{
    /// <summary>
    /// <c>typ dpop+jwt</c>, ES256, the key's <c>jwk</c>; claims <c>htm</c>, <c>htu</c> (the URL without query and
    /// fragment), <c>iat</c>, a fresh <c>jti</c> and the Gateway <paramref name="nonce"/> when it has issued one.
    /// </summary>
    public static string Create(DeviceKey key, string method, Uri url, DateTimeOffset issuedAt, string? nonce)
    {
        if (url.Scheme != Uri.UriSchemeHttps) throw new ArgumentException("A device proof needs an https URL.", nameof(url));
        var header = JsonSerializer.Serialize(new
        {
            typ = "dpop+jwt",
            alg = "ES256",
            jwk = new { kty = "EC", crv = "P-256", x = key.X, y = key.Y },
        });
        var claims = new Dictionary<string, object>
        {
            ["htm"] = method.ToUpperInvariant(),
            ["htu"] = url.GetLeftPart(UriPartial.Path),
            ["iat"] = issuedAt.ToUnixTimeSeconds(),
            ["jti"] = DeviceKey.Base64Url(RandomNumberGenerator.GetBytes(18)),
        };
        if (!string.IsNullOrEmpty(nonce)) claims["nonce"] = nonce;
        var input = DeviceKey.Base64Url(Encoding.UTF8.GetBytes(header)) + "."
            + DeviceKey.Base64Url(Encoding.UTF8.GetBytes(JsonSerializer.Serialize(claims)));
        var signature = key.Sign(Encoding.ASCII.GetBytes(input));
        if (signature.Length != 64) throw new CryptographicException("The device key returned no ES256 signature.");
        return input + "." + DeviceKey.Base64Url(signature);
    }
}

/// <summary>A refusal of the device sign-in as its answer carries it (v2 §11).</summary>
public sealed record DeviceSignInRefusal(int Status, string Code, string Class, bool Ask, TimeSpan? RetryAfter)
{
    /// <summary>
    /// A device or account that is gone for good: the key is no use any more. The program shows its
    /// ordinary signed-out page and never retries this record.
    /// </summary>
    public bool DeviceGone => Code is "device_unknown" or "device_revoked" or "access_denied";
}

/// <summary>
/// A refusal no retry changes: a definite device answer or a configuration defect (v2 §11). A transient
/// fault is retried inside <see cref="DeviceSignInExchange.ExchangeAsync"/> until its token ends.
/// </summary>
public sealed class DeviceSignInRefusedException(DeviceSignInRefusal refusal)
    : Exception("The device sign-in was refused: " + refusal.Code + " (" + refusal.Class + ").")
{
    public DeviceSignInRefusal Refusal { get; } = refusal;
}

/// <summary>What a successful exchange returned: the server's answer body and its <c>Set-Cookie</c> lines.</summary>
public sealed record DeviceSignInTransfer(string Body, IReadOnlyList<string> SetCookies);

/// <summary>
/// The exchange of a `server` program (v2 §6.2): nonce challenge, proof, the server's answer. Transient faults
/// (nonce races, clock skew, 5xx, 429, network) are retried with backoff from 1 s to 60 s until the caller's
/// token ends and are never a sign-in prompt; definite and configuration answers throw
/// <see cref="DeviceSignInRefusedException"/>.
/// </summary>
public static class DeviceSignInExchange
{
    /// <summary>The Gateway sign-in route a proof is bound to (<c>htu</c>); the program's server forwards to it.</summary>
    public static Uri GatewaySignInUrl(string deviceId) =>
        new("https://api.kombify.io/v1/devices/" + Uri.EscapeDataString(deviceId) + "/sign-in");

    private const int ProofAttempts = 4;
    private const int AnswerLimit = 64 * 1024;
    private static readonly TimeSpan BackoffStart = TimeSpan.FromSeconds(1);
    private static readonly TimeSpan BackoffCeiling = TimeSpan.FromSeconds(60);

    public static Task<DeviceSignInTransfer> ExchangeAsync(HttpClient http, Uri serverRoute, string deviceId,
        DeviceKey key, CancellationToken cancellationToken) =>
        ProveAsync(http, serverRoute, deviceId, key, null, HttpStatusCode.OK, cancellationToken);

    /// <summary>
    /// The same proof, nonce and retry rules for another route of the program's own server that forwards the
    /// device's sign-in proof to the Gateway (Homelab's one-click Home Node pairing): the request also carries the
    /// product session as <paramref name="cookieHeader"/> when given, and <paramref name="success"/> is the answer
    /// that ends the exchange. With <paramref name="stopOnBudget"/> a budget refusal (<c>device_exchange_limited</c>,
    /// <c>device_rate_limited</c>) is thrown at once with its <c>Retry-After</c> instead of being waited out, so a
    /// caller that can do without the answer for now (Homelab's Gateway API token) spends no further proof on it.
    /// </summary>
    public static Task<DeviceSignInTransfer> ProveAsync(HttpClient http, Uri serverRoute, string deviceId,
        DeviceKey key, string? cookieHeader, HttpStatusCode success, CancellationToken cancellationToken,
        bool stopOnBudget = false) =>
        ProveCoreAsync(http, serverRoute, GatewaySignInUrl(deviceId), key,
            JsonSerializer.Serialize(new { device_id = deviceId }), cookieHeader, success, cancellationToken, stopOnBudget);

    /// <summary>A public native client proves the same device key directly to the Gateway for its own assertion.</summary>
    public static Task<DeviceSignInTransfer> PublicAssertionAsync(HttpClient http, string deviceId, string client,
        DeviceKey key, CancellationToken cancellationToken) =>
        ProveCoreAsync(http, GatewaySignInUrl(deviceId), GatewaySignInUrl(deviceId), key,
            JsonSerializer.Serialize(new { client }), null, HttpStatusCode.OK, cancellationToken, stopOnBudget: true);

    private static async Task<DeviceSignInTransfer> ProveCoreAsync(HttpClient http, Uri serverRoute, Uri gateway,
        DeviceKey key, string body, string? cookieHeader, HttpStatusCode success, CancellationToken cancellationToken,
        bool stopOnBudget)
    {
        string? nonce = null;
        var skew = TimeSpan.Zero;
        var backoff = BackoffStart;
        while (true)
        {
            cancellationToken.ThrowIfCancellationRequested();
            DeviceSignInRefusal? refusal = null;
            for (var attempt = 0; attempt < ProofAttempts && refusal is null or { Code: "use_dpop_nonce" or "device_proof_replayed" or "device_proof_clock" }; attempt++)
            {
                var proof = DeviceProof.Create(key, "POST", gateway, DateTimeOffset.UtcNow + skew, nonce);
                nonce = null; // single use
                try
                {
                    using var request = new HttpRequestMessage(HttpMethod.Post, serverRoute)
                    {
                        Content = new StringContent(body, Encoding.UTF8, "application/json"),
                    };
                    request.Headers.Add("DPoP", proof);
                    if (cookieHeader is not null) request.Headers.TryAddWithoutValidation("Cookie", cookieHeader);
                    request.Headers.Accept.Add(new MediaTypeWithQualityHeaderValue("application/json"));
                    using var response = await http.SendAsync(request, cancellationToken).ConfigureAwait(false);
                    var answer = await ReadAnswerAsync(response, cancellationToken).ConfigureAwait(false);
                    if (response.Headers.TryGetValues("DPoP-Nonce", out var next)) nonce = next.FirstOrDefault()?.Trim();
                    if (response.StatusCode == success)
                    {
                        var cookies = response.Headers.TryGetValues("Set-Cookie", out var lines) ? lines.ToArray() : [];
                        return new DeviceSignInTransfer(answer, cookies);
                    }
                    refusal = ReadRefusal(response, answer);
                    if (refusal.Code == "device_proof_clock" && response.Headers.Date is { } date)
                        skew = date - DateTimeOffset.UtcNow;
                }
                catch (HttpRequestException)
                {
                    refusal = new DeviceSignInRefusal(0, "transport", "transient", false, null);
                    break;
                }
                catch (TaskCanceledException) when (!cancellationToken.IsCancellationRequested)
                {
                    // The request's own timeout, not the caller's token.
                    refusal = new DeviceSignInRefusal(0, "transport", "transient", false, null);
                    break;
                }
            }

            refusal ??= new DeviceSignInRefusal(0, "transport", "transient", false, null);
            if (refusal.Class != "transient"
                || (stopOnBudget && refusal.Code is "device_exchange_limited" or "device_rate_limited"))
                throw new DeviceSignInRefusedException(refusal);
            // Nonce races and skew were retried above; what is left waits (never prompts).
            var wait = refusal.RetryAfter is { } retryAfter && retryAfter > backoff
                ? TimeSpan.FromTicks(Math.Min(retryAfter.Ticks, BackoffCeiling.Ticks)) : backoff;
            await Task.Delay(wait, cancellationToken).ConfigureAwait(false);
            backoff = TimeSpan.FromTicks(Math.Min(backoff.Ticks * 2, BackoffCeiling.Ticks));
        }
    }

    private static async Task<string> ReadAnswerAsync(HttpResponseMessage response, CancellationToken token)
    {
        await using var stream = await response.Content.ReadAsStreamAsync(token).ConfigureAwait(false);
        using var buffer = new MemoryStream();
        var chunk = new byte[8192];
        int read;
        while ((read = await stream.ReadAsync(chunk, token).ConfigureAwait(false)) > 0)
        {
            if (buffer.Length + read > AnswerLimit) throw new HttpRequestException("The device sign-in answer is too large.");
            buffer.Write(chunk, 0, read);
        }
        return Encoding.UTF8.GetString(buffer.GetBuffer(), 0, (int)buffer.Length);
    }

    /// <summary>
    /// The refusal of an answer. Only the Gateway's shape (<c>class</c>, <c>retryable</c>, <c>ask</c> and a
    /// <c>device_</c>-prefixed code, or this server's own) is believed; anything else, and every 5xx, 429 and
    /// 408, is transient.
    /// </summary>
    internal static DeviceSignInRefusal ReadRefusal(HttpResponseMessage response, string answer)
    {
        var status = (int)response.StatusCode;
        var retryAfter = response.Headers.RetryAfter?.Delta;
        string code = "", cls = "transient";
        var ask = false;
        try
        {
            using var document = JsonDocument.Parse(answer);
            var root = document.RootElement;
            code = root.TryGetProperty("error", out var e) && e.ValueKind == JsonValueKind.String ? e.GetString() ?? "" : "";
            var parsedClass = root.TryGetProperty("class", out var c) && c.ValueKind == JsonValueKind.String ? c.GetString() : null;
            ask = root.TryGetProperty("ask", out var a) && a.ValueKind == JsonValueKind.True;
            var shaped = root.TryGetProperty("retryable", out _) && root.TryGetProperty("ask", out _)
                && parsedClass is "definite" or "transient" or "configuration"
                && (code.StartsWith("device_", StringComparison.Ordinal) || code is "use_dpop_nonce" or "access_denied" or "membership_required" or "session_required"
                    or "origin_refused" or "json_required");
            if (shaped) cls = parsedClass!;
        }
        catch (JsonException)
        {
            // Not a refusal of ours: transient.
        }
        if (status >= 500 || status is 429 or 408) cls = "transient";
        return new DeviceSignInRefusal(status, code, cls, ask, retryAfter);
    }
}
