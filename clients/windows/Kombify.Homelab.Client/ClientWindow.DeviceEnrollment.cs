#if CLOUD_DESKTOP
using System.Text.Json;
using Kombify.Client.Shell;

namespace Kombify.Homelab.Client;

// Device enrollment at the first interactive sign-in (workspace
// platform/standards/desktop-device-sign-in.v2.md §4, "Server programs").
//
// Homelab Runtime is a `server` program of the Gateway's client table
// (`homelab-desktop`, serverCaller `homelab`), so this client never enrolls on
// its own: after the person's own interactive sign-in it creates or reuses the §2
// device key, sends the §4 body and one proof of that key to its product server,
// and the server forwards both to POST https://api.kombify.io/v1/devices with the
// person's own api.kombify.io bearer. A Windows computer that runs only this
// client then holds the same device record every other kombify program on the
// machine signs in by, so its next start needs no browser at all (§6.2).
//
// Enrollment is never the sign-in's outcome: the sign-in has already completed, the
// enrollment never prompts, and it ends either in the shared state naming
// the record or in one line of the client log — `device enrollment: <code>` for a
// refusal, which this run then ignores, and which the next interactive sign-in
// asks again (the Gateway admits an enrollment only with `auth_time` ≤300 s, so a
// later start is its definite `device_enrollment_stale`, not a retry).
internal sealed partial class ClientWindow
{
    private const string DeviceEnrollRoute = "/api/v2/auth/device/enroll";
    private const string DeviceApplicationId = "homelab-desktop";
    /// <summary>One request, its nonce answer and the transient ones (§4).</summary>
    private static readonly TimeSpan EnrollDeadline = TimeSpan.FromSeconds(20);
    // The follower writes `signed_in` from this same sign-in; the enrollment starts on that word, not before.
    private static readonly TimeSpan EnrollStateWait = TimeSpan.FromSeconds(5);
    private static readonly TimeSpan EnrollStatePoll = TimeSpan.FromMilliseconds(250);
    private static readonly System.Text.RegularExpressions.Regex DeviceIdShape =
        new("^dvr_[0-9A-HJKMNP-TV-Z]{26}$", System.Text.RegularExpressions.RegexOptions.CultureInvariant);
    // The enrollment of the person's last sign-in; it never throws. The first API token waits for it.
    private Task _deviceEnrollment = Task.CompletedTask;

    /// <summary>
    /// Enrolls this computer's device key for <paramref name="account"/> after the person's own interactive
    /// sign-in, when the shared state names the account, and writes the record it gets back. A record the state
    /// already names is asked for again: the Gateway answers a registered key with its record, and one that was
    /// removed meanwhile would end every session that follows it. The key is created when no kombify program made
    /// one (§2), else reused; one the Gateway refuses for good is replaced once. Every way this can end is one line
    /// in the client log: a definite refusal is `device enrollment: &lt;code&gt;` and is ignored for this run, a
    /// transient one keeps the state and is asked again at the next interactive sign-in.
    /// </summary>
    private async Task EnrollDeviceAsync(DeviceSignInAccount account)
    {
        try
        {
            if (!DeviceSignInFollower.Enabled || !IsCloudProductMode()) return;
            if (!await AwaitEnrollmentStateAsync(account.Subject)) return;
            // The session this sign-in just imported: the server needs it for the person's own bearer (§4).
            var cookies = await ProductCookiesAsync();
            if (cookies.Count != 2) return;
            var deviceId = await EnrollLiveKeyAsync(cookies);
            if (deviceId is null) return;
            var written = await Task.Run(() => DeviceSignIn.WriteDeviceRecord(account.Subject, deviceId));
            LogEnrollment(written switch
            {
                null => "the shared state could not be written",
                { Written: true } => "this computer is enrolled",
                _ => "the shared state named no signed-in account",
            });
        }
        catch (Exception error) when (error is not OutOfMemoryException)
        {
            // Never the sign-in's problem, and never a screen: one line, and the next sign-in asks again.
            LogEnrollment(EnrollmentOutcome(error));
        }
    }

    /// <summary>
    /// True when the shared state names <paramref name="subject"/>: the one state that enrolls (§4). The follower's own write lands from the same sign-in, so this waits a few seconds for that
    /// word instead of giving up on the read that came first.
    /// </summary>
    private static async Task<bool> AwaitEnrollmentStateAsync(string subject)
    {
        var deadline = DateTime.UtcNow + EnrollStateWait;
        while (true)
        {
            var state = await Task.Run(DeviceSignIn.Read);
            if (state.Kind == DeviceSignInKind.SignedIn && state.Subject == subject) return true;
            if (state.Kind == DeviceSignInKind.NotReadable || DateTime.UtcNow >= deadline) return false;
            try
            {
                await Task.Delay(EnrollStatePoll);
            }
            catch (TaskCanceledException)
            {
                return false;
            }
        }
    }

    /// <summary>
    /// Enrolls the key of this OS user, and once a new one when the Gateway refuses the first for good: a sign-out
    /// removed its record (a revoked key never comes back), or it belongs to another account of this computer.
    /// </summary>
    private async Task<string?> EnrollLiveKeyAsync(IReadOnlyList<ProductCookie> cookies)
    {
        using (var key = await Task.Run(DeviceKey.Create))
        {
            try
            {
                return await EnrollDeviceKeyAsync(key, cookies);
            }
            catch (DeviceSignInRefusedException refused) when (refused.Refusal.KeyRetired)
            {
                LogEnrollment(refused.Refusal.Code + "; a new device key follows");
                await Task.Run(() => DeviceKey.Retire(key));
            }
        }
        using var renewed = await Task.Run(DeviceKey.Create);
        return await EnrollDeviceKeyAsync(renewed, cookies);
    }

    /// <summary>
    /// One enrollment (§4): the §4 body and one proof of the key bound to the Gateway's devices route go to this
    /// product's server, which forwards both with the person's own bearer. The package runs the nonce, replay, clock
    /// and backoff rules (§6.2, §11); this run's own deadline is the 20 s above. Returns the record, or null when the
    /// Gateway refused (thrown as <see cref="DeviceSignInRefusedException"/>) or answered something unreadable.
    /// </summary>
    private async Task<string?> EnrollDeviceKeyAsync(DeviceKey key, IReadOnlyList<ProductCookie> cookies)
    {
        var body = JsonSerializer.Serialize(new
        {
            platform = "windows",
            custody_class = key.Custody,
            display_name = DeviceDisplayName(),
            app_id = DeviceApplicationId,
        });
        var cookieHeader = string.Join("; ", cookies.Select(c => c.Name + "=" + c.Value));
        using var deadline = new CancellationTokenSource(EnrollDeadline);
        try
        {
            var csrf = await RuntimeCsrf.FetchAsync(_cloudProductHttpClient, ProductOrigin, cookieHeader, deadline.Token);
            cookieHeader += "; csrf_token=" + csrf;
            var transfer = await DeviceSignInExchange.EnrollAsync(_cloudProductHttpClient,
                new Uri(ProductOrigin, DeviceEnrollRoute), body, key, cookieHeader, csrf, deadline.Token);
            using var answer = JsonDocument.Parse(transfer.Body);
            var record = answer.RootElement.ValueKind == JsonValueKind.Object
                && answer.RootElement.TryGetProperty("device_id", out var value) && value.ValueKind == JsonValueKind.String
                    ? value.GetString() ?? ""
                    : "";
            if (DeviceIdShape.IsMatch(record)) return record;
            LogEnrollment("the answer names no device record");
            return null;
        }
        catch (OperationCanceledException) when (deadline.IsCancellationRequested)
        {
            LogEnrollment("deadline");
            return null;
        }
        catch (JsonException)
        {
            LogEnrollment("the answer is not one this client can read");
            return null;
        }
    }

    /// <summary>The §4 <c>display_name</c>: this machine's name, bounded as the Gateway bounds it.</summary>
    private static string DeviceDisplayName()
    {
        var name = new string(Environment.MachineName.Where(c => !char.IsControl(c)).ToArray()).Trim();
        return name.Length switch
        {
            0 => "This PC",
            <= 64 => name,
            _ => name[..64].TrimEnd(),
        };
    }

    /// <summary>Why an enrollment did not complete, as one log word (never a token, a proof or a body).</summary>
    private static string EnrollmentOutcome(Exception error) => error switch
    {
        DeviceSignInRefusedException refused => refused.Refusal.Code.Length > 0
            ? refused.Refusal.Code
            : "HTTP " + refused.Refusal.Status,
        DeviceKeyException key => "key_" + key.Fault,
        InvalidOperationException { Message: "csrf_token_invalid" } => "csrf_token_invalid",
        _ => error.GetType().Name,
    };

    /// <summary>
    /// One line in the client's own log. The enrollment never reaches a screen: a person's sign-in has already
    /// succeeded by the time it runs, and §4 gives a machine without a record the ordinary browser sign-in, not a
    /// message.
    /// </summary>
    private void LogEnrollment(string outcome)
    {
        try
        {
            var path = _config.RuntimeLogPath();
            Directory.CreateDirectory(Path.GetDirectoryName(path) ?? _config.RuntimeDataDir);
            AppendRuntimeLog(path, $"[{DateTimeOffset.Now:u}] device enrollment: {outcome}");
        }
        catch (Exception error) when (error is IOException or UnauthorizedAccessException)
        {
            // A log that cannot be written is not the enrollment's fault.
        }
    }
}
#endif
