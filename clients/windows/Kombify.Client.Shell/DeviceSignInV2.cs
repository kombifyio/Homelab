using System.Globalization;
using System.Net;
using System.Net.Http.Headers;
using System.Security.Cryptography;
using System.Security.Principal;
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
// assertion never reaches this process. The key is created at the first interactive sign-in, deleted
// once the Gateway has removed its record (§8 step 4) and never exported.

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
/// software provider. Opened silently; a program that finds none has no device to sign in with, and the
/// first interactive program on the OS user creates it (<see cref="Create"/>).
/// </summary>
public sealed class DeviceKey : IDisposable
{
    public const string Name = "kombify-device-v1";

    /// <summary>The §2 custody class of a key held by the TPM.</summary>
    public const string HardwareCustody = "hardware";
    /// <summary>The §2 custody class of a key held by the software key storage provider.</summary>
    public const string SoftwareCustody = "os-protected";

    private static readonly CngProvider PlatformProvider = new("Microsoft Platform Crypto Provider");
    // The stores in the §2 order, with the custody class each one's key is enrolled with (v2 §2, §4).
    private static readonly (CngProvider Provider, string Custody)[] Stores =
    [
        (PlatformProvider, HardwareCustody),
        (CngProvider.MicrosoftSoftwareKeyStorageProvider, SoftwareCustody),
    ];
    // Creation holds this mutex (§2): two programs starting together make one key, never two.
    private const string CreationMutexName = @"Global\kombify.desktop-sign-in.v2.";
    private static readonly TimeSpan CreationWait = TimeSpan.FromSeconds(5);
    private const int BusyAttempts = 5;
    private static readonly TimeSpan BusyPause = TimeSpan.FromMilliseconds(250);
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

    private DeviceKey(CngKey key, string custody)
    {
        _key = key;
        _ecdsa = new ECDsaCng(key);
        Custody = custody;
        var parameters = _ecdsa.ExportParameters(includePrivateParameters: false);
        X = Base64Url(parameters.Q.X!);
        Y = Base64Url(parameters.Q.Y!);
    }

    /// <summary>The public half (JWK members).</summary>
    public string X { get; }
    public string Y { get; }

    /// <summary>
    /// How this key is held (§2 custody classes): <see cref="HardwareCustody"/> in the TPM provider,
    /// <see cref="SoftwareCustody"/> in the software one. The enrollment sends it (v2 §4).
    /// </summary>
    public string Custody { get; }

    /// <summary>
    /// Opens the key of this OS user, or null when there is none. A busy or refusing store throws
    /// <see cref="DeviceKeyException"/>; it is never treated as "no key". Right after a sign-in every kombify
    /// program of the computer asks the one TPM at once, so a busy store is asked again for about a second.
    /// </summary>
    public static DeviceKey? Open()
    {
        for (var attempt = 1; ; attempt++)
        {
            try
            {
                return OpenOnce();
            }
            catch (DeviceKeyException error) when (error.Fault == DeviceKeyFault.Busy && attempt < BusyAttempts)
            {
                Thread.Sleep(BusyPause);
            }
        }
    }

    private static DeviceKey? OpenOnce()
    {
        if (!OperatingSystem.IsWindows()) return null;
        foreach (var (provider, custody) in Stores)
        {
            try
            {
                return new DeviceKey(CngKey.Open(Name, provider, OpenOptions), custody);
            }
            catch (CryptographicException error) when (AbsentOrUnsupported(error))
            {
                // No key, or no such provider (no TPM), in this store: the next one.
            }
            catch (CryptographicException error) when (Busy(error))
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

    /// <summary>
    /// This OS user's device key — the one that exists, else a new one (§2): CNG, the TPM provider first, else the
    /// software one, non-exportable either way. Creation holds the §2 mutex, so that two programs of the same OS
    /// user starting together make one key. A store that cannot answer now throws
    /// <see cref="DeviceKeyException"/> with <see cref="DeviceKeyFault.Busy"/> and creates nothing elsewhere: a
    /// second key next to an inaccessible TPM key would be a defect, not a fallback.
    /// </summary>
    public static DeviceKey Create()
    {
        if (!OperatingSystem.IsWindows())
            throw new DeviceKeyException(DeviceKeyFault.Failed, new PlatformNotSupportedException("A device key needs CNG."));
        if (Open() is { } existing) return existing;
        using var gate = DeviceKeyGate.TryAcquire(CreationMutexName + DeviceKeyGate.UserSid(), CreationWait)
            ?? throw new DeviceKeyException(DeviceKeyFault.Busy,
                new TimeoutException("Another kombify program is creating the device key."));
        // Another kombify program may have made the key while this one waited for the mutex.
        if (Open() is { } raced) return raced;
        foreach (var (provider, custody) in Stores)
        {
            try
            {
                using (CngKey.Create(CngAlgorithm.ECDsaP256, Name, new CngKeyCreationParameters
                       {
                           Provider = provider,
                           ExportPolicy = CngExportPolicies.None,
                           KeyCreationOptions = CngKeyCreationOptions.None,
                           KeyUsage = CngKeyUsages.Signing,
                       }))
                {
                    return Open() ?? throw new DeviceKeyException(DeviceKeyFault.Failed,
                        new CryptographicException("The device key cannot be opened although it was just created."));
                }
            }
            catch (CryptographicException error) when (provider == PlatformProvider && AbsentOrUnsupported(error))
            {
                // No TPM 2.0 on this machine, or it does not carry this key: os-protected custody follows.
            }
            catch (CryptographicException error) when (Busy(error))
            {
                throw new DeviceKeyException(DeviceKeyFault.Busy, error);
            }
            catch (CryptographicException error)
            {
                throw new DeviceKeyException(DeviceKeyFault.Failed, error);
            }
        }
        throw new DeviceKeyException(DeviceKeyFault.Failed,
            new CryptographicException("No key storage provider could hold the device key."));
    }

    /// <summary>
    /// Deletes <paramref name="retired"/> from its store (v2 §8 step 4, §11): the Gateway has removed its record or
    /// refuses it for good, and a revoked key never comes back, so the next sign-in needs a new one. Only that very
    /// key goes: one another kombify program has made since stays. True when it was deleted. A store that cannot
    /// answer now throws <see cref="DeviceKeyException"/>.
    /// </summary>
    public static bool Retire(DeviceKey retired)
    {
        if (!OperatingSystem.IsWindows()) return false;
        using var gate = DeviceKeyGate.TryAcquire(CreationMutexName + DeviceKeyGate.UserSid(), CreationWait)
            ?? throw new DeviceKeyException(DeviceKeyFault.Busy,
                new TimeoutException("Another kombify program is using the device key store."));
        using var stored = Open();
        if (stored is null || stored.X != retired.X || stored.Y != retired.Y) return false;
        try
        {
            stored._key.Delete();
            return true;
        }
        catch (CryptographicException error)
        {
            throw new DeviceKeyException(Busy(error) ? DeviceKeyFault.Busy : DeviceKeyFault.Failed, error);
        }
    }

    /// <summary>No key in that store, or no such provider on this machine: the next store may hold one.</summary>
    private static bool AbsentOrUnsupported(CryptographicException error) =>
        error.HResult is NteBadKeyset or NteNoKey or NteBadProvider or NteProviderDll or NteNotSupported
            or NteDeviceNotFound;

    /// <summary>The store cannot answer now. Retried later, and never a reason to create a key somewhere else.</summary>
    internal static bool Busy(CryptographicException error) =>
        error.HResult == NteDeviceNotReady || (error.HResult & unchecked((int)0xFFFF0000)) == unchecked((int)0x80280000);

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

    /// <summary>
    /// An enrollment the Gateway refuses because of the key itself: its record is removed, or belongs to another
    /// account. No later sign-in changes that; <see cref="DeviceKey.Retire"/> and a new key do (v2 §8, §11).
    /// </summary>
    public bool KeyRetired => Code is "device_revoked" or "device_key_conflict";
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

    /// <summary>The Gateway's enrollment route (v2 §4): the one URL an enrollment proof is bound to (<c>htu</c>).</summary>
    public static Uri GatewayDevicesUrl => new("https://api.kombify.io/v1/devices");

    /// <summary>
    /// The enrollment of this OS user's device key through the program's own server (v2 §4, "Server programs"):
    /// the body the caller built (platform, custody class, display name, <c>app_id</c>) and one proof of
    /// <paramref name="key"/> bound to <see cref="GatewayDevicesUrl"/> go to <paramref name="serverRoute"/>,
    /// which forwards both with the person's bearer. The nonce challenge, the single-use nonce and the transient
    /// backoff are the sign-in's own rules (§6.2, §11); 200 is the answer, its body the Gateway's
    /// (<c>device_id</c>, <c>created</c>). The caller supplies the Runtime's double-submit token as
    /// <paramref name="csrfToken"/> and in <paramref name="cookieHeader"/>, and owns the deadline.
    /// </summary>
    public static Task<DeviceSignInTransfer> EnrollAsync(HttpClient http, Uri serverRoute, string body, DeviceKey key,
        string cookieHeader, string csrfToken, CancellationToken cancellationToken) =>
        ProveCoreAsync(http, serverRoute, GatewayDevicesUrl, key, body, cookieHeader, HttpStatusCode.OK,
            cancellationToken, stopOnBudget: false, csrfToken: csrfToken);

    private static async Task<DeviceSignInTransfer> ProveCoreAsync(HttpClient http, Uri serverRoute, Uri gateway,
        DeviceKey key, string body, string? cookieHeader, HttpStatusCode success, CancellationToken cancellationToken,
        bool stopOnBudget, string? csrfToken = null)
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
                try
                {
                    var sent = nonce;
                    var proof = DeviceProof.Create(key, "POST", gateway, DateTimeOffset.UtcNow + skew, sent);
                    nonce = null; // single use
                    using var request = new HttpRequestMessage(HttpMethod.Post, serverRoute)
                    {
                        Content = new StringContent(body, Encoding.UTF8, "application/json"),
                    };
                    request.Headers.Add("DPoP", proof);
                    if (cookieHeader is not null) request.Headers.TryAddWithoutValidation("Cookie", cookieHeader);
                    if (csrfToken is not null) request.Headers.Add("X-CSRF-Token", csrfToken);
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
                    // A busy lease is refused before the nonce is spent. The atomic exchange
                    // limit can also refuse after it is spent, so only a busy lease can reuse it.
                    if (refusal.Code == "device_exchange_running") nonce ??= sent;
                    if (refusal.Code == "device_proof_clock" && response.Headers.Date is { } date)
                        skew = date - DateTimeOffset.UtcNow;
                }
                catch (CryptographicException error) when (DeviceKey.Busy(error))
                {
                    // After a sign-in every kombify program signs at once, and the TPM cancels a command it has no
                    // room for (§11 "key busy"): this program tries again instead of staying signed out.
                    refusal = new DeviceSignInRefusal(0, "key_busy", "transient", false, null);
                    break;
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
    /// The Gateway's device-refusal shape supplies its class and ask decision. Runtime middleware can
    /// instead send <c>{error:{code}}</c>. Other 4xx answers are configuration refusals; 408, 429 and 5xx
    /// remain transient, as do the proof's nonce, replay and clock challenges.
    /// </summary>
    internal static DeviceSignInRefusal ReadRefusal(HttpResponseMessage response, string answer)
    {
        var status = (int)response.StatusCode;
        var retryAfter = response.Headers.RetryAfter?.Delta;
        string code = "", cls = status is >= 400 and < 500 && status is not (408 or 429) ? "configuration" : "transient";
        var ask = false;
        try
        {
            using var document = JsonDocument.Parse(answer);
            var root = document.RootElement;
            if (root.ValueKind != JsonValueKind.Object)
                return new DeviceSignInRefusal(status, code, cls, false, retryAfter);
            if (root.TryGetProperty("error", out var e))
                code = e.ValueKind == JsonValueKind.String ? e.GetString() ?? ""
                    : e.ValueKind == JsonValueKind.Object && e.TryGetProperty("code", out var nested) && nested.ValueKind == JsonValueKind.String
                        ? nested.GetString() ?? "" : "";
            var parsedClass = root.TryGetProperty("class", out var c) && c.ValueKind == JsonValueKind.String ? c.GetString() : null;
            var shaped = root.TryGetProperty("retryable", out _) && root.TryGetProperty("ask", out _)
                && parsedClass is "definite" or "transient" or "configuration"
                && (code.StartsWith("device_", StringComparison.Ordinal) || code is "use_dpop_nonce" or "access_denied" or "membership_required" or "session_required"
                    or "origin_refused" or "json_required");
            if (shaped)
            {
                cls = parsedClass!;
                ask = root.TryGetProperty("ask", out var a) && a.ValueKind == JsonValueKind.True;
            }
            else if (code is "use_dpop_nonce" or "device_proof_replayed" or "device_proof_clock") cls = "transient";
        }
        catch (JsonException)
        {
            // Preserve the status-based class for a non-JSON middleware or proxy answer.
        }
        if (status >= 500 || status is 429 or 408) cls = "transient";
        return new DeviceSignInRefusal(status, code, cls, ask, retryAfter);
    }
}

/// <summary>
/// The §2 creation mutex of the device key (<c>Global\kombify.desktop-sign-in.v2.&lt;SID&gt;</c>), released when it
/// is disposed: the wait is bounded, and a program that dies holding it leaves it abandoned rather than lost.
/// </summary>
internal sealed class DeviceKeyGate : IDisposable
{
    private readonly Mutex _mutex;

    private DeviceKeyGate(Mutex mutex) => _mutex = mutex;

    /// <summary>The named mutex, or null when it is not had within <paramref name="wait"/> or cannot be opened.</summary>
    public static DeviceKeyGate? TryAcquire(string name, TimeSpan wait)
    {
        Mutex mutex;
        try
        {
            mutex = new Mutex(false, name);
        }
        catch (Exception error) when (error is UnauthorizedAccessException or IOException or WaitHandleCannotBeOpenedException)
        {
            return null;
        }
        var held = false;
        try
        {
            held = mutex.WaitOne(wait);
        }
        catch (AbandonedMutexException)
        {
            held = true; // a creator died holding it; it is this program's now
        }
        if (held) return new DeviceKeyGate(mutex);
        mutex.Dispose();
        return null;
    }

    /// <summary>The <c>SID</c> of this OS user: one key and one mutex per OS user (v2 §9).</summary>
    public static string UserSid()
    {
        try
        {
            using var identity = WindowsIdentity.GetCurrent();
            return identity.User?.Value ?? "";
        }
        catch (Exception error) when (error is System.Security.SecurityException or UnauthorizedAccessException)
        {
            return "";
        }
    }

    public void Dispose()
    {
        try
        {
            _mutex.ReleaseMutex();
        }
        catch (ApplicationException)
        {
            // Not held by this thread any more: nothing to release.
        }
        _mutex.Dispose();
    }
}
