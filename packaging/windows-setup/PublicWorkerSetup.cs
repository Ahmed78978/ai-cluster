using System;
using System.Drawing;
using System.IO;
using System.IO.Compression;
using System.Net;
using System.Reflection;
using System.Security.AccessControl;
using System.Security.Cryptography.X509Certificates;
using System.Security.Principal;
using System.Threading.Tasks;
using System.Windows.Forms;

[assembly: AssemblyTitle("AI Cluster Worker Setup")]
[assembly: AssemblyProduct("AI Cluster")]
[assembly: AssemblyCompany("AI Cluster contributors")]

internal sealed class PublicWorkerSetup : Form
{
    private readonly TextBox invitation;
    private readonly TextBox details;
    private readonly Button action;
    private readonly Button close;
    private readonly bool uninstall;
    private bool busy;

    [STAThread]
    internal static void Main(string[] args)
    {
        ServicePointManager.SecurityProtocol = SecurityProtocolType.Tls12;
        if (args.Length == 4 && args[0] == "--install-pairing" && args[2] == "--log")
        {
            using (var output = new StreamWriter(args[3], true))
            {
                output.AutoFlush = true;
                try
                {
                    RequireSetupSignature();
                    InstallPairing(Path.GetFullPath(args[1]), output.WriteLine);
                    output.WriteLine("AI Cluster Worker installation completed.");
                }
                catch (Exception error)
                {
                    output.WriteLine(error.ToString());
                    Environment.ExitCode = 1;
                }
            }
            return;
        }
        if (args.Length != 0 && !(args.Length == 1 && args[0] == "--uninstall"))
        {
            MessageBox.Show("Use Setup without arguments, or --uninstall to remove the worker.", "AI Cluster Worker Setup");
            Environment.ExitCode = 1;
            return;
        }
        Application.EnableVisualStyles();
        Application.SetCompatibleTextRenderingDefault(false);
        Application.Run(new PublicWorkerSetup(args.Length == 1 && args[0] == "--uninstall"));
    }

    private PublicWorkerSetup(bool uninstall)
    {
        this.uninstall = uninstall;
        Text = uninstall ? "Remove AI Cluster Worker" : "AI Cluster Worker Setup";
#if UNSIGNED_RELEASE
        Text += " (unsigned build)";
#endif
        Font = SystemFonts.MessageBoxFont;
        ClientSize = new Size(590, 375);
        MinimumSize = new Size(500, 345);
        StartPosition = FormStartPosition.CenterScreen;
        var layout = new TableLayoutPanel { Dock = DockStyle.Fill, ColumnCount = 1, Padding = new Padding(16) };
        layout.RowStyles.Add(new RowStyle(SizeType.AutoSize));
        layout.RowStyles.Add(new RowStyle(SizeType.AutoSize));
        layout.RowStyles.Add(new RowStyle(SizeType.Percent, 100));
        layout.RowStyles.Add(new RowStyle(SizeType.AutoSize));
        var explanation = new Label
        {
            AutoSize = true,
            MaximumSize = new Size(550, 0),
            Text = uninstall
                ? "Remove the AI Cluster Worker service and program files. Cached models stay on this PC."
                : "Setup will install a Windows service that starts at boot and connects to your AI Cluster controller. " +
                    "Paste the invitation for " + Environment.MachineName + ".",
        };
#if UNSIGNED_RELEASE
        explanation.Text = "This build is unsigned. " + explanation.Text;
#endif
        invitation = new TextBox
        {
            Dock = DockStyle.Fill, MaxLength = 4096, AccessibleName = "Setup invitation",
            Multiline = true, Height = 76, ScrollBars = ScrollBars.Vertical, Visible = !uninstall,
        };
        details = new TextBox { Dock = DockStyle.Fill, Multiline = true, ReadOnly = true, ScrollBars = ScrollBars.Vertical };
        var buttons = new FlowLayoutPanel { AutoSize = true, Dock = DockStyle.Fill, FlowDirection = FlowDirection.RightToLeft };
        close = new Button { Text = "Close", AutoSize = true };
        action = new Button { Text = uninstall ? "Remove" : "Install", AutoSize = true };
        close.Click += (sender, args) => Close();
        action.Click += Run;
        buttons.Controls.Add(close);
        buttons.Controls.Add(action);
        layout.Controls.Add(explanation, 0, 0);
        layout.Controls.Add(invitation, 0, 1);
        layout.Controls.Add(details, 0, 2);
        layout.Controls.Add(buttons, 0, 3);
        Controls.Add(layout);
        AcceptButton = action;
        FormClosing += (sender, args) => { if (busy) args.Cancel = true; };
    }

    private async void Run(object sender, EventArgs args)
    {
        RemoteInvitation enrollment = null;
        try
        {
            if (!uninstall)
                enrollment = RemoteInvitation.Parse(invitation.Text);
        }
        catch (InvalidDataException error)
        {
            details.Text = error.Message;
            return;
        }
        invitation.Clear();
        invitation.Enabled = false;
        action.Enabled = false;
        close.Enabled = false;
        busy = true;
        details.Clear();
        bool succeeded = false;
        IProgress<string> progress = new Progress<string>(line => details.AppendText(line + Environment.NewLine));
        try
        {
            await Task.Run(() =>
            {
                RequireSetupSignature();
                if (uninstall)
                    NativeWorkerInstall.Uninstall(progress.Report);
                else
                    Install(enrollment, progress.Report);
            });
            succeeded = true;
            details.AppendText((uninstall ? "AI Cluster Worker removed." :
                "AI Cluster Worker installed. Check the worker from your controller.") + Environment.NewLine);
        }
        catch (Exception error)
        {
            details.AppendText(error.Message + Environment.NewLine);
        }
        finally
        {
            invitation.Enabled = !succeeded;
            action.Enabled = !succeeded;
            close.Enabled = true;
            busy = false;
        }
    }

    private static void Install(RemoteInvitation enrollment, Action<string> log)
    {
        string stage = CreateStage();
        try
        {
            ExtractPayload(stage);
            string worker = Path.Combine(stage, "aicluster.exe");
            RequireWorkerSignature(worker);

            log("Connecting to your controller to pair this PC.");
            byte[] pairing = enrollment.Enroll(Environment.MachineName.ToLowerInvariant());
            File.WriteAllBytes(Path.Combine(stage, "worker-pairing.json"), pairing);
            NativeWorkerInstall.Install(stage, log);
        }
        finally
        {
            try { Directory.Delete(stage, true); }
            catch (IOException) { log("Windows could not remove the protected temporary setup folder."); }
            catch (UnauthorizedAccessException) { log("Windows could not remove the protected temporary setup folder."); }
        }
    }

    private static void RequireSetupSignature()
    {
#if !UNSIGNED_RELEASE
        NativeWorkerInstall.RequireTrustedExecutable(Application.ExecutablePath);
#endif
    }

    private static void RequireWorkerSignature(string worker)
    {
#if !UNSIGNED_RELEASE
        NativeWorkerInstall.RequireTrustedExecutable(worker);
        using (var setupSigner = new X509Certificate2(X509Certificate.CreateFromSignedFile(Application.ExecutablePath)))
        using (var workerSigner = new X509Certificate2(X509Certificate.CreateFromSignedFile(worker)))
        {
            if (!String.Equals(setupSigner.Subject, workerSigner.Subject, StringComparison.Ordinal) ||
                !String.Equals(setupSigner.Issuer, workerSigner.Issuer, StringComparison.Ordinal))
                throw new InvalidDataException("The worker and Setup have different publishers.");
        }
#endif
    }

    private static void InstallPairing(string pairing, Action<string> log)
    {
        string stage = CreateStage();
        try
        {
            ExtractPayload(stage);
            RequireWorkerSignature(Path.Combine(stage, "aicluster.exe"));
            File.Copy(pairing, Path.Combine(stage, "worker-pairing.json"), false);
            NativeWorkerInstall.Install(stage, log);
        }
        finally
        {
            try { Directory.Delete(stage, true); }
            catch (IOException) { log("Windows could not remove the protected temporary setup folder."); }
            catch (UnauthorizedAccessException) { log("Windows could not remove the protected temporary setup folder."); }
        }
    }

    private static string CreateStage()
    {
        var security = new DirectorySecurity();
        security.SetAccessRuleProtection(true, false);
        foreach (var account in new[] { WellKnownSidType.BuiltinAdministratorsSid, WellKnownSidType.LocalSystemSid })
            security.AddAccessRule(new FileSystemAccessRule(new SecurityIdentifier(account, null),
                FileSystemRights.FullControl, InheritanceFlags.ContainerInherit | InheritanceFlags.ObjectInherit,
                PropagationFlags.None, AccessControlType.Allow));
        string root = Environment.GetFolderPath(Environment.SpecialFolder.ProgramFiles);
        if (String.IsNullOrEmpty(root))
            throw new InvalidOperationException("Windows did not provide the Program Files folder.");
        string stage = Path.Combine(root, "AIClusterSetup-" + Guid.NewGuid().ToString("N"));
        Directory.CreateDirectory(stage, security);
        return stage;
    }

    private static void ExtractPayload(string stage)
    {
        using (var resource = typeof(PublicWorkerSetup).Assembly.GetManifestResourceStream("AICluster.PublicBundle.zip"))
        {
            if (resource == null)
                throw new InvalidDataException("Setup is missing its worker files.");
            using (var zip = new ZipArchive(resource, ZipArchiveMode.Read))
            {
                foreach (string name in new[] { "aicluster.exe", "runtime-assets.tsv" })
                {
                    var member = zip.GetEntry(name);
                    if (member == null || member.Length < 1 || member.Length > 32 * 1024 * 1024)
                        throw new InvalidDataException("Setup is missing a required worker file.");
                    ExtractMember(member, Path.Combine(stage, name));
                }
                string notices = Path.Combine(stage, "third-party");
                Directory.CreateDirectory(notices);
                foreach (var member in zip.Entries)
                {
                    if (member.FullName == "third-party/" + member.Name && member.Name.EndsWith(".txt", StringComparison.Ordinal) &&
                        member.Name.IndexOfAny(Path.GetInvalidFileNameChars()) < 0 && member.Length <= 1024 * 1024)
                        ExtractMember(member, Path.Combine(notices, member.Name));
                }
            }
        }
    }

    private static void ExtractMember(ZipArchiveEntry member, string path)
    {
        using (var source = member.Open())
        using (var destination = new FileStream(path, FileMode.CreateNew))
            source.CopyTo(destination);
    }
}
