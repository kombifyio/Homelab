using System.Text;

namespace Kombify.HomeNode;

/// <summary>
/// wsl.exe writes its own messages as UTF-16LE while the Linux child writes UTF-8,
/// both on the same redirected pipe. Decode from the bytes instead of trusting one
/// encoding.
/// </summary>
public static class HomeNodeConsoleText
{
    public static string Decode(byte[] bytes)
    {
        if (bytes.Length == 0)
        {
            return "";
        }

        if (bytes.Length >= 2 && bytes[0] == 0xFF && bytes[1] == 0xFE)
        {
            return Encoding.Unicode.GetString(bytes, 2, bytes.Length - 2);
        }

        if (bytes.Length >= 3 && bytes[0] == 0xEF && bytes[1] == 0xBB && bytes[2] == 0xBF)
        {
            return Encoding.UTF8.GetString(bytes, 3, bytes.Length - 3);
        }

        var pairs = bytes.Length / 2;
        if (pairs > 0)
        {
            var nulHighBytes = 0;
            for (var i = 1; i < pairs * 2; i += 2)
            {
                if (bytes[i] == 0)
                {
                    nulHighBytes++;
                }
            }

            // UTF-16LE text has a NUL high byte on nearly every ASCII character;
            // UTF-8 text almost never does.
            if (nulHighBytes * 10 >= pairs * 9)
            {
                return Encoding.Unicode.GetString(bytes, 0, pairs * 2);
            }
        }

        return Encoding.UTF8.GetString(bytes);
    }
}
