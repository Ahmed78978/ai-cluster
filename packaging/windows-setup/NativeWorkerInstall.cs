using System;
using System.Collections.Generic;
using System.ComponentModel;
using System.Diagnostics;
using System.IO;
using System.IO.Compression;
using System.Net;
using System.Reflection;
using System.Runtime.InteropServices;
using System.Security.AccessControl;
using System.Security.Cryptography;
using System.Security.Cryptography.X509Certificates;
using System.Security.Principal;
using System.ServiceProcess;
using System.Text.RegularExpressions;
using System.Threading.Tasks;
using System.Web.Script.Serialization;
using Microsoft.Win32;
using Microsoft.Win32.SafeHandles;

internal static class NativeWorkerInstall
{
    private const string ServiceName = "AIClusterWorker";
    private const string DisplayName = "AI Cluster Worker";
    private const string LocalService = @"NT AUTHORITY\LocalService";
    private const string Executable = "aicluster.exe";
    private const string Pairing = "worker-pairing.json";
    private const string UninstallRoot = @"SOFTWARE\Microsoft\Windows\CurrentVersion\Uninstall";
    private const long MaxArchive = 512L * 1024 * 1024;
    private const long MaxUnpacked = 1024L * 1024 * 1024;
    private static readonly string[] RuntimeLibraries = { "msvcp140.dll", "vcruntime140.dll", "vcruntime140_1.dll" };

    internal static void Install(string stage, Action<string> log)
    {
        if (!Environment.Is64BitProcess)
            throw new InvalidOperationException("This installer requires Windows x64.");
        string id = ValidateRelayPairing(Path.Combine(stage, Pairing));
        string program = RequiredFolder(Environment.SpecialFolder.ProgramFiles);
        string state = Path.Combine(RequiredFolder(Environment.SpecialFolder.CommonApplicationData), ServiceName);
        string app = Path.Combine(program, ServiceName);
        string data = Path.Combine(state, "data");
        string config = Path.Combine(state, "worker.json");
        string prepared = Path.Combine(stage, "app");
        string executable = Path.Combine(app, Executable);
        string runtime = Path.Combine(app, "runtime");
        string setupName = "AIClusterWorkerSetup-" + Guid.NewGuid().ToString("N") + ".exe";
        bool appCreated = false, configCreated = false, serviceCreated = false, uninstallCreated = false;

        using (var manager = OpenServiceManager())
        {
            using (var existing = OpenExisting(manager))
                if (!existing.IsInvalid)
                    throw new InvalidOperationException("AI Cluster Worker is already installed. Uninstall it first.");
            if (Directory.Exists(app) || File.Exists(app))
                throw new InvalidOperationException("The AI Cluster Worker program folder already exists. Remove the previous installation first.");
            if (File.Exists(config) || Directory.Exists(config))
                throw new InvalidOperationException("This PC already has a worker pairing. Uninstall the previous worker first.");
            using (var existing = Registry.LocalMachine.OpenSubKey(UninstallRoot + "\\" + ServiceName))
                if (existing != null)
                    throw new InvalidOperationException("Windows already has an AI Cluster Worker uninstall entry. Uninstall the previous worker first.");

            try
            {
                ProtectDirectory(prepared, FileSystemRights.ReadAndExecute, true);
                log("Preparing the verified AI runtime…");
                PrepareRuntime(stage, Path.Combine(prepared, "runtime"), log);
                File.Copy(Path.Combine(stage, Executable), Path.Combine(prepared, Executable), false);
                File.Copy(Assembly.GetExecutingAssembly().Location, Path.Combine(prepared, setupName), false);
                CopyNotices(Path.Combine(stage, "third-party"), Path.Combine(prepared, "third-party"));

                ProtectDirectory(state, FileSystemRights.ReadAndExecute);
                ProtectDirectory(data, FileSystemRights.Modify);
                using (var source = File.OpenRead(Path.Combine(stage, Pairing)))
                using (var destination = new FileStream(config, FileMode.CreateNew, FileAccess.Write, FileShare.None))
                {
                    configCreated = true;
                    source.CopyTo(destination);
                    destination.Flush(true);
                }
                Directory.Move(prepared, app);
                appCreated = true;

                string command = QuotePath(executable) + " worker --service --managed --config " + QuotePath(config) +
                    " --runtime " + QuotePath(runtime) + " --data " + QuotePath(data);
                using (var service = CreateService(manager, ServiceName, DisplayName, ServiceAccess,
                    ServiceOwnProcess, ServiceAutoStart, ServiceErrorNormal, command, null, IntPtr.Zero,
                    null, LocalService, null))
                {
                    RequireHandle(service, "Create AI Cluster Worker service");
                    serviceCreated = true;
                    ConfigureRecovery(service);
                    log("Starting the AI Cluster Worker service…");
                    if (!StartService(service, 0, IntPtr.Zero))
                        ThrowWin32("Start AI Cluster Worker service");
                }
                using (var controller = new ServiceController(ServiceName))
                    controller.WaitForStatus(ServiceControllerStatus.Running, TimeSpan.FromSeconds(20));
                uninstallCreated = true;
                RegisterUninstall(app, Path.Combine(app, setupName));
                log("Worker " + id + " is installed. Check its relay connection from the controller.");
            }
            catch
            {
                bool serviceRemoved = !serviceCreated || TryRollback(() => RemoveService(manager), log);
                if (serviceRemoved)
                {
                    if (uninstallCreated)
                        TryRollback(RemoveUninstallEntry, log);
                    if (appCreated)
                        TryRollback(() => RemoveProgramDirectory(app, log), log);
                    if (configCreated)
                        TryRollback(() => File.Delete(config), log);
                }
                throw;
            }
        }
    }

    // The bootstrap executable can call this from an explicit, elevated
    // uninstall entry point. Pairing is removed and model/update data is kept.
    internal static void Uninstall(Action<string> log)
    {
        string app = Path.Combine(RequiredFolder(Environment.SpecialFolder.ProgramFiles), ServiceName);
        using (var registration = Registry.LocalMachine.OpenSubKey(UninstallRoot + "\\" + ServiceName))
        {
            if (registration == null || !String.Equals(registration.GetValue("InstallLocation") as string,
                app, StringComparison.OrdinalIgnoreCase))
                throw new InvalidOperationException("There is no AI Cluster Worker installation registered by this setup.");
        }
        using (var manager = OpenServiceManager())
            RemoveService(manager);
        string state = Path.Combine(RequiredFolder(Environment.SpecialFolder.CommonApplicationData), ServiceName);
        if (Directory.Exists(state))
        {
            CheckDirectory(state, true);
            string config = Path.Combine(state, "worker.json");
            if (File.Exists(config))
                File.Delete(config);
        }
        RemoveProgramDirectory(app, log);
        RemoveUninstallEntry();
        log("Worker uninstalled. Cached model and update files were kept.");
    }

    private static string ValidateRelayPairing(string path)
    {
        var file = new FileInfo(path);
        if (!file.Exists || file.Length == 0 || file.Length > 128 * 1024)
            throw new InvalidDataException("Setup requires a valid worker pairing file.");
        var json = new JavaScriptSerializer { MaxJsonLength = 128 * 1024 };
        var config = json.Deserialize<Dictionary<string, object>>(File.ReadAllText(path));
        object id, listen, relay, identity, url, token;
        Uri address;
        if (config == null || !config.TryGetValue("id", out id) ||
            !Regex.IsMatch(id as string ?? "", @"\A[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?\z") ||
            !config.TryGetValue("listen", out listen) || (listen as string) != "" ||
            !config.TryGetValue("identity", out identity) || !(identity is Dictionary<string, object>) ||
            !config.TryGetValue("relay", out relay))
            throw new InvalidDataException("Setup only accepts a private relay worker pairing.");
        var settings = relay as Dictionary<string, object>;
        if (settings == null || !settings.TryGetValue("url", out url) ||
            !Uri.TryCreate(url as string, UriKind.Absolute, out address) || address.Scheme != "wss" ||
            address.Host.Length == 0 || address.UserInfo.Length != 0 ||
            address.Query.Length != 0 || address.Fragment.Length != 0 ||
            !settings.TryGetValue("token", out token) || String.IsNullOrWhiteSpace(token as string))
            throw new InvalidDataException("Setup requires a valid HTTPS relay connection.");
        return (string)id;
    }

    private static string RequiredFolder(Environment.SpecialFolder folder)
    {
        string path = Environment.GetFolderPath(folder);
        if (!Path.IsPathRooted(path) || !Directory.Exists(path))
            throw new DirectoryNotFoundException("Windows could not locate " + folder + ".");
        return path;
    }

    private static void ProtectDirectory(string path, FileSystemRights serviceRights, bool programFiles = false)
    {
        var security = new DirectorySecurity();
        security.SetAccessRuleProtection(true, false);
        security.SetOwner(new SecurityIdentifier(WellKnownSidType.BuiltinAdministratorsSid, null));
        const InheritanceFlags inherit = InheritanceFlags.ContainerInherit | InheritanceFlags.ObjectInherit;
        foreach (var account in new[] { WellKnownSidType.BuiltinAdministratorsSid, WellKnownSidType.LocalSystemSid, WellKnownSidType.LocalServiceSid })
        {
            security.AddAccessRule(new FileSystemAccessRule(new SecurityIdentifier(account, null),
                account == WellKnownSidType.LocalServiceSid ? serviceRights : FileSystemRights.FullControl,
                inherit, PropagationFlags.None, AccessControlType.Allow));
        }
        if (programFiles)
            security.AddAccessRule(new FileSystemAccessRule(new SecurityIdentifier(WellKnownSidType.BuiltinUsersSid, null),
                FileSystemRights.ReadAndExecute, inherit, PropagationFlags.None, AccessControlType.Allow));
        if (Directory.Exists(path))
        {
            CheckDirectory(path, true);
            Directory.SetAccessControl(path, security);
        }
        else
        {
            Directory.CreateDirectory(path, security);
            CheckDirectory(path, true);
        }
    }

    private static void CheckDirectory(string path, bool ownerRequired)
    {
        if ((File.GetAttributes(path) & FileAttributes.ReparsePoint) != 0)
            throw new IOException("Unexpected reparse point at " + path + ".");
        if (ownerRequired)
        {
            var owner = (SecurityIdentifier)Directory.GetAccessControl(path, AccessControlSections.Owner).GetOwner(typeof(SecurityIdentifier));
            if (owner == null || (!owner.IsWellKnown(WellKnownSidType.BuiltinAdministratorsSid) && !owner.IsWellKnown(WellKnownSidType.LocalSystemSid)))
                throw new IOException("Unexpected owner at " + path + ".");
        }
    }

    private static void RemoveProgramDirectory(string path, Action<string> log)
    {
        if (!Directory.Exists(path))
            return;
        CheckDirectory(path, true);
        string setup = Path.GetFullPath(Assembly.GetExecutingAssembly().Location);
        if (!String.Equals(Path.GetDirectoryName(setup), path, StringComparison.OrdinalIgnoreCase))
        {
            Directory.Delete(path, true);
            return;
        }
        // Windows keeps the running EXE mapped until this uninstaller exits.
        foreach (string item in Directory.GetFileSystemEntries(path))
        {
            if (String.Equals(item, setup, StringComparison.OrdinalIgnoreCase))
                continue;
            if (Directory.Exists(item))
                Directory.Delete(item, true);
            else
                File.Delete(item);
        }
        const int delayUntilReboot = 4;
        if (!MoveFileEx(setup, null, delayUntilReboot) || !MoveFileEx(path, null, delayUntilReboot))
            ThrowWin32("Schedule removal of the running uninstall executable");
        log("Windows will remove the uninstall executable and empty program folder on the next restart.");
    }

    private static void RegisterUninstall(string app, string setup)
    {
        string publisher;
#if UNSIGNED_RELEASE
        publisher = "AI Cluster contributors (unsigned build)";
#else
        using (var signer = new X509Certificate2(X509Certificate.CreateFromSignedFile(setup)))
            publisher = signer.GetNameInfo(X509NameType.SimpleName, false);
#endif
        using (var key = Registry.LocalMachine.CreateSubKey(UninstallRoot + "\\" + ServiceName))
        {
            key.SetValue("DisplayName", DisplayName);
            key.SetValue("Publisher", publisher);
            key.SetValue("DisplayVersion", FileVersionInfo.GetVersionInfo(setup).FileVersion ?? "");
            key.SetValue("DisplayIcon", QuotePath(setup));
            key.SetValue("InstallLocation", app);
            key.SetValue("UninstallString", QuotePath(setup) + " --uninstall");
            key.SetValue("NoModify", 1, RegistryValueKind.DWord);
            key.SetValue("NoRepair", 1, RegistryValueKind.DWord);
        }
    }

    private static void RemoveUninstallEntry()
    {
        Registry.LocalMachine.DeleteSubKeyTree(UninstallRoot + "\\" + ServiceName, false);
    }

    private static void CopyNotices(string source, string destination)
    {
        if (!Directory.Exists(source))
            return;
        CheckDirectory(source, false);
        Directory.CreateDirectory(destination);
        foreach (string file in Directory.GetFiles(source))
        {
            if ((File.GetAttributes(file) & FileAttributes.ReparsePoint) != 0)
                throw new IOException("Unexpected third-party notice link.");
            File.Copy(file, Path.Combine(destination, Path.GetFileName(file)), false);
        }
        foreach (string directory in Directory.GetDirectories(source))
            CopyNotices(directory, Path.Combine(destination, Path.GetFileName(directory)));
    }

    private static bool TryRollback(Action action, Action<string> log)
    {
        try { action(); return true; }
        catch (Exception error) { log("Setup rollback needs attention: " + error.Message); return false; }
    }

    private static string QuotePath(string path)
    {
        if (path.Contains("\"") || path.EndsWith("\\", StringComparison.Ordinal))
            throw new IOException("Invalid worker installation path.");
        return "\"" + path + "\"";
    }

    private static void PrepareRuntime(string stage, string destination, Action<string> log)
    {
        string selected = null;
        if (File.Exists(Path.Combine(Environment.SystemDirectory, "vulkan-1.dll")))
        {
            string vulkan = DownloadRuntime(stage, "vulkan", log);
            EnsureVCRuntime(stage, vulkan, log);
            try
            {
                string devices = ProbeRuntime(vulkan);
                if (Regex.IsMatch(devices, @"(?im)^\s*Vulkan[0-9]+:\s*(?![^\r\n]*(?:llvmpipe|lavapipe|software rasterizer))\S"))
                {
                    selected = vulkan;
                    log("Vulkan GPU detected by the runtime probe.");
                }
            }
            catch (RuntimeProbeException error)
            {
                log("The verified Vulkan runtime could not initialize. " + error.Message);
            }
        }
        if (selected == null)
        {
            log("The runtime probe found no Vulkan GPU. Preparing the CPU runtime.");
            selected = DownloadRuntime(stage, "cpu", log);
            EnsureVCRuntime(stage, selected, log);
            ProbeRuntime(selected);
        }
        Directory.Move(selected, destination);
    }

    private static string DownloadRuntime(string stage, string backend, Action<string> log)
    {
        string[] manifest = File.ReadAllLines(Path.Combine(stage, "runtime-assets.tsv"));
        if (manifest.Length < 2 || !Regex.IsMatch(manifest[0], @"\Ab[0-9]{1,12}\z"))
            throw new InvalidDataException("Invalid embedded AI runtime version.");
        string match = null;
        foreach (string line in manifest)
        {
            if (!line.StartsWith("win-" + backend + " ", StringComparison.Ordinal))
                continue;
            if (match != null)
                throw new InvalidDataException("Duplicate embedded AI runtime entry.");
            match = line;
        }
        string[] entry = (match ?? "").Split(' ');
        if (entry.Length != 3 || !Regex.IsMatch(entry[1], @"\A[0-9a-f]{64}\z") ||
            !Regex.IsMatch(entry[2], @"\A[A-Za-z0-9_-][A-Za-z0-9_.-]{0,150}\.zip\z"))
            throw new InvalidDataException("Invalid embedded AI runtime asset.");

        string zip = Path.Combine(stage, entry[2]);
        log("Downloading pinned runtime " + entry[2] + "…");
        Download(new Uri("https://github.com/ggml-org/llama.cpp/releases/download/" + manifest[0] + "/" + entry[2]),
            zip, MaxArchive, HostForGitHub);
        using (var sha = SHA256.Create())
        using (var file = File.OpenRead(zip))
        {
            string digest = BitConverter.ToString(sha.ComputeHash(file)).Replace("-", "");
            if (!String.Equals(digest, entry[1], StringComparison.OrdinalIgnoreCase))
                throw new InvalidDataException("AI runtime archive checksum does not match the pinned release.");
        }

        string unpacked = Path.Combine(stage, "runtime-" + backend);
        // The directory retains its own ACL when moved into Program Files.
        ProtectDirectory(unpacked, FileSystemRights.ReadAndExecute, true);
        ExtractRuntime(zip, unpacked);
        File.WriteAllText(Path.Combine(unpacked, "aicluster-runtime.txt"), manifest[0] + " " + backend + "\n");
        return unpacked;
    }

    private static void ExtractRuntime(string path, string destination)
    {
        string root = Path.GetFullPath(destination) + Path.DirectorySeparatorChar;
        long unpacked = 0;
        using (var file = File.OpenRead(path))
        using (var zip = new ZipArchive(file, ZipArchiveMode.Read))
        {
            if (zip.Entries.Count > 4096)
                throw new InvalidDataException("Too many files in the AI runtime archive.");
            foreach (var entry in zip.Entries)
            {
                string relative = entry.FullName.Replace('/', Path.DirectorySeparatorChar);
                if (Path.IsPathRooted(relative) || relative.Contains(":"))
                    throw new InvalidDataException("Invalid AI runtime archive entry.");
                string target = Path.GetFullPath(Path.Combine(root, relative));
                if (!target.StartsWith(root, StringComparison.OrdinalIgnoreCase))
                    throw new InvalidDataException("AI runtime archive entry is outside the runtime folder.");
                if (entry.Name.Length == 0)
                {
                    Directory.CreateDirectory(target);
                    continue;
                }
                if (entry.Length > MaxUnpacked - unpacked)
                    throw new InvalidDataException("AI runtime archive exceeds the unpacked size limit.");
                Directory.CreateDirectory(Path.GetDirectoryName(target));
                using (var input = entry.Open())
                using (var output = new FileStream(target, FileMode.CreateNew, FileAccess.Write, FileShare.None))
                    unpacked += CopyLimited(input, output, entry.Length);
            }
        }
    }

    private static void EnsureVCRuntime(string stage, string runtime, Action<string> log)
    {
        if (VCRuntimePresent(runtime))
            return;
        string installer = Path.Combine(stage, "vc_redist.x64.exe");
        if (!File.Exists(installer))
        {
            log("Downloading the Microsoft Visual C++ x64 Redistributable…");
            Download(new Uri("https://aka.ms/vc14/vc_redist.x64.exe"), installer, 64L * 1024 * 1024, HostForMicrosoft);
            RequireTrustedExecutable(installer);
            using (var signer = new X509Certificate2(X509Certificate.CreateFromSignedFile(installer)))
                if (!String.Equals(signer.GetNameInfo(X509NameType.SimpleName, false), "Microsoft Corporation", StringComparison.Ordinal))
                    throw new InvalidDataException("Microsoft Visual C++ Redistributable did not have the expected Microsoft signer.");
        }

        log("Installing Microsoft's signed Visual C++ redistributable…");
        int exitCode;
        RunNative(installer, "/install /quiet /norestart", 180000, false, out exitCode);
        if (exitCode != 0 && exitCode != 3010 && exitCode != 1638)
            throw new InvalidOperationException("Microsoft Visual C++ installation failed (exit " + exitCode + ").");
        if (!VCRuntimePresent(runtime))
            throw new InvalidOperationException("Microsoft Visual C++ runtime files are unavailable. Complete any requested restart and run setup again.");
    }

    private static bool VCRuntimePresent(string runtime)
    {
        foreach (string name in RuntimeLibraries)
            if (!File.Exists(Path.Combine(runtime, name)) && !File.Exists(Path.Combine(Environment.SystemDirectory, name)))
                return false;
        return true;
    }

    private static string ProbeRuntime(string runtime)
    {
        int exitCode;
        string devices = RunNative(Path.Combine(runtime, "llama-server.exe"), "--list-devices", 30000, true, out exitCode);
        if (exitCode != 0 || String.IsNullOrWhiteSpace(devices))
            throw new RuntimeProbeException("The verified model runtime could not list devices (exit " + exitCode + "). Check the Windows runtime and GPU driver.");
        string help = RunNative(Path.Combine(runtime, "ggml-rpc-server.exe"), "--help", 15000, true, out exitCode);
        if (exitCode != 0 || help.IndexOf("--port", StringComparison.Ordinal) < 0)
            throw new RuntimeProbeException("The verified RPC runtime did not return the expected options (exit " + exitCode + ").");
        return devices;
    }

    private sealed class RuntimeProbeException : InvalidOperationException
    {
        public RuntimeProbeException(string message) : base(message) {}
    }

    private static string RunNative(string path, string arguments, int timeoutMilliseconds, bool capture, out int exitCode)
    {
        if (!File.Exists(path))
            throw new FileNotFoundException("Expected native installer component is missing.", Path.GetFileName(path));
        var start = new ProcessStartInfo(path, arguments) {
            WorkingDirectory = Path.GetDirectoryName(path), UseShellExecute = false, CreateNoWindow = true,
            RedirectStandardOutput = capture, RedirectStandardError = capture
        };
        using (var process = Process.Start(start))
        {
            if (process == null)
                throw new InvalidOperationException("Windows did not start " + Path.GetFileName(path) + ".");
            Task<string> output = capture ? process.StandardOutput.ReadToEndAsync() : null;
            Task<string> errors = capture ? process.StandardError.ReadToEndAsync() : null;
            if (!process.WaitForExit(timeoutMilliseconds))
            {
                process.Kill();
                process.WaitForExit();
                throw new System.TimeoutException(Path.GetFileName(path) + " timed out.");
            }
            exitCode = process.ExitCode;
            if (!capture)
                return "";
            if (!Task.WaitAll(new Task[] { output, errors }, 5000))
                throw new System.TimeoutException("The runtime probe did not close its output.");
            return output.Result + "\n" + errors.Result;
        }
    }

    private static bool HostForGitHub(string host)
    {
        return host == "github.com" || host.EndsWith(".githubusercontent.com", StringComparison.Ordinal);
    }

    private static bool HostForMicrosoft(string host)
    {
        return host == "aka.ms" || host.EndsWith(".microsoft.com", StringComparison.Ordinal) ||
            host.EndsWith(".visualstudio.com", StringComparison.Ordinal);
    }

    private static void Download(Uri url, string path, long limit, Func<string, bool> allowedHost)
    {
        for (int redirect = 0; redirect <= 8; redirect++)
        {
            if (url.Scheme != "https" || !url.IsDefaultPort || url.UserInfo.Length != 0 ||
                !allowedHost(url.DnsSafeHost.ToLowerInvariant()))
                throw new IOException("A runtime download pointed to an unexpected destination.");
            var request = (HttpWebRequest)WebRequest.Create(url);
            request.AllowAutoRedirect = false;
            request.Timeout = 30000;
            request.ReadWriteTimeout = 30000;
            request.UserAgent = "AIClusterWorkerSetup";
            using (var response = (HttpWebResponse)request.GetResponse())
            {
                int status = (int)response.StatusCode;
                if (status == 301 || status == 302 || status == 303 || status == 307 || status == 308)
                {
                    Uri next;
                    if (!Uri.TryCreate(url, response.Headers[HttpResponseHeader.Location], out next))
                        throw new IOException("A runtime download returned an invalid redirect.");
                    url = next;
                    continue;
                }
                if (status != 200 || response.ContentLength > limit)
                    throw new IOException("The runtime download returned an invalid response.");
                using (var input = response.GetResponseStream())
                using (var output = new FileStream(path, FileMode.CreateNew, FileAccess.Write, FileShare.None))
                    CopyLimited(input, output, limit);
                return;
            }
        }
        throw new IOException("The runtime download redirected too many times.");
    }

    private static long CopyLimited(Stream input, Stream output, long limit)
    {
        byte[] buffer = new byte[64 * 1024];
        long total = 0;
        for (int count; (count = input.Read(buffer, 0, buffer.Length)) != 0;)
        {
            if (count > limit - total)
                throw new IOException("A runtime payload exceeds the allowed size.");
            output.Write(buffer, 0, count);
            total += count;
        }
        return total;
    }

    private const uint ManagerAccess = 0x0001 | 0x0002; // connect and create service
    private const uint ServiceAccess = 0x0002 | 0x0004 | 0x0010 | 0x0020 | 0x00010000;
    private const uint ServiceOwnProcess = 0x10, ServiceAutoStart = 2, ServiceErrorNormal = 1;
    private const int ServiceMissing = 1060, ServiceMarkedForDelete = 1072;

    private static ServiceHandle OpenServiceManager()
    {
        ServiceHandle manager = OpenSCManager(null, null, ManagerAccess);
        RequireHandle(manager, "Open Service Control Manager");
        return manager;
    }

    private static ServiceHandle OpenExisting(ServiceHandle manager)
    {
        ServiceHandle service = OpenService(manager, ServiceName, ServiceAccess);
        if (!service.IsInvalid || Marshal.GetLastWin32Error() == ServiceMissing)
            return service;
        ThrowWin32("Open AI Cluster Worker service");
        return service;
    }

    private static void RemoveService(ServiceHandle manager)
    {
        using (var service = OpenExisting(manager))
        {
            if (service.IsInvalid)
                return;
            using (var controller = new ServiceController(ServiceName))
            {
                if (controller.Status == ServiceControllerStatus.StartPending)
                    controller.WaitForStatus(ServiceControllerStatus.Running, TimeSpan.FromSeconds(15));
                if (controller.Status != ServiceControllerStatus.Stopped)
                {
                    if (controller.Status != ServiceControllerStatus.StopPending)
                        controller.Stop();
                    controller.WaitForStatus(ServiceControllerStatus.Stopped, TimeSpan.FromSeconds(20));
                }
            }
            if (!DeleteService(service) && Marshal.GetLastWin32Error() != ServiceMarkedForDelete)
                ThrowWin32("Remove AI Cluster Worker service");
        }
    }

    private static void ConfigureRecovery(ServiceHandle service)
    {
        var description = new ServiceDescription { Text = "Serves model workloads for your paired AI cluster controller." };
        if (!ChangeServiceDescription(service, 1, ref description))
            ThrowWin32("Describe AI Cluster Worker service");
        uint[] delays = { 5000, 15000, 30000 };
        int size = Marshal.SizeOf(typeof(ServiceAction));
        IntPtr actions = Marshal.AllocHGlobal(size * delays.Length);
        try
        {
            for (int i = 0; i < delays.Length; i++)
                Marshal.StructureToPtr(new ServiceAction { Type = 1, Delay = delays[i] }, IntPtr.Add(actions, i * size), false);
            var failure = new FailureActions { ResetPeriod = 86400, Count = (uint)delays.Length, Actions = actions };
            if (!ChangeServiceFailureActions(service, 2, ref failure))
                ThrowWin32("Configure AI Cluster Worker service recovery");
            int onNonCrash = 1;
            if (!ChangeServiceFailureFlag(service, 4, ref onNonCrash))
                ThrowWin32("Enable AI Cluster Worker service recovery");
        }
        finally { Marshal.FreeHGlobal(actions); }
    }

    private static void RequireHandle(ServiceHandle handle, string operation)
    {
        if (handle.IsInvalid)
            ThrowWin32(operation);
    }

    private static void ThrowWin32(string operation)
    {
        int error = Marshal.GetLastWin32Error();
        throw new Win32Exception(error, operation + ": " + new Win32Exception(error).Message);
    }

    private sealed class ServiceHandle : SafeHandleZeroOrMinusOneIsInvalid
    {
        private ServiceHandle() : base(true) {}
        protected override bool ReleaseHandle() { return CloseServiceHandle(handle); }
    }

    [StructLayout(LayoutKind.Sequential, CharSet = CharSet.Unicode)]
    private struct ServiceDescription { public string Text; }

    [StructLayout(LayoutKind.Sequential)]
    private struct ServiceAction { public uint Type, Delay; }

    [StructLayout(LayoutKind.Sequential)]
    private struct FailureActions
    {
        public uint ResetPeriod;
        public IntPtr RebootMessage, Command;
        public uint Count;
        public IntPtr Actions;
    }

    [DllImport("advapi32.dll", EntryPoint = "OpenSCManagerW", ExactSpelling = true, CharSet = CharSet.Unicode, SetLastError = true)]
    private static extern ServiceHandle OpenSCManager(string machine, string database, uint access);

    [DllImport("advapi32.dll", EntryPoint = "OpenServiceW", ExactSpelling = true, CharSet = CharSet.Unicode, SetLastError = true)]
    private static extern ServiceHandle OpenService(ServiceHandle manager, string name, uint access);

    [DllImport("advapi32.dll", EntryPoint = "CreateServiceW", ExactSpelling = true, CharSet = CharSet.Unicode, SetLastError = true)]
    private static extern ServiceHandle CreateService(ServiceHandle manager, string name, string displayName,
        uint access, uint serviceType, uint startType, uint errorControl, string command,
        string loadOrderGroup, IntPtr tag, string dependencies, string account, string password);

    [DllImport("advapi32.dll", EntryPoint = "ChangeServiceConfig2W", ExactSpelling = true, SetLastError = true)]
    [return: MarshalAs(UnmanagedType.Bool)]
    private static extern bool ChangeServiceDescription(ServiceHandle service, int level, ref ServiceDescription description);

    [DllImport("advapi32.dll", EntryPoint = "ChangeServiceConfig2W", ExactSpelling = true, SetLastError = true)]
    [return: MarshalAs(UnmanagedType.Bool)]
    private static extern bool ChangeServiceFailureActions(ServiceHandle service, int level, ref FailureActions actions);

    [DllImport("advapi32.dll", EntryPoint = "ChangeServiceConfig2W", ExactSpelling = true, SetLastError = true)]
    [return: MarshalAs(UnmanagedType.Bool)]
    private static extern bool ChangeServiceFailureFlag(ServiceHandle service, int level, ref int flag);

    [DllImport("advapi32.dll", EntryPoint = "StartServiceW", ExactSpelling = true, SetLastError = true)]
    [return: MarshalAs(UnmanagedType.Bool)]
    private static extern bool StartService(ServiceHandle service, int argCount, IntPtr args);

    [DllImport("advapi32.dll", SetLastError = true)]
    [return: MarshalAs(UnmanagedType.Bool)]
    private static extern bool DeleteService(ServiceHandle service);

    [DllImport("advapi32.dll", SetLastError = true)]
    [return: MarshalAs(UnmanagedType.Bool)]
    private static extern bool CloseServiceHandle(IntPtr service);

    [DllImport("kernel32.dll", EntryPoint = "MoveFileExW", ExactSpelling = true, CharSet = CharSet.Unicode, SetLastError = true)]
    [return: MarshalAs(UnmanagedType.Bool)]
    private static extern bool MoveFileEx(string existing, string replacement, int flags);

    internal static void RequireTrustedExecutable(string path)
    {
        var info = new TrustFile { Size = (uint)Marshal.SizeOf(typeof(TrustFile)), Path = Path.GetFullPath(path) };
        IntPtr file = Marshal.AllocHGlobal(Marshal.SizeOf(typeof(TrustFile)));
        bool ready = false;
        try
        {
            Marshal.StructureToPtr(info, file, false);
            ready = true;
            var data = new TrustData {
                Size = (uint)Marshal.SizeOf(typeof(TrustData)), UiChoice = 2, // no UI
                UnionChoice = 1, File = file, StateAction = 1, // file, verify
                ProviderFlags = 0x80 // check the certificate chain for revocation
            };
            var action = new Guid("00AAC56B-CD44-11D0-8CC2-00C04FC295EE");
            int trust;
            try { trust = WinVerifyTrust(new IntPtr(-1), ref action, ref data); }
            finally
            {
                data.StateAction = 2; // close verification state
                WinVerifyTrust(new IntPtr(-1), ref action, ref data);
            }
            if (trust != 0)
                throw new InvalidDataException("Windows could not validate the Authenticode signature of " +
                    Path.GetFileName(path) + " (0x" + unchecked((uint)trust).ToString("X8") + ").");
        }
        finally
        {
            if (ready)
                Marshal.DestroyStructure(file, typeof(TrustFile));
            Marshal.FreeHGlobal(file);
        }
    }

    [StructLayout(LayoutKind.Sequential, CharSet = CharSet.Unicode)]
    private struct TrustFile
    {
        public uint Size;
        public string Path;
        public IntPtr Handle, Subject;
    }

    [StructLayout(LayoutKind.Sequential)]
    private struct TrustData
    {
        public uint Size;
        public IntPtr PolicyCallback, SipCallback;
        public uint UiChoice, RevocationChecks, UnionChoice;
        public IntPtr File;
        public uint StateAction;
        public IntPtr StateData, UrlReference;
        public uint ProviderFlags, UiContext;
        public IntPtr SignatureSettings;
    }

    [DllImport("wintrust.dll", ExactSpelling = true)]
    private static extern int WinVerifyTrust(IntPtr window, ref Guid action, ref TrustData data);
}
