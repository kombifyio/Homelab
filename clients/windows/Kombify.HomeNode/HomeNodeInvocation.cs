using System.Text;

namespace Kombify.HomeNode;

/// <summary>One child process, described as data: no shell, no string concatenation.</summary>
public sealed record HomeNodeInvocation
{
    public required string FileName { get; init; }
    public IReadOnlyList<string> Arguments { get; init; } = [];

    /// <summary>Written to the child's standard input; never shown or logged.</summary>
    public HomeNodeStandardInput? StandardInput { get; init; }

    /// <summary>Windows asks for permission through UAC; no input or output is redirected then.</summary>
    public bool Elevated { get; init; }

    public string Display
    {
        get
        {
            var builder = new StringBuilder(FileName);
            foreach (var argument in Arguments)
            {
                builder.Append(' ');
                builder.Append(Quote(argument));
            }

            if (StandardInput is not null)
            {
                builder.Append(" <stdin>");
            }

            return builder.ToString();
        }
    }

    private static string Quote(string value) =>
        value.Length > 0 && value.All(ch => char.IsAsciiLetterOrDigit(ch)
            || ch is '-' or '_' or '.' or '/' or ':' or '=' or '[' or ']' or '@')
            ? value
            : "'" + value.Replace("'", "'\\''") + "'";
}

/// <summary>
/// What a step writes to a child's standard input. The text never appears in
/// <see cref="ToString"/> or in a log: a pairing token travels this way because a
/// command line is readable by every local user.
/// </summary>
public sealed class HomeNodeStandardInput
{
    private readonly string _text;

    private HomeNodeStandardInput(string text) => _text = text;

    /// <summary>Non-secret script or configuration text.</summary>
    public static HomeNodeStandardInput Text(string text) => new(text);

    /// <summary>A credential; only the child reads it.</summary>
    public static HomeNodeStandardInput Secret(string text) => new(text);

    internal string Content => _text;

    public override string ToString() => "<stdin>";
}
