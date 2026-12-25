#if CLOUD_DESKTOP
using System.Net;
using System.Text.Json;
using System.Text.Json.Serialization;
using Kombify.Client.Shell;
using Microsoft.Web.WebView2.Core;

namespace Kombify.Homelab.Client;

// The kombify API token of the product page (platform-1fttu5). The hosted dashboard calls the Gateway
// (api.kombify.io/v1/homelab) with the person's kombify API access token; the product session cookie is not
// that token. In a browser the page gets it from Auth0 itself, but in this window that Auth0 navigation goes to
// the system browser, the token lands there and the window stayed on "continue in your browser" at every start.
//
// The page asks the shell instead (gated like the device-context read: the current product document's revision
// and token). The shell proves the device key to Homelab Runtime (POST /api/v2/auth/device/gateway-token) with
// the window's product session, exactly as the one-click Home Node pairing does; the server exchanges the device
// assertion, revokes the refresh token of that exchange at once, verifies the access token and answers it alone
// (at most 900 s). The token is held in memory only, never written to disk, registry or log, and handed only to
// the current product document of the same session (the session epoch moves at every sign-out, account change
// and new sign-in, and a token of an older epoch is never delivered).
//
// Spend: every new token is one exchange of the device record's Gateway budget (12 per hour, 60 per day, shared
// with the device sign-in and the Home Node pairing). A token is minted only when the page asks and holds none
// valid for another minute (the page itself waits while it is hidden), a page's "fresh" ask replaces a held token
// at most once per token and only after it was held for five minutes, a token from before the person confirmed their
// e-mail address is replaced at such an ask four times an hour, one exchange window apart, a budget refusal waits its Retry-After
// (one to fifteen minutes) and a definite refusal holds until the session changes.
internal sealed partial class ClientWindow
{
    private const string GatewayTokenRead = "kombify.homelab.gateway-token.read.v1";
    private const string GatewayTokenStatus = "kombify.homelab.gateway-token.status.v1";
    private const string GatewayTokenResult = "kombify.homelab.gateway-token.result.v1";
    private static readonly TimeSpan GatewayTokenMaxLifetime = TimeSpan.FromSeconds(900);
    private static readonly TimeSpan GatewayTokenReuseMargin = TimeSpan.FromSeconds(60);
    private static readonly TimeSpan GatewayTokenFreshAfter = TimeSpan.FromMinutes(5);
    private static readonly TimeSpan GatewayTokenRetryMin = TimeSpan.FromMinutes(1);
    private static readonly TimeSpan GatewayTokenRetryMax = TimeSpan.FromMinutes(15);
    private static readonly TimeSpan GatewayTokenRetryAfterRefusal = TimeSpan.FromMinutes(5);

    private sealed record GatewayTokenRequest(string Type, string RequestId, long DocumentRevision,
        string DocumentToken, bool Fresh);

    private sealed record GatewayTokenGrant(string Subject, long Epoch, string AccessToken, DateTimeOffset IssuedAt,
        DateTimeOffset ExpiresAt, bool FromFresh, bool EmailUnconfirmed);

    // The Gateway admits one exchange per device and program in 30 seconds.
    private static readonly TimeSpan GatewayExchangeWindow = TimeSpan.FromSeconds(32);
    // A third of the device's hourly budget; the rest stays for the ordinary tokens and the Home Node pairing.
    private const int UnconfirmedReplacementsPerHour = 4;

    private static readonly JsonSerializerOptions GatewayTokenJson = new()
    {
        PropertyNamingPolicy = JsonNamingPolicy.SnakeCaseLower,
        UnmappedMemberHandling = JsonUnmappedMemberHandling.Disallow,
        RespectRequiredConstructorParameters = true,
        RespectNullableAnnotations = true
    };

    // Moves at every session change (ForgetGatewayToken); everything below belongs to one epoch.
    private long _productSessionEpoch;
    private GatewayTokenGrant? _gatewayToken;
    private Task<GatewayTokenGrant?>? _gatewayTokenMint;
    // A definite refusal holds until the session changes; a budget refusal or a fault waits until this time.
    private bool _gatewayTokenRefused;
    // Longer than the Gateway's 30 seconds between two exchanges, which a sign-in by device has just used.
    private static readonly TimeSpan FirstTokenPageWait = TimeSpan.FromSeconds(40);
    private static readonly TimeSpan FirstTokenHeadStart = TimeSpan.FromSeconds(15);
    // Moves when the same session gets new cookies (ProductSessionRenewed).
    private long _productSessionRenewals;
    private int _unconfirmedReplacements;
    private DateTimeOffset _unconfirmedReplacementsSince;
    private DateTimeOffset _gatewayTokenRetryAt = DateTimeOffset.MinValue;

    private void RegisterGatewayTokenBridge()
    {
        _webView.CoreWebView2.WebMessageReceived += OnGatewayTokenRequested;
    }

    /// <summary>
    /// A session change (sign-out, account change, a new sign-in): the held token, a refusal and a wait are
    /// dropped, and a mint still running for the previous session is never delivered.
    /// </summary>
    private void ForgetGatewayToken()
    {
        _productSessionEpoch++;
        _gatewayToken = null;
        _connectGrant = null;
        _gatewayTokenMint = null;
        _gatewayTokenRefused = false;
        _gatewayTokenRetryAt = DateTimeOffset.MinValue;
    }

    /// <summary>
    /// The same person's session with new cookies (BindProductSessionAsync). It is no session change: the held token
    /// came from the same device key and stays, and a page that asked before still gets its answer. Dropping that
    /// answer left the page waiting for more than a minute, and then it asked the person to sign in again.
    /// </summary>
    private void ProductSessionRenewed()
    {
        _productSessionRenewals++;
        _gatewayTokenRefused = false;
        _gatewayTokenRetryAt = DateTimeOffset.MinValue;
    }

    /// <summary>
    /// The Gateway admits one exchange per device and program in 30 seconds (v2 §6.3). The page needs its token to show
    /// anything, the binding of the session can wait: it lets the token go first, for a bounded time.
    /// </summary>
    private async Task FirstTokenBeforeAsync(CancellationToken cancellationToken)
    {
        var until = DateTime.UtcNow + FirstTokenHeadStart;
        while (_gatewayToken is null && !_gatewayTokenRefused && !IsDisposed && DateTime.UtcNow < until)
            await Task.Delay(TimeSpan.FromMilliseconds(250), cancellationToken);
    }

    private async void OnGatewayTokenRequested(object? sender, CoreWebView2WebMessageReceivedEventArgs args)
    {
        GatewayTokenRequest? request;
        var source = args.Source;
        var revision = _deviceContextDocumentRevision;
        var token = _deviceContextDocumentToken;
        var epoch = _productSessionEpoch;
        try
        {
            var json = args.WebMessageAsJson;
            if (json.Length > 1024 || !json.Contains("kombify.homelab.gateway-token.", StringComparison.Ordinal)) return;
            if (!IsCurrentDeviceContextDocument(source, revision, token)) return;
            request = JsonSerializer.Deserialize<GatewayTokenRequest>(json, GatewayTokenJson);
        }
        catch (JsonException) { return; }
        if (request is null || request.Type is not (GatewayTokenRead or GatewayTokenStatus)
            || !Guid.TryParse(request.RequestId, out _)
            || request.DocumentRevision != revision || request.DocumentToken != token) return;

        // The status read mints nothing: it tells the page that this shell supplies the token (Cloud mode).
        if (request.Type == GatewayTokenStatus)
        {
            ReplyGatewayToken(revision, token, epoch, request.RequestId, IsCloudProductMode() ? "ok" : "unavailable", null);
            return;
        }

        // Another connection mode answers at once, so the page never waits for a token this window has not.
        GatewayTokenGrant? grant = null;
        try
        {
            if (IsCloudProductMode()) grant = await GatewayTokenForDocumentAsync(epoch, request.Fresh);
        }
        catch (Exception error) when (error is not OutOfMemoryException)
        {
            grant = null;
        }
        ReplyGatewayToken(revision, token, epoch, request.RequestId, grant is null ? "unavailable" : "ok", grant);
    }

    private void ReplyGatewayToken(long revision, string token, long epoch, string requestId, string status,
        GatewayTokenGrant? grant)
    {
        // Only the document that asked, still shown (no navigation since: same revision and token; an in-page
        // route change of the same document keeps both) and still on this product's origin receives an answer; a
        // token only in the session it asked in. After another session it hears "unavailable" instead of nothing.
        if (IsDisposed || _webView.CoreWebView2 is null || _deviceContextNavigating
            || revision != _deviceContextDocumentRevision || token != _deviceContextDocumentToken
            || !Uri.TryCreate(_webView.CoreWebView2.Source, UriKind.Absolute, out var current)
            || !ClientAuthority.SameOrigin(current, ProductOrigin)) return;
        if (epoch != _productSessionEpoch || (grant is not null && (!IsCloudProductMode() || grant.Epoch != epoch)))
        {
            grant = null;
            status = "unavailable";
        }
        var message = new Dictionary<string, object?>
        {
            ["type"] = GatewayTokenResult,
            ["request_id"] = requestId,
            ["document_revision"] = revision,
            ["status"] = status,
        };
        if (grant is not null)
        {
            message["access_token"] = grant.AccessToken;
            message["expires_at"] = grant.ExpiresAt.ToUnixTimeSeconds();
        }
        try { _webView.CoreWebView2.PostWebMessageAsJson(JsonSerializer.Serialize(message)); }
        catch (Exception error) when (error is InvalidOperationException or ArgumentException
            or System.Runtime.InteropServices.COMException or ObjectDisposedException) { /* the document is gone */ }
    }

    /// <summary>
    /// The held token of the window's session while it is valid for another minute (a fresh ask replaces it at
    /// most once, after five minutes); otherwise one shared mint. Null when there is none to give now.
    /// A token from before the person confirmed their e-mail address makes every step that needs the address
    /// refuse, so a fresh ask waits for the next exchange and replaces it: they go on without a restart.
    /// Runs on the UI thread (WebView2 cookie store).
    /// </summary>
    private async Task<GatewayTokenGrant?> GatewayTokenForDocumentAsync(long epoch, bool fresh)
    {
        var now = DateTimeOffset.UtcNow;
        if (_gatewayToken is { } held && (held.Epoch != epoch || held.ExpiresAt - GatewayTokenReuseMargin <= now))
            _gatewayToken = null;
        if (now - _unconfirmedReplacementsSince > TimeSpan.FromHours(1))
            (_unconfirmedReplacements, _unconfirmedReplacementsSince) = (0, now);
        if (fresh && _unconfirmedReplacements < UnconfirmedReplacementsPerHour
            && _gatewayToken is { EmailUnconfirmed: true } unconfirmed)
        {
            // Never longer than one window, also when the clock was set back.
            var age = now - unconfirmed.IssuedAt;
            if (age < GatewayExchangeWindow)
                await Task.Delay(age > TimeSpan.Zero ? GatewayExchangeWindow - age : GatewayExchangeWindow);
            if (IsDisposed || epoch != _productSessionEpoch) return null;
            now = DateTimeOffset.UtcNow;
            // Another ask replaced it while this one waited.
            if (_gatewayToken is { } replaced && !ReferenceEquals(replaced, unconfirmed)
                && replaced.ExpiresAt - GatewayTokenReuseMargin > now) return replaced;
            if (_gatewayTokenMint is null) _unconfirmedReplacements++;
        }
        else if (_gatewayToken is { } current
            && (!fresh || current.FromFresh || now - current.IssuedAt < GatewayTokenFreshAfter))
            return current;
        if (_gatewayTokenRefused || now < _gatewayTokenRetryAt) return null;

        var mint = _gatewayTokenMint ??= MintGatewayTokenAsync(epoch, fresh && _gatewayToken is not null);
        try
        {
            var grant = await mint;
            return grant is not null && grant.Epoch == epoch && epoch == _productSessionEpoch ? grant : null;
        }
        finally
        {
            if (ReferenceEquals(_gatewayTokenMint, mint)) _gatewayTokenMint = null;
        }
    }

    /// <summary>
    /// True when the token itself says that the e-mail address is not confirmed. The Gateway verifies tokens; this
    /// reads the claim only to know when a new one helps, and an unreadable token changes nothing.
    /// </summary>
    private static bool SaysEmailUnconfirmed(string accessToken)
    {
        var parts = accessToken.Split('.');
        if (parts.Length != 3) return false;
        try
        {
            var payload = parts[1].Replace('-', '+').Replace('_', '/');
            using var claims = JsonDocument.Parse(
                Convert.FromBase64String(payload.PadRight(payload.Length + (4 - payload.Length % 4) % 4, '=')));
            return !Says("https://kombify.io/email_verified") && !Says("email_verified");

            bool Says(string claim) => claims.RootElement.TryGetProperty(claim, out var value)
                && value.ValueKind == JsonValueKind.True;
        }
        catch (Exception error) when (error is FormatException or JsonException or InvalidOperationException)
        {
            return false;
        }
    }

    private ConnectAccessGrant? _connectGrant;

    private async Task<ConnectAccessGrant> ConnectDeviceGrantAsync(CancellationToken token)
    {
        var identity = await CurrentConnectIdentityAsync(token);
        var epoch = _productSessionEpoch;
        var state = await Task.Run(DeviceSignIn.Read, token);
        if (state.Kind != DeviceSignInKind.SignedIn || state.DeviceId.Length == 0
            || state.Subject != DeviceSignIn.SubjectHash(DeviceSignIn.KombifyIssuer, identity.Subject))
            throw new ConnectAccountException();
        if (_connectGrant is { } held && held.Subject == identity.Subject && held.DeviceId == state.DeviceId
            && held.ExpiresAt > DateTimeOffset.UtcNow.AddMinutes(1)) return held;
        using var key = await Task.Run(DeviceKey.Open, token);
        if (key is null) throw new ConnectAccountException();
        var grant = await ConnectEnrollment.ExchangeDeviceGrantAsync(_cloudProductHttpClient, state.DeviceId,
            key, identity.Subject, token);
        if (epoch != _productSessionEpoch) throw new ConnectAccountException();
        await ConnectEnrollment.RequireCurrentAccountAsync(identity, CurrentConnectIdentityAsync, token);
        _ = ConnectEnrollment.RetireLegacyRefreshAsync(_cloudProductHttpClient, identity.Subject, CancellationToken.None);
        return _connectGrant = grant;
    }

    private async Task<GatewayTokenGrant?> MintGatewayTokenAsync(long epoch, bool fromFresh)
    {
        // The session's cookies can be renewed while a mint runs: it then compares two different pairs and fails.
        // What it left (a wait or a refusal) says nothing about the renewed session, which gets one mint of its own.
        var renewals = _productSessionRenewals;
        var grant = await MintGatewayTokenOnceAsync(epoch, fromFresh);
        if (grant is not null || renewals == _productSessionRenewals || epoch != _productSessionEpoch) return grant;
        _gatewayTokenRefused = false;
        _gatewayTokenRetryAt = DateTimeOffset.MinValue;
        return await MintGatewayTokenOnceAsync(epoch, fromFresh);
    }

    private async Task<GatewayTokenGrant?> MintGatewayTokenOnceAsync(long epoch, bool fromFresh)
    {
        using var limit = new CancellationTokenSource(DeviceSignInFollower.SilentAttemptLimit);
        var token = limit.Token;
        try
        {
            // Until the enrollment of the sign-in that just ended is done there is no device record, or one it is
            // about to replace; the refusal that followed held for the whole session.
            await _deviceEnrollment.WaitAsync(token);
            var session = await VerifiedProductSessionAsync(token);
            var subject = session.Identity.Subject;
            var state = await Task.Run(DeviceSignIn.Read, token);
            // The shared state names the account by its subject hash (desktop-device-sign-in.v1 §1).
            if (state.Kind != DeviceSignInKind.SignedIn
                || state.Subject != DeviceSignIn.SubjectHash(DeviceSignIn.KombifyIssuer, subject)
                || state.DeviceId.Length == 0)
                return Refused(epoch);
            using var key = await Task.Run(DeviceKey.Open, token);
            if (key is null) return Refused(epoch);
            var answer = await DeviceSignInExchange.ProveAsync(_cloudProductHttpClient,
                new Uri(ProductOrigin, "/api/v2/auth/device/gateway-token"), state.DeviceId, key, session.CookieHeader,
                HttpStatusCode.OK, token, stopOnBudget: true);
            var received = DateTimeOffset.UtcNow;
            using var document = JsonDocument.Parse(answer.Body);
            var root = document.RootElement;
            var accessToken = root.TryGetProperty("access_token", out var value) && value.ValueKind == JsonValueKind.String
                ? value.GetString() ?? "" : "";
            var expiresIn = root.TryGetProperty("expires_in", out var lifetime) && lifetime.ValueKind == JsonValueKind.Number
                && lifetime.TryGetInt32(out var seconds) ? seconds : 0;
            var answered = root.TryGetProperty("subject", out var named) && named.ValueKind == JsonValueKind.String
                ? named.GetString() : null;
            if (accessToken.Length is 0 or > 16384 || expiresIn <= 0 || answered != subject)
                return Wait(epoch, GatewayTokenRetryAfterRefusal);
            if (epoch != _productSessionEpoch) return null;
            // Counted from the answer, never longer than the device sign-in's 900 s bound.
            var grant = new GatewayTokenGrant(subject, epoch, accessToken, received,
                received + TimeSpan.FromSeconds(Math.Min(expiresIn, GatewayTokenMaxLifetime.TotalSeconds)), fromFresh,
                SaysEmailUnconfirmed(accessToken));
            _gatewayToken = grant;
            return grant;
        }
        catch (DeviceSignInRefusedException refused)
            when (refused.Refusal.Code is "device_exchange_limited" or "device_rate_limited")
        {
            // The budget is spent for now: wait what the answer says, within one to fifteen minutes.
            var wait = refused.Refusal.RetryAfter ?? GatewayTokenRetryMin;
            return Wait(epoch, wait < GatewayTokenRetryMin ? GatewayTokenRetryMin
                : wait > GatewayTokenRetryMax ? GatewayTokenRetryMax : wait);
        }
        catch (DeviceSignInRefusedException refused) when (refused.Refusal.DeviceGone
            || refused.Refusal.Code is "device_account_mismatch" or "membership_required" or "device_client_mismatch"
                or "device_exchange_refused" or "session_required")
        {
            // No retry changes this answer for this session; a session change (or a new sign-in) clears it.
            return Refused(epoch);
        }
        catch (DeviceSignInRefusedException)
        {
            return Wait(epoch, GatewayTokenRetryAfterRefusal);
        }
        catch (Exception error) when (error is not OutOfMemoryException)
        {
            // Cancelled, busy key store, transport, an unreadable answer, a session that ended: one minute.
            return Wait(epoch, GatewayTokenRetryMin);
        }
    }

    private GatewayTokenGrant? Refused(long epoch)
    {
        if (epoch == _productSessionEpoch) _gatewayTokenRefused = true;
        return null;
    }

    private GatewayTokenGrant? Wait(long epoch, TimeSpan wait)
    {
        if (epoch == _productSessionEpoch) _gatewayTokenRetryAt = DateTimeOffset.UtcNow + wait;
        return null;
    }
}
#endif
