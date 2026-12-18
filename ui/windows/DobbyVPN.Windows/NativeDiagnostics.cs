using System;
using System.Collections.Generic;
using System.IO;
using System.IO.Compression;
using System.ComponentModel;
using System.Reflection;
using System.Runtime.InteropServices;
using Microsoft.Win32.SafeHandles;
using System.Linq;
using System.Text;
using System.Text.Json;
using System.Text.Json.Serialization;
using System.Threading.Tasks;
using System.Threading;

namespace DobbyVPN.Windows;

// UI-thread-owned writer; file reads allow the backend and UI to keep appending.
internal sealed class NativeDiagnostics(string backendPath, string uiPath)
{
    internal static NativeDiagnostics Current { get; } = new(
        string.IsNullOrEmpty(Environment.GetEnvironmentVariable("DOBBY_LOG_PATH"))
            ? Path.Combine(Environment.GetFolderPath(Environment.SpecialFolder.CommonApplicationData), "DobbyVPN", "Logs", "backend.jsonl")
            : Environment.GetEnvironmentVariable("DOBBY_LOG_PATH")!,
        string.IsNullOrEmpty(Environment.GetEnvironmentVariable("DOBBY_UI_LOG_PATH"))
            ? Path.Combine(Environment.GetFolderPath(Environment.SpecialFolder.LocalApplicationData), "DobbyVPN", "Logs", "ui_diagnostics.jsonl")
            : Environment.GetEnvironmentVariable("DOBBY_UI_LOG_PATH")!);
    private readonly object _gate = new();
    private readonly string[] _paths = [backendPath, uiPath];
    private readonly Dictionary<string, string> _lastErrors = new();
    private readonly string _run = Guid.NewGuid().ToString("N");
    private long _sequence;
    internal string UiPath => uiPath;
    public string WriteFailure { get; private set; } = "";

    public void Record(string message, string category)
    {
        lock (_gate)
        {
            if (_lastErrors.GetValueOrDefault(category) == message) return;
            _lastErrors[category] = message;
            if (string.IsNullOrEmpty(message)) return;
            Write("ERROR", category, message, null);
        }
    }

    internal void RecordReadFailure(string path, Exception? error)
    {
        lock (_gate)
        {
            var key = "\0read:" + path;
            if (error is null)
            {
                _lastErrors.Remove(key);
                return;
            }
            // Stack frames can change between reads (including tiered JIT).
            // An episode follows the failure, while its first full stack remains
            // available in the ordinary diagnostic record and export.
            var identity = ReadFailureIdentity(error);
            if (_lastErrors.GetValueOrDefault(key) == identity) return;
            _lastErrors[key] = identity;
            Write("ERROR", "ui.logs.read_failed", error.ToString(), new { path });
        }
    }

    private static string ReadFailureIdentity(Exception error) => JsonSerializer.Serialize(new
    {
        type = error.GetType().FullName, error.HResult, error.Message,
        cause = error.InnerException is null ? null : ReadFailureIdentity(error.InnerException)
    });

    public void RecordInfo(string category, string message, object fields)
    {
        lock (_gate) Write("INFO", category, message, fields);
    }

    public void RecordError(string category, string message, object fields)
    {
        lock (_gate) Write("ERROR", category, message, fields);
    }

    public void RecordDebug(string category, string message, object fields)
    {
        lock (_gate) Write("DEBUG", category, message, fields);
    }

    private static readonly JsonSerializerOptions DiagnosticJson = new()
    {
        Converters = { new RedactingJsonElementConverter() }
    };

    private void Write(string level, string category, string message, object? fields)
    {
        var safeMessage = DiagnosticRedaction.Redact(message);
        try
        {
            Directory.CreateDirectory(Path.GetDirectoryName(uiPath)!);
            object? safeFields = fields is null ? null : JsonSerializer.SerializeToElement(fields);
            var line = JsonSerializer.Serialize(new
            {
                schema = "dobby.log/v1", timestamp = DateTimeOffset.UtcNow,
                source = "windows-ui", level, @event = category, message = safeMessage, fields = safeFields,
                process_id = Environment.ProcessId, run_id = _run, process_sequence = ++_sequence,
                build = new {
                    version = Assembly.GetExecutingAssembly().GetName().Version?.ToString(),
                    commit = Assembly.GetExecutingAssembly().GetCustomAttributes<AssemblyMetadataAttribute>()
                        .FirstOrDefault(item => item.Key == "DobbySourceCommit")?.Value,
                    configuration = Assembly.GetExecutingAssembly().GetCustomAttribute<AssemblyConfigurationAttribute>()?.Configuration,
                    platform = Environment.OSVersion.ToString(), architecture = RuntimeInformation.ProcessArchitecture.ToString()
                }
            }, DiagnosticJson);
            NativeLogFiles.Append(uiPath, Encoding.UTF8.GetBytes(line + "\n"));
        }
        catch (Exception error)
        {
            WriteFailure = $"UI diagnostic write failed: {DiagnosticRedaction.Redact(error.ToString())}\nOriginal diagnostic: {safeMessage}";
            System.Diagnostics.Trace.TraceError(WriteFailure);
        }
    }

    private sealed class RedactingJsonElementConverter : JsonConverter<JsonElement>
    {
        public override JsonElement Read(ref Utf8JsonReader reader, Type typeToConvert, JsonSerializerOptions options) =>
            throw new NotSupportedException("Diagnostic fields are write-only");

        public override void Write(Utf8JsonWriter writer, JsonElement value, JsonSerializerOptions options)
        {
            switch (value.ValueKind)
            {
                case JsonValueKind.Object:
                    writer.WriteStartObject();
                    foreach (var property in value.EnumerateObject())
                    {
                        writer.WritePropertyName(property.Name);
                        Write(writer, property.Value, options);
                    }
                    writer.WriteEndObject();
                    break;
                case JsonValueKind.Array:
                    writer.WriteStartArray();
                    foreach (var item in value.EnumerateArray()) Write(writer, item, options);
                    writer.WriteEndArray();
                    break;
                case JsonValueKind.String:
                    writer.WriteStringValue(DiagnosticRedaction.Redact(value.GetString()!));
                    break;
                default:
                    value.WriteTo(writer);
                    break;
            }
        }
    }

    private static FileStream OpenLog(string path) =>
        new(path, FileMode.Open, FileAccess.Read, FileShare.ReadWrite | FileShare.Delete, 65536, true);

    public async Task SaveAsync(string destination, string header)
    {
        var path = Path.GetFullPath(destination);
        if (_paths.SelectMany(source => new[] {source, source + ".previous", source + ".lock"}).Any(source => string.Equals(Path.GetFullPath(source), path, StringComparison.OrdinalIgnoreCase)))
            throw new IOException("Choose an export destination outside the diagnostic input files.");
        var temporary = Path.Combine(Path.GetDirectoryName(path)!, $".dobby-export-{Guid.NewGuid():N}.tmp");
        try
        {
            await using (var output = new FileStream(temporary, FileMode.CreateNew, FileAccess.Write, FileShare.None, 65536, true))
                await ExportAsync(output, header);
            File.Move(temporary, path, true);
        }
        catch (Exception original)
        {
            try { File.Delete(temporary); }
            catch (Exception cleanup) { throw new AggregateException(original, cleanup); }
            throw;
        }
    }

    internal sealed record Entry(string Id, string Timestamp, string Level, string Source, string Message, string Raw, DateTimeOffset? Time)
    {
        internal LogHighlight? Highlight { get; init; }
    }

    [StructLayout(LayoutKind.Sequential)]
    private struct FileInformation
    {
        public uint Attributes;
        public System.Runtime.InteropServices.ComTypes.FILETIME Creation, Access, Write;
        public uint Volume, SizeHigh, SizeLow, Links, IndexHigh, IndexLow;
    }
    [DllImport("kernel32.dll", SetLastError = true)]
    [return: MarshalAs(UnmanagedType.Bool)]
    private static extern bool GetFileInformationByHandle(SafeFileHandle file, out FileInformation information);
    private static string Identity(FileStream file)
    {
        if (!GetFileInformationByHandle(file.SafeFileHandle, out var info)) throw new Win32Exception(Marshal.GetLastWin32Error());
        return $"{info.Volume}:{info.IndexHigh}:{info.IndexLow}";
    }

    public Task ClearViewAsync() => Task.Run(() =>
    {
        var offsets = new Dictionary<string, long>();
        foreach (var path in _paths)
            NativeLogFiles.WithLock(path, false, () =>
            {
                foreach (var name in new[] { path + ".previous", path })
                {
                    try { using var file = OpenLog(name); offsets[Identity(file)] = file.Length; }
                    catch (FileNotFoundException) { }
                    catch (DirectoryNotFoundException) { }
                }
            });
        var boundary = uiPath + ".view";
        Directory.CreateDirectory(Path.GetDirectoryName(boundary)!);
        var temporary = boundary + ".tmp";
        try
        {
            using (var output = new FileStream(temporary, FileMode.Create, FileAccess.Write))
            {
                JsonSerializer.Serialize(output, offsets);
                output.Flush(true);
            }
            File.Move(temporary, boundary, true);
        }
        finally { File.Delete(temporary); }
    });

    public Task<(List<Entry> Entries, string Error)> EntriesAsync() => Task.Run(() =>
    {
        var entries = new List<Entry>();
        var issues = new List<string>();
        Dictionary<string, long> offsets;
        var boundary = uiPath + ".view";
        try
        {
            offsets = File.Exists(boundary) ? JsonSerializer.Deserialize<Dictionary<string, long>>(File.ReadAllText(boundary)) ?? [] : [];
            RecordReadFailure(boundary, null);
        }
        catch (Exception error)
        {
            RecordReadFailure(boundary, error);
            return (entries, $"Viewing boundary: {error}");
        }
        foreach (var path in _paths.SelectMany(path => new[] { path + ".previous", path }))
        {
            try
            {
                using var file = OpenLog(path);
                var id = Identity(file);
                var size = file.Length;
                var start = Math.Max(Math.Min(offsets.GetValueOrDefault(id), size), Math.Max(0, size - 131072));
                file.Position = start > 0 ? start - 1 : 0;
                var bytes = new byte[(int)Math.Min(size - file.Position, 131073)];
                file.ReadExactly(bytes);
                var position = start;
                if (start > 0 && bytes.Length > 0)
                {
                    var boundaryLine = bytes[0] == 10;
                    bytes = bytes[1..];
                    if (!boundaryLine)
                    {
                        var newline = Array.IndexOf(bytes, (byte)10);
                        if (newline < 0) { RecordReadFailure(path, null); continue; }
                        position += newline + 1;
                        bytes = bytes[(newline + 1)..];
                    }
                }
                var name = Path.GetFileName(path);
                var stream = name.Contains("stderr") ? "Backend stderr" : name.Contains("ui") ? "App" : "Backend";
                var characters = new char[bytes.Length];
                // Keep an incomplete final UTF-8 character pending until the next read.
                var length = Encoding.UTF8.GetDecoder().GetChars(bytes, 0, bytes.Length, characters, 0, flush: false);
                var lines = new string(characters, 0, length).Split('\n');
                for (var index = 0; index < lines.Length; index++)
                {
                    var raw = lines[index];
                    var entryId = $"{id}:{position}";
                    position += Encoding.UTF8.GetByteCount(raw) + 1;
                    if (raw.Length == 0 || index == lines.Length - 1 && raw.StartsWith('{')) continue;
                    entries.Add(ParseEntry(raw, entryId, stream));
                }
                RecordReadFailure(path, null);
            }
            catch (FileNotFoundException) { RecordReadFailure(path, null); }
            catch (DirectoryNotFoundException) { RecordReadFailure(path, null); }
            catch (Exception error) { issues.Add($"{path}: {error}"); RecordReadFailure(path, error); }
        }
        if (WriteFailure.Length > 0) issues.Add(WriteFailure);
        var datedPositions = entries.Select((entry, index) => (entry, index)).Where(item => item.entry.Time is not null).ToArray();
        var datedEntries = datedPositions.OrderBy(item => item.entry.Time).ThenBy(item => item.index).Select(item => item.entry).ToArray();
        var ordered = entries.ToArray();
        for (var index = 0; index < datedPositions.Length; index++) ordered[datedPositions[index].index] = datedEntries[index];
        return (ordered.ToList(), string.Join("\n", issues));
    });

    internal static Entry ParseEntry(string raw, string id, string stream)
    {
        try
        {
            using var document = JsonDocument.Parse(raw);
            var value = document.RootElement;
            string Field(string key, string fallback = "") => value.TryGetProperty(key, out var field) && field.ValueKind == JsonValueKind.String ? field.GetString()! : fallback;
            string? StringField(string key) => value.TryGetProperty(key, out var field) && field.ValueKind == JsonValueKind.String ? field.GetString() : null;
            bool? BooleanField(string key) => value.TryGetProperty(key, out var field) && field.ValueKind is JsonValueKind.True or JsonValueKind.False ? field.GetBoolean() : null;
            var timestamp = Field("timestamp");
            var eventName = StringField("event");
            var capture = eventName == "stderr.capture";
            var displayLevel = capture ? "INFO" : Field("level", "INFO").ToUpperInvariant();
            var displayMessage = capture ? "Stderr capture initialized" : Field("message", raw);
            var failureCodeValid = !value.TryGetProperty("failure_code", out var failureCodeField) ||
                failureCodeField.ValueKind == JsonValueKind.String;
            var highlight = failureCodeValid
                ? LogRowPresentation.Classify(displayLevel, eventName, StringField("category"), displayMessage,
                    StringField("state"), BooleanField("recovering"), StringField("failure_code"))
                : LogRowPresentation.ForLevel(displayLevel);
            return new Entry(id, timestamp, displayLevel,
                string.Join(" · ", new[] { stream, Field("source") }.Where(text => text.Length > 0)),
                displayMessage, raw,
                DateTimeOffset.TryParse(timestamp, System.Globalization.CultureInfo.InvariantCulture, System.Globalization.DateTimeStyles.RoundtripKind, out var time) ? time : null)
            {
                Highlight = highlight,
            };
        }
        catch (Exception error) when (error is JsonException or InvalidOperationException)
        { return new Entry(id, "", "RAW", stream, raw, raw, null); }
    }

    public async Task ExportAsync(Stream destination, string header, CancellationToken cancellationToken = default, bool requireComplete = false)
    {
        var inputs = new List<(string Path, FileStream File, long Length)>();
        var issues = new List<string>();
        Exception? original = null;
        try
        {
            // Capture all handles and lengths before compression begins. Locks
            // are released immediately, so producers can rotate during copying.
            // The backend's raw stderr is retained beside its structured log and
            // shares that destination's rotation lock, so a backend that wrote
            // straight to stderr is readable from the export alone.
            foreach (var path in new[] { backendPath, uiPath })
            {
                var names = path == backendPath
                    ? new[] {path + ".stderr.previous", path + ".stderr", path + ".previous", path}
                    : new[] {path + ".previous", path};
                try
                {
                    NativeLogFiles.WithLock(path, false, () =>
                    {
                        foreach (var name in names)
                        {
                            try
                            {
                                var input = OpenLog(name);
                                try { inputs.Add((name, input, input.Length)); }
                                catch { input.Dispose(); throw; }
                            }
                            catch (FileNotFoundException) { }
                            catch (DirectoryNotFoundException) { }
                            catch (Exception error) { issues.Add($"{name}: {error}"); }
                        }
                    });
                }
                catch (Exception error) { issues.Add($"{path}: {error}"); }
            }
            await using var output = new GZipStream(destination, CompressionLevel.Optimal, leaveOpen: true);
            await output.WriteAsync(Encoding.UTF8.GetBytes(header), cancellationToken);
            var buffer = new byte[65536];
            var delimiters = "\r\n"u8.ToArray();
            foreach (var (path, input, length) in inputs)
            {
                await output.WriteAsync(Encoding.UTF8.GetBytes($"\n--- {Path.GetFileName(path)} ---\n"), cancellationToken);
                var remaining = length;
                using var pending = new MemoryStream();
                async Task WriteRecordAsync(ReadOnlyMemory<byte> record, bool newline)
                {
                    cancellationToken.ThrowIfCancellationRequested();
                    var crlf = newline && record.Length > 0 && record.Span[^1] == (byte)'\r';
                    await output.WriteAsync(DiagnosticRedaction.RedactRecord(crlf ? record[..^1] : record), cancellationToken);
                    if (newline)
                        await output.WriteAsync(delimiters.AsMemory(crlf ? 0 : 1), cancellationToken);
                }
                while (remaining > 0)
                {
                    int count;
                    try
                    {
                        count = await input.ReadAsync(buffer.AsMemory(0, (int)Math.Min(buffer.Length, remaining)), cancellationToken);
                        if (count == 0) throw new EndOfStreamException("Log shortened during export");
                    }
                    catch (OperationCanceledException) when (cancellationToken.IsCancellationRequested) { throw; }
                    catch (Exception error) { issues.Add($"{path}: {error}"); break; }
                    cancellationToken.ThrowIfCancellationRequested();
                    var start = 0;
                    for (var index = 0; index < count; index++)
                    {
                        if (buffer[index] != (byte)'\n') continue;
                        if (pending.Length == 0)
                            await WriteRecordAsync(buffer.AsMemory(start, index - start), true);
                        else
                        {
                            pending.Write(buffer, start, index - start);
                            await WriteRecordAsync(pending.GetBuffer().AsMemory(0, (int)pending.Length), true);
                            pending.SetLength(0);
                        }
                        start = index + 1;
                    }
                    cancellationToken.ThrowIfCancellationRequested();
                    if (start < count) pending.Write(buffer, start, count - start);
                    remaining -= count;
                }
                if (pending.Length > 0)
                    await WriteRecordAsync(pending.GetBuffer().AsMemory(0, (int)pending.Length), false);
            }
            foreach (var (_, input, _) in inputs)
            {
                try { await input.DisposeAsync(); }
                catch (Exception error) { issues.Add(error.ToString()); }
            }
            inputs.Clear();
            if (!string.IsNullOrEmpty(WriteFailure)) issues.Add(WriteFailure);
            var collectionErrors = DiagnosticRedaction.Redact(string.Join("\n", issues));
            if (issues.Count > 0 && requireComplete) throw new IOException("Diagnostic collection failed: " + collectionErrors);
            if (issues.Count > 0)
                await output.WriteAsync(Encoding.UTF8.GetBytes("\nCollection errors\n" + collectionErrors + "\n"), cancellationToken);
        }
        catch (Exception error) { original = error; throw; }
        finally
        {
            var failures = new List<Exception>();
            foreach (var (_, input, _) in inputs)
                try { await input.DisposeAsync(); } catch (Exception error) { failures.Add(error); }
            if (failures.Count > 0)
            {
                if (original is not null) failures.Insert(0, original);
                throw new AggregateException(failures);
            }
        }
    }
}

// The same one-byte OS lock is used by Go writers and native collectors.
internal static class NativeLogFiles
{
    internal const long Threshold = 150_000_000;
    private static readonly object Gate = new();

    [StructLayout(LayoutKind.Sequential)]
    private struct Overlapped { public IntPtr Internal, InternalHigh; public uint Offset, OffsetHigh; public IntPtr Event; }
    [DllImport("kernel32.dll", SetLastError = true)]
    [return: MarshalAs(UnmanagedType.Bool)]
    private static extern bool LockFileEx(SafeFileHandle file, uint flags, uint reserved, uint low, uint high, ref Overlapped overlapped);
    [DllImport("kernel32.dll", SetLastError = true)]
    [return: MarshalAs(UnmanagedType.Bool)]
    private static extern bool UnlockFileEx(SafeFileHandle file, uint reserved, uint low, uint high, ref Overlapped overlapped);

    internal static void WithLock(string path, bool writing, Action action)
    {
        lock (Gate)
        {
            FileStream file;
            try { file = new FileStream(path + ".lock", writing ? FileMode.OpenOrCreate : FileMode.Open,
                writing ? FileAccess.ReadWrite : FileAccess.Read, FileShare.ReadWrite); }
            catch (FileNotFoundException) when (!writing) { action(); return; }
            catch (DirectoryNotFoundException) when (!writing) { action(); return; }
            using (file)
            {
                var overlapped = new Overlapped();
                if (!LockFileEx(file.SafeFileHandle, writing ? 2u : 0u, 0, 1, 0, ref overlapped))
                    throw new Win32Exception(Marshal.GetLastWin32Error());
                Exception? original = null;
                try { action(); } catch (Exception error) { original = error; throw; }
                finally
                {
                    if (!UnlockFileEx(file.SafeFileHandle, 0, 1, 0, ref overlapped))
                    {
                        var error = new Win32Exception(Marshal.GetLastWin32Error());
                        if (original is not null) throw new AggregateException(original, error);
                        throw error;
                    }
                }
            }
        }
    }

    internal static void Append(string path, byte[] record)
    {
        WithLock(path, true, () =>
        {
            if (File.Exists(path) && new FileInfo(path).Length >= Threshold) Rotate(path);
            using var file = new FileStream(path, FileMode.Append, FileAccess.Write, FileShare.ReadWrite | FileShare.Delete);
            file.Write(record);
        });
    }

    // Replace the name in one operation and let readers finish using an open
    // handle to the displaced generation.
    private static void Rotate(string path)
    {
        const uint deleteAccess = 0x00010000;
        const uint openExisting = 3;
        const int fileRenameInfoEx = 22;
        const int replaceExisting = 1;
        const int posixSemantics = 2;
        using var file = CreateFileW(path, deleteAccess, FileShare.ReadWrite | FileShare.Delete,
            IntPtr.Zero, openExisting, 0, IntPtr.Zero);
        if (file.IsInvalid) throw RotationError(path);

        var name = Encoding.Unicode.GetBytes(Path.GetFullPath(path + ".previous") + "\0");
        var nameOffset = Marshal.OffsetOf<RenameInfo>(nameof(RenameInfo.Name)).ToInt32();
        var size = Math.Max(Marshal.SizeOf<RenameInfo>(), nameOffset + name.Length);
        var buffer = Marshal.AllocHGlobal(size);
        try
        {
            Marshal.StructureToPtr(new RenameInfo
            {
                Flags = replaceExisting | posixSemantics,
                RootDirectory = IntPtr.Zero,
                Name = 0,
                NameLength = name.Length - sizeof(char),
            }, buffer, false);
            Marshal.Copy(name, 0, IntPtr.Add(buffer, nameOffset), name.Length);
            if (!SetFileInformationByHandle(file, fileRenameInfoEx, buffer, size)) throw RotationError(path);
        }
        finally { Marshal.FreeHGlobal(buffer); }
    }

    private static IOException RotationError(string path)
    {
        var cause = new Win32Exception(Marshal.GetLastWin32Error());
        return new IOException($"Could not rotate diagnostic log '{path}': {cause.Message}", cause);
    }

    [StructLayout(LayoutKind.Sequential)]
    private struct RenameInfo
    {
        internal int Flags;
        internal IntPtr RootDirectory;
        internal int NameLength;
        internal ushort Name;
    }

    [DllImport("kernel32.dll", CharSet = CharSet.Unicode, ExactSpelling = true, SetLastError = true)]
    private static extern SafeFileHandle CreateFileW(string path, uint access, FileShare share,
        IntPtr security, uint disposition, uint flags, IntPtr template);

    [DllImport("kernel32.dll", ExactSpelling = true, SetLastError = true)]
    [return: MarshalAs(UnmanagedType.Bool)]
    private static extern bool SetFileInformationByHandle(SafeFileHandle file, int informationClass,
        IntPtr information, int size);
}
