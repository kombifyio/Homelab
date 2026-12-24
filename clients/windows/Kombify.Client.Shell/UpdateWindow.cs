using System.Diagnostics;
using System.Security;

namespace Kombify.Client.Shell;

/// <summary>
/// How a client's <see cref="UpdateWindow"/> looks: its name, one sentence that says what is installed and that the
/// client opens again by itself, the client's logo file and its page colours (<c>#RRGGBB</c>) for the current
/// Windows app theme. <see cref="LogoPlate"/> is the surface behind a logo that is made for light pages only.
/// </summary>
public sealed record UpdateWindowLook(string Title, string Text, string LogoPath, string Paper, string Ink,
    string Track, string Bar, bool RightToLeft, string LogoPlate = "Transparent");

/// <summary>
/// The small window that stands while an update replaces a client. The update's detached PowerShell owns it, because
/// no file of the client may be in use meanwhile. It also brings the updated client to the front: Windows lets only a
/// program that is in front hand the front over, so without it, or after a click on an installer's own window, the
/// client opened behind the browser. Whoever moves on to another program meanwhile keeps that one in front.
/// </summary>
public static class UpdateWindow
{
    /// <summary>The environment variable that carries <see cref="Markup"/> to the script.</summary>
    public const string Variable = "KOMBIFY_UPDATE_WINDOW";

    /// <summary>
    /// The first lines of the update's script: show the window where Windows allows it (a locked-down PowerShell does
    /// not, and the update runs without it) and define <c>Wait-While</c>, which keeps it alive while something else
    /// runs, and <c>Open-Client</c>, which starts the client and closes the window once the client shows its own.
    /// </summary>
    public const string Script = """
        $window = $null
        try {
            Add-Type -AssemblyName PresentationFramework
            $window = [Windows.Markup.XamlReader]::Parse($env:KOMBIFY_UPDATE_WINDOW)
            $window.Show()
        } catch { $window = $null }
        function Wait-While([scriptblock]$busy, [int]$seconds) {
            $limit = [DateTime]::UtcNow.AddSeconds($seconds)
            while ((& $busy) -and [DateTime]::UtcNow -lt $limit) {
                if ($window) { try { $window.Dispatcher.Invoke([Action]{ }, [Windows.Threading.DispatcherPriority]::Background) } catch { } }
                Start-Sleep -Milliseconds 15
            }
        }
        function Open-Client([string]$path) {
            $client = Start-Process -FilePath $path -PassThru
            if ($window) {
                Wait-While { $client.Refresh(); -not $client.HasExited -and $client.MainWindowHandle -eq [IntPtr]::Zero } 30
                $window.Close()
            }
        }

        """;

    /// <summary>The window as XAML. The logo is read into memory at once, because the update replaces its file.</summary>
    public static string Markup(UpdateWindowLook look)
    {
        var logo = File.Exists(look.LogoPath)
            ? $"""<BitmapImage CacheOption="OnLoad" UriSource="{Escape(new Uri(look.LogoPath).AbsoluteUri)}" />"""
            : "";
        var icon = logo.Length == 0 ? "" : $"<Window.Icon>{logo}</Window.Icon>";
        var mark = logo.Length == 0 ? "" : $"""
            <Border Width="48" Height="48" Margin="0,0,0,18" Padding="{(look.LogoPlate == "Transparent" ? 0 : 4)}" CornerRadius="10" HorizontalAlignment="Left" Background="{look.LogoPlate}">
              <Image><Image.Source>{logo}</Image.Source></Image>
            </Border>
            """;
        return $"""
            <Window xmlns="http://schemas.microsoft.com/winfx/2006/xaml/presentation" Title="{Escape(look.Title)}" Width="480"
                SizeToContent="Height" ResizeMode="NoResize" WindowStartupLocation="CenterScreen" UseLayoutRounding="True"
                Background="{look.Paper}" FontFamily="Segoe UI Variable Text, Segoe UI" FontSize="14"
                FlowDirection="{(look.RightToLeft ? "RightToLeft" : "LeftToRight")}">
              <WindowChrome.WindowChrome>
                <WindowChrome CaptionHeight="400" ResizeBorderThickness="0" GlassFrameThickness="1" UseAeroCaptionButtons="False" />
              </WindowChrome.WindowChrome>
              {icon}
              <StackPanel Margin="32,30,32,32">
                {mark}
                <TextBlock Margin="0,0,0,20" TextWrapping="Wrap" LineHeight="21" Foreground="{look.Ink}" Text="{Escape(look.Text)}" />
                <ProgressBar Height="3" IsIndeterminate="True" BorderThickness="0" Background="{look.Track}" Foreground="{look.Bar}" />
              </StackPanel>
            </Window>
            """;
    }

    /// <summary>
    /// Waits until the script's window stands, at most four seconds, so that the client closes behind it and the
    /// screen is never empty in between.
    /// </summary>
    public static async Task ShownAsync(Process script)
    {
        for (var i = 0; i < 40 && !script.HasExited && script.MainWindowHandle == IntPtr.Zero; i++)
        {
            await Task.Delay(100).ConfigureAwait(true);
            script.Refresh();
        }
    }

    private static string Escape(string value) => SecurityElement.Escape(value);
}
