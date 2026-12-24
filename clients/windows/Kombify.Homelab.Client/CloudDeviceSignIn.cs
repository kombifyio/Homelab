#if CLOUD_DESKTOP
using System.Net;
using System.Text;
using System.Text.Json;
using System.Text.RegularExpressions;
using Kombify.Client.Shell;
using Microsoft.Web.WebView2.Core;

namespace Kombify.Homelab.Client;

// One sign-in per device (workspace platform/standards/desktop-device-sign-in.v1.md and
// desktop-device-sign-in.v2.md): the Connected edition follows the shared state of the kombify
// desktop programs and writes it after its own sign-in and a person's sign-out. When the state
// names the device record of the account (v2 §3) and no session of its own is open, it signs in
// by the device key (v2 §6.2: the key proves itself to this product's server, which exchanges
// the proof and answers with the product session; no browser, loopback port or prompt, and no
// refresh token kept). Without a record it opens the ordinary signed-out page; the person's own
// sign-in is the one browser login. Its own session stays the product cookie in its own WebView2
// profile; nothing of it is shared. No screen here ever says that a sign-in failed or that
// another program signed the person out: it shows its ordinary pages.
internal sealed partial class ClientWindow
{
    private DeviceSignInFollower? _deviceSignIn;
    private bool _personSigningOut;
    // How long a sign-out waits for the rest of the profile once the session itself is gone.
    private static readonly TimeSpan ProfileClearWait = TimeSpan.FromSeconds(5);
    private Task _profileClearing = Task.CompletedTask;

    // A sign-out's own removal (v2 §8 step 2) is proved three times, 1 s doubling, within 10 s, as the
    // Workbench's removal is; a record still not gone then stays queued for the next start.
    private static readonly TimeSpan DeviceRemovalDeadline = TimeSpan.FromSeconds(10);
    // The shared word is read back after the sign-out, at most this long; the follower retries its write meanwhile.
    private static readonly TimeSpan DeviceRemovalConfirmation = TimeSpan.FromSeconds(20);
    private static readonly TimeSpan DeviceRemovalConfirmStep = TimeSpan.FromSeconds(1);
    private const int DeviceRemovalAttempts = 3;
    private const int DeviceRemovalAnswerLimit = 16 * 1024;
    private static readonly Uri GatewayDevicesBase = new("https://api.kombify.io/v1/devices/");
    // Server-made record ids (v2 §3): `dvr_` + 26 Crockford base32 characters.
    private static readonly Regex DeviceRecordId = new("^dvr_[0-9A-HJKMNP-TV-Z]{26}$", RegexOptions.CultureInvariant);
    // One queue file, read and written by the sign-out and by a start's retry on the same process.
    private static readonly object DeviceRemovalGate = new();

    private bool IsCloudProductMode() =>
        !DesktopEdition.IsLocal && !IsLocalMode() && !IsServerMode() && _boundServerProfile is null;

    private static string ProductIdentityMarkerPath() =>
        Path.Combine(ClientConfig.StateDirectory(), "webview2-cloud-product-v1", "identity");

    // The account of this client's own session as the shared state names it (subject hash and
    // label); not a credential. Deleted with the session.
    private static string DeviceAccountPath() =>
        Path.Combine(ClientConfig.StateDirectory(), "device-sign-in-account.json");

    /// <summary>
    /// The launch read (§3): returns the first page. With a present state and no matching
    /// session of its own, the window opens on the ordinary signed-out page, so that the login
    /// page does not start an interactive browser login while the follower decides.
    /// </summary>
    private async Task<string> StartDeviceSignInAsync(string launchUrl)
    {
        if (!IsCloudProductMode() || !DeviceSignInFollower.Enabled) return launchUrl;
        // A sign-out whose record removal did not get an answer is asked again at this start (v2 §8 step 2).
        _ = RemoveDeviceRecordAsync();
        var session = new HomelabDeviceSession(this);
        _deviceSignIn = new DeviceSignInFollower(session);
        Activated += (_, _) => _deviceSignIn?.OnActivated();
        FormClosed += (_, _) => _deviceSignIn?.Dispose();
        try
        {
            var state = await Task.Run(DeviceSignIn.Read);
            if (state.Kind is DeviceSignInKind.Absent or DeviceSignInKind.NotReadable) return launchUrl;
            var own = await session.CurrentAccountAsync(CancellationToken.None);
            return state.Kind == DeviceSignInKind.SignedIn && own?.Subject == state.Subject
                ? launchUrl
                : SignedOutUrl(personSignedOut: false);
        }
        catch (Exception error) when (error is not OutOfMemoryException)
        {
            return launchUrl;
        }
    }

    private static string SignedOutUrl(bool personSignedOut) =>
        new Uri(ProductOrigin, personSignedOut ? "/login?manual=1&client=windows&logged_out=1" : "/login?manual=1&client=windows").ToString();

    /// <summary>The ordinary signed-out page: the product's sign-in page without an automatic browser login.</summary>
    private void ShowCloudSignedOut(bool personSignedOut = false)
    {
        if (IsDisposed || _webView.CoreWebView2 is null) return;
        _webView.CoreWebView2.Navigate(SignedOutUrl(personSignedOut));
    }

    /// <summary>A navigation that is the product's own sign-out, which only the person starts (account menu, settings).</summary>
    private static bool IsProductSignOutNavigation(Uri uri) =>
        ClientAuthority.SameOrigin(uri, ProductOrigin)
        && uri.AbsolutePath is "/api/v2/auth/logout" or "/auth/logout";

    /// <summary>
    /// A person signed out here (§5): (1) signed_out first, (2) this client's own session,
    /// (3) the browser's Universal Login session through the product's own sign-out in the
    /// system browser, which ends at Auth0 with Homelab's client id and lands on the product's
    /// signed-out page. A failure of (2) or (3) never undoes (1).
    /// <para>
    /// The device record leaves the account list too (v2 §8 step 2): the record the state names is read before
    /// <c>signed_out</c> is written, because that write leaves no record to name, and the shared state is then read
    /// back until it says <c>signed_out</c>: only that word queues the record and asks the Gateway for it, so a
    /// sign-in another program wrote meanwhile is never overridden by this removal. A removal the Gateway did not
    /// answer for stays queued and is asked again at the next start, so the sign-out never waits for the Gateway and
    /// never shows its failure.
    /// </para>
    /// </summary>
    private async Task PersonSignOutAsync()
    {
        if (_personSigningOut) return;
        _personSigningOut = true;
        try
        {
            var (removal, revision) = await Task.Run(SignOutDeviceRemoval);
            // The page that asked has let go of its data and shows nothing any more.
            NavigateHtml(RenderProgress(ShellText.Get("SigningOutTitle")));
            if (_deviceSignIn is { } follower) await follower.SignedOutByPersonAsync();
            if (removal is not null) _ = ConfirmSignOutAndRemoveAsync(removal, revision);
            _cloudProductLoginCancellation?.Cancel();
            await ClearLocalProductSessionAsync();
            ShowCloudSignedOut(personSignedOut: true);
            OpenInBrowser(new Uri(ProductOrigin, "/api/v2/auth/logout?next=%2Fauth%2Fcloud-logout").ToString());
        }
        catch (Exception error) when (error is not OutOfMemoryException)
        {
            ShowCloudSignedOut(personSignedOut: true);
        }
        finally
        {
            _personSigningOut = false;
        }
    }

    /// <summary>
    /// Ends this client's own session (§5). The product session is a stateless cookie of the
    /// product server and this client holds no Auth0 refresh token for it, so there is nothing
    /// to revoke; everything of the session in its WebView2 profile is deleted.
    /// </summary>
    private async Task EndCloudProductSessionAsync()
    {
        _cloudProductLoginCancellation?.Cancel();
        await ClearLocalProductSessionAsync();
        ShowCloudSignedOut();
    }

    private async Task ClearLocalProductSessionAsync()
    {
        if (!IsDisposed && _webView.CoreWebView2 is not null)
        {
            // The session ends with its cookies. WebView2 sets no limit for the rest of the profile, and the window
            // had nothing to show until it was done; the next sign-in waits for it (RunCloudProductLoginAsync).
            await ClearProductCookiesAsync();
            _profileClearing = ClearProductProfileAsync(_profileClearing);
            if (await Task.WhenAny(_profileClearing, Task.Delay(ProfileClearWait)) == _profileClearing)
                await _profileClearing;
        }
        else TryDelete(ProductIdentityMarkerPath());
        TryDelete(DeviceAccountPath());
    }

    // The marker names whose data the profile holds, so it goes last: a client closed before that clears again when
    // somebody else signs in.
    private async Task ClearProductProfileAsync(Task earlier)
    {
        try { await earlier; }
        catch (Exception error) when (error is not OutOfMemoryException) { }
        await _webView.CoreWebView2.Profile.ClearBrowsingDataAsync();
        TryDelete(ProductIdentityMarkerPath());
    }

    private static void TryDelete(string path)
    {
        try
        {
            File.Delete(path);
        }
        catch (Exception error) when (error is IOException or UnauthorizedAccessException) { }
    }

    /// <summary>
    /// The record this sign-out removes (v2 §8 step 2) and the revision the shared state stood at before the
    /// sign-out was written: the record the state names now, else the one an earlier sign-out queued and no start
    /// could remove yet. Nothing here reaches the Gateway or touches the queue.
    /// </summary>
    private static (string? DeviceId, ulong Revision) SignOutDeviceRemoval()
    {
        if (!DeviceSignInFollower.Enabled) return (null, 0);
        var state = DeviceSignIn.Read();
        return (state.Kind == DeviceSignInKind.SignedIn && DeviceRecordId.IsMatch(state.DeviceId)
            ? state.DeviceId
            : QueuedDeviceRemoval(), state.Revision);
    }

    private static string DeviceRemovalPath() =>
        Path.Combine(ClientConfig.StateDirectory(), "device-sign-in-removal.json");

    /// <summary>The record id a sign-out queued for removal, or null.</summary>
    private static string? QueuedDeviceRemoval()
    {
        lock (DeviceRemovalGate)
        {
            try
            {
                if (!File.Exists(DeviceRemovalPath())) return null;
                using var queued = JsonDocument.Parse(File.ReadAllText(DeviceRemovalPath()));
                var id = queued.RootElement.ValueKind == JsonValueKind.Object
                    && queued.RootElement.TryGetProperty("device_id", out var value) && value.ValueKind == JsonValueKind.String
                    ? value.GetString() ?? ""
                    : "";
                return DeviceRecordId.IsMatch(id) ? id : null;
            }
            catch (Exception error) when (error is IOException or UnauthorizedAccessException or JsonException)
            {
                return null;
            }
        }
    }

    /// <summary>
    /// Queues <paramref name="deviceId"/> for the starts that follow: a doubt, a closed window or a crash then has
    /// something to carry the removal. Written only once this client's <c>signed_out</c> is the shared word.
    /// </summary>
    private static void QueueDeviceRemoval(string deviceId)
    {
        lock (DeviceRemovalGate)
        {
            try
            {
                BindingWrite(DeviceRemovalPath(), JsonSerializer.Serialize(new { device_id = deviceId }));
            }
            catch (Exception error) when (error is IOException or UnauthorizedAccessException)
            {
                // This run's attempt still happens; only a doubt has nothing left to carry it.
            }
        }
    }

    /// <summary>
    /// Forgets <paramref name="deviceId"/> once it is removed, and only while the queue still names it: a
    /// sign-out that queued another record meanwhile keeps its own. Never throws.
    /// </summary>
    private static void ClearQueuedDeviceRemoval(string deviceId)
    {
        lock (DeviceRemovalGate)
        {
            if (QueuedDeviceRemoval() != deviceId) return;
            TryDelete(DeviceRemovalPath());
        }
    }

    /// <summary>
    /// Waits until this client's sign-out is the shared word, then queues the record and asks the Gateway for it
    /// (v2 §8 steps 1 and 2). The shell's sign-out answer says only that its attempt returned, so the state is read
    /// back instead: <c>signed_out</c> proves the word and the removal follows it, while another program's newer
    /// sign-in (a revision past the one this sign-out read) withdraws it. A sign-out that never lands removes
    /// nothing and queues nothing.
    /// </summary>
    private async Task ConfirmSignOutAndRemoveAsync(string deviceId, ulong revision)
    {
        try
        {
            using var limit = new CancellationTokenSource(DeviceRemovalConfirmation);
            while (true)
            {
                var state = await Task.Run(DeviceSignIn.Read, limit.Token);
                if (state.Kind == DeviceSignInKind.SignedOut)
                {
                    await Task.Run(() => QueueDeviceRemoval(deviceId), limit.Token);
                    _ = RemoveDeviceRecordAsync(deviceId, state.Revision);
                    return;
                }
                if (state.Kind == DeviceSignInKind.SignedIn && state.Revision > revision)
                {
                    AppendRuntimeLog(_config.RuntimeLogPath(),
                        $"[{DateTimeOffset.Now:u}] device sign-in: a newer sign-in ended the sign-out; nothing is removed");
                    return;
                }
                await Task.Delay(DeviceRemovalConfirmStep, limit.Token);
            }
        }
        catch (OperationCanceledException)
        {
            // The shell's write may still land after this bound: the record waits queued, and a start whose state is
            // signed_out then removes it (a state that says signed in withdraws it).
            QueueDeviceRemoval(deviceId);
            AppendRuntimeLog(_config.RuntimeLogPath(),
                $"[{DateTimeOffset.Now:u}] device sign-in: the sign-out has not landed yet; the record waits queued");
        }
        catch (Exception error) when (error is not OutOfMemoryException)
        {
            QueueDeviceRemoval(deviceId);
            AppendRuntimeLog(_config.RuntimeLogPath(),
                $"[{DateTimeOffset.Now:u}] device sign-in: the sign-out could not be confirmed ({error.GetType().Name}); the record waits queued");
        }
    }

    /// <summary>
    /// Removes <paramref name="queued"/>, else the record a start still has queued, from the account's device
    /// list (v2 §8 step 2) with the key's own proof: <c>DELETE /v1/devices/{id}</c> carrying
    /// <c>{"reason":"signed_out"}</c> and no nonce, because a removal only reduces rights. Only a shared word that
    /// is not a signed-in one past <paramref name="queuedRevision"/> is removed for, so a newer sign-in is never
    /// overridden by an old sign-out. A definite answer (a 2xx that is no configuration refusal,
    /// <c>device_unknown</c>, <c>device_revoked</c>) clears the queue; anything else (no network, 5xx, 429, a busy
    /// key store, a routing or configuration refusal, an answer this client cannot read) keeps it, and the next
    /// start asks again. So the person's sign-out neither waits for the Gateway nor is undone by it, and no screen
    /// ever says that a removal failed. Never throws.
    /// </summary>
    private async Task RemoveDeviceRecordAsync(string? queued = null, ulong queuedRevision = 0)
    {
        if (!DeviceSignInFollower.Enabled) return;
        using var deadline = new CancellationTokenSource(DeviceRemovalDeadline);
        var outcome = "no_record";
        try
        {
            if ((queued ?? QueuedDeviceRemoval()) is not { } deviceId) return;
            if (DeviceSignIn.Read() is { Kind: DeviceSignInKind.SignedIn } signedIn && signedIn.Revision > queuedRevision)
            {
                // The person is signed in again: that word is newer than the sign-out this removal carries.
                ClearQueuedDeviceRemoval(deviceId);
                AppendRuntimeLog(_config.RuntimeLogPath(),
                    $"[{DateTimeOffset.Now:u}] device sign-in: a newer sign-in ended the sign-out; nothing is removed");
                return;
            }
            outcome = "deadline";
            using var key = await Task.Run(DeviceKey.Open, deadline.Token);
            if (key is null)
            {
                // No key of this OS user is left to prove the record with (step 4 deletes it): the record's
                // idle expiry is the last bound, and asking again would prove nothing.
                ClearQueuedDeviceRemoval(deviceId);
                return;
            }
            var url = new Uri(GatewayDevicesBase, Uri.EscapeDataString(deviceId));
            var body = JsonSerializer.Serialize(new { reason = "signed_out" });
            for (var attempt = 0; attempt < DeviceRemovalAttempts; attempt++)
            {
                if (attempt > 0) await Task.Delay(TimeSpan.FromSeconds(1 << (attempt - 1)), deadline.Token);
                // Before every request: opening the key and a backoff are time a newer word can land in.
                if (DeviceSignIn.Read() is { Kind: DeviceSignInKind.SignedIn } newer && newer.Revision > queuedRevision)
                {
                    ClearQueuedDeviceRemoval(deviceId);
                    AppendRuntimeLog(_config.RuntimeLogPath(),
                        $"[{DateTimeOffset.Now:u}] device sign-in: a newer sign-in ended the sign-out; nothing is removed");
                    return;
                }
                using var request = new HttpRequestMessage(HttpMethod.Delete, url)
                {
                    Content = new StringContent(body, Encoding.UTF8, "application/json"),
                };
                request.Headers.Add("DPoP", DeviceProof.Create(key, "DELETE", url, DateTimeOffset.UtcNow, null));
                using var response = await _cloudProductHttpClient.SendAsync(request, deadline.Token);
                var (code, answerClass) = await DeviceRemovalAnswerAsync(response, deadline.Token);
                outcome = code is { Length: > 0 } ? code : "HTTP " + (int)response.StatusCode;
                if (DeviceRemoved(response.StatusCode, code, answerClass))
                {
                    // Step 4: this very key's record is gone for good, so the next sign-in starts with a new key; the
                    // queue holds until the key is deleted. An unknown record says nothing about the key, which the
                    // next enrollment asks about.
                    if (code is not "device_unknown") await Task.Run(() => DeviceKey.Retire(key), deadline.Token);
                    ClearQueuedDeviceRemoval(deviceId);
                    AppendRuntimeLog(_config.RuntimeLogPath(),
                        $"[{DateTimeOffset.Now:u}] device sign-in: the record of this sign-out is removed ({outcome})");
                    return;
                }
                // Only an answer another proof may change is asked again; a definite or configuration answer
                // about this key is not, and the queue keeps the record for a start that can act on it.
                var again = (int)response.StatusCode >= 500 || response.StatusCode == HttpStatusCode.TooManyRequests
                    || code is null || answerClass == "transient";
                if (!again) break;
            }
        }
        catch (OperationCanceledException)
        {
            // The removal's own deadline: the queue asks again at the next start.
            outcome = "deadline";
        }
        catch (DeviceKeyException store)
        {
            outcome = "key_" + store.Fault;
        }
        catch (Exception error) when (error is not OutOfMemoryException)
        {
            outcome = error.GetType().Name;
        }
        AppendRuntimeLog(_config.RuntimeLogPath(),
            $"[{DateTimeOffset.Now:u}] device sign-in: the record of this sign-out stays queued ({outcome})");
    }

    /// <summary>
    /// The §11 code and class of a removal answer: "" for an answer that carries none, null for a body this
    /// client cannot read, which is no statement about the record either way.
    /// </summary>
    private static async Task<(string? Code, string? Class)> DeviceRemovalAnswerAsync(HttpResponseMessage response,
        CancellationToken token)
    {
        try
        {
            if (response.Content.Headers.ContentLength is > DeviceRemovalAnswerLimit) return (null, null);
            var body = await response.Content.ReadAsStringAsync(token);
            if (body.Length > DeviceRemovalAnswerLimit) return (null, null);
            using var answer = JsonDocument.Parse(body);
            if (answer.RootElement.ValueKind != JsonValueKind.Object) return (null, null);
            var root = answer.RootElement;
            string? Text(string property) =>
                root.TryGetProperty(property, out var value) && value.ValueKind == JsonValueKind.String ? value.GetString() : null;
            return (Text("error") ?? "", Text("class"));
        }
        catch (JsonException)
        {
            return (null, null);
        }
    }

    /// <summary>
    /// True when the record is gone now or was gone already (v2 §8 step 2): a 2xx that is no configuration
    /// refusal, or the refusal of a record that no longer exists. A 404 alone is no removal: the Gateway
    /// answers a routing or configuration fault as <c>device_route_not_found</c> and an unknown record as
    /// <c>device_unknown</c>.
    /// </summary>
    private static bool DeviceRemoved(HttpStatusCode status, string? code, string? answerClass) =>
        code is "device_unknown" or "device_revoked"
        || ((int)status is >= 200 and < 300 && answerClass != "configuration");

    private async Task<bool> HasProductCookiesAsync()
    {
        if (IsDisposed || _webView.CoreWebView2 is null) return false;
        var cookies = await _webView.CoreWebView2.CookieManager.GetCookiesAsync(ProductOrigin.ToString());
        return cookies.Count(c => c.Name is SessionCookie or OriginCookie && c.Expires > DateTime.Now) == 2;
    }

    private static void SaveDeviceAccount(DeviceSignInAccount account)
    {
        try
        {
            BindingWrite(DeviceAccountPath(), JsonSerializer.Serialize(new { subject = account.Subject, label = account.Label }));
        }
        catch (Exception error) when (error is IOException or UnauthorizedAccessException) { }
    }

    private static void BindingWrite(string path, string content)
    {
        Directory.CreateDirectory(Path.GetDirectoryName(path)!);
        var temp = path + ".tmp";
        File.WriteAllText(temp, content);
        File.Move(temp, path, overwrite: true);
    }

    private static DeviceSignInAccount? ReadDeviceAccount()
    {
        try
        {
            if (!File.Exists(DeviceAccountPath())) return null;
            using var document = JsonDocument.Parse(File.ReadAllText(DeviceAccountPath()));
            var subject = document.RootElement.GetProperty("subject").GetString();
            var label = document.RootElement.GetProperty("label").GetString() ?? "";
            return subject is { Length: 43 } ? new DeviceSignInAccount(subject, label) : null;
        }
        catch (Exception error) when (error is IOException or UnauthorizedAccessException or JsonException
            or KeyNotFoundException or InvalidOperationException)
        {
            return null;
        }
    }

    /// <summary>
    /// The account of the session in the WebView: its own record, or, for a session from before
    /// device sign-in (first start after the upgrade), the product's whoami once.
    /// </summary>
    private async Task<DeviceSignInAccount?> CurrentProductAccountAsync(CancellationToken token)
    {
        if (!await HasProductCookiesAsync()) return null;
        if (ReadDeviceAccount() is { } account) return account;
        try
        {
            var cookies = (await _webView.CoreWebView2.CookieManager.GetCookiesAsync(ProductOrigin.ToString()))
                .Where(c => c.Name is SessionCookie or OriginCookie).ToArray();
            using var request = new HttpRequestMessage(HttpMethod.Get, new Uri(ProductOrigin, "/api/v2/whoami"));
            request.Headers.TryAddWithoutValidation("Cookie", string.Join("; ", cookies.Select(c => c.Name + "=" + c.Value)));
            using var response = await _cloudProductHttpClient.SendAsync(request, token);
            if (!response.IsSuccessStatusCode) return null;
            using var whoami = JsonDocument.Parse(await response.Content.ReadAsStringAsync(token));
            var subject = whoami.RootElement.GetProperty("subject").GetString();
            if (string.IsNullOrEmpty(subject)) return null;
            var email = whoami.RootElement.TryGetProperty("email", out var value) && value.ValueKind == JsonValueKind.String
                ? value.GetString() : null;
            account = DeviceSignInAccount.FromIdToken(DeviceSignIn.KombifyIssuer, subject, email, null);
            SaveDeviceAccount(account);
            return account;
        }
        catch (Exception error) when (error is HttpRequestException or JsonException or KeyNotFoundException
            or InvalidOperationException or TaskCanceledException)
        {
            return null;
        }
    }

    private sealed class HomelabDeviceSession(ClientWindow window) : IDeviceSignInSession
    {
        public string Product => DeviceSignInProduct.Homelab;

        public Task<DeviceSignInAccount?> CurrentAccountAsync(CancellationToken cancellationToken) =>
            window.IsDisposed ? Task.FromResult<DeviceSignInAccount?>(null) : window.CurrentProductAccountAsync(cancellationToken);

        public Task EndSessionAsync(CancellationToken cancellationToken) =>
            window.IsDisposed ? Task.CompletedTask : window.EndCloudProductSessionAsync();

        public Task<DeviceSignInAccount?> SilentSignInAsync(string expectedSubject, CancellationToken cancellationToken) =>
            window.IsDisposed
                ? Task.FromResult<DeviceSignInAccount?>(null)
                : window.RunProductLoginAsync(cancellationToken, expectedSubject);

        /// <summary>
        /// A session of the shared state's account that names no device is one from before the device
        /// binding: nothing in it makes a removal end it. The server is asked what the session carries;
        /// only a session that names no device at all is bound, because a session that names another
        /// device ends with that device on its own. The proof's pair replaces the cookies in place, so an
        /// unconfirmed attempt leaves the person signed in.
        /// </summary>
        public async Task<DeviceBinding?> BindSessionAsync(DeviceSignInState state, CancellationToken cancellationToken)
        {
            if (window.IsDisposed) return null;
            var binding = await window.ProductSessionBindingAsync(cancellationToken);
            if (binding is null) return DeviceBinding.Unconfirmed;
            if (binding.Length != 0) return DeviceBinding.Bound;
            await window.FirstTokenBeforeAsync(cancellationToken);
            return await window.BindProductSessionAsync(state, cancellationToken);
        }
    }
}
#endif
