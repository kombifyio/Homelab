using System.ComponentModel;
using System.Diagnostics;
using System.Net;
using System.Net.Http;
using System.Net.Sockets;
using System.Security.Cryptography;
using System.Security.Cryptography.X509Certificates;
using System.Text;
using System.Text.Json;
using System.Text.RegularExpressions;
using Microsoft.Win32;

namespace Kombify.Homelab.Client;

// Teaches this computer a home that is used only at home. The names of such a home (lab.home and its sign-in
// host) are known only to the DNS server on the home server, and only the home's own root certificate vouches
// for them. This does by itself what the home's page http://<address>/device/setup describes for Windows:
//
//   1. as the person: reads the root certificate from the home server and compares it with the fingerprint
//      Homelab received from the Guard over the bound SSH connection. No other certificate goes any further.
//   2. as administrator, after Windows asked: DNS rules for exactly these names, and the certificate into the
//      trusted roots of this computer. All other names keep the DNS server they have.
//
// Undo: remove the DNS rules with the comment "StackKits <domain>" and the certificate "kombify Homelab <domain>".
internal sealed partial record HomeNames(string Domain, string Address, string SignInHost, string CaSha256)
{
    // Run only by this program itself, elevated: `exe --open-home <base64 of Installation>`.
    internal const string OpenHomeSwitch = "--open-home";
    private const string PolicyKey = @"SYSTEM\CurrentControlSet\Services\Dnscache\Parameters\DnsPolicyConfig";
    private const string RuleCommentPrefix = "StackKits ";
    private const string CertificateNamePrefix = "kombify Homelab ";
    private const int CancelledByPerson = 1223;
    private const int MaxCertificateBytes = 16 * 1024;

    private sealed record Installation(HomeNames Home, byte[] Certificate);

    // The zones that never exist on the internet (pkg/guardreach/signin_origin.go, localOnlyReservedZones).
    private static readonly string[] LocalZones = [
        "localhost", "local", "localdomain", "lan", "home", "home.arpa",
        "internal", "test", "invalid", "example", "onion", "alt", "arpa",
    ];

    [GeneratedRegex(@"^(?:[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?\z", RegexOptions.CultureInvariant)]
    private static partial Regex NamePattern();

    [GeneratedRegex(@"^h[0-9a-f]{24}\.kombifyid\.com\z", RegexOptions.CultureInvariant)]
    private static partial Regex SignInHostPattern();

    [GeneratedRegex(@"^[0-9a-f]{64}\z", RegexOptions.CultureInvariant)]
    private static partial Regex DigestPattern();

    private string RuleComment => RuleCommentPrefix + Domain;
    private string CertificateName => CertificateNamePrefix + Domain;
    private string[] Namespaces => SignInHost.Length == 0 ? ["." + Domain] : ["." + Domain, SignInHost];

    // Only a zone of its own at home, one kombify sign-in host and a server inside the home network: a page can
    // never point the rest of the internet somewhere else with this.
    private bool IsValid() =>
        Domain.Length <= 253 && NamePattern().IsMatch(Domain)
        && LocalZones.Any(zone => Domain == zone || Domain.EndsWith("." + zone, StringComparison.Ordinal))
        && (SignInHost.Length == 0 || SignInHostPattern().IsMatch(SignInHost))
        && DigestPattern().IsMatch(CaSha256)
        && IPAddress.TryParse(Address, out var address) && address.ToString() == Address && IsPrivate(address);

    private static bool IsPrivate(IPAddress address)
    {
        var bytes = address.GetAddressBytes();
        return address.AddressFamily == AddressFamily.InterNetwork
            ? bytes[0] == 10 || (bytes[0] == 172 && bytes[1] is >= 16 and <= 31) || (bytes[0] == 192 && bytes[1] == 168)
            : (bytes[0] & 0xFE) == 0xFC;
    }

    // Answers "ok", "declined" (the person refused Windows the permission) or "error".
    internal async Task<string> OpenAsync()
    {
        if (!IsValid()) return "error";
        try
        {
            if (IsInstalled()) return "ok";
            var certificate = await ReadCertificateAsync();
            if (certificate is null || Environment.ProcessPath is not { } executable) return "error";
            var start = new ProcessStartInfo(executable) { UseShellExecute = true, Verb = "runas" };
            start.ArgumentList.Add(OpenHomeSwitch);
            start.ArgumentList.Add(Convert.ToBase64String(
                JsonSerializer.SerializeToUtf8Bytes(new Installation(this, certificate))));
            using var elevated = Process.Start(start);
            if (elevated is null) return "error";
            await elevated.WaitForExitAsync();
            return elevated.ExitCode == 0 ? "ok" : "error";
        }
        catch (Win32Exception error) when (error.NativeErrorCode == CancelledByPerson) { return "declined"; }
        catch (Exception error) when (error is Win32Exception or InvalidOperationException or HttpRequestException
            or IOException or OperationCanceledException or CryptographicException or UnauthorizedAccessException
            or System.Security.SecurityException) { return "error"; }
    }

    private async Task<byte[]?> ReadCertificateAsync()
    {
        using var handler = new SocketsHttpHandler { AllowAutoRedirect = false, UseProxy = false };
        using var http = new HttpClient(handler)
        {
            Timeout = TimeSpan.FromSeconds(15),
            MaxResponseContentBufferSize = MaxCertificateBytes,
        };
        var host = Address.Contains(':') ? $"[{Address}]" : Address;
        using var response = await http.GetAsync($"http://{host}/device/setup/root.cer");
        if (response.StatusCode != HttpStatusCode.OK) return null;
        var certificate = await response.Content.ReadAsByteArrayAsync();
        return IsRootOfHome(certificate) ? certificate : null;
    }

    private bool IsRootOfHome(byte[] raw)
    {
        if (raw.Length is 0 or > MaxCertificateBytes || Convert.ToHexStringLower(SHA256.HashData(raw)) != CaSha256) return false;
        using var certificate = X509CertificateLoader.LoadCertificate(raw);
        return certificate.Extensions.OfType<X509BasicConstraintsExtension>().Any(extension => extension.CertificateAuthority);
    }

    private bool IsInstalled()
    {
        using var store = new X509Store(StoreName.Root, StoreLocation.LocalMachine);
        store.Open(OpenFlags.ReadOnly | OpenFlags.OpenExistingOnly);
        if (!store.Certificates.Any(certificate => certificate.GetCertHashString(HashAlgorithmName.SHA256)
                .Equals(CaSha256, StringComparison.OrdinalIgnoreCase))) return false;
        using var policies = Registry.LocalMachine.OpenSubKey(PolicyKey);
        if (policies is null) return false;
        var answered = new HashSet<string>(StringComparer.OrdinalIgnoreCase);
        foreach (var name in policies.GetSubKeyNames())
        {
            using var rule = policies.OpenSubKey(name);
            if (rule is null || rule.GetValue("Comment") as string != RuleComment) continue;
            // A rule for an earlier address of the server would still win for its names.
            if (rule.GetValue("GenericDNSServers") as string != Address) return false;
            if (rule.GetValue("Name") is string[] names) answered.UnionWith(names);
        }
        return Namespaces.All(answered.Contains);
    }

    // The elevated part; returns the exit code. It trusts nothing it was handed without checking it again.
    internal static int InstallElevated(string argument)
    {
        try
        {
            var installation = JsonSerializer.Deserialize<Installation>(Convert.FromBase64String(argument));
            if (installation is not { Home: { Domain: not null, Address: not null, SignInHost: not null, CaSha256: not null } home,
                    Certificate: not null }
                || !home.IsValid() || !home.IsRootOfHome(installation.Certificate)) return 1;
            if (!home.InstallNames()) return 1;
            home.InstallCertificate(installation.Certificate);
            return 0;
        }
        catch (Exception error) when (error is FormatException or JsonException or CryptographicException or Win32Exception
            or InvalidOperationException or UnauthorizedAccessException or System.Security.SecurityException) { return 1; }
    }

    private bool InstallNames()
    {
        // Every value is a checked DNS name or IP address, so none can end the quotes. Modules of the person must
        // not run with the rights of the administrator, so only those of Windows are found.
        var script = new StringBuilder("$ErrorActionPreference = 'Stop'; $ProgressPreference = 'SilentlyContinue'\n")
            .Append("$env:PSModulePath = \"$PSHOME\\Modules\"; Import-Module DnsClient\n")
            .Append($"Get-DnsClientNrptRule | Where-Object Comment -eq '{RuleComment}' | Remove-DnsClientNrptRule -Force\n");
        foreach (var name in Namespaces)
            script.Append($"Add-DnsClientNrptRule -Namespace '{name}' -NameServers '{Address}' -Comment '{RuleComment}'\n");
        script.Append("Clear-DnsClientCache\n");
        var system = Environment.GetFolderPath(Environment.SpecialFolder.System);
        var start = new ProcessStartInfo(Path.Combine(system, "WindowsPowerShell", "v1.0", "powershell.exe"))
        {
            UseShellExecute = false,
            CreateNoWindow = true,
            WorkingDirectory = system,
            Arguments = "-NoProfile -NonInteractive -WindowStyle Hidden -EncodedCommand "
                + Convert.ToBase64String(Encoding.Unicode.GetBytes(script.ToString())),
        };
        using var process = Process.Start(start);
        if (process is null) return false;
        if (process.WaitForExit(TimeSpan.FromMinutes(1))) return process.ExitCode == 0;
        process.Kill(entireProcessTree: true);
        return false;
    }

    private void InstallCertificate(byte[] raw)
    {
        using var certificate = X509CertificateLoader.LoadCertificate(raw);
        certificate.FriendlyName = CertificateName;
        using var store = new X509Store(StoreName.Root, StoreLocation.LocalMachine);
        store.Open(OpenFlags.ReadWrite);
        // A home that was set up anew has a new root; the old one vouches for nothing any more.
        foreach (var earlier in store.Certificates)
            if (earlier.FriendlyName == CertificateName && earlier.Thumbprint != certificate.Thumbprint) store.Remove(earlier);
        store.Add(certificate);
    }

    // Read-only check used during uninstall so Windows asks for administrator rights only when a DNS rule or home
    // root certificate from Homelab is actually present on this computer.
    internal static bool HasInstalledEntries() => HasInstalledDnsRules() || HasInstalledCertificates();

    private static bool HasInstalledDnsRules()
    {
        try
        {
            using var policies = Registry.LocalMachine.OpenSubKey(PolicyKey);
            if (policies is null) return false;
            foreach (var name in policies.GetSubKeyNames())
            {
                using var rule = policies.OpenSubKey(name);
                if (rule?.GetValue("Comment") is string comment
                    && comment.StartsWith(RuleCommentPrefix, StringComparison.Ordinal))
                    return true;
            }
        }
        catch (Exception error) when (error is System.Security.SecurityException or IOException or UnauthorizedAccessException) { }
        return false;
    }

    private static bool HasInstalledCertificates()
    {
        try
        {
            using var store = new X509Store(StoreName.Root, StoreLocation.LocalMachine);
            store.Open(OpenFlags.ReadOnly | OpenFlags.OpenExistingOnly);
            return store.Certificates.Any(certificate =>
                certificate.FriendlyName.StartsWith(CertificateNamePrefix, StringComparison.Ordinal));
        }
        catch (Exception error) when (error is CryptographicException or System.Security.SecurityException or IOException or UnauthorizedAccessException)
        {
            return false;
        }
    }

    // Elevated uninstall cleanup: removes every DNS rule ("StackKits <domain>") and every home root certificate
    // ("kombify Homelab <domain>") that Homelab added to this computer (platform-7rni.10.126).
    internal static void RemoveAllElevated()
    {
        RemoveAllDnsRulesElevated();
        RemoveAllCertificatesElevated();
    }

    private static void RemoveAllDnsRulesElevated()
    {
        if (!HasInstalledDnsRules()) return;
        try
        {
            const string script =
                "$ErrorActionPreference = 'Stop'; $ProgressPreference = 'SilentlyContinue'\n" +
                "$env:PSModulePath = \"$PSHOME\\Modules\"; Import-Module DnsClient\n" +
                "Get-DnsClientNrptRule | Where-Object { $_.Comment -like 'StackKits *' } | Remove-DnsClientNrptRule -Force\n" +
                "Clear-DnsClientCache\n";
            var system = Environment.GetFolderPath(Environment.SpecialFolder.System);
            var start = new ProcessStartInfo(Path.Combine(system, "WindowsPowerShell", "v1.0", "powershell.exe"))
            {
                UseShellExecute = false,
                CreateNoWindow = true,
                WorkingDirectory = system,
                Arguments = "-NoProfile -NonInteractive -WindowStyle Hidden -EncodedCommand "
                    + Convert.ToBase64String(Encoding.Unicode.GetBytes(script)),
            };
            using var process = Process.Start(start);
            if (process is null) return;
            if (!process.WaitForExit(TimeSpan.FromMinutes(1)))
                process.Kill(entireProcessTree: true);
        }
        catch (Exception error) when (error is Win32Exception or InvalidOperationException or IOException
            or UnauthorizedAccessException or System.Security.SecurityException) { }
    }

    private static void RemoveAllCertificatesElevated()
    {
        try
        {
            using var store = new X509Store(StoreName.Root, StoreLocation.LocalMachine);
            store.Open(OpenFlags.ReadWrite);
            var matching = store.Certificates
                .Where(certificate => certificate.FriendlyName.StartsWith(CertificateNamePrefix, StringComparison.Ordinal))
                .ToList();
            foreach (var certificate in matching)
                store.Remove(certificate);
        }
        catch (Exception error) when (error is CryptographicException or System.Security.SecurityException
            or IOException or UnauthorizedAccessException) { }
    }
}
