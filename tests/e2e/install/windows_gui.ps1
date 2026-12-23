#Requires -Version 5.1
param([Parameter(Mandatory = $true)][string]$InstallerPath, [switch]$Offline)
$ErrorActionPreference = 'Stop'
$ProgressPreference = 'SilentlyContinue'
$admin = [Security.Principal.WindowsPrincipal]::new([Security.Principal.WindowsIdentity]::GetCurrent())
if (-not $admin.IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)) { throw 'Run this acceptance in an elevated, disposable Windows runner.' }
$InstallerPath = (Resolve-Path -LiteralPath $InstallerPath).Path
$repo = (Resolve-Path (Join-Path $PSScriptRoot '../../..')).Path
$bootstrap = Join-Path $repo 'deploy/install_win.ps1'
$root = Join-Path ([IO.Path]::GetTempPath()) ('gptadmin-gui-' + [Guid]::NewGuid().ToString('N'))
$node = Join-Path $root 'node root'
$leaf = Join-Path $root 'executor root'
$fresh = Join-Path $root 'missing-choice'
$visual = Join-Path $root 'visual-only'
$nodeName = 'gui-node-' + [Guid]::NewGuid().ToString('N').Substring(0, 8)
$leafName = 'gui-leaf-' + [Guid]::NewGuid().ToString('N').Substring(0, 8)
New-Item -ItemType Directory -Force -Path $root | Out-Null
$script:AllowCleanup = $true

function Get-FreePort {
    $socket = [Net.Sockets.TcpListener]::new([Net.IPAddress]::Loopback, 0)
    $socket.Start()
    try { return $socket.LocalEndpoint.Port } finally { $socket.Stop() }
}
function Read-Settings([string]$Path) {
    $values = @{}
    foreach ($line in Get-Content -LiteralPath $Path) {
        $parts = $line -split '=', 2
        if ($parts.Length -eq 2) { $values[$parts[0]] = $parts[1] }
    }
    return $values
}
function Stop-OwnedProcess([Diagnostics.Process]$Process) {
    if (-not $Process -or $Process.HasExited) { return }
    $killer = $null
    try {
        $killer = Start-Process -FilePath "$env:SystemRoot\System32\taskkill.exe" -ArgumentList @('/PID', [string]$Process.Id, '/T', '/F') -NoNewWindow -PassThru
        if (-not $killer.WaitForExit(15000) -or -not $Process.WaitForExit(15000)) { throw 'Could not stop the owned setup process tree.' }
    } catch {
        # A disposable runner may be discarded with files left over. Never race
        # an installer still running by deleting its target underneath it.
        $script:AllowCleanup = $false
        throw
    } finally { if ($killer) { $killer.Dispose() } }
}
function Run-Setup([string[]]$Options, [string]$Directory, [int]$Expected = 0) {
    # /D must be the last NSIS option. Its unquoted tail is the complete path.
    if ($Offline) { $Options += '/OFFLINE' }
    $diagnostic = Join-Path $root ('result-' + [Guid]::NewGuid().ToString('N') + '.ini')
    $arguments = @('/S', ('/RESULTFILE="' + $diagnostic + '"')) + $Options + @('/D=' + $Directory)
    $process = Start-Process -FilePath $InstallerPath -ArgumentList $arguments -PassThru
    try {
        if (-not $process.WaitForExit(600000)) {
            Stop-OwnedProcess $process
            throw 'Windows installer did not complete within 10 minutes.'
        }
        if ($process.ExitCode -ne $Expected) {
            $reason = 'No diagnostic receipt was returned.'
            if (Test-Path -LiteralPath $diagnostic) { $reason = (Read-Settings $diagnostic).message }
            throw "Installer for $([IO.Path]::GetFileName($Directory)) returned $($process.ExitCode); expected $Expected. $reason"
        }
    } finally {
        try { Stop-OwnedProcess $process } finally { $process.Dispose() }
        Remove-Item -LiteralPath $diagnostic -Force -ErrorAction SilentlyContinue
    }
}
function Invoke-LocalHttp([string]$Uri, [hashtable]$Headers, [string]$Body = '') {
    $request = [Net.HttpWebRequest]::Create($Uri)
    $request.Proxy = $null
    $request.AllowAutoRedirect = $false
    $request.Timeout = 30000
    foreach ($key in $Headers.Keys) { $request.Headers[$key] = $Headers[$key] }
    if ($Body) {
        $request.Method = 'POST'; $request.ContentType = 'application/json'
        $bytes = [Text.Encoding]::UTF8.GetBytes($Body)
        $request.ContentLength = $bytes.Length
        $stream = $request.GetRequestStream()
        try { $stream.Write($bytes, 0, $bytes.Length) } finally { $stream.Dispose() }
    }
    try { $response = $request.GetResponse() }
    catch [Net.WebException] { $response = $_.Exception.Response; if (-not $response) { throw } }
    try {
        $reader = [IO.StreamReader]::new($response.GetResponseStream())
        try { return @{ StatusCode=[int]$response.StatusCode; Content=$reader.ReadToEnd() } }
        finally { $reader.Dispose() }
    } finally { $response.Dispose() }
}
function Wait-Server([string]$Url, [string]$Name, [string]$Status, [hashtable]$Headers) {
    for ($i = 0; $i -lt 60; $i++) {
        $response = Invoke-LocalHttp "$Url/servers" $Headers
        if ($response.StatusCode -eq 200) {
            $servers = ($response.Content | ConvertFrom-Json).servers
            if (@($servers | Where-Object { $_.name -eq $Name -and $_.status -eq $Status }).Count) { return }
        }
        Start-Sleep -Milliseconds 500
    }
    throw "Server $Name did not reach $Status."
}
function Stop-Installation([string]$Directory) {
    if (Test-Path -LiteralPath (Join-Path $Directory 'Uninstall.exe')) {
        # NSIS normally copies itself and exits before the child is done. Run an
        # explicit disposable copy with documented _?= so this is the real PID.
        # Keep _?= last and unquoted, including the directory's spaces.
        $copy = Join-Path $root ('uninstall-' + [Guid]::NewGuid().ToString('N') + '.exe')
        Copy-Item -LiteralPath (Join-Path $Directory 'Uninstall.exe') -Destination $copy
        $p = $null
        try {
            $p = Start-Process -FilePath $copy -ArgumentList @('/S', ('_?=' + $Directory)) -PassThru
            if (-not $p.WaitForExit(90000)) { Stop-OwnedProcess $p; throw 'Uninstaller timeout.' }
            if ($p.ExitCode -ne 0) { throw 'Uninstaller failed.' }
        } finally {
            if ($p) { try { Stop-OwnedProcess $p } finally { $p.Dispose() } }
            Remove-Item -LiteralPath $copy -Force -ErrorAction SilentlyContinue
        }
    } elseif ((Test-Path "$Directory/node.env") -or (Test-Path "$Directory/shellmcp.env")) {
        & powershell.exe -NoProfile -NonInteractive -ExecutionPolicy Bypass -File $bootstrap -System -Uninstall -InstallDir $Directory
        if ($LASTEXITCODE -ne 0) { throw 'Native cleanup failed.' }
    }
}

# Drive the real NSIS window before testing the actual installed runtimes. These
# Win32 controls are the same controls a person sees, not a replacement UI.
Add-Type -ReferencedAssemblies System.Drawing -TypeDefinition @'
using System;
using System.Collections.Generic;
using System.Runtime.InteropServices;
using System.Text;
using System.Drawing;
public static class NativeWizard {
  [StructLayout(LayoutKind.Sequential)] struct Icon { public int size; public IntPtr window; public int id; public Guid guid; }
  [DllImport("user32.dll")] static extern bool EnumWindows(EnumCallback callback, IntPtr data);
  [DllImport("user32.dll")] static extern uint GetWindowThreadProcessId(IntPtr window,out int pid);
  [DllImport("shell32.dll")] static extern int Shell_NotifyIconGetRect(ref Icon icon, out Rect rect);
  public static bool HasIcon(int process) {
    bool found=false;
    EnumWindows(delegate(IntPtr window,IntPtr data) {
      int pid; GetWindowThreadProcessId(window, out pid);
      if(pid==process) {
        Icon icon=new Icon { size=Marshal.SizeOf(typeof(Icon)), window=window, id=100 };
        Rect rect; found=Shell_NotifyIconGetRect(ref icon,out rect)>=0;
      }
      return !found;
    },IntPtr.Zero);
    return found;
  }
  public delegate bool EnumCallback(IntPtr window, IntPtr data);
  [DllImport("user32.dll")] public static extern bool EnumChildWindows(IntPtr parent, EnumCallback callback, IntPtr data);
  [DllImport("user32.dll")] public static extern IntPtr GetDlgItem(IntPtr parent, int id);
  [DllImport("user32.dll")] public static extern bool IsWindowEnabled(IntPtr window);
  [DllImport("user32.dll")] public static extern bool IsWindowVisible(IntPtr window);
  [DllImport("user32.dll")] public static extern int GetWindowLong(IntPtr window, int index);
  [DllImport("user32.dll", CharSet=CharSet.Unicode)] public static extern int GetClassName(IntPtr window, StringBuilder name, int count);
  [DllImport("user32.dll", CharSet=CharSet.Unicode)] public static extern int GetWindowText(IntPtr window, StringBuilder text, int count);
  [DllImport("user32.dll")] public static extern bool RedrawWindow(IntPtr window, IntPtr rect, IntPtr region, uint flags);
  [DllImport("user32.dll")] public static extern IntPtr SendMessage(IntPtr window, uint message, IntPtr wparam, IntPtr lparam);
  [DllImport("user32.dll", CharSet=CharSet.Unicode)] public static extern IntPtr SendMessage(IntPtr window, uint message, IntPtr wparam, string value);
  [StructLayout(LayoutKind.Sequential)] public struct Rect { public int Left, Top, Right, Bottom; }
  [DllImport("user32.dll")] public static extern bool GetWindowRect(IntPtr window, out Rect rect);
  [DllImport("user32.dll")] public static extern bool PrintWindow(IntPtr window, IntPtr dc, uint flags);
  public static IntPtr[] Controls(IntPtr parent, string wanted, bool radio) {
    var result = new List<IntPtr>();
    EnumChildWindows(parent, delegate(IntPtr window, IntPtr data) {
      var cls = new StringBuilder(100); GetClassName(window, cls, cls.Capacity);
      int style = GetWindowLong(window, -16) & 15;
      if (IsWindowVisible(window) && cls.ToString() == wanted && (!radio || style == 4 || style == 9)) result.Add(window);
      return true;
    }, IntPtr.Zero);
    return result.ToArray();
  }
  public static void Capture(IntPtr window, string path) {
    // Refresh the dialog and newly visible transparent labels before capture.
    RedrawWindow(window, IntPtr.Zero, IntPtr.Zero, 0x0185);
    Rect r; if (!GetWindowRect(window, out r)) throw new Exception("Cannot read wizard bounds");
    using (var bitmap = new Bitmap(r.Right-r.Left, r.Bottom-r.Top)) {
      using (var graphics = Graphics.FromImage(bitmap)) {
        IntPtr dc = graphics.GetHdc();
        try { if (!PrintWindow(window, dc, 0)) throw new Exception("Cannot capture the wizard"); }
        finally { graphics.ReleaseHdc(dc); }
      }
      bitmap.Save(path, System.Drawing.Imaging.ImageFormat.Png);
    }
  }
  public static string ReadText(IntPtr window) {
    var value = new StringBuilder(2048);
    GetWindowText(window, value, value.Capacity);
    return value.ToString();
  }
}
'@
$ui = $null
try {
    Run-Setup @() $fresh 2
    if (Test-Path -LiteralPath $fresh) { throw 'A fresh silent install without a role changed the computer.' }
    $ui = Start-Process -FilePath $InstallerPath -ArgumentList @('/D=' + $visual) -PassThru
    $window = [IntPtr]::Zero
    for ($i=0; $i -lt 80; $i++) {
        $ui.Refresh(); $window = $ui.MainWindowHandle
        if ($window -ne [IntPtr]::Zero -and [NativeWizard]::IsWindowEnabled([NativeWizard]::GetDlgItem($window, 1))) { break }
        if ($ui.HasExited) { throw 'Wizard exited before its welcome screen.' }
        Start-Sleep -Milliseconds 250
    }
    if ($window -eq [IntPtr]::Zero) { throw 'No native wizard window appeared.' }
    if ([NativeWizard]::ReadText($window) -notlike '*Bez Hands*') { throw 'Wizard product name must be Bez Hands.' }
    [void][NativeWizard]::SendMessage([NativeWizard]::GetDlgItem($window, 1), 0x00F5, [IntPtr]::Zero, [IntPtr]::Zero)
    $radios = @()
    for ($i=0; $i -lt 40; $i++) {
        $radios = @([NativeWizard]::Controls($window, 'Button', $true))
        if ($radios.Count -eq 2) { break }
        Start-Sleep -Milliseconds 250
    }
    if ($radios.Count -ne 2) { throw 'Wizard does not expose the two real role choices.' }
    $radioLabels = @($radios | ForEach-Object { [NativeWizard]::ReadText($_) })
    if ($radioLabels[0] -cne 'Full (Сервер + Клиент)' -or $radioLabels[1] -cne 'Клиент (подключить этот компьютер)') { throw 'Wizard role labels do not match the public names.' }
    $boxes = @([NativeWizard]::Controls($window, 'Button', $false) | Where-Object { ([NativeWizard]::GetWindowLong($_,-16) -band 15) -eq 3 })
    if ($boxes.Count -ne 1 -or [NativeWizard]::SendMessage($boxes[0],0x00F0,[IntPtr]::Zero,[IntPtr]::Zero).ToInt32() -ne 1) { throw 'Fresh interactive setup must offer a checked tray choice.' }
    foreach ($radio in $radios) {
        if ([NativeWizard]::SendMessage($radio, 0x00F0, [IntPtr]::Zero, [IntPtr]::Zero) -ne [IntPtr]::Zero) { throw 'Fresh GUI preselected an unknown role.' }
    }
    if ([NativeWizard]::IsWindowEnabled([NativeWizard]::GetDlgItem($window, 1))) { throw 'Next must require an explicit role.' }
    [void][NativeWizard]::SendMessage($radios[1], 0x00F5, [IntPtr]::Zero, [IntPtr]::Zero)
    $edits = @([NativeWizard]::Controls($window, 'Edit', $false))
    if ($edits.Count -ne 1) { throw 'Connect choice did not reveal exactly one address field.' }
    if ([NativeWizard]::IsWindowEnabled([NativeWizard]::GetDlgItem($window, 1))) { throw 'Connect choice accepted an empty address.' }
    [void][NativeWizard]::SendMessage($edits[0], 0x000C, [IntPtr]::Zero, 'https://admin.example.com')
    if (-not [NativeWizard]::IsWindowEnabled([NativeWizard]::GetDlgItem($window, 1))) { throw 'Connect choice stayed disabled with an address.' }
    $labels = @([NativeWizard]::Controls($window, 'Static', $false) | ForEach-Object { [NativeWizard]::ReadText($_) } | Where-Object { $_ })
    Write-Host ('Visible wizard labels: ' + ($labels | ConvertTo-Json -Compress))
    [NativeWizard]::Capture($window, (Join-Path (Split-Path $InstallerPath) 'windows-role-choice.png'))
    Stop-OwnedProcess $ui; $ui.Dispose(); $ui = $null
    if (Test-Path -LiteralPath $visual) { throw 'Choosing a role installed files before Install was pressed.' }
    $hubPort = Get-FreePort
    $url = "http://127.0.0.1:$hubPort"
    Run-Setup @('/ROLE=node', "/HUBPORT=$hubPort", ('/PORT=' + (Get-FreePort)), "/NAME=$nodeName") $node
    $cfg = Read-Settings "$node/node.env"
    $nodeReceipt = Get-Content "$node/setup/install-result.json" -Raw | ConvertFrom-Json
    $nodeMenu = Join-Path ([Environment]::GetFolderPath('CommonPrograms')) ("Bez Hands ($($nodeReceipt.install_id))")
    if (-not (Test-Path -LiteralPath $nodeMenu)) { throw 'Node Start Menu shortcut is missing.' }
    $tray = Join-Path $node 'setup/gptadmin-status.exe'
    $pref = Join-Path $env:APPDATA "GPTAdmin/status/$($nodeReceipt.install_id)/visible"
    if (!(Test-Path $tray) -or (Test-Path $pref)) { throw 'Silent setup must install controls without enabling the icon.' }
    function Tray-Processes { Get-Process -Name gptadmin-status -ErrorAction SilentlyContinue | Where-Object { $_.Path -eq $tray } }
    function Check-Tray([int]$Count) {
        for ($i=0; $i -lt 50; $i++) {
            $running = @(Tray-Processes)
            if ($running.Count -eq $Count -and (!$Count -or [NativeWizard]::HasIcon($running[0].Id))) { return }
            Start-Sleep -Milliseconds 200
        }
        throw "Expected $Count status processes."
    }
    $nodePid = (Get-Process -Name gptadmin-node | Where-Object { $_.Path -eq "$node\bin\gptadmin-node.exe" }).Id
    if (!$nodePid) { throw 'Missing original Node PID.' }
    foreach ($action in @('show','show','hide','show','hide')) {
        $p = Start-Process $tray -ArgumentList $action -PassThru
        if ($action -eq 'hide') { if (!$p.WaitForExit(10000) -or $p.ExitCode) { throw 'Hide failed.' }; Check-Tray 0 }
        else { Start-Sleep -Seconds 2; Check-Tray 1 }
        if (!(Get-Process -Id $nodePid -ErrorAction SilentlyContinue)) { throw 'Changing visibility interrupted Node.' }
    }
    Run-Setup @() $node
    Check-Tray 0
    if ((Get-Content -Raw $pref) -ne '0') { throw 'Upgrade lost disabled preference.' }
    Start-Process $tray -ArgumentList show
    Check-Tray 1
    $headers = @{Authorization="Bearer $($cfg.CTL_TOKEN)"}
    Wait-Server $url $nodeName 'online' $headers
    $body = @{target="shell:$nodeName"; cmd='echo windows-gui-ok > gui-receipt.txt'; cwd=$node; timeout=10} | ConvertTo-Json
    $response = Invoke-LocalHttp "$url/mcp-relay/shell_exec" $headers $body
    if ($response.StatusCode -eq 428) {
        $challenge = $response.Content | ConvertFrom-Json
        if ($challenge.executed -ne $false -or -not $challenge.context) { throw 'Invalid instruction challenge.' }
        $headers['X-GPTAdmin-Context'] = $challenge.context
        $response = Invoke-LocalHttp "$url/mcp-relay/shell_exec" $headers $body
    }
    if ($response.StatusCode -ne 200 -or -not (Test-Path "$node/gui-receipt.txt") -or (Get-Content "$node/gui-receipt.txt" -Raw).Trim() -ne 'windows-gui-ok') { throw 'The installed Node did not perform its harmless command.' }
    $task = Get-ScheduledTask -TaskName $cfg.SHELLMCP_SERVICE_NAME
    if ($task.State -ne 'Running' -or -not @($task.Triggers | Where-Object {$_.CimClass.CimClassName -eq 'MSFT_TaskBootTrigger'}).Count) { throw 'Node system startup was not installed.' }
    Run-Setup @('/ROLE=executor', "/HUBURL=$url", ('/PORT=' + (Get-FreePort)), "/NAME=$leafName") $leaf
    $before = Read-Settings "$leaf/shellmcp.env"
    Wait-Server $url $leafName 'awaiting_approval' $headers
    $receipt = Get-Content "$leaf/setup/install-result.json" -Raw | ConvertFrom-Json
    if ($receipt.role -ne 'executor' -or $receipt.hub_url -ne $url -or $receipt.scope -ne 'system') { throw 'Installer receipt does not describe the actual executor.' }
    $registry = "HKLM:\Software\Microsoft\Windows\CurrentVersion\Uninstall\GPTAdmin-$($receipt.install_id)"
    if ((Get-ItemProperty -LiteralPath $registry).InstallLocation -ne $leaf) { throw 'Installed Apps registration is missing.' }
    Run-Setup @() $leaf
    $after = Read-Settings "$leaf/shellmcp.env"
    if ($after.SHELLMCP_TOKEN -ne $before.SHELLMCP_TOKEN -or $after.HUB_URL -ne $url -or (Test-Path "$leaf/node.env")) { throw 'GUI update changed existing identity, manager or role.' }
    Stop-Installation $leaf
    if (-not (Test-Path "$leaf/shellmcp.env") -or (Test-Path "$leaf/bin/shellmcp.exe") -or (Test-Path "$leaf/Uninstall.exe") -or (Test-Path -LiteralPath $registry)) { throw 'Uninstall did not remove the program while retaining settings.' }
    if (Get-ScheduledTask -TaskName $before.SHELLMCP_SERVICE_NAME -ErrorAction SilentlyContinue) { throw 'Uninstall left its startup task.' }
    $leafMenu = Join-Path ([Environment]::GetFolderPath('CommonPrograms')) ("Bez Hands ($($receipt.install_id))")
    if ((Test-Path -LiteralPath $leafMenu) -or -not (Test-Path -LiteralPath $nodeMenu)) { throw 'Uninstall changed the shortcuts of another installation.' }
    Stop-Installation $node
    Check-Tray 0
    if ((Test-Path $tray) -or (Test-Path $nodeMenu)) { throw 'Uninstall left the status executable or menu.' }
    Write-Host 'PASS: checked tray choice, shell icon, singleton, unchanged Node PID, hidden upgrade, real command, enrollment and removal.'
} finally {
    if ($ui) { try { Stop-OwnedProcess $ui } finally { $ui.Dispose() } }
    if ($script:AllowCleanup) {
        if (Test-Path "$leaf/bin/shellmcp.exe") { Stop-Installation $leaf }
        if (Test-Path "$node/bin/gptadmin-node.exe") { Stop-Installation $node }
        Remove-Item -LiteralPath $root -Recurse -Force -ErrorAction Continue
    }
}
