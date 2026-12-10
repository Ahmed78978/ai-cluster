using System;
using System.Collections.Generic;
using System.Globalization;
using System.IO;
using System.Net;
using System.Net.Security;
using System.Net.WebSockets;
using System.Security.Authentication;
using System.Security.Cryptography;
using System.Security.Cryptography.X509Certificates;
using System.Text;
using System.Text.RegularExpressions;
using System.Threading;
using System.Web.Script.Serialization;

internal sealed class RemoteInvitation
{
    private const int MaxPairingSize = 128 * 1024;
    private static readonly Regex HexKey = new Regex(@"\A[0-9a-f]{64}\z");
    private static readonly Regex RelayRoute = new Regex(@"/v1/connect/enroll-v1-[0-9a-f]+-[0-9a-f]+\z");
    private readonly Uri url;
    private readonly string token;
    private readonly string fingerprint;
    private readonly string claim;

    private RemoteInvitation(Uri url, string token, string fingerprint, string claim)
    {
        this.url = url;
        this.token = token;
        this.fingerprint = fingerprint;
        this.claim = claim;
    }

    internal static RemoteInvitation Parse(string text)
    {
        if (String.IsNullOrWhiteSpace(text) || text.Length > 4096)
            throw new InvalidDataException("Paste a current invitation from your AI Cluster controller.");
        Dictionary<string, string> values = null;
        try
        {
            values = new JavaScriptSerializer { MaxJsonLength = 4096 }
                .Deserialize<Dictionary<string, string>>(text);
        }
        catch (ArgumentException) { }
        catch (InvalidOperationException) { }

        string endpoint;
        Uri url;
        string token;
        string fingerprint;
        string claim;
        if (values == null || !values.TryGetValue("url", out endpoint) ||
            !Uri.TryCreate(endpoint, UriKind.Absolute, out url) || url.Scheme != "wss" ||
            url.Host.Length == 0 || url.UserInfo.Length != 0 || url.Query.Length != 0 ||
            url.Fragment.Length != 0 || !RelayRoute.IsMatch(url.AbsolutePath) ||
            !ReadKey(values, "token", out token) ||
            !ReadKey(values, "fingerprint", out fingerprint) ||
            !ReadKey(values, "claim", out claim))
            throw new InvalidDataException("This invitation is invalid. Ask your controller owner for a current one.");
        return new RemoteInvitation(url, token, fingerprint, claim);
    }

    private static bool ReadKey(Dictionary<string, string> values, string name, out string key)
    {
        return values.TryGetValue(name, out key) && key != null && HexKey.IsMatch(key);
    }

    internal byte[] Enroll(string hostname)
    {
        using (var timeout = new CancellationTokenSource(TimeSpan.FromSeconds(55)))
        using (var socket = new ClientWebSocket())
        {
            using (timeout.Token.Register(socket.Abort))
            {
                socket.Options.SetRequestHeader("Authorization", "Bearer " + token);
                // The outer connection uses Windows' normal HTTPS certificate validation.
                socket.ConnectAsync(url, timeout.Token).GetAwaiter().GetResult();
                using (var stream = new WebSocketStream(socket, timeout.Token))
                using (var secure = new SslStream(stream, false, VerifyController))
                {
                    secure.AuthenticateAsClient("127.0.0.1", null, SslProtocols.Tls12, false);
                    byte[] payload = Encoding.UTF8.GetBytes(new JavaScriptSerializer().Serialize(new { hostname }));
                    var headers = Encoding.ASCII.GetBytes(
                        "POST /v1/enroll HTTP/1.1\r\nHost: 127.0.0.1\r\nConnection: close\r\n" +
                        "Authorization: Bearer " + claim + "\r\nIdempotency-Key: " + RetryKey() + "\r\n" +
                        "Content-Type: application/json\r\nContent-Length: " +
                        payload.Length.ToString(CultureInfo.InvariantCulture) + "\r\n\r\n");
                    secure.Write(headers, 0, headers.Length);
                    secure.Write(payload, 0, payload.Length);
                    secure.Flush();
                    return ReadPairing(secure);
                }
            }
        }
    }

    private bool VerifyController(object sender, X509Certificate certificate, X509Chain chain, SslPolicyErrors errors)
    {
        if (certificate == null)
            return false;
        using (var peer = new X509Certificate2(certificate))
        using (var digest = SHA256.Create())
        {
            DateTime now = DateTime.UtcNow;
            return now >= peer.NotBefore.ToUniversalTime() && now <= peer.NotAfter.ToUniversalTime() &&
                String.Equals(Hex(digest.ComputeHash(peer.RawData)), fingerprint, StringComparison.Ordinal);
        }
    }

    private string RetryKey()
    {
        string machine = Microsoft.Win32.Registry.GetValue(
            @"HKEY_LOCAL_MACHINE\SOFTWARE\Microsoft\Cryptography", "MachineGuid", null) as string;
        Guid id;
        if (!Guid.TryParse(machine, out id))
            throw new InvalidOperationException("Windows could not identify this PC for pairing.");
        using (var hmac = new HMACSHA256(Encoding.ASCII.GetBytes(claim)))
            return Hex(hmac.ComputeHash(id.ToByteArray()));
    }

    private static string Hex(byte[] digest)
    {
        return BitConverter.ToString(digest).Replace("-", "").ToLowerInvariant();
    }

    private static byte[] ReadPairing(Stream input)
    {
        string response = ReadHeaders(input);
        string[] lines = response.Split(new[] { "\r\n" }, StringSplitOptions.None);
        if (!lines[0].StartsWith("HTTP/1.1 200 ", StringComparison.Ordinal))
        {
            if (lines[0].StartsWith("HTTP/1.1 403 ", StringComparison.Ordinal))
                throw new InvalidDataException("This invitation is for a different PC.");
            throw new IOException("The controller did not accept this invitation. Ask for a current invitation for this PC.");
        }

        int contentLength = -1;
        bool isJson = false;
        foreach (string line in lines)
        {
            if (line.StartsWith("Transfer-Encoding:", StringComparison.OrdinalIgnoreCase) ||
                line.StartsWith("Content-Encoding:", StringComparison.OrdinalIgnoreCase))
                throw new InvalidDataException("Unexpected response encoding.");
            if (line.StartsWith("Content-Length:", StringComparison.OrdinalIgnoreCase))
            {
                if (contentLength != -1 || !Int32.TryParse(line.Substring(15).Trim(), NumberStyles.None,
                    CultureInfo.InvariantCulture, out contentLength))
                    throw new InvalidDataException("Invalid pairing response length.");
            }
            if (line.StartsWith("Content-Type:", StringComparison.OrdinalIgnoreCase))
                isJson = String.Equals("application/json", line.Substring(13).Trim(), StringComparison.OrdinalIgnoreCase);
        }
        if (!isJson || contentLength < 1 || contentLength > MaxPairingSize)
            throw new InvalidDataException("The controller returned an invalid pairing response.");
        var data = new byte[contentLength];
        int offset = 0;
        while (offset < contentLength)
        {
            int count = input.Read(data, offset, contentLength - offset);
            if (count == 0)
                throw new EndOfStreamException("The controller disconnected before completing pairing.");
            offset += count;
        }
        return data;
    }

    private static string ReadHeaders(Stream input)
    {
        using (var buffer = new MemoryStream())
        {
            uint suffix = 0;
            while (buffer.Length < 8192)
            {
                int value = input.ReadByte();
                if (value < 0)
                    break;
                suffix = (suffix << 8) | (uint)value;
                buffer.WriteByte((byte)value);
                if (suffix == 0x0d0a0d0a)
                    return Encoding.ASCII.GetString(buffer.ToArray());
            }
            throw new InvalidDataException("The controller returned incomplete pairing headers.");
        }
    }

    private sealed class WebSocketStream : Stream
    {
        private readonly ClientWebSocket socket;
        private readonly CancellationToken cancel;

        internal WebSocketStream(ClientWebSocket socket, CancellationToken cancel)
        {
            this.socket = socket;
            this.cancel = cancel;
        }

        public override bool CanRead { get { return true; } }
        public override bool CanWrite { get { return true; } }
        public override bool CanSeek { get { return false; } }
        public override long Length { get { throw new NotSupportedException(); } }
        public override long Position
        {
            get { throw new NotSupportedException(); }
            set { throw new NotSupportedException(); }
        }

        public override int Read(byte[] buffer, int offset, int count)
        {
            if (count == 0)
                return 0;
            var segment = new ArraySegment<byte>(buffer, offset, count);
            for (;;)
            {
                var result = socket.ReceiveAsync(segment, cancel).GetAwaiter().GetResult();
                if (result.MessageType == WebSocketMessageType.Close)
                    return 0;
                if (result.MessageType != WebSocketMessageType.Binary)
                    throw new InvalidDataException("The relay returned an unexpected message format.");
                if (result.Count > 0)
                    return result.Count;
            }
        }

        public override void Write(byte[] buffer, int offset, int count)
        {
            if (count > 0)
                socket.SendAsync(new ArraySegment<byte>(buffer, offset, count),
                    WebSocketMessageType.Binary, true, cancel).GetAwaiter().GetResult();
        }

        public override void Flush() { }
        public override long Seek(long offset, SeekOrigin origin) { throw new NotSupportedException(); }
        public override void SetLength(long value) { throw new NotSupportedException(); }
    }
}
