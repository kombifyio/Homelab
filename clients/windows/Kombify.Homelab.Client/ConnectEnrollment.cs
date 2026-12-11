using System.Diagnostics;
using System.Reflection;
using System.Security.Cryptography;
using System.Text;
using System.Text.Json;
using Kombify.Client.Shell;

namespace Kombify.Homelab.Client;

internal sealed record ConnectProductIdentity(string Subject, string Tenant);
internal sealed record ConnectAccessGrant(string AccessToken, string Subject, string DeviceId, DateTimeOffset ExpiresAt);
internal sealed class ConnectAccountException : Exception { }

/// <summary>
/// Registers this Homelab Windows client as a kombify Connect installation
/// (<c>app_id homelab-windows</c>) so the Homelab dashboard's device view
/// can show it next to the other kombify apps on this machine. Registration
/// alone grants nothing: the installation stays <c>pending</c> until an active
/// installation of the same account confirms it (contract section 5).
/// </summary>
internal static class ConnectEnrollment
{
    internal const string AppId = "homelab-windows";
    private const string KeyName = "kombify-techstack-client-connect-dpop";
    private static string SubjectHash(string subject) => Convert.ToHexString(
        SHA256.HashData(Encoding.UTF8.GetBytes(subject)));

    private static string InstallationPath(string subject) => Path.Combine(
        ClientConfig.StateDirectory(), "connect-installations", SubjectHash(subject) + ".json");

    internal static void ShowFailure(Exception ex)
    {
        if (ex is ConnectAccountException)
        {
            MessageBox.Show(CloudLoginText.Get("ConnectAccountRequired"), "kombify Connect",
                MessageBoxButtons.OK, MessageBoxIcon.Warning);
            return;
        }
        if (ex is ConnectDenialException denial)
        {
            MessageBox.Show($"{denial.Title}\n\n{denial.Body}", "kombify Connect", MessageBoxButtons.OK, MessageBoxIcon.Warning);
            return;
        }

        MessageBox.Show($"kombify Connect request failed.\n\n{ex.Message}", "kombify Connect",
            MessageBoxButtons.OK, MessageBoxIcon.Error);
    }

    internal static HttpClient NewHttpClient() =>
        new(new HttpClientHandler { AllowAutoRedirect = false }) { Timeout = TimeSpan.FromSeconds(15) };

    private const string NativeClientId = "D8srdyeDyzxIpuqRYo4lwmEDaUKFE3X8";

    internal static async Task<ConnectAccessGrant> ExchangeDeviceGrantAsync(HttpClient http, string deviceId,
        DeviceKey key, string expectedSubject, CancellationToken token)
    {
        var assertion = await DeviceSignInExchange.PublicAssertionAsync(http, deviceId, AppId, key, token);
        using var proof = JsonDocument.Parse(assertion.Body);
        // Once sent, finish reading and retiring the family even if its window closes.
        token.ThrowIfCancellationRequested();
        using var exchangeLimit = new CancellationTokenSource(TimeSpan.FromSeconds(15));
        using var response = await http.PostAsync(new Uri("https://login.kombify.io/oauth/token"),
            new FormUrlEncodedContent(new Dictionary<string, string>
            {
                ["grant_type"] = "urn:ietf:params:oauth:grant-type:token-exchange",
                ["client_id"] = NativeClientId,
                ["subject_token_type"] = "urn:kombify:device-sign-in",
                ["subject_token"] = proof.RootElement.GetProperty("assertion").GetString()!,
                ["audience"] = "https://api.kombify.io",
                ["scope"] = "openid profile email offline_access",
            }), exchangeLimit.Token);
        var body = await response.Content.ReadAsStringAsync(exchangeLimit.Token);
        if (!response.IsSuccessStatusCode)
        {
            string? code = null;
            try
            {
                using var fault = JsonDocument.Parse(body);
                if (fault.RootElement.TryGetProperty("error", out var error) && error.ValueKind == JsonValueKind.String)
                    code = error.GetString();
            }
            catch (JsonException) { }

            var transient = (int)response.StatusCode >= 500 || (int)response.StatusCode == 429
                || code is "too_many_attempts" or "temporarily_unavailable" or "server_error";
            throw new DeviceSignInRefusedException(new DeviceSignInRefusal((int)response.StatusCode,
                transient ? "device_sign_in_unavailable" : "device_exchange_refused",
                transient ? "transient" : "configuration", false, null));
        }
        using var document = JsonDocument.Parse(body);
        var root = document.RootElement;
        var validated = false;
        var refresh = root.TryGetProperty("refresh_token", out var stored) ? stored.GetString() : null;
        try
        {
            var access = root.GetProperty("access_token").GetString()!;
            var payload = access.Split('.')[1].Replace('-', '+').Replace('_', '/');
            payload = payload.PadRight(payload.Length + (4 - payload.Length % 4) % 4, '=');
            using var claims = JsonDocument.Parse(Convert.FromBase64String(payload));
            var c = claims.RootElement;
            if (c.GetProperty("sub").GetString() != expectedSubject
                || c.GetProperty("iss").GetString() != "https://login.kombify.io/"
                || c.GetProperty("azp").GetString() != NativeClientId
                || c.GetProperty("https://kombify.io/device_id").GetString() != deviceId)
                throw new ConnectAccountException();
            var audience = c.GetProperty("aud");
            if (!(audience.ValueKind == JsonValueKind.String && audience.GetString() == "https://api.kombify.io")
                && !(audience.ValueKind == JsonValueKind.Array
                    && audience.EnumerateArray().Any(a => a.GetString() == "https://api.kombify.io")))
                throw new ConnectAccountException();
            var issued = c.GetProperty("iat").GetInt64();
            var expiration = c.GetProperty("exp").GetInt64();
            if (expiration <= issued || expiration - issued > 900)
                throw new DeviceSignInRefusedException(new DeviceSignInRefusal(502,
                    "device_exchange_refused", "configuration", false, null));
            // Auth0's clock bounds the token; the local deadline only governs cache reuse.
            var remaining = expiration - (response.Headers.Date?.ToUnixTimeSeconds() ?? issued);
            if (remaining <= 0 || remaining > 900)
                throw new DeviceSignInRefusedException(new DeviceSignInRefusal(503,
                    "device_sign_in_unavailable", "transient", false, null));
            token.ThrowIfCancellationRequested();
            validated = true;
            return new ConnectAccessGrant(access, expectedSubject, deviceId, DateTimeOffset.UtcNow.AddSeconds(remaining));
        }
        finally
        {
            // This is an access-only operation: close its ephemeral family before the token is used.
            if (!string.IsNullOrWhiteSpace(refresh))
            {
                try
                {
                    using var revoked = await http.PostAsync(new Uri("https://login.kombify.io/oauth/revoke"),
                        new FormUrlEncodedContent(new Dictionary<string, string>
                        {
                            ["client_id"] = NativeClientId,
                            ["token"] = refresh,
                        }), CancellationToken.None);
                    revoked.EnsureSuccessStatusCode();
                }
                catch (Exception error) when (error is HttpRequestException or TaskCanceledException)
                {
                    if (validated)
                        throw new DeviceSignInRefusedException(new DeviceSignInRefusal(503,
                            "device_sign_in_unavailable", "transient", false, null));
                    Trace.TraceWarning("Connect exchange family retirement is temporarily unavailable.");
                }
            }
        }
    }

    // Retirement only: this token is never used to authenticate a Connect request.
    internal static async Task RetireLegacyRefreshAsync(HttpClient http, string subject, CancellationToken token)
    {
        var target = ClientConfig.CredentialTarget("connect-refresh-token/" + SubjectHash(subject));
        try
        {
            var legacy = WindowsCredentialStore.Read(target);
            if (string.IsNullOrWhiteSpace(legacy)) return;
            using var response = await http.PostAsync(new Uri("https://login.kombify.io/oauth/revoke"),
                new FormUrlEncodedContent(new Dictionary<string, string>
                {
                    ["client_id"] = NativeClientId,
                    ["token"] = legacy,
                }), token);
            if (response.IsSuccessStatusCode) WindowsCredentialStore.Delete(target);
            else Trace.TraceWarning("Connect legacy credential retirement returned HTTP " + (int)response.StatusCode);
        }
        catch (Exception error) when (error is HttpRequestException or System.ComponentModel.Win32Exception
            || error is TaskCanceledException && !token.IsCancellationRequested)
        {
            Trace.TraceWarning("Connect legacy credential retirement is temporarily unavailable.");
        }
    }

    internal static async Task<T> WithVerifiedSessionAsync<T>(
        ConnectProductIdentity expected,
        Func<CancellationToken, Task<ConnectProductIdentity>> currentIdentity,
        Func<CancellationToken, Task<ConnectAccessGrant>> acquireGrant,
        Func<ConnectAccessGrant, CancellationToken, Task<T>> operation,
        CancellationToken token)
    {
        await RequireCurrentAccountAsync(expected, currentIdentity, token);
        var session = await acquireGrant(token);
        if (session.Subject != expected.Subject) throw new ConnectAccountException();
        await RequireCurrentAccountAsync(expected, currentIdentity, token);
        return await operation(session, token);
    }

    internal static async Task RequireCurrentAccountAsync(ConnectProductIdentity expected,
        Func<CancellationToken, Task<ConnectProductIdentity>> currentIdentity, CancellationToken token)
    {
        token.ThrowIfCancellationRequested();
        if (await currentIdentity(token) != expected) throw new ConnectAccountException();
        token.ThrowIfCancellationRequested();
    }

    internal static ConnectDeviceKey OpenKey() => ConnectDeviceKey.OpenOrCreate(KeyName);

    internal static ConnectEnrollmentClient Client(ClientConfig config, HttpClient http) =>
        new(http, new Uri(config.ConnectOrigin));

    public static async Task<ConnectInstallation> EnrollAsync(ClientConfig config,
        ConnectProductIdentity identity, Func<CancellationToken, Task<ConnectProductIdentity>> currentIdentity,
        Func<CancellationToken, Task<ConnectAccessGrant>> acquireGrant, CancellationToken cancellationToken)
    {
        using var http = NewHttpClient();
        var installation = await WithVerifiedSessionAsync(identity, currentIdentity,
            acquireGrant,
            async (session, token) =>
            {
                using var key = OpenKey();
                return await Client(config, http).RegisterAsync(session.AccessToken, key,
                    AppId, $"Homelab Runtime on {Environment.MachineName}", AppVersion(),
                    ConnectDeviceRef.Compute(identity.Subject), token);
            }, cancellationToken);

        await RequireCurrentAccountAsync(identity, currentIdentity, cancellationToken);
        var path = InstallationPath(identity.Subject);
        Directory.CreateDirectory(Path.GetDirectoryName(path)!);
        File.WriteAllText(
            path,
            JsonSerializer.Serialize(new
            {
                subjectHash = SubjectHash(identity.Subject),
                installationId = installation.InstallationId,
                status = installation.Status,
                custodyClass = installation.CustodyClass,
                keyName = KeyName,
                registeredAt = DateTimeOffset.UtcNow,
            }, new JsonSerializerOptions { WriteIndented = true }));
        return installation;
    }

    internal static string? RegisteredInstallationId(string subject)
    {
        var path = InstallationPath(subject);
        if (!File.Exists(path))
        {
            return null;
        }

        using var document = JsonDocument.Parse(File.ReadAllText(path));
        if (!document.RootElement.TryGetProperty("subjectHash", out var hash)
            || hash.GetString() != SubjectHash(subject)) throw new ConnectAccountException();
        return document.RootElement.TryGetProperty("installationId", out var id) ? id.GetString() : null;
    }

    private static string AppVersion()
    {
        var informational = Assembly.GetEntryAssembly()?
            .GetCustomAttribute<AssemblyInformationalVersionAttribute>()?.InformationalVersion ?? "0.0.0-dev";
        // Connect version_string: no build metadata beyond the allowed characters.
        var version = new string(informational.TakeWhile(ch => char.IsLetterOrDigit(ch) || ch is '.' or '-' or '_').ToArray());
        return string.IsNullOrEmpty(version) ? "0.0.0-dev" : version;
    }
}

/// <summary>
/// "kombify Connect" settings, opened from the window's system menu: registers this PC and,
/// once this installation is active, confirms the account's other pending installations.
/// </summary>
internal sealed class ConnectSettingsForm : Form
{
    private readonly ClientConfig _config;
    private readonly ConnectProductIdentity _identity;
    private readonly Func<CancellationToken, Task<ConnectProductIdentity>> _currentIdentity;
    private readonly Func<CancellationToken, Task<ConnectAccessGrant>> _acquireGrant;
    private readonly Action _forgetGrant;
    private readonly CancellationTokenSource _closed = new();
    private readonly Label _status = new() { Dock = DockStyle.Top, Height = 56, Padding = new Padding(8) };
    private readonly ListView _installations = new()
    {
        Dock = DockStyle.Fill,
        View = View.Details,
        FullRowSelect = true,
        MultiSelect = false,
    };
    private readonly Button _register = new() { Text = "Register this PC", AutoSize = true };
    private readonly Button _refresh = new() { Text = "Refresh", AutoSize = true };
    private readonly Button _confirm = new() { Text = "Confirm selected", AutoSize = true, Enabled = false };

    public ConnectSettingsForm(ClientConfig config, ConnectProductIdentity identity,
        Func<CancellationToken, Task<ConnectProductIdentity>> currentIdentity,
        Func<CancellationToken, Task<ConnectAccessGrant>> acquireGrant, Action forgetGrant)
    {
        _config = config;
        _identity = identity;
        _currentIdentity = currentIdentity;
        _acquireGrant = acquireGrant;
        _forgetGrant = forgetGrant;
        Text = "kombify Connect";
        Size = new Size(720, 420);
        StartPosition = FormStartPosition.CenterParent;
        _installations.Columns.Add("App", 160);
        _installations.Columns.Add("Name", 280);
        _installations.Columns.Add("Status", 100);
        _installations.Columns.Add("Platform", 100);
        var buttons = new FlowLayoutPanel { Dock = DockStyle.Bottom, Height = 44, Padding = new Padding(6) };
        buttons.Controls.AddRange([_register, _refresh, _confirm]);
        Controls.Add(_installations);
        Controls.Add(buttons);
        Controls.Add(_status);

        _register.Click += async (_, _) => await RunAsync(async token =>
        {
            await ConnectEnrollment.EnrollAsync(_config, _identity, _currentIdentity, _acquireGrant, token);
            await LoadAsync(token);
        });
        _refresh.Click += async (_, _) => await RunAsync(LoadAsync);
        _confirm.Click += async (_, _) => await RunAsync(ConfirmSelectedAsync);
        _installations.SelectedIndexChanged += (_, _) => UpdateConfirm();
        Shown += (_, _) => Describe();
        FormClosed += (_, _) => _closed.Cancel();
    }

    private bool _thisActive;

    private void Describe()
    {
        var id = ConnectEnrollment.RegisteredInstallationId(_identity.Subject);
        _status.Text = id is null
                ? "This PC is not registered with kombify Connect yet."
                : $"This PC is registered ({id}). Refresh to see its status and your other installations.";
        _register.Enabled = true;
        _refresh.Enabled = id is not null;
    }

    private void UpdateConfirm()
    {
        _confirm.Enabled = _thisActive
            && _installations.SelectedItems.Count == 1
            && (_installations.SelectedItems[0].Tag as ConnectInstallation)?.Status == "pending";
    }

    private async Task LoadAsync(CancellationToken token)
    {
        using var http = ConnectEnrollment.NewHttpClient();
        var installations = await ConnectEnrollment.WithVerifiedSessionAsync(_identity, _currentIdentity,
            _acquireGrant,
            async (session, ct) =>
            {
                using var key = ConnectEnrollment.OpenKey();
                return await ConnectEnrollment.Client(_config, http).ListInstallationsAsync(session.AccessToken, key, ct);
            }, token);
        await ConnectEnrollment.RequireCurrentAccountAsync(_identity, _currentIdentity, token);
        var ownId = ConnectEnrollment.RegisteredInstallationId(_identity.Subject);
        _thisActive = installations.Any(entry => entry.InstallationId == ownId && entry.Status == "active");
        _installations.Items.Clear();
        foreach (var entry in installations)
        {
            var item = new ListViewItem([entry.AppId, entry.DisplayName, entry.Status, entry.Platform]) { Tag = entry };
            _installations.Items.Add(item);
        }

        var own = installations.FirstOrDefault(entry => entry.InstallationId == ownId);
        _status.Text = own is null
            ? "This PC is not registered with kombify Connect yet."
            : own.Status == "active"
                ? "This PC is active. Select a pending installation of your account to confirm it."
                : $"This PC is {own.Status}. Confirm it from another active kombify app of your account.";
        UpdateConfirm();
    }

    private async Task ConfirmSelectedAsync(CancellationToken token)
    {
        if (_installations.SelectedItems.Count != 1 || _installations.SelectedItems[0].Tag is not ConnectInstallation target)
        {
            return;
        }

        using var http = ConnectEnrollment.NewHttpClient();
        await ConnectEnrollment.WithVerifiedSessionAsync(_identity, _currentIdentity,
            _acquireGrant,
            async (session, ct) =>
            {
                using var key = ConnectEnrollment.OpenKey();
                await ConnectEnrollment.Client(_config, http).ConfirmAsync(session.AccessToken, key,
                    target.InstallationId, ct);
                return true;
            }, token);
        await LoadAsync(token);
    }

    private async Task RunAsync(Func<CancellationToken, Task> action)
    {
        UseWaitCursor = true;
        Enabled = false;
        try
        {
            await ConnectEnrollment.RequireCurrentAccountAsync(_identity, _currentIdentity, _closed.Token);
            await action(_closed.Token);
        }
        catch (OperationCanceledException) when (_closed.IsCancellationRequested) { }
        catch (Exception ex)
        {
            if (ex is ConnectDenialException denial && (denial.Status == System.Net.HttpStatusCode.Unauthorized
                || denial.ReasonCode == "connect_authentication_required")) _forgetGrant();
            if (!IsDisposed) ConnectEnrollment.ShowFailure(ex);
        }
        finally
        {
            if (!IsDisposed)
            {
                Enabled = true;
                UseWaitCursor = false;
            }
        }
    }
}
