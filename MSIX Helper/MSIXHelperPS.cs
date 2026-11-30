// MSIXHelperPS.cs - PowerShell host for MSIX Helper (Go).
//
// The helper loads the .NET Framework 4 runtime (CLR) into its own process and calls
// MSIXHelper.PowerShellHost.Run(). PowerShell 5.1 (System.Management.Automation) then runs
// INSIDE the helper process, so inside the MSIX container. powershell.exe is not used.
//
// Compiled by build.cmd with the C# compiler that ships with Windows (.NET Framework 4, C# 5):
// no Visual Studio or .NET SDK needed. AnyCPU: the same dll works for the 32-bit and 64-bit helper.
//
// Contract with the Go side (powershell.go):
//   argument     : <working dir> + '\x1F' + <script text>  (working dir may be empty)
//   return value : 0 = OK, 1 = the script wrote one or more errors, 2 = the script stopped (exception)
//   output       : environment variable MSIXHELPER_PSOUTPUT, one entry per line "<type>:<text>"
//                  O = output, I = information (Write-Host), W = warning, E = error, V = verbose, X = stopped
using System;
using System.Reflection;
using System.Text;
using System.Management.Automation;
using System.Management.Automation.Runspaces;

[assembly: AssemblyTitle("MSIX Helper PowerShell host")]
[assembly: AssemblyProduct("MSIX Helper (Go)")]
[assembly: AssemblyCompany("Provolve B.V.")]
[assembly: AssemblyVersion("0.15.5.0")]
[assembly: AssemblyFileVersion("0.15.5.0")]

namespace MSIXHelper
{
    public static class PowerShellHost
    {
        const string OutputVariable = "MSIXHELPER_PSOUTPUT";
        const int MaxOutput = 30000; // an environment variable holds at most 32767 characters

        static readonly object sync = new object();
        static StringBuilder buffer;
        static bool truncated;

        // Run is called by ICLRRuntimeHost::ExecuteInDefaultAppDomain: the signature must be static int (string).
        public static int Run(string argument)
        {
            buffer = new StringBuilder();
            truncated = false;
            int result = 0;
            try
            {
                string workingDir = "";
                string script = argument ?? "";
                int separator = script.IndexOf('\x1F');
                if (separator >= 0)
                {
                    workingDir = script.Substring(0, separator);
                    script = script.Substring(separator + 1);
                }

                using (Runspace runspace = RunspaceFactory.CreateRunspace(InitialSessionState.CreateDefault()))
                {
                    runspace.Open();
                    if (workingDir.Length > 0)
                        runspace.SessionStateProxy.Path.SetLocation(workingDir);

                    // Same as "powershell.exe -ExecutionPolicy Bypass" (also used by PsfLauncher), only for this process,
                    // so modules and dot-sourced scripts can be loaded. A policy enforced by Group Policy stays in force.
                    using (PowerShell policy = PowerShell.Create())
                    {
                        policy.Runspace = runspace;
                        policy.AddCommand("Set-ExecutionPolicy").AddParameter("Scope", "Process")
                              .AddParameter("ExecutionPolicy", "Bypass").AddParameter("Force");
                        try { policy.Invoke(); } catch (Exception) { }
                    }

                    using (PowerShell ps = PowerShell.Create())
                    {
                        ps.Runspace = runspace;

                        // All streams are collected the moment they are written, so the log keeps the order of the script.
                        ps.Streams.Error.DataAdded += delegate(object s, DataAddedEventArgs e)
                        {
                            ErrorRecord r = ((PSDataCollection<ErrorRecord>)s)[e.Index];
                            string text = r.ToString();
                            if (r.InvocationInfo != null && r.InvocationInfo.ScriptLineNumber > 0)
                                text += " (line " + r.InvocationInfo.ScriptLineNumber + ")";
                            Add('E', text);
                        };
                        ps.Streams.Warning.DataAdded += delegate(object s, DataAddedEventArgs e)
                        {
                            Add('W', ((PSDataCollection<WarningRecord>)s)[e.Index].Message);
                        };
                        ps.Streams.Verbose.DataAdded += delegate(object s, DataAddedEventArgs e)
                        {
                            Add('V', ((PSDataCollection<VerboseRecord>)s)[e.Index].Message);
                        };
                        ps.Streams.Information.DataAdded += delegate(object s, DataAddedEventArgs e)
                        {
                            object data = ((PSDataCollection<InformationRecord>)s)[e.Index].MessageData;
                            Add('I', data == null ? "" : data.ToString());
                        };

                        PSDataCollection<PSObject> input = new PSDataCollection<PSObject>();
                        input.Complete();
                        PSDataCollection<PSObject> output = new PSDataCollection<PSObject>();
                        output.DataAdded += delegate(object s, DataAddedEventArgs e)
                        {
                            PSObject o = ((PSDataCollection<PSObject>)s)[e.Index];
                            Add('O', o == null ? "" : o.ToString());
                        };

                        // Out-String -Stream formats objects the same way as the console, one line at a time.
                        ps.AddScript(script).AddCommand("Out-String").AddParameter("Stream");
                        ps.Invoke<PSObject, PSObject>(input, output, null);
                        if (ps.Streams.Error.Count > 0)
                            result = 1;
                    }
                }
            }
            catch (Exception ex)
            {
                Exception inner = ex;
                while (inner is TargetInvocationException && inner.InnerException != null)
                    inner = inner.InnerException;
                Add('X', inner.Message);
                result = 2;
            }

            string collected;
            lock (sync) { collected = buffer.ToString(); }
            if (truncated)
                collected += "W:Powershell output is truncated after " + MaxOutput + " characters.\n";
            Environment.SetEnvironmentVariable(OutputVariable, collected);
            return result;
        }

        // Add stores one record; multi-line text becomes one entry per line.
        static void Add(char type, string text)
        {
            lock (sync)
            {
                if (truncated)
                    return;
                foreach (string line in (text ?? "").Replace("\r\n", "\n").Split('\n'))
                {
                    if (buffer.Length + line.Length + 3 > MaxOutput)
                    {
                        truncated = true;
                        return;
                    }
                    buffer.Append(type).Append(':').Append(line.Replace('\r', ' ')).Append('\n');
                }
            }
        }
    }
}
