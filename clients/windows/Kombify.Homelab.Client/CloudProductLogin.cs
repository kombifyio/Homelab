#if CLOUD_DESKTOP
using System.Net;
using System.Net.Sockets;
using System.Security.Cryptography;
using System.Text;
using System.Text.Json;
using Kombify.Client.Shell;
using Microsoft.Web.WebView2.Core;

namespace Kombify.Homelab.Client;

internal sealed partial class ClientWindow
{
    private CancellationTokenSource? _cloudProductLoginCancellation;
    private readonly SemaphoreSlim _cloudProductLoginGate = new(1, 1);
    private readonly HttpClient _cloudProductHttpClient = new(new HttpClientHandler
        { AllowAutoRedirect = false, UseCookies = false }) { Timeout = TimeSpan.FromSeconds(15) };
    private static readonly Uri ProductOrigin = new(ClientAuthority.CloudOrigin);
    private const string SessionCookie = "homelab_session";
    private const string OriginCookie = "homelab_session_origin";

    private Task BeginCloudProductLoginAsync() => RunProductLoginAsync(CancellationToken.None);

    /// <summary>
    /// One product sign-in. Without <paramref name="expectedSubject"/> it is the person's own login through
    /// the system browser. With it, it is the device sign-in of the account the shared state names
    /// (desktop-device-sign-in.v2.md §6.2): the device key proves itself to this product's server, which
    /// exchanges the proof and answers with the product session; no browser, port or prompt. It runs at most
    /// 60 s and never replaces an attempt that is already running. Returns the account of the session it
    /// imported, or null; on any failure the window shows the ordinary signed-out page, never a sign-in
    /// error.
    /// </summary>
    private async Task<DeviceSignInAccount?> RunProductLoginAsync(CancellationToken limit,
        string? expectedSubject = null)
    {
        var deviceSignIn = expectedSubject is not null;
        if (deviceSignIn && _cloudProductLoginCancellation is not null) return null;
        _cloudProductLoginCancellation?.Cancel();
        var attempt = CancellationTokenSource.CreateLinkedTokenSource(limit);
        attempt.CancelAfter(deviceSignIn ? DeviceSignInFollower.SilentAttemptLimit : TimeSpan.FromMinutes(5));
        _cloudProductLoginCancellation = attempt;
        await _cloudProductLoginGate.WaitAsync();
        try
        {
            if (!ReferenceEquals(_cloudProductLoginCancellation, attempt)) return null;
            return await RunCloudProductLoginAsync(attempt, expectedSubject);
        }
        finally
        {
            _cloudProductLoginGate.Release();
            if (ReferenceEquals(_cloudProductLoginCancellation, attempt))
                _cloudProductLoginCancellation = null;
            attempt.Dispose();
        }
    }

    /// <summary>The product session as a login hands it over: the cookie lines and the identity they carry.</summary>
    private sealed record ProductTransfer(IReadOnlyList<string> SetCookies, string Subject, string Tenant);

    private async Task<DeviceSignInAccount?> RunCloudProductLoginAsync(CancellationTokenSource attempt,
        string? expectedSubject)
    {
        var token = attempt.Token;
        var deviceSignIn = expectedSubject is not null;
        var importing = false;
        try
        {
            var transfer = deviceSignIn
                ? await DeviceSignInTransferAsync(expectedSubject!, token)
                : await BrowserLoginTransferAsync(token);
            var subject = transfer.Subject;
            var tenant = transfer.Tenant;
            var cookies = ParseProductCookies(transfer.SetCookies);
            var email = await VerifyProductIdentityAsync(cookies, subject, tenant, token);
            var account = DeviceSignInAccount.FromIdToken(DeviceSignIn.KombifyIssuer, subject, email, null);
            if (deviceSignIn && account.Subject != expectedSubject)
            {
                // Another account than the device's (§6.2): nothing of it is imported or shown.
                // The product session is a stateless cookie this client never stored, so there is
                // no refresh token of its own to revoke.
                throw new InvalidOperationException("The device sign-in returned another account.");
            }

            // One WebView profile holds one account's product data. Another account first ends
            // what the previous one left (device sign-in §3: an account change is followed).
            var identityHash = Convert.ToHexString(SHA256.HashData(Encoding.UTF8.GetBytes(subject + "\n" + tenant)));
            var markerPath = ProductIdentityMarkerPath();
            if (File.Exists(markerPath) && File.ReadAllText(markerPath).Trim() != identityHash)
                await ClearLocalProductSessionAsync();
            // What an earlier sign-out still deletes would take this session along.
            await Task.WhenAny(_profileClearing, Task.Delay(Timeout.Infinite, token));
            token.ThrowIfCancellationRequested();
            if (File.Exists(markerPath) && File.ReadAllText(markerPath).Trim() != identityHash)
                throw new InvalidOperationException("The previous account's data could not be removed.");
            if (!File.Exists(markerPath))
            {
                Directory.CreateDirectory(Path.GetDirectoryName(markerPath)!);
                using var marker = new FileStream(markerPath, FileMode.CreateNew, FileAccess.Write, FileShare.None);
                marker.Write(Encoding.ASCII.GetBytes(identityHash + "\n"));
                marker.Flush(flushToDisk: true);
            }

            importing = true;
            await ClearProductCookiesAsync();
            token.ThrowIfCancellationRequested();
            ImportProductCookies(cookies);
            await VerifyProductCookiesAsync(cookies);
            token.ThrowIfCancellationRequested();
            SaveDeviceAccount(account);
            ForgetGatewayToken();
            if (!deviceSignIn)
            {
                if (_deviceSignIn is { } follower) _ = follower.SignedInInteractivelyAsync(account);
                // A machine that runs only this client enrolls its own key now, through this product's server
                // (desktop-device-sign-in.v2.md §4 "Server programs", ClientWindow.DeviceEnrollment.cs): after the
                // state names the account, and never a part of this sign-in's outcome.
                _deviceEnrollment = EnrollDeviceAsync(account);
            }
            // The dashboard shows nothing before it has its API token, so the sign-in page stays until the shell holds
            // one, for a bounded time; a refusal ends the wait at once.
            var session = _productSessionEpoch;
            NavigateHtml(RenderProgress(ShellText.Get("SigningInTitle")));
            if (!deviceSignIn) ComeForwardAfterBrowserSignIn();
            await Task.WhenAny(GatewayTokenForDocumentAsync(session, fresh: false), Task.Delay(FirstTokenPageWait));
            // A sign-out or another account meanwhile has its own page.
            if (IsDisposed || session != _productSessionEpoch) return account;
            _webView.CoreWebView2.Navigate(new Uri(ProductOrigin, "/dashboard").ToString());
            return account;
        }
        catch (Exception error) when (error is not OutOfMemoryException)
        {
            // Cancelled, refused, timed out or failed: the ordinary signed-out page, no error.
            // A replacement attempt keeps the screen (the gate keeps it from importing until
            // this cleanup ends).
            if (!IsDisposed && importing) await ClearProductCookiesAsync();
            if (!IsDisposed && ReferenceEquals(_cloudProductLoginCancellation, attempt))
            {
                if (await HasProductCookiesAsync()) _webView.CoreWebView2.Navigate(new Uri(ProductOrigin, "/dashboard").ToString());
                else ShowCloudSignedOut();
            }
            return null;
        }
    }

    /// <summary>
    /// The device sign-in (v2 §6.2): the device key of this OS user proves itself to this product's server,
    /// which forwards the proof to the Gateway, exchanges the assertion at Auth0 and answers with the product
    /// session. Needs the device record the shared state names for <paramref name="expectedSubject"/>; without
    /// one (or a key) the device has nothing to prove and this refuses, so that the window shows its ordinary
    /// signed-out page. A definite refusal never prompts here: the person's own sign-in control is the one ask.
    /// </summary>
    private async Task<ProductTransfer> DeviceSignInTransferAsync(string expectedSubject, CancellationToken token)
    {
        var state = await Task.Run(DeviceSignIn.Read, token);
        if (state.Kind != DeviceSignInKind.SignedIn || state.Subject != expectedSubject || state.DeviceId.Length == 0)
            throw new InvalidOperationException("This device has no sign-in record for the account.");
        using var key = await Task.Run(DeviceKey.Open, token)
            ?? throw new InvalidOperationException("This device has no device key.");
        var transfer = await DeviceSignInExchange.ExchangeAsync(_cloudProductHttpClient,
            new Uri(ProductOrigin, "/api/v2/auth/device/sign-in"), state.DeviceId, key, token);
        using var identity = JsonDocument.Parse(transfer.Body);
        var subject = identity.RootElement.GetProperty("subject").GetString() ?? "";
        var tenant = identity.RootElement.GetProperty("tenantId").GetString() ?? "";
        if (subject.Length == 0 || tenant.Length == 0)
            throw new InvalidOperationException("The device sign-in has no product identity.");
        return new ProductTransfer(transfer.SetCookies, subject, tenant);
    }

    /// <summary>The person's own login through the system browser and the product server's native handoff.</summary>
    private async Task<ProductTransfer> BrowserLoginTransferAsync(CancellationToken token)
    {
        TcpListener? listener = null;
        try
        {
            for (var port = 63690; port <= 63694; port++)
            {
                try
                {
                    listener = new TcpListener(IPAddress.Loopback, port);
                    listener.Start(4);
                    break;
                }
                catch (SocketException)
                {
                    listener?.Stop();
                    listener = null;
                }
            }
            if (listener is null)
                throw new InvalidOperationException("No approved loopback login port is available.");

            var verifier = Base64Url(RandomNumberGenerator.GetBytes(32));
            var challenge = Base64Url(SHA256.HashData(Encoding.ASCII.GetBytes(verifier)));
            // The program's own loopback address and attempt state (StackKits #3407): the server's
            // handoff returns there with exactly this state. No relay takes part.
            var callbackPort = ((IPEndPoint)listener.LocalEndpoint).Port;
            var state = DeviceSignInSilentRoute.State(DeviceSignInSilentRoute.HomelabWindows, callbackPort);
            using var startContent = JsonContent(new Dictionary<string, object>
            {
                ["verifier_challenge"] = challenge,
                ["redirect_uri"] = DeviceSignInSilentRoute.LoopbackUri(callbackPort),
                ["state"] = state,
            });
            using var start = await _cloudProductHttpClient.PostAsync(new Uri(ProductOrigin, "/api/v2/auth/native/start"), startContent, token);
            if (!start.IsSuccessStatusCode)
                throw new InvalidOperationException("Homelab Runtime could not start this browser login.");
            using var startJSON = JsonDocument.Parse(await start.Content.ReadAsStringAsync(token));
            var loginURL = startJSON.RootElement.GetProperty("login_url").GetString() ?? "";
            if (!Uri.TryCreate(loginURL, UriKind.Absolute, out var loginUri)
                || !ClientAuthority.SameOrigin(loginUri, ProductOrigin)
                || loginUri.AbsolutePath != "/api/v2/auth/login")
                throw new InvalidOperationException("Homelab Runtime returned an invalid browser login URL.");

            NavigateHtml(RenderProgress(CloudLoginText.Get("WaitingTitle"), BrowserAgainHtml(loginURL)));
            OpenInBrowser(loginURL);
            var ticket = await AwaitProductCallbackAsync(listener, state, token)
                ?? throw new InvalidOperationException("The browser login was refused.");
            using var redeemContent = JsonContent(new { ticket, verifier, state });
            using var redeem = await _cloudProductHttpClient.PostAsync(new Uri(ProductOrigin, "/api/v2/auth/native/redeem"), redeemContent, token);
            if (!redeem.IsSuccessStatusCode)
                throw new InvalidOperationException("The browser login could not be transferred to this client.");
            using var identityJSON = JsonDocument.Parse(await redeem.Content.ReadAsStringAsync(token));
            var subject = identityJSON.RootElement.GetProperty("subject").GetString() ?? "";
            var tenant = identityJSON.RootElement.GetProperty("tenantId").GetString() ?? "";
            if (subject.Length == 0 || tenant.Length == 0)
                throw new InvalidOperationException("The transferred login has no product identity.");
            var cookies = redeem.Headers.TryGetValues("Set-Cookie", out var lines) ? lines.ToArray() : [];
            return new ProductTransfer(cookies, subject, tenant);
        }
        finally
        {
            listener?.Stop();
        }
    }

    private static string Base64Url(byte[] bytes) => Convert.ToBase64String(bytes)
        .TrimEnd('=').Replace('+', '-').Replace('/', '_');

    // What the browser shows at the end of a sign-in: the shell's own page, in the language of the Homelab window it
    // sends the person back to. Everything is inside the page; the client answers this one request only.
    private static string RenderSignInReturn(string outcome) => RenderShell(SignInPageText(outcome + "Title"),
        spinner: false, $"<p>{Html(SignInPageText(outcome + "Text"))}</p>", failed: outcome != "Confirmed", SignInPageIcon());

    private static readonly System.Resources.ResourceManager SignInPageMessages = new(
        "Kombify.Homelab.Client.SignInPageMessages", typeof(ShellText).Assembly);

    private static string SignInPageText(string key) =>
        SignInPageMessages.GetString(key, System.Globalization.CultureInfo.CurrentUICulture)
        ?? throw new InvalidOperationException("Missing sign-in page message: " + key);

    private static string SignInPageIcon()
    {
        var icon = Path.Combine(AppContext.BaseDirectory, "Assets", "kombify-navy.ico");
        return File.Exists(icon)
            ? $"""<link rel="icon" href="data:image/x-icon;base64,{Convert.ToBase64String(File.ReadAllBytes(icon))}">"""
            : "";
    }

    /// <summary>
    /// Waits for the browser's return on the loopback port: the ticket, or null when the
    /// product server reports a refused attempt (<c>error</c> with this attempt's state).
    /// </summary>
    private static async Task<string?> AwaitProductCallbackAsync(TcpListener listener, string expectedState,
        CancellationToken token)
    {
        while (true)
        {
            using var client = await listener.AcceptTcpClientAsync(token);
            using var stream = client.GetStream();
            using var reader = new StreamReader(stream, Encoding.ASCII, leaveOpen: true);
            // A connection the browser opens and leaves idle (a preconnect) never holds up the
            // real return: its request head must arrive within 10 s, else the next one is taken.
            using var headerLimit = CancellationTokenSource.CreateLinkedTokenSource(token);
            headerLimit.CancelAfter(TimeSpan.FromSeconds(10));
            var requestLine = "";
            var host = "";
            try
            {
                requestLine = await reader.ReadLineAsync(headerLimit.Token) ?? "";
                for (var i = 0; i < 32; i++)
                {
                    var line = await reader.ReadLineAsync(headerLimit.Token);
                    if (line is null || line.Length == 0) break;
                    if (line.StartsWith("Host:", StringComparison.OrdinalIgnoreCase)) host = line[5..].Trim();
                }
            }
            catch (OperationCanceledException) when (!token.IsCancellationRequested)
            {
                continue;
            }
            catch (IOException)
            {
                continue;
            }
            var callback = DeviceSignInSilentRoute.ReadCallback(requestLine, host,
                ((IPEndPoint)listener.LocalEndpoint).Port, expectedState);
            var ticket = callback?.Ticket;
            var refused = callback is { Ticket: null, Error: not null };
            var success = ticket is { Length: 43 };
            var body = RenderSignInReturn(success ? "Confirmed" : refused ? "Refused" : "Expired");
            var status = success || refused ? "200 OK" : "400 Bad Request";
            var bytes = Encoding.UTF8.GetBytes($"HTTP/1.1 {status}\r\nContent-Type: text/html; charset=utf-8\r\nContent-Security-Policy: default-src 'none'; img-src data:; style-src 'unsafe-inline'\r\nCache-Control: no-store\r\nReferrer-Policy: no-referrer\r\nContent-Length: {Encoding.UTF8.GetByteCount(body)}\r\nConnection: close\r\n\r\n{body}");
            await stream.WriteAsync(bytes, token);
            if (success) return ticket!;
            if (refused) return null;
        }
    }

    private sealed record ProductCookie(string Name, string Value, int MaxAge);

    private static IReadOnlyDictionary<string, ProductCookie> ParseProductCookies(IReadOnlyList<string> values)
    {
        if (values.Count == 0)
            throw new InvalidOperationException("The product session cookies are missing.");
        var cookies = new Dictionary<string, ProductCookie>(StringComparer.Ordinal);
        var headerCount = 0;
        foreach (var line in values)
        {
            if (++headerCount > 16 || line.Length > 8192)
                throw new InvalidOperationException("The product session cookie headers are invalid.");
            var parts = line.Split(';', StringSplitOptions.TrimEntries | StringSplitOptions.RemoveEmptyEntries);
            if (parts.Length == 0) continue;
            var first = parts[0].Split('=', 2);
            if (first.Length != 2 || first[0] is not (SessionCookie or OriginCookie))
                continue;
            if (cookies.ContainsKey(first[0]) || first[1].Length == 0
                || !parts.Any(p => p.Equals("Secure", StringComparison.OrdinalIgnoreCase))
                || !parts.Any(p => p.Equals("HttpOnly", StringComparison.OrdinalIgnoreCase))
                || !parts.Any(p => p.Equals("Path=/", StringComparison.OrdinalIgnoreCase))
                || !parts.Any(p => p.Equals("SameSite=Lax", StringComparison.OrdinalIgnoreCase))
                || parts.Any(p => p.StartsWith("Domain=", StringComparison.OrdinalIgnoreCase)))
                throw new InvalidOperationException("The product session cookie attributes are invalid.");
            var agePart = parts.FirstOrDefault(p => p.StartsWith("Max-Age=", StringComparison.OrdinalIgnoreCase));
            if (agePart is null || !int.TryParse(agePart[8..], out var maxAge) || maxAge <= 0)
                throw new InvalidOperationException("The product session cookie has no valid expiry.");
            cookies.Add(first[0], new ProductCookie(first[0], first[1], maxAge));
        }
        if (cookies.Count != 2) throw new InvalidOperationException("The product session cookies are incomplete.");
        return cookies;
    }

    private async Task ClearProductCookiesAsync()
    {
        // Every session change passes here (sign-out, account change, a new sign-in's import): what the shell
        // holds for the previous session is dropped and no mint still running for it is delivered.
        ForgetGatewayToken();
        if (_webView.CoreWebView2 is null) return;
        foreach (var cookie in await _webView.CoreWebView2.CookieManager.GetCookiesAsync(ProductOrigin.ToString()))
            if (cookie.Name is SessionCookie or OriginCookie)
                _webView.CoreWebView2.CookieManager.DeleteCookie(cookie);
    }

    private void ImportProductCookies(IReadOnlyDictionary<string, ProductCookie> cookies)
    {
        // The session cookie carries the device authority, so it is written last: a half-applied pair
        // then keeps the previous session instead of looking bound, and the next start binds again.
        foreach (var entry in cookies.Values.OrderBy(c => c.Name == SessionCookie ? 1 : 0))
        {
            var cookie = _webView.CoreWebView2.CookieManager.CreateCookie(entry.Name, entry.Value,
                ProductOrigin.Host, "/");
            cookie.IsSecure = true;
            cookie.IsHttpOnly = true;
            cookie.SameSite = CoreWebView2CookieSameSiteKind.Lax;
            cookie.Expires = DateTime.Now.AddSeconds(entry.MaxAge);
            _webView.CoreWebView2.CookieManager.AddOrUpdateCookie(cookie);
        }
    }

    private async Task VerifyProductCookiesAsync(IReadOnlyDictionary<string, ProductCookie> expected)
    {
        var actual = await _webView.CoreWebView2.CookieManager.GetCookiesAsync(ProductOrigin.ToString());
        foreach (var entry in expected.Values)
            if (!actual.Any(c => c.Name == entry.Name && c.Value == entry.Value))
                throw new InvalidOperationException("The WebView rejected the product session.");
    }

    /// <summary>Checks the imported session against the redeemed identity; returns its email (the device label).</summary>
    private async Task<string?> VerifyProductIdentityAsync(IReadOnlyDictionary<string, ProductCookie> cookies,
        string subject, string tenant, CancellationToken token)
    {
        using var request = new HttpRequestMessage(HttpMethod.Get, new Uri(ProductOrigin, "/api/v2/whoami"));
        request.Headers.TryAddWithoutValidation("Cookie",
            string.Join("; ", cookies.Values.Select(c => c.Name + "=" + c.Value)));
        using var response = await _cloudProductHttpClient.SendAsync(request, token);
        if (!response.IsSuccessStatusCode)
            throw new InvalidOperationException("Homelab Runtime did not accept the transferred session.");
        using var whoami = JsonDocument.Parse(await response.Content.ReadAsStringAsync(token));
        if (whoami.RootElement.GetProperty("subject").GetString() != subject
            || whoami.RootElement.GetProperty("tenantId").GetString() != tenant)
            throw new InvalidOperationException("The transferred session belongs to a different product identity.");
        return whoami.RootElement.TryGetProperty("email", out var email) && email.ValueKind == JsonValueKind.String
            ? email.GetString() : null;
    }

    /// <summary>
    /// What this client's product session is bound to, as its own server answers it: the device record
    /// the signed session names, "" for a session from before the device binding, or null when the
    /// server could not be asked (no session, unreachable runtime, an answer this client cannot read).
    /// Only a successful answer is a statement about the session; a failure never is.
    /// </summary>
    private async Task<string?> ProductSessionBindingAsync(CancellationToken token)
    {
        if (IsDisposed || _webView.CoreWebView2 is null || !await HasProductCookiesAsync()) return null;
        try
        {
            var cookies = (await _webView.CoreWebView2.CookieManager.GetCookiesAsync(ProductOrigin.ToString()))
                .Where(c => c.Name is SessionCookie or OriginCookie).ToArray();
            using var request = new HttpRequestMessage(HttpMethod.Get, new Uri(ProductOrigin, "/api/v2/whoami"));
            request.Headers.TryAddWithoutValidation("Cookie",
                string.Join("; ", cookies.Select(c => c.Name + "=" + c.Value)));
            using var response = await _cloudProductHttpClient.SendAsync(request, token);
            if (!response.IsSuccessStatusCode) return null;
            using var whoami = JsonDocument.Parse(await response.Content.ReadAsStringAsync(token));
            // An omitted field is the honest answer for a session that names no device; anything the
            // server did say but this client cannot read is no answer at all, never "names none".
            if (!whoami.RootElement.TryGetProperty("deviceId", out var value)) return "";
            return value.ValueKind == JsonValueKind.String ? value.GetString() ?? "" : null;
        }
        catch (Exception error) when (error is HttpRequestException or JsonException or KeyNotFoundException
            or InvalidOperationException or TaskCanceledException)
        {
            return null;
        }
    }

    /// <summary>
    /// The device proof's answer for a session that names no device (v2 §6.2), imported in place: the pair
    /// keeps its two cookie names, so the new values replace the old ones and the session is never removed
    /// first, and the pair that was there is put back unless both halves land and the server names this
    /// device. A refused, cancelled, unreachable or unreadable attempt therefore leaves the person's
    /// current session exactly as it was. The server is asked twice: the transfer must carry this device's
    /// account, and the imported pair must report the expected device back.
    /// </summary>
    private async Task<DeviceBinding> BindProductSessionAsync(DeviceSignInState state, CancellationToken token)
    {
        IReadOnlyList<ProductCookie>? previous = null;
        try
        {
            var transfer = await DeviceSignInTransferAsync(state.Subject, token);
            // The shared state names the account by its subject hash; the server answers the raw subject.
            if (DeviceSignIn.SubjectHash(DeviceSignIn.KombifyIssuer, transfer.Subject) != state.Subject)
            {
                // Another account than the device's: nothing of it is imported and the session stays.
                return DeviceBinding.Unconfirmed;
            }
            var cookies = ParseProductCookies(transfer.SetCookies);
            await VerifyProductIdentityAsync(cookies, transfer.Subject, transfer.Tenant, token);
            // Nothing local has changed yet. The pair is written under the same two names in two updates
            // (session cookie last), so unless both land and the server names this device, what was there
            // is put back and read back: an attempt that is not Bound leaves the session it found.
            previous = await ProductCookiesAsync();
            ImportProductCookies(cookies);
            await VerifyProductCookiesAsync(cookies);
            if (await ProductSessionBindingAsync(token) != state.DeviceId)
            {
                await RestoreProductCookiesAsync(previous);
                return DeviceBinding.Unconfirmed;
            }
            ProductSessionRenewed();
            return DeviceBinding.Bound;
        }
        catch (DeviceSignInRefusedException refusal) when (refusal.Refusal.DeviceGone)
        {
            await RestoreProductCookiesAsync(previous);
            return DeviceBinding.DeviceGone;
        }
        catch (Exception error) when (error is not OutOfMemoryException)
        {
            // Interrupted, timed out, unreachable, a configuration defect or an answer this client cannot
            // read: nothing definite came back and the pair the person had is put back.
            await RestoreProductCookiesAsync(previous);
            return DeviceBinding.Unconfirmed;
        }
    }

    /// <summary>The two product cookies the WebView holds now, in the shape the importer writes.</summary>
    private async Task<IReadOnlyList<ProductCookie>> ProductCookiesAsync()
    {
        if (IsDisposed || _webView.CoreWebView2 is null) return [];
        var now = DateTime.Now;
        var cookies = await _webView.CoreWebView2.CookieManager.GetCookiesAsync(ProductOrigin.ToString());
        return cookies.Where(c => c.Name is SessionCookie or OriginCookie && c.Expires > now)
            .Select(c => new ProductCookie(c.Name, c.Value, Math.Max(1, (int)(c.Expires - now).TotalSeconds)))
            .ToArray();
    }

    /// <summary>
    /// Puts the pair that was there before a binding attempt back and reads it back. A pair that even this
    /// cannot restore is left to the next start, which asks the server what the session now names: the
    /// session cookie is written last, so a half-applied write never looks bound.
    /// </summary>
    private async Task RestoreProductCookiesAsync(IReadOnlyList<ProductCookie>? previous)
    {
        if (previous is null || previous.Count == 0) return;
        var pair = previous.ToDictionary(c => c.Name, c => c, StringComparer.Ordinal);
        ImportProductCookies(pair);
        try
        {
            await VerifyProductCookiesAsync(pair);
        }
        catch (Exception error) when (error is not OutOfMemoryException)
        {
            // The WebView refused the old pair of a session that is still the person's: nothing is claimed
            // about it here, and the next start reads the server's answer before it acts.
        }
    }

    private async Task<ConnectProductIdentity> CurrentConnectIdentityAsync(CancellationToken token) =>
        (await VerifiedProductSessionAsync(token)).Identity;

    /// <summary>The window's product session, checked strictly, and the session as a request's Cookie header.</summary>
    private sealed record VerifiedProductSession(ConnectProductIdentity Identity, string CookieHeader);

    /// <summary>
    /// The product session cookie pair of the WebView, checked strictly (this origin, Secure, HttpOnly, Lax,
    /// unexpired, exactly once each), its identity confirmed by <c>/api/v2/whoami</c> and the identity marker of
    /// the imported login, and unchanged after the check. Throws <see cref="ConnectAccountException"/> otherwise.
    /// Runs on the UI thread (WebView2).
    /// </summary>
    private async Task<VerifiedProductSession> VerifiedProductSessionAsync(CancellationToken token)
    {
        if (IsDisposed || _webView.CoreWebView2 is null)
            throw new ConnectAccountException();
        var actual = await _webView.CoreWebView2.CookieManager.GetCookiesAsync(ProductOrigin.ToString());
        var cookies = new Dictionary<string, string>(StringComparer.Ordinal);
        foreach (var cookie in actual.Where(c => c.Name is SessionCookie or OriginCookie))
        {
            if (cookie.Domain != ProductOrigin.Host || cookie.Path != "/" || !cookie.IsSecure
                || !cookie.IsHttpOnly || cookie.SameSite != CoreWebView2CookieSameSiteKind.Lax
                || cookie.Expires <= DateTime.Now
                || !cookies.TryAdd(cookie.Name, cookie.Value))
                throw new ConnectAccountException();
        }
        if (cookies.Count != 2 || cookies.Values.Any(string.IsNullOrEmpty))
            throw new ConnectAccountException();

        var cookieHeader = string.Join("; ", cookies.Select(c => c.Key + "=" + c.Value));
        using var request = new HttpRequestMessage(HttpMethod.Get, new Uri(ProductOrigin, "/api/v2/whoami"));
        request.Headers.TryAddWithoutValidation("Cookie", cookieHeader);
        using var response = await _cloudProductHttpClient.SendAsync(request, token);
        if (!response.IsSuccessStatusCode) throw new ConnectAccountException();
        using var document = JsonDocument.Parse(await response.Content.ReadAsStringAsync(token));
        var subject = document.RootElement.GetProperty("subject").GetString();
        var tenant = document.RootElement.GetProperty("tenantId").GetString();
        if (string.IsNullOrWhiteSpace(subject) || string.IsNullOrWhiteSpace(tenant))
            throw new ConnectAccountException();
        var expectedMarker = Convert.ToHexString(SHA256.HashData(
            Encoding.UTF8.GetBytes(subject + "\n" + tenant)));
        var markerPath = ProductIdentityMarkerPath();
        if (!File.Exists(markerPath) || File.ReadAllText(markerPath).Trim() != expectedMarker)
            throw new ConnectAccountException();
        var latest = await _webView.CoreWebView2.CookieManager.GetCookiesAsync(ProductOrigin.ToString());
        var latestProduct = latest.Where(c => c.Name is SessionCookie or OriginCookie).ToArray();
        if (latestProduct.Length != 2 || latestProduct.Any(c => c.Domain != ProductOrigin.Host
            || c.Path != "/" || !c.IsSecure || !c.IsHttpOnly
            || c.SameSite != CoreWebView2CookieSameSiteKind.Lax || c.Expires <= DateTime.Now
            || !cookies.TryGetValue(c.Name, out var value) || c.Value != value))
            throw new ConnectAccountException();
        return new VerifiedProductSession(new ConnectProductIdentity(subject, tenant), cookieHeader);
    }
}
#endif
